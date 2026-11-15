package internal

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/eltest"
	"github.com/twitchtv/twirp"
)

// storedInitialSync reads the initial entity sync's progress.
func storedInitialSync(
	t *testing.T, app *Application,
) (EntityInitialSyncState, bool) {
	t.Helper()

	var state EntityInitialSyncState

	err := loadSyncState(t.Context(), app.q, SyncStateEntityInitialSync, &state)
	if errors.Is(err, errNoSyncState) {
		return state, false
	}

	eltest.Must(t, err, "load the initial entity sync state")

	return state, true
}

// staleEntity writes an entity row stamped an hour ago, as an earlier sync
// would have left it.
func staleEntity(
	t *testing.T, q *postgres.Queries, id uuid.UUID, language, title string,
) {
	t.Helper()

	err := q.UpsertEntity(t.Context(), postgres.UpsertEntityParams{
		UUID:     id,
		Type:     TypePerson,
		Language: language,
		Title:    title,
		Names:    []string{title},
		Usable:   true,
		Updated: pgtype.Timestamptz{
			Time: time.Now().Add(-time.Hour), Valid: true,
		},
	})
	eltest.Must(t, err, "write entity %q", title)
}

func entityTitle(t *testing.T, q *postgres.Queries, id uuid.UUID) string {
	t.Helper()

	row, err := q.GetEntity(t.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}

	eltest.Must(t, err, "read entity %s", id)

	return row.Title
}

