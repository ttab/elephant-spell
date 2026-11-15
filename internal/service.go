package internal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-api/spell/spellconnect"
	"github.com/ttab/elephant-spell/dictionaries"
	"github.com/ttab/elephant-spell/hunspell"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/pg/joblock"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/howdah"
	"golang.org/x/oauth2"
)

const (
	ScopeSpellcheckWrite = "spell_write"

	// EventlogChannel is the PostgreSQL NOTIFY channel used to signal that a
	// new eventlog entry is available. The payload is the new event id, but
	// it only serves as a wake-up: the consumer reads all events after its
	// own cursor.
	EventlogChannel = "eventlog"

	// eventPollInterval is the fallback period for draining the eventlog when
	// no notification arrives — the recovery backstop for a silently broken
	// LISTEN connection.
	eventPollInterval = time.Minute

	// eventlogRetention is how long events are kept before pruning. The window
	// only needs to comfortably exceed consumer lag (the fallback poll
	// interval plus listener reconnect/bounce recovery time); a restarting
	// replica reloads full state and resumes from the latest id, so older
	// events are never needed.
	eventlogRetention = time.Hour

	// eventlogPruneInterval is how often the prune job runs.
	eventlogPruneInterval = 15 * time.Minute

	// DefaultPageSize is the page size ListEntries and ListRules use when
	// the request leaves page_size unset.
	DefaultPageSize = 100

	// MaxPageSize is the largest page ListEntries and ListRules return; a
	// larger page_size is capped to it. The moderation queue reads up to
	// this many pending entries and rules per language in one page.
	MaxPageSize = 500

	// ReadyCheckDictionary is the name of the readiness check that passes
	// once the custom dictionary, rules and entities have been loaded.
	ReadyCheckDictionary = "custom_dictionary"

	// entryKeyConstraint is the primary key of the entry table, (language,
	// entry).
	entryKeyConstraint = "entry_pkey"
)

var (
	_ spell.Check        = &Application{}
	_ spell.Dictionaries = &Application{}
	_ spell.Rules        = &Application{}
)

type Parameters struct {
	Addr            string
	ProfileAddr     string
	TLSAddr         string
	CertFile        string
	KeyFile         string
	Logger          *slog.Logger
	Database        *pgxpool.Pool
	PubsubDatabase  *pgxpool.Pool
	AuthInfoParser  elephantine.AuthInfoParser
	Registerer      prometheus.Registerer
	CORSHosts       []string
	PingInterval    time.Duration
	PingGrace       time.Duration
	DefaultLanguage string

	// HunspellHandles is the most hunspell handles each language may
	// load, which bounds how many checks run hunspell for that language
	// at once. Zero means hunspell.DefaultHandles.
	HunspellHandles int

	// MaxExpansions is the most strings an entry's common mistakes may
	// expand to, all of its "{a|b}" patterns together. Zero means
	// DefaultMaxExpansions.
	MaxExpansions int

	// Documents is the repository client the entity sync follows the
	// repository eventlog and fetches entity documents with, authenticated
	// as the service account. Nil leaves the entity sync off.
	Documents repository.Documents

	// OIDC configuration for the web UI. When OIDCProvider is nil the
	// web UI is not served.
	OIDCProvider *oidc.Provider
	OIDCVerifier *oidc.IDTokenVerifier
	OIDCConfig   *oauth2.Config

	// CookieKeyring seals the session and post-login redirect cookies.
	// howdah has no mode that writes a refresh token to the browser in
	// the clear, so it is required whenever the web UI is served.
	CookieKeyring *howdah.CookieKeyring

	// InsecureCookies drops the Secure attribute from the cookies howdah
	// sets, which a deployment served over plain HTTP needs for the
	// browser to send the session back. For local development only.
	InsecureCookies bool

	// Embedded filesystems for the web UI.
	Templates fs.FS
	Locales   fs.FS
	Assets    fs.FS
	Docs      fs.FS
}

