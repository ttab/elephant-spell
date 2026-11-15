package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/pg/joblock"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/koonkie"
)

// The entity document types the entity sync mirrors.
const (
	TypePerson       = "core/person"
	TypePlace        = "core/place"
	TypeOrganisation = "core/organisation"
)

// isEntityType reports whether a document type is one the entity sync
// mirrors.
func isEntityType(docType string) bool {
	switch docType {
	case TypePerson, TypePlace, TypeOrganisation:
		return true
	default:
		return false
	}
}

// Blocks, roles and data keys the field extraction reads. Nothing else in an
// entity document is read: positions, place types, birthdays and the eidos
// settings are eidos2's business.
const (
	blockAlias      = "core/alias"
	blockDefinition = "core/definition"
	// blockPerson is the core/person meta block of a person document,
	// which carries the person's title.
	blockPerson = TypePerson

	roleShort = "short"
	roleLong  = "long"

	dataText  = "text"
	dataTitle = "title"
)

// errInvalidEntity is the error entityFromDocument wraps when a document
// cannot be mirrored as an entity.
var errInvalidEntity = errors.New("invalid entity document")

// entityFromDocument reduces an entity document to what spellchecking needs.
// It is the one field extraction for entities: the repository eventlog
// follower and the initial sync both mirror a document through it.
//
// The names are the title and the title of every core/alias block, trimmed,
// with blanks and duplicates dropped and the casing kept. The description is
// resolved per type, first non-blank wins: a person's core/person meta block
// data.title, then the short core/definition, then the long one; a place or
// organisation has no title step. The language is lowercased, the form this
// service's language codes take.
func entityFromDocument(doc *newsdoc.Document) (Entity, error) {
	if doc == nil {
		return Entity{}, fmt.Errorf("%w: no document", errInvalidEntity)
	}

	if !isEntityType(doc.Type) {
		return Entity{}, fmt.Errorf("%w: %q is not an entity type",
			errInvalidEntity, doc.Type)
	}

	id, err := uuid.Parse(doc.Uuid)
	if err != nil {
		return Entity{}, fmt.Errorf("%w: uuid %q: %w",
			errInvalidEntity, doc.Uuid, err)
	}

	title := strings.TrimSpace(doc.Title)
	if title == "" {
		return Entity{}, fmt.Errorf("%w: no title", errInvalidEntity)
	}

	names := []string{title}
	seen := map[string]bool{title: true}

	for _, b := range doc.Meta {
		if b.Type != blockAlias {
			continue
		}

		name := strings.TrimSpace(b.Title)
		if name == "" || seen[name] {
			continue
		}

		seen[name] = true

		names = append(names, name)
	}

	return Entity{
		UUID:        id,
		Type:        doc.Type,
		Language:    strings.ToLower(strings.TrimSpace(doc.Language)),
		Title:       title,
		Description: entityDescription(doc),
		Names:       names,
	}, nil
}

// entityDescription resolves the description of an entity document: for a
// person the core/person meta block's data.title, then for every type the
// short definition and then the long one. Short comes before long because a
// short definition is a deliberate subtitle, and long definitions are the
// fallback that exists today. Empty when nothing in the chain has text.
func entityDescription(doc *newsdoc.Document) string {
	if doc.Type == TypePerson {
		title := metaData(doc, blockPerson, "", dataTitle)
		if title != "" {
			return title
		}
	}

	short := metaData(doc, blockDefinition, roleShort, dataText)
	if short != "" {
		return short
	}

	return metaData(doc, blockDefinition, roleLong, dataText)
}

// metaData returns the first non-blank value of key in a meta block of the
// given type, and of the given role unless role is empty, trimmed.
func metaData(doc *newsdoc.Document, blockType, role, key string) string {
	for _, b := range doc.Meta {
		if b.Type != blockType || (role != "" && b.Role != role) {
			continue
		}

		v := strings.TrimSpace(b.Data[key])
		if v != "" {
			return v
		}
	}

	return ""
}

