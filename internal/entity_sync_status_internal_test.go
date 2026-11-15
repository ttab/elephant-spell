package internal

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/eltest"
)

// TestEntitySyncStatus checks what the status page reads: nothing on a fresh
// database, then the job lock, the follower's position and lag, the initial
// sync's progress, and the entity counts of the table and of this replica's
// index, side by side, for every language either of them has.
func TestEntitySyncStatus(t *testing.T) {
	pool := robustnessDB(t)
	app := entityReplica(t, pool)
	q := app.q
	ctx := t.Context()

	status, err := app.EntitySyncStatus(ctx)
	eltest.Must(t, err, "read the status of a fresh database")

	if status.Enabled || status.Lock != nil || status.Follower != nil ||
		status.Initial != nil || len(status.Languages) != 0 {
		t.Fatalf("a fresh database has a status: %+v", status)
	}

	if status.Now.IsZero() {
		t.Error("the status has no database time")
	}

	app.documents = newFakeDocuments()

	// Three usable Swedish entities, one of them unpublished later, and
	// one German one.
	for _, title := range []string{"Anna", "Bertil", "Cecilia"} {
		storeEntity(t, q, uuid.New(), "sv-se", title, true)
	}

	storeEntity(t, q, uuid.New(), "sv-se", "Dolt", false)
	storeEntity(t, q, uuid.New(), "de-de", "Olaf Scholz", true)

	// This replica has loaded a different set: one Swedish entity and a
	// Norwegian one that is no longer in the table.
	app.entities.Set(Entity{
		UUID: uuid.New(), Type: TypePerson, Language: "sv-se",
		Title: "Anna", Names: []string{"Anna"},
	})
	app.entities.Set(Entity{
		UUID: uuid.New(), Type: TypePerson, Language: "nb-no",
		Title: "Ola", Names: []string{"Ola", "Ola Nordmann den yngre av Bergen"},
	})

	lastEvent := time.Now().Add(-90 * time.Second).UTC().Truncate(time.Second)

	err = storeSyncState(ctx, q, SyncStateEntityEventlog, EntityEventlogState{
		Position: 42, CaughtUp: true, LastEvent: lastEvent,
	})
	eltest.Must(t, err, "store the follower position")

	now, err := q.DatabaseNow(ctx)
	eltest.Must(t, err, "read the database clock")

	started := now.Time.Add(-time.Minute)

	err = storeSyncState(ctx, q, SyncStateEntityInitialSync, EntityInitialSyncState{
		Listing: initialSyncListing(), After: "cursor", Started: started,
	})
	eltest.Must(t, err, "store the initial sync progress")

	// One row older than the run, which the run has not reached yet.
	err = q.UpsertEntity(ctx, postgres.UpsertEntityParams{
		UUID: uuid.New(), Type: TypePlace, Language: "sv-se",
		Title: "Gammal", Names: []string{"Gammal"}, Usable: true,
		Updated: pgtype.Timestamptz{Time: started.Add(-time.Hour), Valid: true},
	})
	eltest.Must(t, err, "write an entity from before the run")

	_, err = pool.Exec(ctx,
		`INSERT INTO job_lock(name, holder, touched, iteration)
		 VALUES ($1, 'spell-7f9c', now() - interval '5 seconds', 3)`,
		EntitySyncLock)
	eltest.Must(t, err, "take the entity sync job lock")

	status, err = app.EntitySyncStatus(ctx)
	eltest.Must(t, err, "read the status")

	if !status.Enabled {
		t.Error("a replica with a repository client reports the sync off")
	}

	if status.Lock == nil || status.Lock.Holder != "spell-7f9c" {
		t.Errorf("lock = %+v, want held by spell-7f9c", status.Lock)
	} else if age := status.Now.Sub(status.Lock.Touched); age < 4*time.Second || age > time.Minute {
		t.Errorf("the lock was renewed %v ago, want about 5s", age)
	}

	f := status.Follower
	if f == nil || f.Position != 42 || !f.CaughtUp || !f.LastEvent.Equal(lastEvent) {
		t.Fatalf("follower = %+v, want position 42 caught up at %v", f, lastEvent)
	}

	if f.Stored.IsZero() {
		t.Error("the follower has no stored time")
	}

	if lag := f.Lag(status.Now); lag < 80*time.Second || lag > 10*time.Minute {
		t.Errorf("lag = %v, want about 90s", lag)
	}

	i := status.Initial
	if i == nil || i.Done || !i.Started.Equal(started) {
		t.Fatalf("initial = %+v, want in progress since %v", i, started)
	}

	if i.Written != 5 {
		t.Errorf("the initial sync has written %d entities, want 5", i.Written)
	}

	want := []EntityLanguageStatus{
		{Language: "de-de", Usable: 1},
		{Language: "nb-no", Loaded: 1, TooLong: 1},
		{Language: "sv-se", Usable: 4, Unpublished: 1, Loaded: 1},
	}

	if !slices.Equal(status.Languages, want) {
		t.Errorf("languages = %+v, want %+v", status.Languages, want)
	}
}