// TestInitialEntitySync runs the initial sync over a listing that spans all
// three entity types in short pages, on top of a table and a follower
// position an earlier sync left behind, as a re-run after the operator
// deleted the entity-initial-sync row finds them.
func TestInitialEntitySync(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	reg := prometheus.NewPedanticRegistry()
	app := syncApp(t, pool, docs, reg)
	q := app.q

	var (
		anna     = uuid.New() // published at 2, with a newer draft
		stockhlm = uuid.New() // a place
		acme     = uuid.New() // an organisation, in English
		hidden   = uuid.New() // unpublished
		draft    = uuid.New() // never published
		untitled = uuid.New() // published without a title
		stale    = uuid.New() // only in the table
		gone     = uuid.New() // only in the table, its language's last
	)

	docs.store(entityDoc(anna, TypePerson, "Anna Andersson",
		alias("Anna A")), 2)
	docs.store(entityDoc(anna, TypePerson, "Utkast Andersson"), 3)
	docs.setHead(anna, 2)
	docs.store(entityDoc(stockhlm, TypePlace, "Stockholm"), 1)

	en := entityDoc(acme, TypeOrganisation, "Acme Corporation")
	en.Language = "en-GB"
	docs.store(en, 4)

	docs.store(entityDoc(hidden, TypePerson, "Dold Person"), 1)
	docs.setHead(hidden, -1)
	docs.store(entityDoc(draft, TypePerson, "Ny Person"), 1)
	docs.setHead(draft, 0)
	docs.store(entityDoc(untitled, TypePlace, ""), 1)

	// Short pages: the listing has four documents, so the first page
	// crosses from persons to places and the second from places to
	// organisations.
	docs.pageCap = 2

	// What an earlier sync left behind.
	staleEntity(t, q, anna, "sv-se", "Gammal Andersson")
	staleEntity(t, q, stale, "sv-se", "Borta Person")
	staleEntity(t, q, gone, "de-de", "Weg Person")
	staleEntity(t, q, hidden, "sv-se", "Dold Person")

	err := storeSyncState(t.Context(), q, SyncStateEntityEventlog,
		EntityEventlogState{Position: 1, CaughtUp: true})
	eltest.Must(t, err, "store an old follower position")

	docs.append(&repository.EventlogItem{Event: "document"})
	tail := docs.append(&repository.EventlogItem{Event: "document"})

	err = app.maybeInitialEntitySync(t.Context())
	eltest.Must(t, err, "run the initial sync")

	for id, want := range map[uuid.UUID]string{
		anna:     "Anna Andersson",
		stockhlm: "Stockholm",
		acme:     "Acme Corporation",
		hidden:   "",
		draft:    "",
		untitled: "",
		stale:    "",
		gone:     "",
	} {
		if got := entityTitle(t, q, id); got != want {
			t.Errorf("entity %s title = %q, want %q", id, got, want)
		}
	}

	row, err := q.GetEntity(t.Context(), acme)
	eltest.Must(t, err, "read the organisation")

	if row.Language != "en-gb" || row.Type != TypeOrganisation || !row.Usable {
		t.Errorf("organisation row = %+v", row)
	}

	pos, ok := storedPosition(t, app)
	if !ok || pos.Position != tail || !pos.CaughtUp {
		t.Errorf("follower position = %+v, want the tail %d", pos, tail)
	}

	state, _ := storedInitialSync(t, app)
	if !state.Done || state.After != "" {
		t.Errorf("initial sync state = %+v, want done", state)
	}

	// One reload per language that has entities or lost them, and no
	// event per entity.
	got := syncedEvents(t, app, 0)
	want := []string{"de-de * false", "en-gb * false", "sv-se * false"}

	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Errorf("local eventlog = %q, want %q", got, want)
	}

	calls := docs.listCalls()
	if len(calls) != 2 {
		t.Fatalf("listed %d pages, want 2", len(calls))
	}

	for i, c := range calls {
		var types []string

		for _, s := range c.Selectors {
			if s.Status != statusUsable {
				t.Errorf("page %d selector status %q", i, s.Status)
			}

			types = append(types, s.Type)
		}

		wantTypes := []string{TypePerson, TypePlace, TypeOrganisation}
		if !slices.Equal(types, wantTypes) {
			t.Errorf("page %d selectors = %v", i, types)
		}

		if c.Limit != initialSyncPageSize ||
			c.Version != repository.ListVersion_LIST_VERSION_SELECTED {
			t.Errorf("page %d limit %d version %v", i, c.Limit, c.Version)
		}

		if (i == 0) != (c.After == "") {
			t.Errorf("page %d after = %q", i, c.After)
		}
	}

	// A replica that applies the reload events ends up with the listing.
	replica := entityReplica(t, pool)

	err = replica.preloadEntities(t.Context())
	eltest.Must(t, err, "preload the replica")

	wantLookup(t, replica.entities, "Anna A", anna)
	wantLookup(t, replica.entities, "Acme Corporation", acme)
	wantLookup(t, replica.entities, "Utkast Andersson")
	wantLookup(t, replica.entities, "Borta Person")

	for _, c := range []struct {
		docType, outcome string
		want             float64
	}{
		{"person", outcomeUpserted, 1},
		{"place", outcomeUpserted, 1},
		{"organisation", outcomeUpserted, 1},
		{"place", outcomeInvalid, 1},
	} {
		got := testutil.ToFloat64(app.metrics.EntitySync.initial.
			WithLabelValues(c.docType, c.outcome))
		if got != c.want {
			t.Errorf("initial{type=%q,outcome=%q} = %v, want %v",
				c.docType, c.outcome, got, c.want)
		}
	}

	problems, err := testutil.GatherAndLint(reg)
	eltest.Must(t, err, "gather metrics")

	for _, p := range problems {
		t.Errorf("metric %s: %s", p.Metric, p.Text)
	}

	// Done means done: the next start lists nothing.
	err = app.maybeInitialEntitySync(t.Context())
	eltest.Must(t, err, "start again")

	if n := len(docs.listCalls()); n != 2 {
		t.Errorf("a completed initial sync listed again: %d calls", n)
	}
}

// TestInitialEntitySyncResume cuts a run short after two pages and checks
// that the next run resumes from the stored cursor, keeps the follower
// position the first run pinned, and keeps the rows the first run wrote.
func TestInitialEntitySyncResume(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	app := syncApp(t, pool, docs, prometheus.NewRegistry())
	q := app.q

	ids := make([]uuid.UUID, 5)

	for i := range ids {
		ids[i] = uuid.New()
		docs.store(entityDoc(ids[i], TypePerson, "Person "+string(rune('A'+i))), 1)
	}

	docs.pageCap = 2
	docs.listFailAfter = 2
	docs.listErr = twirp.NewError(twirp.Unavailable, "the repository is down")

	tail := docs.append(&repository.EventlogItem{Event: "document"})

	err := app.maybeInitialEntitySync(t.Context())
	if err == nil {
		t.Fatal("the initial sync succeeded against a failing listing")
	}

	state, ok := storedInitialSync(t, app)
	if !ok || state.Done || state.After == "" {
		t.Fatalf("progress after two pages = %+v", state)
	}

	// The third call failed; it asked for the cursor the second page
	// returned, which is the one stored.
	calls := docs.listCalls()
	if len(calls) != 3 || calls[2].After != state.After {
		t.Errorf("stored cursor %q is not the one the failed call used",
			state.After)
	}

	written := 0

	for _, id := range ids {
		if entityTitle(t, q, id) != "" {
			written++
		}
	}

	if written != 4 {
		t.Errorf("%d entities written after two pages, want 4", written)
	}

	if got := syncedEvents(t, app, 0); len(got) != 0 {
		t.Errorf("events before the run completed: %q", got)
	}

	// The repository moves on while the sync is down.
	docs.append(&repository.EventlogItem{Event: "document"})

	docs.listFailAfter = -1

	err = app.maybeInitialEntitySync(t.Context())
	eltest.Must(t, err, "resume the initial sync")

	calls = docs.listCalls()
	if len(calls) != 4 || calls[3].After != state.After {
		t.Errorf("resumed with %d calls, last after %q, want after %q",
			len(calls), calls[len(calls)-1].After, state.After)
	}

	for _, id := range ids {
		if entityTitle(t, q, id) == "" {
			t.Errorf("entity %s missing after the resume", id)
		}
	}

	pos, _ := storedPosition(t, app)
	if pos.Position != tail {
		t.Errorf("follower position = %d, want %d pinned by the first run",
			pos.Position, tail)
	}

	if got := syncedEvents(t, app, 0); !slices.Equal(got, []string{"sv-se * false"}) {
		t.Errorf("local eventlog = %q", got)
	}
}