func NewApplication(
	_ context.Context, p Parameters,
) (*Application, error) {
	dictFS := dictionaries.GetFS()

	dictFiles, err := dictFS.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("list embedded dictionaries: %w", err)
	}

	handles := p.HunspellHandles
	if handles == 0 {
		handles = hunspell.DefaultHandles
	}

	maxExpansions := p.MaxExpansions
	if maxExpansions == 0 {
		maxExpansions = DefaultMaxExpansions
	}

	// One entity index for the whole process, not one per spellchecker:
	// a check falls back to entities in other languages, so every
	// spellchecker holds the same index.
	entities := NewEntityIndex(p.Logger)

	languages := make(map[string]*Spellcheck)

	// Instantiate one spellchecker per language. Each checker loads its
	// first hunspell handle now, and further handles from the embedded
	// files when checks start waiting for one.
	for _, file := range dictFiles {
		lang, ok := strings.CutSuffix(file.Name(), ".dic")
		if !ok {
			continue
		}

		checker, err := hunspell.NewCheckerFS(
			dictFS, lang+".aff", lang+".dic",
			hunspell.WithHandles(handles),
		)
		if err != nil {
			return nil, fmt.Errorf("create hunspell checker for %q: %w",
				lang, err)
		}

		// Convert from sv_SE to sv-se.
		code := strings.ToLower(strings.Replace(lang, "_", "-", 1))

		spell, err := NewSpellcheck(code, checker,
			WithMaxExpansions(maxExpansions),
			WithEntityIndex(entities),
			WithSpellcheckLogger(p.Logger.With("language", code)))
		if err != nil {
			return nil, fmt.Errorf("create spellchecker: %w", err)
		}

		languages[code] = spell
	}

	metrics, err := NewMetrics(p.Registerer, languages, entities)
	if err != nil {
		return nil, fmt.Errorf("register metrics: %w", err)
	}

	// FanOut signals the in-process consumer that the eventlog has advanced;
	// the Subscriber owns the single LISTEN connection (on the direct pool,
	// as LISTEN cannot go through PgBouncer) and provides built-in ping-based
	// health checking.
	updates := pg.NewFanOut[int64](EventlogChannel)

	subscriber := pg.NewSubscriber(
		p.Logger, p.PubsubDatabase,
		[]pg.ChannelSubscription{updates},
		pg.WithPingInterval(p.PingInterval),
		pg.WithPingGrace(p.PingGrace),
	)

	// Wire the fallback-poll recovery: when consecutive polls keep finding
	// work without an intervening notification the Subscriber is bounced to
	// rebuild a silently-broken LISTEN connection.
	err = updates.EnableRecovery(
		elephantine.NewMetricsHelper(p.Registerer),
		subscriber.Bounce,
	)
	if err != nil {
		return nil, fmt.Errorf("enable eventlog recovery: %w", err)
	}

	app := Application{
		p:          p,
		logger:     p.Logger,
		db:         p.Database,
		q:          postgres.New(p.Database),
		languages:  languages,
		entities:   entities,
		metrics:    metrics,
		documents:  p.Documents,
		updates:    updates,
		subscriber: subscriber,

		maxExpansions: maxExpansions,
	}

	return &app, nil
}

type Application struct {
	p          Parameters
	logger     *slog.Logger
	db         *pgxpool.Pool
	q          *postgres.Queries
	updates    *pg.FanOut[int64]
	subscriber *pg.Subscriber

	languages map[string]*Spellcheck

	// entities holds every loaded entity, for all languages at once.
	entities *EntityIndex

	// documents is the repository client of the entity sync, nil when
	// the sync is off.
	documents repository.Documents

	// metrics holds the service's collectors. It is nil in tests that
	// build an Application by hand.
	metrics *Metrics

	// maxExpansions is the most strings an entry's common mistakes may
	// expand to.
	maxExpansions int

	// loaded is set once the entry updater has preloaded the custom
	// dictionary, rules and entities and caught up with the local
	// eventlog.
	loaded atomic.Bool
}

func (a *Application) Run(ctx context.Context) error {
	grace := elephantine.NewGracefulShutdown(a.logger, 10*time.Second)
	server := elephantine.NewAPIServer(
		a.logger, a.p.Addr, a.p.ProfileAddr,
		elephantine.APIServerCORSHosts(a.p.CORSHosts...),
		elephantine.APIServerTLS(a.p.TLSAddr, a.p.CertFile, a.p.KeyFile),
	)

	opts, err := elephantine.NewDefaultServiceOptions(
		a.logger, a.p.AuthInfoParser, a.p.Registerer,
		elephantine.ServiceAuthRequired,
	)
	if err != nil {
		return fmt.Errorf("set up service options: %w", err)
	}

	checkServer := spell.NewCheckServer(a, opts.ServerOptions())
	dictServer := spell.NewDictionariesServer(a, opts.ServerOptions())
	rulesServer := spell.NewRulesServer(a, opts.ServerOptions())

	server.RegisterAPI(checkServer, opts)
	server.RegisterAPI(dictServer, opts)
	server.RegisterAPI(rulesServer, opts)

	// The same three services on their Connect paths
	// (/elephant.spell.<Service>/), served by the same *Application. The
	// generated ServiceHandlers adapt the plain spell.* interfaces, so
	// there is one implementation and no second set of methods to keep in
	// step; the handlers return coded errors that each stack renders in
	// its own vocabulary.
	handlerOpts := opts.HandlerOptions()

	checkPath, checkHandler := spellconnect.NewCheckServiceHandler(
		a, handlerOpts...)
	dictPath, dictHandler := spellconnect.NewDictionariesServiceHandler(
		a, handlerOpts...)
	rulesPath, rulesHandler := spellconnect.NewRulesServiceHandler(
		a, handlerOpts...)

	server.RegisterConnect(checkPath, checkHandler, opts)
	server.RegisterConnect(dictPath, dictHandler, opts)
	server.RegisterConnect(rulesPath, rulesHandler, opts)

	// The web UI is optional: without a login client there is nothing to
	// serve it with, and the RPC surface stands on its own.
	if a.p.OIDCProvider != nil {
		err = a.setupUI(server.Mux)
		if err != nil {
			return fmt.Errorf("set up web UI: %w", err)
		}
	}

	a.registerReadyChecks(server.Health)

	grp := elephantine.NewErrGroup(ctx, a.logger)

	grp.Required("server", func(ctx context.Context) error {
		return server.ListenAndServe(grace.CancelOnQuit(ctx))
	})

	grp.Required("subscriber", func(ctx context.Context) error {
		return a.subscriber.Run(grace.CancelOnStop(ctx))
	})

	grp.Required("entry_updater", func(ctx context.Context) error {
		return a.runEntryUpdater(grace.CancelOnStop(ctx))
	})

	grp.Required("eventlog_pruner", func(ctx context.Context) error {
		return joblock.Run(
			grace.CancelOnStop(ctx), a.db, a.logger,
			"eventlog-pruner", "eventlog-prune",
			joblock.Options{},
			a.runEventlogPruner)
	})

	// Off, and opting out of the group, without a repository client.
	grp.Required(entitySyncTask, a.entitySyncJob(grace))

	err = grp.Wait()
	if err != nil {
		return fmt.Errorf("run server: %w", err)
	}

	return nil
}

