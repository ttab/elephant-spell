package internal

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	texttemplate "text/template"
	"time"

	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/howdah"
)

// fakeEntitySync is the entity sync page's source, recording the reloads it
// is asked for.
type fakeEntitySync struct {
	status   *EntitySyncStatus
	reloads  []string
	statuses int
}

func (f *fakeEntitySync) EntitySyncStatus(
	_ context.Context,
) (*EntitySyncStatus, error) {
	f.statuses++

	return f.status, nil
}

func (f *fakeEntitySync) RequestEntityReload(
	_ context.Context, language string,
) ([]string, error) {
	f.reloads = append(f.reloads, language)

	switch language {
	case "":
		return []string{"de-de", "sv-se"}, nil
	case "sv-se":
		return []string{"sv-se"}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownEntityLanguage, language)
	}
}

func entitySyncRoutes(source EntitySyncSource, canWrite bool) *routeRecorder {
	ui := NewEntitySyncUI(slog.New(slog.DiscardHandler), passAuth{}, source)
	ui.writer = func(context.Context) (string, bool) {
		return "core://user/1", canWrite
	}

	rr := newRouteRecorder()

	ui.registerRoutes(rr)

	return rr
}

func reloadRequest(language string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/entities/_reload",
		strings.NewReader(url.Values{"language": {language}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	return req
}

func httpErrorCode(err error) int {
	he := howdah.AsHTTPError(err)
	if he == nil {
		return 0
	}

	return he.Code
}

// TestEntitySyncUIScope checks that both routes refuse a user without the
// spell_write scope before reading or writing anything.
func TestEntitySyncUIScope(t *testing.T) {
	source := &fakeEntitySync{status: &EntitySyncStatus{}}
	rr := entitySyncRoutes(source, false)

	rr.serve(httptest.NewRequest(http.MethodGet, "/entities/", nil))

	if code := httpErrorCode(rr.err); code != http.StatusForbidden {
		t.Errorf("the status page answered %v, want 403", rr.err)
	}

	rr.serve(reloadRequest("sv-se"))

	if code := httpErrorCode(rr.err); code != http.StatusForbidden {
		t.Errorf("the reload answered %v, want 403", rr.err)
	}

	if source.statuses != 0 || len(source.reloads) != 0 {
		t.Errorf("a user without the scope read %d statuses and reloaded %v",
			source.statuses, source.reloads)
	}
}

// TestEntitySyncUIRoutes checks that the status page renders the status and
// that the reload button asks for one language, or every language when it
// sends none, and answers with the refreshed status and what it reloaded.
func TestEntitySyncUIRoutes(t *testing.T) {
	source := &fakeEntitySync{status: &EntitySyncStatus{Enabled: true}}
	rr := entitySyncRoutes(source, true)

	rr.serve(httptest.NewRequest(http.MethodGet, "/entities/", nil))

	if rr.err != nil {
		t.Fatalf("status page: %v", rr.err)
	}

	if rr.page.Template != tmplEntitySync {
		t.Errorf("the status page rendered %q", rr.page.Template)
	}

	if v, ok := rr.page.Contents.(entitySyncView); !ok || !v.Enabled || v.Reloaded {
		t.Errorf("the status page has contents %+v", rr.page.Contents)
	}

	for _, c := range []struct {
		language string
		want     []string
	}{
		{language: "sv-se", want: []string{"sv-se"}},
		{language: "", want: []string{"de-de", "sv-se"}},
	} {
		rr.serve(reloadRequest(c.language))

		if rr.err != nil {
			t.Fatalf("reload %q: %v", c.language, rr.err)
		}

		if got := source.reloads[len(source.reloads)-1]; got != c.language {
			t.Errorf("the button asked to reload %q, want %q", got, c.language)
		}

		v, ok := rr.page.Contents.(entitySyncView)
		if rr.page.Template != tmplEntitySyncMain || !ok || !v.Reloaded ||
			strings.Join(v.ReloadedLanguages, ",") != strings.Join(c.want, ",") {
			t.Errorf("reload %q answered %q with %+v",
				c.language, rr.page.Template, rr.page.Contents)
		}
	}

	rr.serve(reloadRequest("fi-fi"))

	if code := httpErrorCode(rr.err); code != http.StatusBadRequest {
		t.Errorf("a reload of an unknown language answered %v, want 400", rr.err)
	}
}

// renderEntitySync renders the status fragment with template funcs that
// substitute td's data the way the localizer does with the default text.
func renderEntitySync(t *testing.T, view entitySyncView) string {
	t.Helper()

	funcs := template.FuncMap{
		"t": func(args ...string) string {
			if len(args) > 0 {
				return args[len(args)-1]
			}

			return ""
		},
		"td": func(_ string, text string, data any) string {
			tpl := texttemplate.Must(texttemplate.New("").Parse(text))

			var buf bytes.Buffer

			err := tpl.Execute(&buf, data)
			if err != nil {
				t.Fatalf("execute message %q: %v", text, err)
			}

			return buf.String()
		},
	}

	tpl, err := template.New(tmplEntitySyncMain).Funcs(funcs).
		ParseFiles("../templates/" + tmplEntitySyncMain)
	if err != nil {
		t.Fatalf("parse template: %v", err)
	}

	var buf bytes.Buffer

	err = tpl.ExecuteTemplate(&buf, tmplEntitySyncMain, struct {
		Contents entitySyncView
	}{Contents: view})
	if err != nil {
		t.Fatalf("execute template: %v", err)
	}

	return buf.String()
}

func wantContains(t *testing.T, out string, parts ...string) {
	t.Helper()

	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("the page lacks %q:\n%s", p, out)
		}
	}
}