// TestInitialEntitySyncStartsOver checks that a run starts from scratch,
// pinning the follower anew, when the repository rejects the stored cursor
// and when the stored cursor belongs to another listing.
func TestInitialEntitySyncStartsOver(t *testing.T) {
	for name, stored := range map[string]EntityInitialSyncState{
		"rejected cursor": {
			Listing: initialSyncListing(),
			After:   "not a cursor",
		},
		"other listing": {
			Listing: "core/person=usable",
			After:   "0/" + uuid.Nil.String(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			pool := robustnessDB(t)
			docs := newFakeDocuments()
			app := syncApp(t, pool, docs, prometheus.NewRegistry())

			id := uuid.New()
			docs.store(entityDoc(id, TypePerson, "Anna Andersson"), 1)

			stored.Started = time.Now().Add(-time.Hour)

			err := storeSyncState(t.Context(), app.q,
				SyncStateEntityInitialSync, stored)
			eltest.Must(t, err, "store progress")

			err = storeSyncState(t.Context(), app.q, SyncStateEntityEventlog,
				EntityEventlogState{Position: 1, CaughtUp: true})
			eltest.Must(t, err, "store a follower position")

			docs.append(&repository.EventlogItem{Event: "document"})
			tail := docs.append(&repository.EventlogItem{Event: "document"})

			err = app.maybeInitialEntitySync(t.Context())
			eltest.Must(t, err, "run the initial sync")

			calls := docs.listCalls()
			if calls[len(calls)-1].After != "" {
				t.Errorf("the last listing call was after %q, want the start",
					calls[len(calls)-1].After)
			}

			if name == "other listing" && len(calls) != 1 {
				t.Errorf("listed %d times with another listing's cursor stored",
					len(calls))
			}

			if entityTitle(t, app.q, id) != "Anna Andersson" {
				t.Error("the entity was not written")
			}

			pos, _ := storedPosition(t, app)
			if pos.Position != tail {
				t.Errorf("follower position = %d, want the tail %d",
					pos.Position, tail)
			}

			state, _ := storedInitialSync(t, app)
			if !state.Done {
				t.Errorf("state = %+v, want done", state)
			}
		})
	}
}

// TestInitialEntitySyncRejectedTwice checks that a run starts over only once:
// a cursor refused again after starting over fails the run.
func TestInitialEntitySyncRejectedTwice(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	app := syncApp(t, pool, docs, prometheus.NewRegistry())

	for range 3 {
		docs.store(entityDoc(uuid.New(), TypePerson, "Anna Andersson"), 1)
	}

	err := storeSyncState(t.Context(), app.q, SyncStateEntityInitialSync,
		EntityInitialSyncState{
			Listing: initialSyncListing(),
			After:   "not a cursor",
			Started: time.Now(),
		})
	eltest.Must(t, err, "store progress")

	docs.pageCap = 1
	docs.listFailAfter = 2
	docs.listErr = twirp.InvalidArgumentError("after", "unknown cursor")

	err = app.maybeInitialEntitySync(t.Context())
	if err == nil {
		t.Fatal("the initial sync started over twice")
	}

	if n := len(docs.listCalls()); n != 3 {
		t.Errorf("listed %d times, want 3", n)
	}
}
