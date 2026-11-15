package internal

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/eltest"
)

// entityReplica builds an Application that only has what draining the local
// eventlog into the entity index needs, standing in for one replica.
func entityReplica(t *testing.T, pool *pgxpool.Pool) *Application {
	t.Helper()

	logger := slog.New(slog.DiscardHandler)

	return &Application{
		logger:    logger,
		db:        pool,
		q:         postgres.New(pool),
		languages: map[string]*Spellcheck{"sv-se": newCasingCheck(t)},
		entities:  NewEntityIndex(logger),
		updates:   pg.NewFanOut[int64](EventlogChannel),

		maxExpansions: DefaultMaxExpansions,
	}
}

// storeEntity writes an entity row by hand, as the entity sync will.
func storeEntity(
	t *testing.T, q *postgres.Queries, id uuid.UUID, language, title string,
	usable bool, names ...string,
) {
	t.Helper()

	err := q.UpsertEntity(t.Context(), postgres.UpsertEntityParams{
		UUID:     id,
		Type:     "core/person",
		Language: language,
		Title:    title,
		Names:    append([]string{title}, names...),
		Usable:   usable,
		Updated:  pgtype.Timestamptz{Time: time.Now(), Valid: true},
	})
	eltest.Must(t, err, "write entity %q", title)
}

// writeEntities runs fn and records the entity changes in one transaction,
// as the entity sync will.
func writeEntities(
	t *testing.T, app *Application,
	fn func(q *postgres.Queries), changes ...EntityChange,
) {
	t.Helper()

	ctx := t.Context()

	err := pg.WithTX(ctx, app.db, func(tx pgx.Tx) error {
		q := app.q.WithTx(tx)

		if fn != nil {
			fn(q)
		}

		return app.recordEntityChanges(ctx, q, tx, changes)
	})
	eltest.Must(t, err, "write entity changes")
}

// drain applies every event after the cursor and returns the new cursor.
func drain(t *testing.T, app *Application, cursor int64) int64 {
	t.Helper()

	_, cursor, err := app.drainEventlog(t.Context(), cursor)
	eltest.Must(t, err, "drain the local eventlog")

	return cursor
}

// TestEntityPreload checks that the preload loads every usable entity row,
// a language without a dictionary included, and leaves out the rest, paging
// by key so a row deleted from a page already read does not make it skip
// one on a later page.
func TestEntityPreload(t *testing.T) {
	pool := robustnessDB(t)
	app := entityReplica(t, pool)
	q := app.q

	var ids []uuid.UUID

	for _, title := range []string{"Aaa", "Bbb", "Ccc", "Ddd", "Eee"} {
		id := uuid.New()
		ids = append(ids, id)

		storeEntity(t, q, id, "sv-se", title, true)
	}

	slices.SortFunc(ids, func(a, b uuid.UUID) int {
		return slices.Compare(a[:], b[:])
	})

	german := uuid.New()
	storeEntity(t, q, german, "de-de", "Olaf Scholz", true)

	draft := uuid.New()
	storeEntity(t, q, draft, "sv-se", "Utkast", false)

	ctx := t.Context()

	var pages int

	err := app.preloadEntityPages(ctx, 2, func() {
		pages++

		if pages != 1 {
			return
		}

		err := q.DeleteEntity(ctx, ids[0])
		eltest.Must(t, err, "delete the first entity")
	})
	eltest.Must(t, err, "preload entities")

	for _, id := range ids[1:] {
		if _, ok := app.entities.Get(id); !ok {
			t.Errorf("entity %s was not preloaded", id)
		}
	}

	wantLookup(t, app.entities, "Olaf Scholz", german)
	wantLookup(t, app.entities, "Utkast")
}

