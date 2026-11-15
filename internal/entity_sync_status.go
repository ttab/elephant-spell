package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine/pg"
)

// EntitySyncStatus is the state of the entity sync as the admin UI's status
// page shows it. It is read from the database and from the entity index of
// the replica that serves the page; nothing in it comes from the repository.
type EntitySyncStatus struct {
	// Enabled is whether the replica serving the page runs the entity
	// sync at all: it has a repository endpoint and NO_ENTITY_SYNC is not
	// set. Every replica is configured alike, so false means that no
	// replica is mirroring entities, and the tables only hold what an
	// earlier deployment wrote.
	Enabled bool
	// Now is the database's clock, which every age on the page is
	// measured against, so that no replica's own clock is compared with
	// the time another replica wrote.
	Now time.Time
	// Lock is the entity-sync job lock, nil when no replica has ever
	// taken it.
	Lock *EntitySyncLockStatus
	// Follower is the repository eventlog follower's stored position, nil
	// before the sync has first started.
	Follower *EntitySyncFollowerStatus
	// Initial is the initial entity sync's progress, nil before it has
	// first started.
	Initial *EntityInitialSyncStatus
	// Languages are the entity counts per language, in the entity table
	// and in this replica's entity index, ordered by language.
	Languages []EntityLanguageStatus
}

// EntitySyncLockStatus is the entity-sync job lock: the replica that runs the
// sync, and when it last renewed the lock.
type EntitySyncLockStatus struct {
	Holder  string
	Touched time.Time
}

// EntitySyncFollowerStatus is the repository eventlog follower's position as
// last stored.
type EntitySyncFollowerStatus struct {
	Position int64
	CaughtUp bool
	// LastEvent is the repository's timestamp of the last event applied,
	// zero when none has been applied since the follower last started
	// from the tail.
	LastEvent time.Time
	// Stored is when the position was last written, which is when the
	// follower last applied a batch of events.
	Stored time.Time
}

// Lag is the age of the last applied repository event at the time of the
// status, zero when no event has been applied. On a quiet repository it
// keeps growing while the follower is perfectly current, so it is read
// together with the lock's renewal.
func (f *EntitySyncFollowerStatus) Lag(now time.Time) time.Duration {
	if f == nil || f.LastEvent.IsZero() {
		return 0
	}

	return max(now.Sub(f.LastEvent), 0)
}

// EntityInitialSyncStatus is the initial entity sync's progress.
type EntityInitialSyncStatus struct {
	Done bool
	// Started is when the current or last run began.
	Started time.Time
	// Updated is when the progress was last written: after the last page
	// while a run is in progress, at completion once it is done.
	Updated time.Time
	// Written is the number of entity rows written since the run
	// started, the run's progress. Once it is done, rows the follower has
	// written since count too.
	Written int64
}

// EntityLanguageStatus is the entity count of one language.
type EntityLanguageStatus struct {
	Language string
	// Usable and Unpublished count the rows in the entity table.
	Usable      int64
	Unpublished int64
	// Loaded is the number of entities in the entity index of the replica
	// serving the page, and TooLong the names it holds that are longer
	// than the phrase window and never matched as a unit.
	Loaded  int
	TooLong int
}

// EntitySyncStatus reads the state of the entity sync for the admin UI.
func (a *Application) EntitySyncStatus(
	ctx context.Context,
) (*EntitySyncStatus, error) {
	now, err := a.q.DatabaseNow(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the database clock: %w", err)
	}

	status := EntitySyncStatus{
		Enabled: a.documents != nil,
		Now:     now.Time,
	}

	lock, err := a.q.GetJobLock(ctx, EntitySyncLock)

	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, fmt.Errorf("read the entity sync job lock: %w", err)
	default:
		status.Lock = &EntitySyncLockStatus{
			Holder:  lock.Holder,
			Touched: lock.Touched.Time,
		}
	}

	var follower EntityEventlogState

	updated, ok, err := readSyncState(ctx, a.q, SyncStateEntityEventlog, &follower)
	if err != nil {
		return nil, err
	}

	if ok {
		status.Follower = &EntitySyncFollowerStatus{
			Position:  follower.Position,
			CaughtUp:  follower.CaughtUp,
			LastEvent: follower.LastEvent,
			Stored:    updated,
		}
	}

	var initial EntityInitialSyncState

	updated, ok, err = readSyncState(ctx, a.q, SyncStateEntityInitialSync, &initial)
	if err != nil {
		return nil, err
	}

	if ok {
		status.Initial = &EntityInitialSyncStatus{
			Done:    initial.Done,
			Started: initial.Started,
			Updated: updated,
		}

		if !initial.Started.IsZero() {
			written, err := a.q.CountEntitiesUpdatedSince(ctx,
				pgtype.Timestamptz{Time: initial.Started, Valid: true})
			if err != nil {
				return nil, fmt.Errorf("count the entities the initial sync wrote: %w", err)
			}

			status.Initial.Written = written
		}
	}

	status.Languages, err = a.entityLanguageStatus(ctx)
	if err != nil {
		return nil, err
	}

	return &status, nil
}