const (
	// EntitySyncLock is the job lock the entity sync runs under, so that
	// exactly one replica follows the repository eventlog.
	EntitySyncLock = "entity-sync"

	// entitySyncTask names the entity sync task, in the error group and
	// in the job lock's logs.
	entitySyncTask = "entity_sync"

	// SyncStateEntityEventlog is the sync_state row that holds the entity
	// sync's repository eventlog position, as an EntityEventlogState.
	SyncStateEntityEventlog = "entity-eventlog"

	// entitySyncWait is how long a poll of the repository eventlog waits
	// for new events once the follower has caught up.
	entitySyncWait = 10 * time.Second

	// entitySyncGiveUpAfter is how long the entity sync may spend failing
	// — the failing runs and the waits between them — before joblock.Run
	// gives up and the process exits. It is longer than eidos2's seven
	// minutes on purpose: a repository that is down fails every replica's
	// attempt in turn, and a budget under the ten minutes a container has
	// to run for Kubernetes to reset its restart backoff would put the
	// whole fleet into CrashLoopBackOff over an outage that only costs
	// entity freshness. Half an hour still escalates a job that can never
	// succeed, such as one stuck on an unreadable document, instead of
	// leaving it silent in backoff forever.
	entitySyncGiveUpAfter = 30 * time.Minute

	// entitySyncHealthyRuntime is how long a run has to last to clear the
	// failure budget. The follower blocks until its context is cancelled,
	// so a run that lasts a minute is one that got past whatever it was
	// failing on.
	entitySyncHealthyRuntime = time.Minute
)

// EntitySyncScopes are the scopes the service account's token is requested
// with for the entity sync: read the repository eventlog and documents, and
// nothing else. This list is what bounds the account; the service writes
// nothing back to the repository.
func EntitySyncScopes() []string {
	return []string{"eventlog_read", "doc_read"}
}

// EntityEventlogState is the entity sync's position in the repository
// eventlog, stored in sync_state under SyncStateEntityEventlog.
type EntityEventlogState struct {
	Position int64 `json:"position"`
	CaughtUp bool  `json:"caught_up"`
	// LastEvent is the repository's timestamp of the last event the
	// follower applied, kept so that the admin UI can show the sync's lag
	// without asking the repository. Zero until the follower has applied
	// an event with a timestamp it could read.
	LastEvent time.Time `json:"last_event,omitzero"`
}

// sameProgress reports whether two states are at the same place in the
// repository eventlog.
func (s EntityEventlogState) sameProgress(o EntityEventlogState) bool {
	return s.Position == o.Position && s.CaughtUp == o.CaughtUp
}

// errNoSyncState is returned by loadSyncState when nothing is stored under
// the name.
var errNoSyncState = errors.New("no stored sync state")

// loadSyncState reads the sync_state row name into state.
func loadSyncState[T any](
	ctx context.Context, q *postgres.Queries, name string, state *T,
) error {
	data, err := q.GetSyncState(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNoSyncState
	} else if err != nil {
		return fmt.Errorf("read sync state %q: %w", name, err)
	}

	err = json.Unmarshal(data, state)
	if err != nil {
		return fmt.Errorf("unmarshal sync state %q: %w", name, err)
	}

	return nil
}

// storeSyncState writes state to the sync_state row name.
func storeSyncState[T any](
	ctx context.Context, q *postgres.Queries, name string, state T,
) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal sync state %q: %w", name, err)
	}

	err = q.SetSyncState(ctx, postgres.SetSyncStateParams{
		Name: name,
		Data: data,
	})
	if err != nil {
		return fmt.Errorf("write sync state %q: %w", name, err)
	}

	return nil
}

// entitySyncJob is the entity_sync task. It is off, and opts out of the
// error group, when the application has no repository client. Otherwise it
// runs the sync under EntitySyncLock, supervised by joblock.Run: a failing
// run is restarted with backoff, with the lock released while waiting so
// that another replica can take the work over, and a sync that keeps failing
// for entitySyncGiveUpAfter ends the process.
//
// Nothing else waits for it. A replica that cannot reach the repository
// starts, reports ready and serves checks against the entities it already
// has.
func (a *Application) entitySyncJob(
	grace *elephantine.GracefulShutdown,
) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if a.documents == nil {
			return elephantine.ErrTaskDisabled
		}

		err := joblock.Run(
			grace.CancelOnStop(ctx), a.db, a.logger,
			entitySyncTask, EntitySyncLock,
			joblock.Options{
				MetricsRegisterer: a.p.Registerer,
				GiveUpAfter:       entitySyncGiveUpAfter,
				HealthyRuntime:    entitySyncHealthyRuntime,
			},
			func(ctx context.Context) error {
				// The sync's gauges only mean something while
				// this replica holds the lock.
				defer a.entitySyncMetrics().idle()

				return a.runEntitySync(ctx)
			})

		// A graceful shutdown cancels the context, which is not a
		// failure. Anything else is the sync having exhausted its
		// failure budget.
		if err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("run the entity sync: %w", err)
		}

		return nil
	}
}