// registerReadyChecks adds the readiness checks that keep a replica out of
// service until it can answer spellchecks with the custom dictionary.
func (a *Application) registerReadyChecks(health *elephantine.HealthServer) {
	// Required, because it only reads a flag: it competes with request
	// handling for nothing, so it cannot fail because the replica is busy.
	health.AddReadyFunction(ReadyCheckDictionary, a.dictionaryReady)
}

// dictionaryReady reports whether the custom dictionary, rules and entities
// have been loaded, the readiness check registered as ReadyCheckDictionary.
func (a *Application) dictionaryReady(_ context.Context) error {
	if !a.loaded.Load() {
		return errors.New(
			"the custom dictionary and entities have not been loaded yet")
	}

	return nil
}

// runEventlogPruner periodically deletes events past the retention window. It
// runs under a job lock so only one replica prunes at a time. A failed prune
// is logged but not fatal — the lock is kept and the next tick retries.
func (a *Application) runEventlogPruner(ctx context.Context) error {
	ticker := time.NewTicker(eventlogPruneInterval)
	defer ticker.Stop()

	for {
		before := pgtype.Timestamptz{
			Time:  time.Now().Add(-eventlogRetention),
			Valid: true,
		}

		removed, err := a.q.PruneEventlog(ctx, before)
		switch {
		case err != nil:
			a.logger.ErrorContext(ctx, "prune eventlog",
				elephantine.LogKeyError, err)
		case removed > 0:
			a.logger.InfoContext(ctx, "pruned eventlog",
				"removed", removed)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// runEntryUpdater keeps the spellcheckers in sync with the custom dictionary
// by following the eventlog. It preloads the current entries as a baseline,
// then drains the log on every notification ("wake up and drain") and on a
// periodic fallback tick. The fallback drain's result is reported to the
// FanOut so it can bounce the Subscriber when polling is the only thing
// keeping the consumer afloat.
func (a *Application) runEntryUpdater(ctx context.Context) error {
	// The notification payload is just a kick — the consumer always drains
	// every event past its cursor — so a buffer of one pending wake-up is
	// all the listener channel needs.
	events := make(chan int64, 1)

	go a.updates.ListenAll(ctx, events)

	// Read the cursor before preloading: preload then sees a database state
	// at least as new as the cursor, so every event up to the cursor is
	// already reflected and only later events need replaying. Events that
	// land between the two reads are simply replayed idempotently.
	cursor, err := a.q.GetLastEventID(ctx)
	if err != nil {
		return fmt.Errorf("read last event id: %w", err)
	}

	err = a.preloadEntries(ctx)
	if err != nil {
		return fmt.Errorf("preload entries: %w", err)
	}

	err = a.preloadRules(ctx)
	if err != nil {
		return fmt.Errorf("preload rules: %w", err)
	}

	err = a.preloadEntities(ctx)
	if err != nil {
		return fmt.Errorf("preload entities: %w", err)
	}

	// Catch up on anything written during startup before settling into the
	// notify/poll loop.
	_, cursor, err = a.drainEventlog(ctx, cursor)
	if err != nil {
		return fmt.Errorf("initial eventlog drain: %w", err)
	}

	// The replica now answers spellchecks with the custom dictionary and
	// the entities.
	a.loaded.Store(true)

	ticker := time.NewTicker(eventPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-events:
			// Wire-side wake-up: the FanOut has already reset the
			// recovery streak, so we just drain. A transient failure is
			// not fatal — the next tick (or kick) retries from the same
			// cursor.
			_, cursor, err = a.drainEventlog(ctx, cursor)
			if err != nil {
				a.logger.ErrorContext(ctx, "drain eventlog on notification",
					elephantine.LogKeyError, err)
			}
		case <-ticker.C:
			var applied int

			applied, cursor, err = a.drainEventlog(ctx, cursor)
			if err != nil {
				a.logger.ErrorContext(ctx, "poll eventlog",
					elephantine.LogKeyError, err)

				continue
			}

			a.updates.Polled(applied)
		}
	}
}

func (a *Application) setupUI(mux *http.ServeMux) error {
	var authOpts []howdah.OIDCAuthOption

	if a.p.InsecureCookies {
		authOpts = append(authOpts, howdah.WithInsecureCookies())
	}

	cAuth, err := howdah.NewOIDCAuth(
		a.p.OIDCProvider, a.p.OIDCVerifier, *a.p.OIDCConfig,
		a.p.CookieKeyring, authOpts...,
	)
	if err != nil {
		return fmt.Errorf("set up authentication: %w", err)
	}

	supportedLanguages := make([]string, 0, len(a.languages))
	for code := range a.languages {
		supportedLanguages = append(supportedLanguages, code)
	}

	cDicts := NewDictionariesUI(
		a.logger, cAuth, a.p.AuthInfoParser, a, a,
		supportedLanguages, a.p.DefaultLanguage,
		WithDictionariesMaxExpansions(a.maxExpansions),
	)

	cRules := NewRulesUI(
		a.logger, cAuth, a.p.AuthInfoParser, a, a,
		supportedLanguages, a.p.DefaultLanguage,
	)

	cSpellcheck := NewSpellcheckUI(
		a.logger, cAuth, a.p.AuthInfoParser, a,
		supportedLanguages, a.p.DefaultLanguage,
	)

	// Shown whether or not this deployment runs the entity sync: the page
	// says when it is off, and the entities already in the table are
	// still matched and can still be reloaded.
	cEntities := NewEntitySyncUI(a.logger, cAuth, a)

	cLangs, err := NewLanguages(a.p.Locales)
	if err != nil {
		return fmt.Errorf("load languages: %w", err)
	}

	cUserInfo := NewUserInfo(a.logger, cAuth)

	cDocs, err := NewDocsUI(cAuth, a.p.Docs)
	if err != nil {
		return fmt.Errorf("create docs component: %w", err)
	}

	_, err = howdah.NewApplication(
		a.logger, mux,
		a.p.Templates, a.p.Locales, a.p.Assets,
		[]howdah.Component{
			cAuth, cLangs, cUserInfo, cSpellcheck, cDicts, cRules,
			cEntities, cDocs,
		},
	)
	if err != nil {
		return fmt.Errorf("create howdah application: %w", err)
	}

	return nil
}

// SupportedLanguages implements spell.Dictionaries.
func (a *Application) SupportedLanguages(
	_ context.Context, _ *spell.SupportedLanguagesRequest,
) (*spell.SupportedLanguagesResponse, error) {
	var res spell.SupportedLanguagesResponse

	for language := range a.languages {
		res.Languages = append(res.Languages, &spell.Language{
			Code: language,
		})
	}

	return &res, nil
}

// lookupLanguage lower-cases a language code, the way the check RPCs resolve
// one. Reads use it alone; writes go through writeLanguage.
func lookupLanguage(language string) string {
	return strings.ToLower(language)
}

// writeLanguage resolves the language of a dictionary or rule write the way
// the check RPCs resolve it, and refuses one that is missing or has no
// spellchecker, with an error that names the field.
func (a *Application) writeLanguage(field, language string) (string, error) {
	if language == "" {
		return "", rpc.RequiredArgument(field)
	}

	code := lookupLanguage(language)

	_, ok := a.languages[code]
	if !ok {
		return "", rpc.InvalidArgumentf(field,
			"unsupported language %q", language)
	}

	return code, nil
}

// pageWindow turns a page number and page size from a list request into a
// limit and offset. An unset page size means DefaultPageSize, a larger one
// than MaxPageSize is capped to it, and a negative page, or one so far out
// that its offset overflows, is refused.
func pageWindow(page, pageSize int64) (limit, offset int64, err error) {
	limit = pageSize

	switch {
	case limit <= 0:
		limit = DefaultPageSize
	case limit > MaxPageSize:
		limit = MaxPageSize
	}

	if page < 0 {
		return 0, 0, rpc.InvalidArgument("page", "must not be negative")
	}

	if page > math.MaxInt64/limit {
		return 0, 0, rpc.InvalidArgument("page", "too large")
	}

	return limit, page * limit, nil
}

// requireWriteScope authorizes a dictionary or rule write. The error is
// returned as the *connect.Error the check produced: the Connect mount
// renders it directly, and the Twirp mount's interceptor — installed by
// ServiceOptions.ServerOptions — translates it. One implementation serves
// both stacks precisely because nothing here picks a protocol.
func requireWriteScope(ctx context.Context) (*elephantine.AuthInfo, error) {
	info, err := rpc.RequireAnyScope(ctx, ScopeSpellcheckWrite)
	if err != nil {
		return nil, err
	}

	return info, nil
}

// DeleteEntry implements spell.Dictionaries.
func (a *Application) DeleteEntry(
	ctx context.Context, req *spell.DeleteEntryRequest,
) (_ *spell.DeleteEntryResponse, outErr error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	language, err := a.writeLanguage("language", req.Language)
	if err != nil {
		return nil, err
	}

	if req.Text == "" {
		return nil, rpc.RequiredArgument("text")
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	err = q.DeleteEntry(ctx, postgres.DeleteEntryParams{
		Language: language,
		Entry:    req.Text,
	})
	if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	err = a.recordChange(ctx, q, tx, language, req.Text, true, eventKindEntry)
	if err != nil {
		return nil, rpc.Internalf("record entry change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.DeleteEntryResponse{}, nil
}

// RenameEntry implements spell.Dictionaries.
func (a *Application) RenameEntry(
	ctx context.Context, req *spell.RenameEntryRequest,
) (_ *spell.RenameEntryResponse, outErr error) {
	auth, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	language, err := a.writeLanguage("language", req.Language)
	if err != nil {
		return nil, err
	}

	if req.Text == "" {
		return nil, rpc.RequiredArgument("text")
	}

	if req.NewText == "" {
		return nil, rpc.RequiredArgument("new_text")
	}

	if req.NewText == req.Text {
		return nil, rpc.InvalidArgument("new_text",
			"must differ from the current text")
	}

	// The entry's common mistakes and forms were checked when it was
	// written; only the text changes.
	err = a.entryLimitsArgument("new_", req.NewText, nil, nil)
	if err != nil {
		return nil, err
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	// Refuse to clobber an existing entry with the target text.
	_, err = q.GetEntry(ctx, postgres.GetEntryParams{
		Language: language,
		Entry:    req.NewText,
	})
	if err == nil {
		return nil, rpc.AlreadyExists(
			"an entry with that text already exists")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	affected, err := q.RenameEntry(ctx, postgres.RenameEntryParams{
		Language:  language,
		Entry:     req.Text,
		NewEntry:  req.NewText,
		Updated:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedBy: auth.Claims.Subject,
	})
	if pg.IsConstraintError(err, entryKeyConstraint) {
		// An entry with the target text was created after the check
		// above.
		return nil, rpc.AlreadyExists(
			"an entry with that text already exists")
	} else if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	if affected == 0 {
		return nil, rpc.NotFound("entry does not exist")
	}

	// A rename is a remove of the old text plus an add of the new one, so the
	// listener clears the stale phrase and loads the renamed one.
	err = a.recordChange(ctx, q, tx, language, req.Text, true, eventKindEntry)
	if err != nil {
		return nil, rpc.Internalf("record entry change: %w", err)
	}

	err = a.recordChange(ctx, q, tx, language, req.NewText, false, eventKindEntry)
	if err != nil {
		return nil, rpc.Internalf("record entry change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.RenameEntryResponse{}, nil
}

// GetEntry implements spell.Dictionaries.
func (a *Application) GetEntry(
	ctx context.Context, req *spell.GetEntryRequest,
) (*spell.GetEntryResponse, error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Language == "" {
		return nil, rpc.RequiredArgument("language")
	}

	if req.Text == "" {
		return nil, rpc.RequiredArgument("text")
	}

	row, err := a.q.GetEntry(ctx, postgres.GetEntryParams{
		Language: lookupLanguage(req.Language),
		Entry:    req.Text,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, rpc.NotFound("entry does not exist")
	} else if err != nil {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	level, err := entryLevelToRPC(row.Level)
	if err != nil {
		return nil, rpc.Internalf("get entry level: %v", err)
	}

	var (
		forms         map[string]string
		caseSensitive bool
	)

	if row.Data != nil {
		forms = row.Data.Forms
		caseSensitive = row.Data.CaseSensitive
	}

	var updated string
	if row.Updated.Valid {
		updated = row.Updated.Time.Format(time.RFC3339)
	}

	entry := &spell.CustomEntry{
		Language:       row.Language,
		Text:           row.Entry,
		Status:         string(row.Status),
		Description:    row.Description,
		CommonMistakes: row.CommonMistakes,
		Level:          level,
		Forms:          forms,
		Updated:        updated,
		UpdatedBy:      row.UpdatedBy,
		CaseSensitive:  caseSensitive,
	}

	applyEntryGuards(entry, row.Data)

	res := spell.GetEntryResponse{Entry: entry}

	return &res, nil
}

// applyEntryGuards copies an entry's stored context guards onto its RPC
// representation.
func applyEntryGuards(e *spell.CustomEntry, d *postgres.EntryData) {
	if d == nil {
		return
	}

	e.Before = d.Before
	e.After = d.After
	e.NotBefore = d.NotBefore
	e.NotAfter = d.NotAfter
}

// ListDictionaries implements spell.Dictionaries.
func (a *Application) ListDictionaries(
	ctx context.Context, _ *spell.ListDictionariesRequest,
) (*spell.ListDictionariesResponse, error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := a.q.ListDictionaries(ctx)
	if err != nil {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	ruleRows, err := a.q.ListRuleCounts(ctx)
	if err != nil {
		return nil, rpc.Internalf("read rule counts: %w", err)
	}

	// Merge per-language word and rule counts into one entry per language.
	byLang := make(map[string]*spell.CustomDictionary)

	dict := func(lang string) *spell.CustomDictionary {
		d, ok := byLang[lang]
		if !ok {
			d = &spell.CustomDictionary{Language: lang}
			byLang[lang] = d
		}

		return d
	}

	for _, row := range rows {
		d := dict(row.Language)
		d.EntryCount = row.Entries
		d.PendingCount = row.Pending
	}

	for _, row := range ruleRows {
		d := dict(row.Language)
		d.RuleCount = row.Rules
		d.RulePendingCount = row.Pending
	}

	var res spell.ListDictionariesResponse

	for _, d := range byLang {
		res.Dictionaries = append(res.Dictionaries, d)
	}

	return &res, nil
}

// ListEntries implements spell.Dictionaries.
func (a *Application) ListEntries(
	ctx context.Context,
	req *spell.ListEntriesRequest,
) (*spell.ListEntriesResponse, error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if strings.Contains(req.Query, "%") {
		return nil, rpc.InvalidArgument("query", "query cannot contain '%'")
	}

	var pattern string

	if req.Query != "" {
		pattern = "%" + req.Query + "%"
	}

	status, err := entryStatusFilter(req.Status)
	if err != nil {
		return nil, err
	}

	limit, offset, err := pageWindow(req.Page, req.PageSize)
	if err != nil {
		return nil, err
	}

	rows, err := a.q.ListEntries(ctx, postgres.ListEntriesParams{
		Language: pg.TextOrNull(lookupLanguage(req.Language)),
		Query:    pg.TextOrNull(pattern),
		Status:   status,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	res := spell.ListEntriesResponse{
		Entries: make([]*spell.CustomEntry, len(rows)),
	}

	for i, row := range rows {
		level, err := entryLevelToRPC(row.Level)
		if err != nil {
			return nil, rpc.Internalf("get entry level: %v", err)
		}

		var (
			forms         map[string]string
			caseSensitive bool
		)

		if row.Data != nil {
			forms = row.Data.Forms
			caseSensitive = row.Data.CaseSensitive
		}

		var updated string
		if row.Updated.Valid {
			updated = row.Updated.Time.Format(time.RFC3339)
		}

		res.Entries[i] = &spell.CustomEntry{
			Language:       row.Language,
			Text:           row.Entry,
			Status:         string(row.Status),
			Description:    row.Description,
			CommonMistakes: row.CommonMistakes,
			Level:          level,
			Forms:          forms,
			Updated:        updated,
			UpdatedBy:      row.UpdatedBy,
			CaseSensitive:  caseSensitive,
		}

		applyEntryGuards(res.Entries[i], row.Data)
	}

	return &res, nil
}

// SetEntry implements spell.Dictionaries.
func (a *Application) SetEntry(
	ctx context.Context, req *spell.SetEntryRequest,
) (_ *spell.SetEntryResponse, outErr error) {
	auth, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Entry == nil {
		return nil, rpc.RequiredArgument("entry")
	}

	language, err := a.writeLanguage("entry.language", req.Entry.Language)
	if err != nil {
		return nil, err
	}

	if req.Entry.Text == "" {
		return nil, rpc.RequiredArgument("entry.text")
	}

	status, err := entryStatusArgument("entry.status", req.Entry.Status)
	if err != nil {
		return nil, err
	}

	err = a.entryLimitsArgument("entry.",
		req.Entry.Text, req.Entry.CommonMistakes, req.Entry.Forms)
	if err != nil {
		return nil, err
	}

	level, err := entryLevelFromRPC(req.Entry.Level)
	if err != nil {
		return nil, err
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	err = q.SetEntry(ctx, postgres.SetEntryParams{
		Language:       language,
		Entry:          req.Entry.Text,
		Status:         status,
		Description:    req.Entry.Description,
		CommonMistakes: req.Entry.CommonMistakes,
		Level:          level,
		Data: &postgres.EntryData{
			Forms:         req.Entry.Forms,
			CaseSensitive: req.Entry.CaseSensitive,
			Before:        req.Entry.Before,
			After:         req.Entry.After,
			NotBefore:     req.Entry.NotBefore,
			NotAfter:      req.Entry.NotAfter,
		},
		Updated:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedBy: auth.Claims.Subject,
	})
	if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	err = a.recordChange(ctx, q, tx, language, req.Entry.Text, false, eventKindEntry)
	if err != nil {
		return nil, rpc.Internalf("record entry change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.SetEntryResponse{}, nil
}

// entryLimitsArgument refuses common mistakes that expand to more strings
// than an entry may have, and an entry text, common mistake or form that has
// more words than the phrase window holds, with an InvalidArgument error that
// names the field. The prefix is prepended to the field name.
func (a *Application) entryLimitsArgument(
	prefix string, text string, commonMistakes []string,
	forms map[string]string,
) error {
	err := CheckEntryLimits(text, commonMistakes, forms, a.maxExpansions)

	var (
		lengthErr    *PhraseLengthError
		expansionErr *ExpansionLimitError
	)

	switch {
	case err == nil:
		return nil
	case errors.As(err, &expansionErr):
		return rpc.InvalidArgument(prefix+"common_mistakes",
			expansionErr.Error())
	case errors.As(err, &lengthErr):
		return rpc.InvalidArgument(prefix+lengthErr.Field, lengthErr.Error())
	default:
		return rpc.Internalf("check phrase lengths: %w", err)
	}
}

// SetEntryStatus implements spell.Dictionaries. It updates only the moderation
// status of an existing entry — the lightweight path used by the accept/reject
// workflow.
func (a *Application) SetEntryStatus(
	ctx context.Context, req *spell.SetEntryStatusRequest,
) (_ *spell.SetEntryStatusResponse, outErr error) {
	auth, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	language, err := a.writeLanguage("language", req.Language)
	if err != nil {
		return nil, err
	}

	if req.Text == "" {
		return nil, rpc.RequiredArgument("text")
	}

	status, err := entryStatusArgument("status", req.Status)
	if err != nil {
		return nil, err
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	affected, err := q.SetEntryStatus(ctx, postgres.SetEntryStatusParams{
		Language:  language,
		Entry:     req.Text,
		Status:    status,
		Updated:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedBy: auth.Claims.Subject,
	})
	if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	if affected == 0 {
		return nil, rpc.NotFound("entry does not exist")
	}

	err = a.recordChange(ctx, q, tx, language, req.Text, false, eventKindEntry)
	if err != nil {
		return nil, rpc.Internalf("record entry change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.SetEntryStatusResponse{}, nil
}

// ruleToRPC converts a stored rule row to its RPC representation.
func ruleToRPC(r postgres.Rule) (*spell.Rule, error) {
	level, err := entryLevelToRPC(r.Level)
	if err != nil {
		return nil, err
	}

	var updated string
	if r.Updated.Valid {
		updated = r.Updated.Time.Format(time.RFC3339)
	}

	out := &spell.Rule{
		Id:          r.ID,
		Language:    r.Language,
		Name:        r.Name,
		Status:      string(r.Status),
		Description: r.Description,
		Level:       level,
		Pattern:     r.Pattern,
		Replacement: r.Replacement,
		Updated:     updated,
		UpdatedBy:   r.UpdatedBy,
	}

	if r.Data != nil {
		out.Before = r.Data.Before
		out.After = r.Data.After
		out.NotBefore = r.Data.NotBefore
		out.NotAfter = r.Data.NotAfter
		out.CaseSensitive = r.Data.CaseSensitive
	}

	return out, nil
}

func entryLevelFromRPC(level spell.CorrectionLevel) (postgres.EntryLevel, error) {
	l := postgres.EntryLevelError

	switch level {
	case spell.CorrectionLevel_LEVEL_ERROR:
	case spell.CorrectionLevel_LEVEL_SUGGESTION:
		l = postgres.EntryLevelSuggestion
	case spell.CorrectionLevel_LEVEL_UNSPECIFIED:
	default:
		return "", rpc.InvalidArgument("level",
			"unhandled level")
	}

	return l, nil
}

// entryStatusArgument checks a moderation status from a request. The column
// is an enum, so an unknown status would otherwise fail as an internal
// database error; worse, before the enum anything other than "pending" was
// stored and silently left the moderation queue. An empty status is a missing
// argument, anything other than "pending" or "accepted" an invalid one.
func entryStatusArgument(field string, status string) (postgres.EntryStatus, error) {
	s := postgres.EntryStatus(status)

	switch s {
	case postgres.EntryStatusPending, postgres.EntryStatusAccepted:
		return s, nil
	case "":
		return "", rpc.RequiredArgument(field)
	default:
		return "", rpc.InvalidArgumentf(field,
			"status must be %q or %q, not %q",
			postgres.EntryStatusPending, postgres.EntryStatusAccepted,
			status)
	}
}

// entryStatusFilter checks an optional moderation status filter from a list
// request. An empty status lists every status.
func entryStatusFilter(status string) (postgres.NullEntryStatus, error) {
	if status == "" {
		return postgres.NullEntryStatus{}, nil
	}

	s, err := entryStatusArgument("status", status)
	if err != nil {
		return postgres.NullEntryStatus{}, err
	}

	return postgres.NullEntryStatus{EntryStatus: s, Valid: true}, nil
}

func entryLevelToRPC(level postgres.EntryLevel) (spell.CorrectionLevel, error) {
	switch level {
	case postgres.EntryLevelError:
		return spell.CorrectionLevel_LEVEL_ERROR, nil
	case postgres.EntryLevelSuggestion:
		return spell.CorrectionLevel_LEVEL_SUGGESTION, nil
	default:
		return spell.CorrectionLevel_LEVEL_UNSPECIFIED,
			fmt.Errorf("unexpected postgres.EntryLevel: %#v", level)
	}
}

// Text implements spell.Check.
func (a *Application) Text(
	ctx context.Context, req *spell.TextRequest,
) (*spell.TextResponse, error) {
	_, ok := elephantine.GetAuthInfo(ctx)
	if !ok {
		return nil, rpc.Unauthenticated("unauthenticated")
	}

	langCode := lookupLanguage(req.Language)

	lang, ok := a.languages[langCode]
	if !ok {
		return nil, rpc.InvalidArgumentf("language",
			"unsupported language %q", req.Language)
	}

	accepted, err := a.acceptedArgument(langCode, req.Accepted)
	if err != nil {
		return nil, err
	}

	res := spell.TextResponse{
		Misspelled: make([]*spell.Misspelled, len(req.Text)),
	}

	for i := range req.Text {
		// Stop between texts once nobody is waiting for the result.
		err := ctx.Err()
		if err != nil {
			return nil, fmt.Errorf("spellcheck text %d: %w", i+1, err)
		}

		m, err := lang.Check(ctx, req.Text[i], req.Suggestions,
			req.CustomOnly, accepted)
		if err != nil {
			return nil, fmt.Errorf(
				"spellcheck text %d: %w", i+1, err)
		}

		res.Misspelled[i] = m
	}

	return &res, nil
}

// acceptedArgument builds the accepted phrases of a TextRequest, refusing a
// list over the limits with InvalidArgument. Phrases too long for the phrase
// window are ignored and counted per language.
func (a *Application) acceptedArgument(
	language string, phrases []string,
) (*AcceptedPhrases, error) {
	accepted, ignored, err := NewAcceptedPhrases(phrases)

	var limitErr *AcceptedLimitError

	switch {
	case errors.As(err, &limitErr):
		return nil, rpc.InvalidArgument("accepted", limitErr.Error())
	case err != nil:
		return nil, fmt.Errorf("read accepted phrases: %w", err)
	}

	if ignored > 0 && a.metrics != nil {
		a.metrics.AcceptedIgnored.WithLabelValues(language).
			Add(float64(ignored))
	}

	return accepted, nil
}

// Suggestions implements spell.Check.
func (a *Application) Suggestions(
	ctx context.Context,
	req *spell.SuggestionsRequest,
) (*spell.SuggestionsResponse, error) {
	_, ok := elephantine.GetAuthInfo(ctx)
	if !ok {
		return nil, rpc.Unauthenticated("unauthenticated")
	}

	if req.Text == "" {
		return nil, rpc.RequiredArgument("text")
	}

	langCode := lookupLanguage(req.Language)

	lang, ok := a.languages[langCode]
	if !ok {
		return nil, rpc.InvalidArgumentf("language",
			"unsupported language %q", req.Language)
	}

	sugg, err := lang.Suggestions(ctx, req.Text, req.CustomOnly)
	if err != nil {
		return nil, fmt.Errorf("generate suggestions: %w", err)
	}

	return &spell.SuggestionsResponse{
		Suggestions: sugg,
	}, nil
}

// eventKind values distinguish dictionary-word, rule and entity changes in
// the local eventlog so the consumer applies each to the right store. The
// entry column holds the entry text, the rule id, or the entity uuid (or
// EntityReloadKey) respectively.
const (
	eventKindEntry  = "entry"
	eventKindRule   = "rule"
	eventKindEntity = "entity"
)

// recordChange appends a change to the eventlog and wakes the consumer. It must
// run inside the same transaction as the write so the change and its event
// commit atomically.
//
// The exclusive table lock serialises eventlog writers: a writer holds it
// until commit, so the next writer cannot draw its event id until this event
// is committed and visible. That keeps commit order equal to id order, which
// the log poller relies on to never skip an event. The published id is only a
// wake-up — the consumer reads all events after its own cursor.
func (a *Application) recordChange(
	ctx context.Context, q *postgres.Queries, db pg.DBExec,
	language, name string, deleted bool, kind string,
) error {
	err := q.LockEventlog(ctx)
	if err != nil {
		return fmt.Errorf("lock eventlog: %w", err)
	}

	id, err := q.InsertEvent(ctx, postgres.InsertEventParams{
		Language: language,
		Entry:    name,
		Deleted:  deleted,
		Kind:     kind,
	})
	if err != nil {
		return fmt.Errorf("append eventlog entry: %w", err)
	}

	err = a.updates.Publish(ctx, db, id)
	if err != nil {
		return fmt.Errorf("publish eventlog notification: %w", err)
	}

	return nil
}
