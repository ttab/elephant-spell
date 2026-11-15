package internal

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ttab/elephantine"
	"github.com/ttab/howdah"
)

// Entity sync page templates.
const (
	tmplEntitySync     = "entity_sync.html"
	tmplEntitySyncMain = "entity_sync_main.html"
)

// EntitySyncSource is what the entity sync page reads and writes: the sync's
// state, and the reload event. The Application implements it.
type EntitySyncSource interface {
	EntitySyncStatus(ctx context.Context) (*EntitySyncStatus, error)
	RequestEntityReload(ctx context.Context, language string) ([]string, error)
}

// EntitySyncUI is the admin UI's entity sync page: the state of the entity
// sync, and a button that makes every replica rebuild its entity index from
// the entity table. Entities are managed in eidos2 and only mirrored here, so
// there is deliberately no entity browser and nothing to edit. Both routes
// need the spell_write scope.
type EntitySyncUI struct {
	log    *slog.Logger
	auth   howdah.Authenticator
	source EntitySyncSource

	// writer reports who the signed-in user is and whether they have the
	// spell_write scope. Tests replace it, as the access token howdah
	// keeps in the context cannot be set from outside.
	writer func(ctx context.Context) (string, bool)
}

func NewEntitySyncUI(
	logger *slog.Logger,
	auth howdah.Authenticator,
	source EntitySyncSource,
) *EntitySyncUI {
	return &EntitySyncUI{
		log:    logger,
		auth:   auth,
		source: source,
		writer: writeScopeSubject,
	}
}

// writeScopeSubject returns the subject of the signed-in user's access token
// and whether it carries the spell_write scope.
func writeScopeSubject(ctx context.Context) (string, bool) {
	accessToken, ok := howdah.AccessToken(ctx)
	if !ok {
		return "", false
	}

	var claims elephantine.JWTClaims

	err := accessToken.Claims(&claims)
	if err != nil {
		return "", false
	}

	return claims.Subject, claims.HasScope(ScopeSpellcheckWrite)
}

func (d *EntitySyncUI) GetTemplateFuncs() template.FuncMap {
	return template.FuncMap{}
}

func (d *EntitySyncUI) RegisterRoutes(mux *howdah.PageMux) {
	d.registerRoutes(mux)
}

// registerRoutes registers the page handlers on a pageRouter, so that tests
// can serve them without a howdah application.
func (d *EntitySyncUI) registerRoutes(mux pageRouter) {
	mux.HandleFunc("GET /entities/{$}", d.page)
	mux.HandleFunc("POST /entities/_reload", d.reload)
}

func (d *EntitySyncUI) MenuHook(hooks *howdah.MenuHooks) {
	hooks.RegisterHook(func() []howdah.MenuItem {
		return []howdah.MenuItem{
			{
				Title:  howdah.TL("EntitySync", "Entity sync"),
				HREF:   "/entities/",
				Weight: 27,
			},
		}
	})
}

// requireWriter authenticates the request and refuses a user without the
// spell_write scope.
func (d *EntitySyncUI) requireWriter(
	ctx context.Context, w http.ResponseWriter, r *http.Request,
) (context.Context, string, error) {
	ctx, err := d.auth.RequireAuth(ctx, w, r)
	if err != nil {
		return nil, "", err
	}

	subject, ok := d.writer(ctx)
	if !ok {
		return nil, "", forbiddenScope()
	}

	return ctx, subject, nil
}

func (d *EntitySyncUI) page(
	ctx context.Context, w http.ResponseWriter, r *http.Request,
) (*howdah.Page, error) {
	ctx, _, err := d.requireWriter(ctx, w, r)
	if err != nil {
		return nil, err
	}

	view, err := d.view(ctx)
	if err != nil {
		return nil, howdah.InternalHTTPError(err)
	}

	return &howdah.Page{
		Template: tmplEntitySync,
		Title:    howdah.TL("EntitySync", "Entity sync"),
		Contents: view,
	}, nil
}