func wantLacks(t *testing.T, out string, parts ...string) {
	t.Helper()

	for _, p := range parts {
		if strings.Contains(out, p) {
			t.Errorf("the page has %q:\n%s", p, out)
		}
	}
}

// TestEntitySyncRender checks the status page in the states it has to make
// sense in: a deployment with the sync off and nothing in the tables, a sync
// whose initial sync is still running, and one that is following the tail,
// with a replica whose index disagrees with the table.
func TestEntitySyncRender(t *testing.T) {
	now := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

	t.Run("off and empty", func(t *testing.T) {
		out := renderEntitySync(t, entitySyncViewOf(&EntitySyncStatus{Now: now}))

		wantContains(t, out,
			"data-sync-off", "NO_ENTITY_SYNC",
			"No replica has run the entity sync yet.",
			"The follower has not started yet.",
			"Has not run yet.",
			"data-no-entities",
			// Reloading what is in the table works without a sync.
			`hx-post="/entities/_reload"`)
		wantLacks(t, out, "data-reloaded", "<table")
	})

	t.Run("initial sync running", func(t *testing.T) {
		out := renderEntitySync(t, entitySyncViewOf(&EntitySyncStatus{
			Enabled: true,
			Now:     now,
			Lock: &EntitySyncLockStatus{
				Holder: "spell-7f9c", Touched: now.Add(-3 * time.Second),
			},
			Follower: &EntitySyncFollowerStatus{
				Position: 1200, CaughtUp: true,
				Stored: now.Add(-10 * time.Minute),
			},
			Initial: &EntityInitialSyncStatus{
				Started: now.Add(-2 * time.Minute),
				Updated: now.Add(-4 * time.Second),
				Written: 3400,
			},
		}))

		wantContains(t, out,
			"spell-7f9c", "3s ago",
			"1200",
			"None since the follower started at the tail",
			"In progress since 2026-11-15 09:58:00 UTC: 3400 entities written so far, the last page 4s ago.",
			"not followed until it completes")
		wantLacks(t, out, "data-sync-off", "Completed")
	})

	t.Run("following", func(t *testing.T) {
		out := renderEntitySync(t, entitySyncViewOf(&EntitySyncStatus{
			Enabled: true,
			Now:     now,
			Follower: &EntitySyncFollowerStatus{
				Position:  1250,
				CaughtUp:  false,
				LastEvent: now.Add(-(2*time.Hour + 5*time.Minute)),
				Stored:    now.Add(-30 * time.Second),
			},
			Initial: &EntityInitialSyncStatus{
				Done:    true,
				Started: now.Add(-48 * time.Hour),
				Updated: now.Add(-47 * time.Hour),
				Written: 51000,
			},
			Languages: []EntityLanguageStatus{
				{Language: "sv-se", Usable: 41000, Unpublished: 12, Loaded: 40999, TooLong: 3},
				{Language: "en-gb", Usable: 900, Loaded: 900},
			},
		}))

		wantContains(t, out,
			"catching up on the compacted log",
			"2026-11-15 07:55:00 UTC", "2h 5m ago",
			"Completed 2026-11-13 11:00:00 UTC (1d 23h ago).",
			`data-language="sv-se"`, "41000", "40999",
			`class="entity-sync-differs"`,
			`name="language" value="sv-se"`,
			`name="language" value=""`)

		if strings.Count(out, "entity-sync-differs") != 1 {
			t.Error("a language whose counts agree is marked as differing")
		}
	})

	t.Run("reloaded", func(t *testing.T) {
		view := entitySyncViewOf(&EntitySyncStatus{Enabled: true, Now: now})
		view.Reloaded = true
		view.ReloadedLanguages = []string{"de-de", "sv-se"}

		wantContains(t, renderEntitySync(t, view),
			"data-reloaded", "de-de, sv-se")

		view.ReloadedLanguages = nil

		wantContains(t, renderEntitySync(t, view),
			"There are no entities to reload.")
	})
}

func TestFormatAge(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0s"},
		{1400 * time.Millisecond, "1s"},
		{59 * time.Second, "59s"},
		{3*time.Minute + 12*time.Second, "3m 12s"},
		{2*time.Hour + 5*time.Minute + 9*time.Second, "2h 5m"},
		{76 * time.Hour, "3d 4h"},
	} {
		if got := formatAge(c.d); got != c.want {
			t.Errorf("formatAge(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// TestSpellcheckResultEntityLevel checks that the spellcheck test page shows
// a recognised entity as an entity, not as an error.
func TestSpellcheckResultEntityLevel(t *testing.T) {
	res := &spell.TextResponse{Misspelled: []*spell.Misspelled{{
		Entries: []*spell.MisspelledEntry{{
			Text:  "Stockholm",
			Level: spell.CorrectionLevel_LEVEL_ENTITY,
		}},
	}}}

	chunks, total := spellChunks([]string{"Stockholm"}, res)

	out := renderSpellcheckResult(t, spellcheckContents{
		Checked: true, Chunks: chunks, TotalIssues: total,
	})

	wantContains(t, out, "badge-entity", ">Entity<")
	wantLacks(t, out, "badge-error")
}