// TestEntitySyncStatusLagWithoutEvents checks that a follower that has
// applied no event has no lag, rather than the age of the zero time.
func TestEntitySyncStatusLagWithoutEvents(t *testing.T) {
	f := &EntitySyncFollowerStatus{Position: 7}

	if lag := f.Lag(time.Now()); lag != 0 {
		t.Errorf("lag = %v, want 0", lag)
	}
}

// TestRequestEntityReload checks that the reload buttons write one reload
// event per language and nothing else: for one language, for every language
// in the table or in this replica's index, and nothing at all for a language
// with no entities. A replica draining the events rebuilds the language
// from the table.
func TestRequestEntityReload(t *testing.T) {
	pool := robustnessDB(t)
	app := entityReplica(t, pool)
	replica := entityReplica(t, pool)
	q := app.q
	ctx := t.Context()

	anna := uuid.New()
	storeEntity(t, q, anna, "sv-se", "Anna Andersson", true)
	storeEntity(t, q, uuid.New(), "de-de", "Olaf Scholz", true)

	// Only in this replica's index: its rows are gone from the table.
	app.entities.Set(Entity{
		UUID: uuid.New(), Type: TypePerson, Language: "nb-no",
		Title: "Ola", Names: []string{"Ola"},
	})

	cursor := drain(t, replica, 0)

	if _, ok := replica.entities.Get(anna); ok {
		t.Fatal("the replica had the entity before any event")
	}

	languages, err := app.RequestEntityReload(ctx, "sv-se")
	eltest.Must(t, err, "reload one language")

	if !slices.Equal(languages, []string{"sv-se"}) {
		t.Errorf("reloaded %v, want sv-se", languages)
	}

	if got := syncedEvents(t, app, cursor); !slices.Equal(got, []string{"sv-se * false"}) {
		t.Errorf("events = %v, want one sv-se reload", got)
	}

	cursor = drain(t, replica, cursor)

	if _, ok := replica.entities.Get(anna); !ok {
		t.Error("the replica did not reload the language from the table")
	}

	_, err = app.RequestEntityReload(ctx, "fi-fi")
	if !errors.Is(err, ErrUnknownEntityLanguage) {
		t.Errorf("a reload of a language with no entities returned %v", err)
	}

	if got := syncedEvents(t, app, cursor); len(got) != 0 {
		t.Errorf("a refused reload wrote events: %v", got)
	}

	languages, err = app.RequestEntityReload(ctx, "")
	eltest.Must(t, err, "reload every language")

	all := []string{"de-de", "nb-no", "sv-se"}

	if !slices.Equal(languages, all) {
		t.Errorf("reloaded %v, want %v", languages, all)
	}

	want := []string{"de-de * false", "nb-no * false", "sv-se * false"}

	got := syncedEvents(t, app, cursor)
	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

// TestLastEventTime checks that the follower keeps the timestamp of the last
// event in a batch that has a readable one, and the previous one otherwise.
func TestLastEventTime(t *testing.T) {
	previous := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

	items := []*repository.EventlogItem{
		{Id: 1, Timestamp: "2026-11-15T08:00:00Z"},
		{Id: 2, Timestamp: "2026-11-15T08:00:05Z"},
		{Id: 3, Timestamp: "garbage"},
	}

	got := lastEventTime(items, previous)
	if want := time.Date(2026, 11, 15, 8, 0, 5, 0, time.UTC); !got.Equal(want) {
		t.Errorf("last event = %v, want %v", got, want)
	}

	if got := lastEventTime(nil, previous); !got.Equal(previous) {
		t.Errorf("an empty batch moved the last event to %v", got)
	}
}