// TestEntityEvents checks that hand-written entity rows reach another
// replica through per-uuid events: a change, an entity in a language the
// replica has no dictionary for, an unpublish and a delete.
func TestEntityEvents(t *testing.T) {
	pool := robustnessDB(t)

	writer := entityReplica(t, pool)
	replica := entityReplica(t, pool)

	cursor, err := replica.q.GetLastEventID(t.Context())
	eltest.Must(t, err, "read the cursor")

	anna := uuid.New()
	german := uuid.New()

	writeEntities(t, writer, func(q *postgres.Queries) {
		storeEntity(t, q, anna, "sv-se", "Anna Andersson", true, "Anna A")
		storeEntity(t, q, german, "de-de", "Olaf Scholz", true)
	}, EntityChanged("sv-se", anna), EntityChanged("de-de", german))

	cursor = drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Anna A", anna)
	wantLookup(t, replica.entities, "Olaf Scholz", german)

	writeEntities(t, writer, func(q *postgres.Queries) {
		storeEntity(t, q, anna, "sv-se", "Anna Andersson", true)
	}, EntityChanged("sv-se", anna))

	cursor = drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Anna A")
	wantLookup(t, replica.entities, "Anna Andersson", anna)

	// Unpublished: the row stays, the entity goes.
	writeEntities(t, writer, func(q *postgres.Queries) {
		storeEntity(t, q, anna, "sv-se", "Anna Andersson", false)
	}, EntityChanged("sv-se", anna))

	cursor = drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Anna Andersson")

	// Published again, then the row goes without a delete event: an
	// upsert event for a row that is gone takes the entity out.
	writeEntities(t, writer, func(q *postgres.Queries) {
		storeEntity(t, q, anna, "sv-se", "Anna Andersson", true)
	}, EntityChanged("sv-se", anna))

	cursor = drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Anna Andersson", anna)

	writeEntities(t, writer, func(q *postgres.Queries) {
		err := q.DeleteEntity(t.Context(), anna)
		eltest.Must(t, err, "delete the entity")
	}, EntityChanged("sv-se", anna))

	writeEntities(t, writer, func(q *postgres.Queries) {
		err := q.DeleteEntity(t.Context(), german)
		eltest.Must(t, err, "delete the entity")
	}, EntityDeleted("de-de", german))

	// An event whose key is neither a uuid nor the reload key is skipped
	// rather than stalling the drain.
	writeEntities(t, writer, nil, EntityChange{
		Language: "sv-se", Key: "not-a-uuid",
	})

	drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Anna Andersson")
	wantLookup(t, replica.entities, "Olaf Scholz")

	loaded, _ := replica.entities.Counts()
	if len(loaded) != 0 {
		t.Errorf("entities still loaded: %v", loaded)
	}
}

// TestEntityReloadEvent checks that the reload key rebuilds one language's
// entities from the table, picking up rows written without events and
// dropping rows deleted without them, and leaves the other languages alone.
func TestEntityReloadEvent(t *testing.T) {
	pool := robustnessDB(t)

	writer := entityReplica(t, pool)
	replica := entityReplica(t, pool)
	q := writer.q

	stale := uuid.New()
	german := uuid.New()

	storeEntity(t, q, stale, "sv-se", "Sten", true)
	storeEntity(t, q, german, "de-de", "Olaf Scholz", true)

	err := replica.preloadEntities(t.Context())
	eltest.Must(t, err, "preload entities")

	cursor, err := replica.q.GetLastEventID(t.Context())
	eltest.Must(t, err, "read the cursor")

	// Rows written without events, as the initial sync writes them.
	fresh := uuid.New()

	err = q.DeleteEntity(t.Context(), stale)
	eltest.Must(t, err, "delete the stale entity")

	storeEntity(t, q, fresh, "sv-se", "Bra", true)

	err = q.DeleteEntity(t.Context(), german)
	eltest.Must(t, err, "delete the german entity")

	drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Sten", stale)

	writeEntities(t, writer, nil, EntityReload("sv-se"))

	drain(t, replica, cursor)

	wantLookup(t, replica.entities, "Sten")
	wantLookup(t, replica.entities, "Bra", fresh)

	// de-de was not reloaded, so its row's deletion is not seen yet.
	wantLookup(t, replica.entities, "Olaf Scholz", german)
}

// TestRecordEntityChanges checks the batched writer: one event per change in
// the order given, all of kind entity, under a single notification, and an
// empty batch writes nothing.
func TestRecordEntityChanges(t *testing.T) {
	pool := robustnessDB(t)
	app := entityReplica(t, pool)
	ctx := t.Context()

	listener, err := pool.Acquire(ctx)
	eltest.Must(t, err, "acquire a listener connection")
	t.Cleanup(listener.Release)

	_, err = listener.Exec(ctx, "LISTEN "+EventlogChannel)
	eltest.Must(t, err, "listen")

	one := uuid.New()
	two := uuid.New()

	writeEntities(t, app, nil,
		EntityChanged("sv-se", one),
		EntityDeleted("de-de", two),
		EntityReload("sv-se"),
	)

	writeEntities(t, app, nil)

	events, err := app.q.ReadEventlog(ctx, postgres.ReadEventlogParams{
		Limit: 10,
	})
	eltest.Must(t, err, "read the local eventlog")

	want := []postgres.Eventlog{
		{Language: "sv-se", Entry: one.String(), Kind: eventKindEntity},
		{Language: "de-de", Entry: two.String(), Kind: eventKindEntity, Deleted: true},
		{Language: "sv-se", Entry: EntityReloadKey, Kind: eventKindEntity},
	}

	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(want), events)
	}

	for i, e := range events {
		w := want[i]

		if e.Language != w.Language || e.Entry != w.Entry ||
			e.Kind != w.Kind || e.Deleted != w.Deleted {
			t.Errorf("event %d = %+v, want %+v", i, e, w)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	_, err = listener.Conn().WaitForNotification(waitCtx)
	eltest.Must(t, err, "wait for the batch's notification")

	quiet, cancelQuiet := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancelQuiet()

	n, err := listener.Conn().WaitForNotification(quiet)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second notification for one batch: %+v, %v", n, err)
	}
}