// entitySyncMetrics returns the entity sync's metrics, nil in tests that
// build an Application by hand.
func (a *Application) entitySyncMetrics() *EntitySyncMetrics {
	if a.metrics == nil {
		return nil
	}

	return a.metrics.EntitySync
}

// runEntitySync mirrors the repository's entities into the entity table
// until the context is cancelled or something fails.
func (a *Application) runEntitySync(ctx context.Context) error {
	// The initial sync over the repository's document listing runs first,
	// while the entity-initial-sync row says it has not completed. A run
	// that starts from scratch pins the follower to the repository
	// eventlog's tail before it lists anything, so nothing published while
	// the listing is paged is missed.
	err := a.maybeInitialEntitySync(ctx)
	if err != nil {
		return fmt.Errorf("run the initial entity sync: %w", err)
	}

	state, err := a.entitySyncStart(ctx)
	if err != nil {
		return err
	}

	return a.followEntityEventlog(ctx, state)
}

// entitySyncStart reads the follower's stored position. With nothing stored,
// which the initial sync normally prevents, it starts the follower at the
// repository eventlog's current tail and stores that, so that the history
// before it is left to the initial sync rather than replayed.
func (a *Application) entitySyncStart(
	ctx context.Context,
) (EntityEventlogState, error) {
	var state EntityEventlogState

	err := loadSyncState(ctx, a.q, SyncStateEntityEventlog, &state)
	if errors.Is(err, errNoSyncState) {
		return a.entitySyncStartAtTail(ctx)
	} else if err != nil {
		return state, fmt.Errorf("load the entity sync position: %w", err)
	}

	return state, nil
}

// entitySyncStartAtTail stores the repository eventlog's current tail as the
// follower's position and returns it.
func (a *Application) entitySyncStartAtTail(
	ctx context.Context,
) (EntityEventlogState, error) {
	tail, err := a.repositoryEventlogTail(ctx)
	if err != nil {
		return EntityEventlogState{}, err
	}

	state := EntityEventlogState{Position: tail, CaughtUp: true}

	err = storeSyncState(ctx, a.q, SyncStateEntityEventlog, state)
	if err != nil {
		return state, fmt.Errorf("store the entity sync start position: %w", err)
	}

	a.logger.InfoContext(ctx, "starting the entity sync at the repository eventlog tail",
		"position", tail)

	return state, nil
}

// repositoryEventlogTail returns the id of the last event in the repository
// eventlog, 0 when it is empty.
func (a *Application) repositoryEventlogTail(ctx context.Context) (int64, error) {
	// The service's own credentials: background work on the service's
	// own behalf, reading a position with nothing caller-influenced.
	res, err := a.documents.Eventlog(ctx, &repository.GetEventlogRequest{
		After:     -1,
		BatchSize: 1,
	})
	if err != nil {
		return 0, fmt.Errorf("read the repository eventlog tail: %w", err)
	}

	if len(res.Items) == 0 {
		return 0, nil
	}

	return res.Items[len(res.Items)-1].Id, nil
}

// followEntityEventlog follows the repository eventlog from state, the
// compacted log until it has caught up and then the tail, and mirrors every
// batch of events into the entity table.
func (a *Application) followEntityEventlog(
	ctx context.Context, state EntityEventlogState,
) error {
	m := a.entitySyncMetrics()

	opts := koonkie.FollowerOptions{
		StartAfter:   state.Position,
		CaughtUp:     state.CaughtUp,
		WaitDuration: entitySyncWait,
	}

	// A nil *PrometheusFollowerMetrics in the interface would not read as
	// nil to the follower, so only set it when there is one.
	if fm := m.followerMetrics(); fm != nil {
		opts.Metrics = fm
	}

	// The service's own credentials, for every call the follower makes:
	// background work on the service's own behalf, following a log, with
	// nothing caller-influenced.
	follower := koonkie.NewLogFollower(a.documents, opts)

	a.logger.InfoContext(ctx, "following the repository eventlog",
		"position", state.Position, "caught_up", state.CaughtUp)

	for {
		items, err := follower.GetNext(ctx)
		if err != nil {
			return fmt.Errorf("read the repository eventlog after %d: %w",
				state.Position, err)
		}

		m.polled(time.Now())

		pos, caughtUp := follower.GetState()
		next := EntityEventlogState{
			Position:  pos,
			CaughtUp:  caughtUp,
			LastEvent: lastEventTime(items, state.LastEvent),
		}

		if len(items) == 0 && next.sameProgress(state) {
			continue
		}

		err = a.syncEntityEvents(ctx, items, next)
		if err != nil {
			return err
		}

		state = next
	}
}