// readSyncState reads the sync_state row name into state and returns when it
// was written, and false when there is no such row.
func readSyncState[T any](
	ctx context.Context, q *postgres.Queries, name string, state *T,
) (time.Time, bool, error) {
	row, err := q.GetSyncStateRow(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	} else if err != nil {
		return time.Time{}, false, fmt.Errorf("read sync state %q: %w", name, err)
	}

	err = json.Unmarshal(row.Data, state)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("unmarshal sync state %q: %w", name, err)
	}

	return row.Updated.Time, true, nil
}

// entityLanguageStatus counts the entities of every language that has rows in
// the entity table or entities in this replica's index.
func (a *Application) entityLanguageStatus(
	ctx context.Context,
) ([]EntityLanguageStatus, error) {
	rows, err := a.q.EntityCounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("count entities: %w", err)
	}

	loaded, tooLong := a.entities.Counts()

	byLanguage := make(map[string]*EntityLanguageStatus)

	get := func(language string) *EntityLanguageStatus {
		s, ok := byLanguage[language]
		if !ok {
			s = &EntityLanguageStatus{Language: language}
			byLanguage[language] = s
		}

		return s
	}

	for _, r := range rows {
		s := get(r.Language)
		s.Usable = r.Usable
		s.Unpublished = r.Unusable
	}

	for language, n := range loaded {
		get(language).Loaded = n
	}

	for language, n := range tooLong {
		get(language).TooLong = n
	}

	out := make([]EntityLanguageStatus, 0, len(byLanguage))

	for _, language := range slices.Sorted(maps.Keys(byLanguage)) {
		out = append(out, *byLanguage[language])
	}

	return out, nil
}

// ErrUnknownEntityLanguage is returned by RequestEntityReload for a language
// that has no entities, neither in the entity table nor in the entity index
// of the replica handling the request.
var ErrUnknownEntityLanguage = errors.New("no entities in that language")

// RequestEntityReload records a reload event for one language, or for every
// language when language is empty, so that every replica rebuilds those
// languages of its entity index from the entity table. It is one write to
// the local eventlog: nothing is read from the repository, and the initial
// entity sync does not run again. It returns the languages it requested a
// reload for.
//
// Every language means each one that has rows in the entity table or
// entities in this replica's index, so that a language whose rows are all
// gone is emptied on every replica too.
func (a *Application) RequestEntityReload(
	ctx context.Context, language string,
) ([]string, error) {
	var languages []string

	err := pg.WithTX(ctx, a.db, func(tx pgx.Tx) error {
		q := a.q.WithTx(tx)

		present, err := q.ListEntityLanguages(ctx)
		if err != nil {
			return fmt.Errorf("list entity languages: %w", err)
		}

		loaded, _ := a.entities.Counts()

		known := slices.Concat(present, slices.Collect(maps.Keys(loaded)))
		slices.Sort(known)
		known = slices.Compact(known)

		switch {
		case language == "":
			languages = known
		case slices.Contains(known, language):
			languages = []string{language}
		default:
			return fmt.Errorf("%w: %q", ErrUnknownEntityLanguage, language)
		}

		changes := make([]EntityChange, len(languages))

		for i, l := range languages {
			changes[i] = EntityReload(l)
		}

		return a.recordEntityChanges(ctx, q, tx, changes)
	})
	if err != nil {
		return nil, fmt.Errorf("request an entity reload: %w", err)
	}

	return languages, nil
}
