package internal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/rpc"
)

const (
	// SyncStateEntityInitialSync is the sync_state row that holds the
	// initial entity sync's progress, as an EntityInitialSyncState.
	// Deleting it makes the entity sync run the initial sync again the
	// next time it starts; see "Re-running the initial entity sync" in
	// docs/ops.md.
	SyncStateEntityInitialSync = "entity-initial-sync"

	// initialSyncPageSize is the page size the initial sync asks the
	// repository's document listing for. A page can come back shorter: the
	// repository also caps a page by the size of its documents.
	initialSyncPageSize = 100
)

// initialSyncSelectors are the listing selectors of the initial sync: the
// documents of each entity type whose usable status points at a version. The
// repository works through them in order and fills a page across their
// boundaries, so the sync is one loop over one listing.
func initialSyncSelectors() []*repository.ListDocumentsSelector {
	return []*repository.ListDocumentsSelector{
		{Type: TypePerson, Status: statusUsable},
		{Type: TypePlace, Status: statusUsable},
		{Type: TypeOrganisation, Status: statusUsable},
	}
}

// initialSyncListing identifies the listing request a stored cursor belongs
// to. A cursor is only valid for the request it came from, so a run whose
// stored listing differs from this one starts over.
func initialSyncListing() string {
	parts := make([]string, 0, len(initialSyncSelectors()))

	for _, s := range initialSyncSelectors() {
		parts = append(parts, s.Type+"="+s.Status)
	}

	return strings.Join(parts, ",")
}

// EntityInitialSyncState is the initial entity sync's progress, stored in
// sync_state under SyncStateEntityInitialSync after every page.
type EntityInitialSyncState struct {
	// Done is set once the listing is exhausted and the reload events are
	// written. The initial sync never runs again while it is set.
	Done bool `json:"done"`
	// Listing is the initialSyncListing the cursor belongs to.
	Listing string `json:"listing,omitempty"`
	// After is the listing's opaque cursor for the next page, empty
	// before the first page.
	After string `json:"after,omitempty"`
	// Started is the database time the run began. Every row the run
	// writes is stamped later than it, so the rows still older than it
	// once the listing is exhausted are entities the repository no
	// longer lists. Zero when no run is in progress.
	Started time.Time `json:"started,omitzero"`
}

// inProgress reports whether a run has begun that this one should resume.
func (s EntityInitialSyncState) inProgress() bool {
	return !s.Done && !s.Started.IsZero() && s.Listing == initialSyncListing()
}

// maybeInitialEntitySync runs the initial entity sync unless the
// entity-initial-sync row says it has completed. It runs inside the entity
// sync job, under the entity-sync lock, before the follower starts.
func (a *Application) maybeInitialEntitySync(ctx context.Context) error {
	var state EntityInitialSyncState

	err := loadSyncState(ctx, a.q, SyncStateEntityInitialSync, &state)
	if err != nil && !errors.Is(err, errNoSyncState) {
		return fmt.Errorf("load the initial entity sync state: %w", err)
	}

	if state.Done {
		return nil
	}

	return a.initialEntitySync(ctx, state)
}

// initialEntitySync pages the repository's document listing into the entity
// table, resuming a run that was cut short, and finishes it.
func (a *Application) initialEntitySync(
	ctx context.Context, state EntityInitialSyncState,
) error {
	var err error

	if state.inProgress() {
		a.logger.InfoContext(ctx, "resuming the initial entity sync",
			"started", state.Started)
	} else {
		state, err = a.startInitialEntitySync(ctx)
		if err != nil {
			return err
		}
	}

	// A run starts over at most once for a rejected cursor. A cursor the
	// repository issued in this same run and then refused is not something
	// starting over again would fix, so that fails the run instead.
	restarted := false

	for {
		res, err := a.listEntities(ctx, state.After)

		switch {
		case state.After != "" && !restarted &&
			rpc.IsCode(err, connect.CodeInvalidArgument):
			// The repository no longer accepts the stored cursor,
			// after an upgrade that changed its format for example.
			// A page is cheap to redo, and so is the whole listing.
			restarted = true

			a.logger.WarnContext(ctx,
				"the repository rejected the initial entity sync cursor, starting over",
				elephantine.LogKeyError, err)

			state, err = a.startInitialEntitySync(ctx)
			if err != nil {
				return err
			}

			continue
		case err != nil:
			return err
		}

		state.After = res.Next

		if res.Next == "" {
			return a.finishInitialEntitySync(ctx, res.Items, state)
		}

		err = a.writeInitialSyncPage(ctx, res.Items, nil, state)
		if err != nil {
			return err
		}
	}
}

// startInitialEntitySync begins a run from the first page. It pins the
// follower to the repository eventlog's current tail first, in the same
// transaction as the new progress, so that nothing published while the
// listing is paged is missed: the follower picks it up from there once the
// listing is done.
func (a *Application) startInitialEntitySync(
	ctx context.Context,
) (EntityInitialSyncState, error) {
	tail, err := a.repositoryEventlogTail(ctx)
	if err != nil {
		return EntityInitialSyncState{}, err
	}

	var state EntityInitialSyncState

	err = pg.WithTX(ctx, a.db, func(tx pgx.Tx) error {
		q := a.q.WithTx(tx)

		now, err := q.DatabaseNow(ctx)
		if err != nil {
			return fmt.Errorf("read the database time: %w", err)
		}

		state = EntityInitialSyncState{
			Listing: initialSyncListing(),
			Started: now.Time,
		}

		err = storeSyncState(ctx, q, SyncStateEntityEventlog,
			EntityEventlogState{Position: tail, CaughtUp: true})
		if err != nil {
			return fmt.Errorf("store the entity sync start position: %w", err)
		}

		err = storeSyncState(ctx, q, SyncStateEntityInitialSync, state)
		if err != nil {
			return fmt.Errorf("store the initial entity sync state: %w", err)
		}

		return nil
	})
	if err != nil {
		return EntityInitialSyncState{}, fmt.Errorf(
			"start the initial entity sync: %w", err)
	}

	a.logger.InfoContext(ctx, "starting the initial entity sync",
		"position", tail)

	return state, nil
}

