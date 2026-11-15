package internal

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/pg"
)

// EntityReloadKey is the entry of an entity event that reloads every entity
// of the event's language from the entity table, instead of naming one
// entity by uuid.
const EntityReloadKey = "*"

// preloadEntities loads every usable entity into the entity index, the
// startup baseline before the local eventlog takes over. Entities in a
// language this build has no dictionary for are loaded too: they are
// fallback candidates for checks in the other languages.
func (a *Application) preloadEntities(ctx context.Context) error {
	return a.preloadEntityPages(ctx, preloadPageSize, nil)
}

// preloadEntityPages is preloadEntities with the page size and a hook that
// runs after each page.
func (a *Application) preloadEntityPages(
	ctx context.Context, pageSize int64, afterPage func(),
) error {
	return preloadAll(ctx, pageSize,
		func(
			ctx context.Context, after *postgres.Entity, limit int64,
		) ([]postgres.Entity, error) {
			params := postgres.PreloadEntitiesParams{Limit: limit}

			if after != nil {
				params.AfterUuid = after.UUID
			}

			rows, err := a.q.PreloadEntities(ctx, params)
			if err != nil {
				return nil, fmt.Errorf("list entities: %w", err)
			}

			return rows, nil
		},
		func(row postgres.Entity) {
			a.entities.Set(entityFromRow(row))
		},
		afterPage,
	)
}

// reloadEntities rebuilds the entities of one language from the entity
// table, the work of a reload event. The rows are read first and swapped in
// at once, so checks see either the old set or the new one.
func (a *Application) reloadEntities(
	ctx context.Context, language string,
) error {
	var entities []Entity

	err := preloadAll(ctx, preloadPageSize,
		func(
			ctx context.Context, after *postgres.Entity, limit int64,
		) ([]postgres.Entity, error) {
			params := postgres.PreloadLanguageEntitiesParams{
				Language: language,
				Limit:    limit,
			}

			if after != nil {
				params.AfterUuid = after.UUID
			}

			rows, err := a.q.PreloadLanguageEntities(ctx, params)
			if err != nil {
				return nil, fmt.Errorf("list entities: %w", err)
			}

			return rows, nil
		},
		func(row postgres.Entity) {
			entities = append(entities, entityFromRow(row))
		},
		nil,
	)
	if err != nil {
		return err
	}

	a.entities.ReplaceLanguage(language, entities)

	a.logger.InfoContext(ctx, "reloaded entities",
		"language", language, "entities", len(entities))

	return nil
}

// applyEntityEvent brings the entity index in line with an entity event.
// The event's entry is the entity's uuid, or EntityReloadKey to reload the
// event's language. Like the other kinds it trusts nothing but the key: an
// upsert re-reads the row, and a row that is gone or no longer usable takes
// the entity out.
func (a *Application) applyEntityEvent(
	ctx context.Context, e postgres.Eventlog,
) error {
	if e.Entry == EntityReloadKey {
		return a.reloadEntities(ctx, e.Language)
	}

	id, err := uuid.Parse(e.Entry)
	if err != nil {
		// Unlike a rule event's id, an entity key comes from a background
		// job rather than a validated RPC, and failing here would stall
		// the drain on this event until the pruner removed it. Nothing
		// could be applied for it anyway.
		a.logger.ErrorContext(ctx, "skip entity event with an invalid uuid",
			"event", e.ID, "entry", e.Entry,
			elephantine.LogKeyError, err)

		return nil
	}

	if e.Deleted {
		a.entities.Remove(id)

		return nil
	}

	row, err := a.q.GetEntity(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		a.entities.Remove(id)

		return nil
	} else if err != nil {
		return fmt.Errorf("read entity from database: %w", err)
	}

	if !row.Usable {
		a.entities.Remove(id)

		return nil
	}

	a.entities.Set(entityFromRow(row))

	return nil
}

// EntityChange is one entity event to record: an entity that changed or was
// deleted, or a reload of a language.
type EntityChange struct {
	Language string
	// Key is the entity uuid as text, or EntityReloadKey.
	Key     string
	Deleted bool
}

// EntityChanged is the event for an entity whose row was written.
func EntityChanged(language string, id uuid.UUID) EntityChange {
	return EntityChange{Language: language, Key: id.String()}
}

// EntityDeleted is the event for an entity whose row was deleted.
func EntityDeleted(language string, id uuid.UUID) EntityChange {
	return EntityChange{Language: language, Key: id.String(), Deleted: true}
}

// EntityReload is the event that makes every replica rebuild the entities
// of a language from the entity table.
func EntityReload(language string) EntityChange {
	return EntityChange{Language: language, Key: EntityReloadKey}
}

// recordEntityChanges appends a batch of entity events to the local
// eventlog and wakes the consumers once. It must run inside the transaction
// that wrote the entity rows, so the rows and their events commit together.
//
// It takes the eventlog's exclusive lock once for the whole batch and
// inserts every event in one statement. recordChange's lock per event is
// affordable because dictionary edits are a human at a keyboard; an entity
// sync is a machine writing hundreds of rows at a time, so it must never
// call recordChange per entity. An empty batch writes nothing.
func (a *Application) recordEntityChanges(
	ctx context.Context, q *postgres.Queries, db pg.DBExec,
	changes []EntityChange,
) error {
	if len(changes) == 0 {
		return nil
	}

	params := postgres.InsertEventsParams{
		Languages: make([]string, len(changes)),
		Entries:   make([]string, len(changes)),
		Deleted:   make([]bool, len(changes)),
		Kind:      eventKindEntity,
	}

	for i, c := range changes {
		params.Languages[i] = c.Language
		params.Entries[i] = c.Key
		params.Deleted[i] = c.Deleted
	}

	err := q.LockEventlog(ctx)
	if err != nil {
		return fmt.Errorf("lock eventlog: %w", err)
	}

	id, err := q.InsertEvents(ctx, params)
	if err != nil {
		return fmt.Errorf("append entity events: %w", err)
	}

	err = a.updates.Publish(ctx, db, id)
	if err != nil {
		return fmt.Errorf("publish eventlog notification: %w", err)
	}

	return nil
}