// lastEventTime returns the repository timestamp of the last event in a batch
// that has a readable one, and previous when none has.
func lastEventTime(
	items []*repository.EventlogItem, previous time.Time,
) time.Time {
	for _, item := range slices.Backward(items) {
		ts, err := time.Parse(time.RFC3339, item.Timestamp)
		if err != nil {
			continue
		}

		return ts
	}

	return previous
}

// What the entity sync does with an event's entity.
type entitySyncAction int

const (
	entityActionNone entitySyncAction = iota
	entityActionUpsert
	entityActionUnpublish
	entityActionDelete
)

// What the entity sync did with an event: the values of the outcome label on
// spell_entity_sync_events_total.
const (
	// outcomeUpserted is a published entity version written to the
	// entity table.
	outcomeUpserted = "upserted"
	// outcomeUnpublished is an unpublish: the row, if any, is kept with
	// usable false.
	outcomeUnpublished = "unpublished"
	// outcomeDeleted is a deleted entity, or one the fetch found gone.
	outcomeDeleted = "deleted"
	// outcomeDenied is an entity the repository refused to let the
	// service account read. Every event being denied means the account
	// is outside the unit the documents are shared with.
	outcomeDenied = "denied"
	// outcomeInvalid is an entity event or document that could not be
	// mirrored: an unparseable uuid, or a document with no title.
	outcomeInvalid = "invalid"
	// outcomeIgnored is an event the sync does not act on: another
	// document type, a document event, or another status.
	outcomeIgnored = "ignored"
)

// Repository eventlog event types and the status the sync acts on.
const (
	eventStatus         = "status"
	eventDeleteDocument = "delete_document"
	statusUsable        = "usable"
)

// entitySyncOp is what the sync decided to do for one repository event,
// worked out before the transaction that applies a batch of them, so that
// no repository call is made while it is open.
type entitySyncOp struct {
	item    *repository.EventlogItem
	action  entitySyncAction
	id      uuid.UUID
	entity  Entity
	outcome string
}