// listEntities reads one page of the usable entity documents.
func (a *Application) listEntities(
	ctx context.Context, after string,
) (*repository.ListDocumentsResponse, error) {
	// The service's own credentials: background work on the service's own
	// behalf, listing the published entity documents, with nothing
	// caller-influenced. What it reads becomes visible to every Check
	// caller, which was accepted for published entity documents; see
	// "Reading the repository" in docs/ops.md.
	res, err := a.documents.ListDocuments(ctx, &repository.ListDocumentsRequest{
		Selectors: initialSyncSelectors(),
		After:     after,
		Limit:     initialSyncPageSize,
	})
	if err != nil {
		return nil, fmt.Errorf("list entity documents: %w", err)
	}

	return res, nil
}

// writeInitialSyncPage writes one page of listed entities and the progress
// after it in one transaction, without local eventlog events: the replicas
// learn of the whole listing from the reload events that finish the run.
// finish, when set, runs in the same transaction after the rows.
func (a *Application) writeInitialSyncPage(
	ctx context.Context, items []*repository.ListDocumentsItem,
	finish func(ctx context.Context, q *postgres.Queries, tx pgx.Tx) error,
	state EntityInitialSyncState,
) error {
	type listed struct {
		docType string
		outcome string
	}

	var (
		entities []Entity
		counted  = make([]listed, 0, len(items))
	)

	for _, item := range items {
		e, err := entityFromDocument(item.Document)
		if err != nil {
			a.logger.WarnContext(ctx, "skip listed entity document",
				elephantine.LogKeyDocumentUUID, item.Uuid,
				elephantine.LogKeyDocumentVersion, item.Version,
				elephantine.LogKeyError, err)

			counted = append(counted, listed{item.Type, outcomeInvalid})

			continue
		}

		entities = append(entities, e)
		counted = append(counted, listed{item.Type, outcomeUpserted})
	}

	err := pg.WithTX(ctx, a.db, func(tx pgx.Tx) error {
		q := a.q.WithTx(tx)

		// The transaction's start, which is after the run's start.
		now, err := q.DatabaseNow(ctx)
		if err != nil {
			return fmt.Errorf("read the database time: %w", err)
		}

		for _, e := range entities {
			err := q.UpsertEntity(ctx, postgres.UpsertEntityParams{
				UUID:        e.UUID,
				Type:        e.Type,
				Language:    e.Language,
				Title:       e.Title,
				Names:       e.Names,
				Description: e.Description,
				Usable:      true,
				Updated:     now,
			})
			if err != nil {
				return fmt.Errorf("upsert entity %s: %w", e.UUID, err)
			}
		}

		if finish != nil {
			err := finish(ctx, q, tx)
			if err != nil {
				return err
			}
		}

		err = storeSyncState(ctx, q, SyncStateEntityInitialSync, state)
		if err != nil {
			return fmt.Errorf("store the initial entity sync state: %w", err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("write initial entity sync page: %w", err)
	}

	m := a.entitySyncMetrics()

	for _, c := range counted {
		m.initialSynced(c.docType, c.outcome)
	}

	return nil
}

// finishInitialEntitySync writes the last page and completes the run in the
// same transaction. It deletes the rows the run did not write, which the
// repository no longer lists as usable entities, and records one reload
// event for every language that has entities or lost some, so that every
// replica rebuilds those languages from the table at once instead of
// applying one event per entity.
func (a *Application) finishInitialEntitySync(
	ctx context.Context, items []*repository.ListDocumentsItem,
	state EntityInitialSyncState,
) error {
	state.Done = true
	state.After = ""

	var languages []string

	finish := func(ctx context.Context, q *postgres.Queries, tx pgx.Tx) error {
		swept, err := q.RemoveEntitiesNotUpdatedSince(ctx,
			pgtype.Timestamptz{Time: state.Started, Valid: true})
		if err != nil {
			return fmt.Errorf("remove entities the listing left out: %w", err)
		}

		present, err := q.ListEntityLanguages(ctx)
		if err != nil {
			return fmt.Errorf("list entity languages: %w", err)
		}

		languages = slices.Concat(present, swept)
		slices.Sort(languages)
		languages = slices.Compact(languages)

		changes := make([]EntityChange, len(languages))

		for i, l := range languages {
			changes[i] = EntityReload(l)
		}

		if len(swept) > 0 {
			a.logger.InfoContext(ctx,
				"removed entities the repository no longer lists",
				"entities", len(swept))
		}

		return a.recordEntityChanges(ctx, q, tx, changes)
	}

	err := a.writeInitialSyncPage(ctx, items, finish, state)
	if err != nil {
		return err
	}

	a.logger.InfoContext(ctx, "completed the initial entity sync",
		"languages", languages)

	return nil
}