func (d *EntitySyncUI) reload(
	ctx context.Context, w http.ResponseWriter, r *http.Request,
) (*howdah.Page, error) {
	ctx, subject, err := d.requireWriter(ctx, w, r)
	if err != nil {
		return nil, err
	}

	err = parseForm(r)
	if err != nil {
		return nil, err
	}

	// An empty language is every language.
	language := strings.TrimSpace(r.FormValue("language"))

	languages, err := d.source.RequestEntityReload(ctx, language)
	if errors.Is(err, ErrUnknownEntityLanguage) {
		return nil, howdah.NewHTTPError(
			http.StatusBadRequest, "Error",
			"There are no entities in that language", err)
	} else if err != nil {
		return nil, howdah.InternalHTTPError(err)
	}

	d.log.InfoContext(ctx, "entity reload requested from the admin UI",
		"languages", languages, "sub", subject)

	view, err := d.view(ctx)
	if err != nil {
		return nil, howdah.InternalHTTPError(err)
	}

	view.Reloaded = true
	view.ReloadedLanguages = languages

	return &howdah.Page{
		Template: tmplEntitySyncMain,
		Contents: view,
	}, nil
}

// entitySyncView is the entity sync page, with the times and ages formatted
// for display.
type entitySyncView struct {
	Enabled   bool
	Lock      *entitySyncLockView
	Follower  *entitySyncFollowerView
	Initial   *entityInitialSyncView
	Languages []EntityLanguageStatus

	// Reloaded is set on the response to a reload, with the languages
	// a reload was requested for, none when there were no entities.
	Reloaded          bool
	ReloadedLanguages []string
}

type entitySyncLockView struct {
	Holder     string
	Touched    string
	TouchedAge string
}

type entitySyncFollowerView struct {
	Position  int64
	CaughtUp  bool
	LastEvent string
	Lag       string
	Stored    string
	StoredAge string
}

type entityInitialSyncView struct {
	Done       bool
	Started    string
	Updated    string
	UpdatedAge string
	Written    int64
}

func (d *EntitySyncUI) view(ctx context.Context) (entitySyncView, error) {
	status, err := d.source.EntitySyncStatus(ctx)
	if err != nil {
		return entitySyncView{}, fmt.Errorf("read the entity sync status: %w", err)
	}

	return entitySyncViewOf(status), nil
}

func entitySyncViewOf(s *EntitySyncStatus) entitySyncView {
	view := entitySyncView{
		Enabled:   s.Enabled,
		Languages: s.Languages,
	}

	if s.Lock != nil {
		view.Lock = &entitySyncLockView{
			Holder:     s.Lock.Holder,
			Touched:    formatUITime(s.Lock.Touched),
			TouchedAge: formatAge(s.Now.Sub(s.Lock.Touched)),
		}
	}

	if f := s.Follower; f != nil {
		view.Follower = &entitySyncFollowerView{
			Position:  f.Position,
			CaughtUp:  f.CaughtUp,
			Stored:    formatUITime(f.Stored),
			StoredAge: formatAge(s.Now.Sub(f.Stored)),
		}

		if !f.LastEvent.IsZero() {
			view.Follower.LastEvent = formatUITime(f.LastEvent)
			view.Follower.Lag = formatAge(f.Lag(s.Now))
		}
	}

	if i := s.Initial; i != nil {
		view.Initial = &entityInitialSyncView{
			Done:       i.Done,
			Updated:    formatUITime(i.Updated),
			UpdatedAge: formatAge(s.Now.Sub(i.Updated)),
			Written:    i.Written,
		}

		if !i.Started.IsZero() {
			view.Initial.Started = formatUITime(i.Started)
		}
	}

	return view
}

// formatUITime formats a time for the admin UI, in UTC.
func formatUITime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05") + " UTC"
}

// formatAge formats a duration as its two largest units: "45s", "3m 12s",
// "2h 5m", "3d 4h". A negative duration, a clock difference between the
// database and whoever wrote the time, is shown as zero.
func formatAge(d time.Duration) string {
	d = max(d, 0).Round(time.Second)

	days := int64(d / (24 * time.Hour))
	hours := int64(d/time.Hour) % 24
	minutes := int64(d/time.Minute) % 60
	seconds := int64(d/time.Second) % 60

	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