// syncEntityEvents mirrors a batch of repository events into the entity
// table. Documents are fetched first; then the rows, one local eventlog
// event per changed entity and the new follower position are written in one
// transaction, the events through recordEntityChanges so that the whole
// batch takes the local eventlog lock once. A failure leaves the stored
// position where it was, and the batch is redone by the next run.
func (a *Application) syncEntityEvents(
	ctx context.Context, items []*repository.EventlogItem,
	next EntityEventlogState,
) error {
	ops := make([]entitySyncOp, 0, len(items))

	for _, item := range items {
		op, err := a.entityEventOp(ctx, item)
		if err != nil {
			return fmt.Errorf("handle repository event %d: %w", item.Id, err)
		}

		ops = append(ops, op)
	}

	err := pg.WithTX(ctx, a.db, func(tx pgx.Tx) error {
		q := a.q.WithTx(tx)

		// Rows are stamped with the database's clock, as the initial
		// sync's are, so that its sweep never compares one replica's
		// clock with another's.
		now, err := q.DatabaseNow(ctx)
		if err != nil {
			return fmt.Errorf("read the database time: %w", err)
		}

		var changes []EntityChange

		for _, op := range ops {
			change, ok, err := applyEntitySyncOp(ctx, q, op, now)
			if err != nil {
				return fmt.Errorf("apply repository event %d: %w",
					op.item.Id, err)
			}

			if ok {
				changes = append(changes, change)
			}
		}

		err = a.recordEntityChanges(ctx, q, tx, changes)
		if err != nil {
			return err
		}

		err = storeSyncState(ctx, q, SyncStateEntityEventlog, next)
		if err != nil {
			return fmt.Errorf("store the entity sync position: %w", err)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("write entity sync batch: %w", err)
	}

	m := a.entitySyncMetrics()

	for _, op := range ops {
		m.handled(op.item, op.outcome)
	}

	return nil
}

// entityEventOp decides what to do with one repository event, as the design
// table has it: a usable status pointing at a version fetches that version
// and upserts it, a usable status of -1 unpublishes, delete_document deletes,
// and anything else, document events included, is ignored. Only the three
// entity types are acted on. It returns an error only for a fetch that
// failed in a way that may succeed on a retry.
func (a *Application) entityEventOp(
	ctx context.Context, item *repository.EventlogItem,
) (entitySyncOp, error) {
	op := entitySyncOp{item: item, outcome: outcomeIgnored}

	if !isEntityType(item.Type) {
		return op, nil
	}

	usable := item.Event == eventStatus && item.Status == statusUsable

	if !usable && item.Event != eventDeleteDocument {
		return op, nil
	}

	id, err := uuid.Parse(item.Uuid)
	if err != nil {
		a.logger.WarnContext(ctx, "skip entity event with an invalid uuid",
			elephantine.LogKeyEventID, item.Id,
			elephantine.LogKeyDocumentUUID, item.Uuid,
			elephantine.LogKeyError, err)

		op.outcome = outcomeInvalid

		return op, nil
	}

	op.id = id

	switch {
	case item.Event == eventDeleteDocument:
		op.action = entityActionDelete
		op.outcome = outcomeDeleted
	case item.Version >= 1:
		return a.fetchEntity(ctx, op)
	case item.Version == -1:
		op.action = entityActionUnpublish
		op.outcome = outcomeUnpublished
	}

	return op, nil
}

// fetchEntity reads exactly the version a usable status points at, the
// published one, and reduces it to an entity. A document that is gone is
// deleted, and one the service account may not read is logged and skipped.
func (a *Application) fetchEntity(
	ctx context.Context, op entitySyncOp,
) (entitySyncOp, error) {
	item := op.item

	// The service's own credentials: background work on the service's own
	// behalf, fetching the document a repository event names, with
	// nothing caller-influenced. What it reads becomes visible to every
	// Check caller, which was accepted for published entity documents;
	// see "Reading the repository" in docs/ops.md.
	res, err := a.documents.Get(ctx, &repository.GetDocumentRequest{
		Uuid:    item.Uuid,
		Version: item.Version,
	})

	switch {
	case rpc.IsCode(err, connect.CodeNotFound):
		op.action = entityActionDelete
		op.outcome = outcomeDeleted

		return op, nil
	case rpc.IsCode(err, connect.CodePermissionDenied):
		a.logger.WarnContext(ctx,
			"skip entity: the service account may not read it",
			elephantine.LogKeyEventID, item.Id,
			elephantine.LogKeyDocumentUUID, item.Uuid,
			elephantine.LogKeyDocumentVersion, item.Version)

		op.outcome = outcomeDenied

		return op, nil
	case err != nil:
		return op, fmt.Errorf("get entity %s version %d: %w",
			item.Uuid, item.Version, err)
	}

	entity, err := entityFromDocument(res.Document)
	if err != nil {
		a.logger.WarnContext(ctx, "skip entity document",
			elephantine.LogKeyEventID, item.Id,
			elephantine.LogKeyDocumentUUID, item.Uuid,
			elephantine.LogKeyDocumentVersion, item.Version,
			elephantine.LogKeyError, err)

		op.outcome = outcomeInvalid

		return op, nil
	}

	// The event names the entity; a document that says otherwise is
	// still mirrored under the uuid the repository filed it under.
	entity.UUID = op.id

	op.action = entityActionUpsert
	op.entity = entity
	op.outcome = outcomeUpserted

	return op, nil
}

// applyEntitySyncOp writes one decided event to the entity table, stamping the
// row with now, and returns the local eventlog event for it, and false when
// nothing changed.
func applyEntitySyncOp(
	ctx context.Context, q *postgres.Queries, op entitySyncOp,
	now pgtype.Timestamptz,
) (EntityChange, bool, error) {
	switch op.action {
	case entityActionUpsert:
		e := op.entity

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
			return EntityChange{}, false, fmt.Errorf("upsert entity: %w", err)
		}

		return EntityChanged(e.Language, e.UUID), true, nil
	case entityActionUnpublish:
		language, err := q.SetEntityUnusable(ctx, postgres.SetEntityUnusableParams{
			UUID:    op.id,
			Updated: now,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return EntityChange{}, false, nil
		} else if err != nil {
			return EntityChange{}, false, fmt.Errorf("unpublish entity: %w", err)
		}

		return EntityChanged(language, op.id), true, nil
	case entityActionDelete:
		language, err := q.RemoveEntity(ctx, op.id)
		if errors.Is(err, pgx.ErrNoRows) {
			return EntityChange{}, false, nil
		} else if err != nil {
			return EntityChange{}, false, fmt.Errorf("delete entity: %w", err)
		}

		return EntityDeleted(language, op.id), true, nil
	case entityActionNone:
	}

	return EntityChange{}, false, nil
}
