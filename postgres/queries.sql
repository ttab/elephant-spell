-- name: SetEntry :exec
INSERT INTO entry(
       language, entry, status, description, common_mistakes, level, data,
       updated, updated_by
) VALUES (
       @language, @entry, @status, @description, @common_mistakes, @level, @data,
       @updated, @updated_by
) ON CONFLICT(language, entry) DO
  UPDATE SET
       status = excluded.status,
       description = excluded.description,
       common_mistakes = excluded.common_mistakes,
       level = excluded.level,
       data = excluded.data,
       updated = excluded.updated,
       updated_by = excluded.updated_by;

-- name: GetEntry :one
SELECT language, entry, status, description, common_mistakes, level, data,
       updated, updated_by
FROM entry
WHERE language = @language AND entry = @entry;

-- SetEntryStatus updates only the moderation status of an entry, used by the
-- accept/reject workflow. It reports the number of rows affected so the caller
-- can tell whether the entry existed.
-- name: SetEntryStatus :execrows
UPDATE entry
SET status = @status, updated = @updated, updated_by = @updated_by
WHERE language = @language AND entry = @entry;

-- name: DeleteEntry :exec
DELETE FROM entry
WHERE language = @language AND entry = @entry;

-- RenameEntry changes an entry's text (its key), keeping the rest of its data.
-- It reports the number of rows affected so the caller can tell whether the
-- entry existed.
-- name: RenameEntry :execrows
UPDATE entry
SET entry = @new_entry, updated = @updated, updated_by = @updated_by
WHERE language = @language AND entry = @entry;

-- name: ListEntries :many
SELECT language, entry, status, description, common_mistakes, level, data,
       updated, updated_by
FROM entry
WHERE
        (sqlc.narg('language')::text IS NULL OR language = @language)
        AND (sqlc.narg('query')::text IS NULL OR (
                entry ILIKE @query
                OR description ILIKE @query
                OR array_to_string(common_mistakes, ' ') ILIKE @query
        ))
        AND (sqlc.narg('status')::entry_status IS NULL OR status = @status)
ORDER BY language, entry
LIMIT sqlc.arg('limit')::bigint OFFSET sqlc.arg('offset')::bigint;

-- PreloadEntries reads a page of entries in key order, starting after the
-- given key. Paging by key rather than by offset means a row deleted on an
-- earlier page cannot shift a later row back across the page boundary.
-- name: PreloadEntries :many
SELECT language, entry, status, description, common_mistakes, level, data,
       updated, updated_by
FROM entry
WHERE (language, entry) > (@after_language::text, @after_entry::text)
ORDER BY language, entry
LIMIT sqlc.arg('limit')::bigint;

-- name: ListDictionaries :many
SELECT language, COUNT(*) AS entries,
       COUNT(*) FILTER (WHERE status = 'pending') AS pending
FROM entry
GROUP BY language;

-- LockEventlog takes an exclusive write lock on the eventlog table. Writers
-- must call this before inserting an event so that event commits are
-- serialised: a writer holds the lock until commit, so the next writer cannot
-- draw its id until the previous event is visible. This keeps commit order
-- equal to id order, which the log poller relies on to never skip an event.
-- name: LockEventlog :exec
LOCK TABLE eventlog IN EXCLUSIVE MODE;

-- name: InsertEvent :one
INSERT INTO eventlog(language, entry, deleted, kind)
VALUES (@language, @entry, @deleted, @kind)
RETURNING id;

-- InsertEvents appends a batch of events of one kind in a single statement
-- and returns the highest id drawn, 0 for an empty batch. The arrays are
-- parallel: one element per event. The caller takes LockEventlog first, once
-- for the whole batch.
-- name: InsertEvents :one
WITH inserted AS (
     INSERT INTO eventlog(language, entry, deleted, kind)
     SELECT unnest(@languages::text[]), unnest(@entries::text[]),
            unnest(@deleted::boolean[]), @kind::text
     RETURNING id
)
SELECT COALESCE(MAX(id), 0)::bigint AS id FROM inserted;

-- name: ReadEventlog :many
SELECT id, language, entry, deleted, created, kind
FROM eventlog
WHERE id > @after
ORDER BY id
LIMIT sqlc.arg('limit')::bigint;

-- name: GetLastEventID :one
SELECT COALESCE(MAX(id), 0)::bigint AS id FROM eventlog;

-- PruneEventlog deletes events older than the cutoff. The eventlog is only a
-- delivery buffer for live consumers, not an audit trail: a restarting replica
-- reloads full state and resumes from the latest id, so events past the
-- consumer lag window are safe to drop.
-- name: PruneEventlog :execrows
DELETE FROM eventlog WHERE created < @before;

-- name: InsertRule :one
INSERT INTO rule(
       language, name, status, description, level, pattern, replacement, data,
       updated, updated_by
) VALUES (
       @language, @name, @status, @description, @level, @pattern, @replacement,
       @data, @updated, @updated_by
)
RETURNING id;

-- UpdateRule updates a rule by id and returns its stored language, which the
-- update never changes, so the change can be recorded for the right
-- spellchecker and checked against the language the caller named.
-- name: UpdateRule :one
UPDATE rule
SET name = @name,
    status = @status,
    description = @description,
    level = @level,
    pattern = @pattern,
    replacement = @replacement,
    data = @data,
    updated = @updated,
    updated_by = @updated_by
WHERE id = @id
RETURNING language;

-- name: GetRule :one
SELECT id, language, name, status, description, level, pattern, replacement,
       data, updated, updated_by
FROM rule
WHERE id = @id;

-- DeleteRule removes a rule and returns its language so the change can be
-- recorded for the right spellchecker.
-- name: DeleteRule :one
DELETE FROM rule
WHERE id = @id
RETURNING language;

-- SetRuleStatus updates only the moderation status of a rule, returning its
-- language so the change can be recorded for the right spellchecker.
-- name: SetRuleStatus :one
UPDATE rule
SET status = @status, updated = @updated, updated_by = @updated_by
WHERE id = @id
RETURNING language;

-- name: ListRules :many
SELECT id, language, name, status, description, level, pattern, replacement,
       data, updated, updated_by
FROM rule
WHERE
        (sqlc.narg('language')::text IS NULL OR language = @language)
        AND (sqlc.narg('query')::text IS NULL OR (
                name ILIKE @query
                OR description ILIKE @query
                OR pattern ILIKE @query
                OR replacement ILIKE @query
        ))
        AND (sqlc.narg('status')::entry_status IS NULL OR status = @status)
ORDER BY language, name
LIMIT sqlc.arg('limit')::bigint OFFSET sqlc.arg('offset')::bigint;

-- PreloadRules reads a page of rules in id order, starting after the given id.
-- name: PreloadRules :many
SELECT id, language, name, status, description, level, pattern, replacement,
       data, updated, updated_by
FROM rule
WHERE id > @after_id::bigint
ORDER BY id
LIMIT sqlc.arg('limit')::bigint;

-- name: ListRuleCounts :many
SELECT language, COUNT(*) AS rules,
       COUNT(*) FILTER (WHERE status = 'pending') AS pending
FROM rule
GROUP BY language;

-- name: UpsertEntity :exec
INSERT INTO entity(
       uuid, type, language, title, names, description, usable, updated
) VALUES (
       @uuid, @type, @language, @title, @names, @description, @usable,
       @updated
)
ON CONFLICT (uuid) DO UPDATE SET
   type = excluded.type,
   language = excluded.language,
   title = excluded.title,
   names = excluded.names,
   description = excluded.description,
   usable = excluded.usable,
   updated = excluded.updated;

-- name: DeleteEntity :exec
DELETE FROM entity WHERE uuid = @uuid;

-- name: GetEntity :one
SELECT uuid, type, language, title, names, description, usable, updated
FROM entity
WHERE uuid = @uuid;

-- PreloadEntities reads a page of usable entities in uuid order, starting
-- after the given uuid. Paging by key rather than by offset means a row
-- deleted on an earlier page cannot shift a later row back across the page
-- boundary.
-- name: PreloadEntities :many
SELECT uuid, type, language, title, names, description, usable, updated
FROM entity
WHERE usable AND uuid > @after_uuid
ORDER BY uuid
LIMIT sqlc.arg('limit')::bigint;

-- PreloadLanguageEntities is PreloadEntities for a single language, the
-- table scan behind an entity reload event.
-- name: PreloadLanguageEntities :many
SELECT uuid, type, language, title, names, description, usable, updated
FROM entity
WHERE usable AND language = @language AND uuid > @after_uuid
ORDER BY uuid
LIMIT sqlc.arg('limit')::bigint;

-- SetEntityUnusable marks an entity unpublished and returns its language, or
-- no row when the entity has none. The row is kept: a later publish upserts
-- it again.
-- name: SetEntityUnusable :one
UPDATE entity SET usable = false, updated = @updated
WHERE uuid = @uuid
RETURNING language;

-- RemoveEntity deletes an entity and returns its language, or no row when the
-- entity has none.
-- name: RemoveEntity :one
DELETE FROM entity WHERE uuid = @uuid
RETURNING language;

-- DatabaseNow returns the database's clock, the start of the current
-- transaction. The initial entity sync stamps its rows with it and sweeps by
-- it, so that no replica's own clock is compared with another's.
-- name: DatabaseNow :one
SELECT now()::timestamptz;

-- RemoveEntitiesNotUpdatedSince deletes every entity row written before a
-- point in time and returns the language of each, the sweep that ends an
-- initial entity sync: whatever the listing did not write again is no longer
-- a usable entity in the repository.
-- name: RemoveEntitiesNotUpdatedSince :many
DELETE FROM entity WHERE updated < @since
RETURNING language;

-- name: ListEntityLanguages :many
SELECT DISTINCT language FROM entity ORDER BY language;

-- name: GetSyncState :one
SELECT data FROM sync_state WHERE name = @name;

-- name: SetSyncState :exec
INSERT INTO sync_state(name, data, updated)
VALUES (@name, @data, now())
ON CONFLICT (name) DO UPDATE SET
   data = excluded.data,
   updated = excluded.updated;

-- GetSyncStateRow reads a sync_state row with the time it was last written,
-- for the entity sync status page.
-- name: GetSyncStateRow :one
SELECT name, data, updated FROM sync_state WHERE name = @name;

-- EntityCounts counts the entity rows of each language, the usable ones that
-- are loaded for matching and the unpublished ones kept for a later publish.
-- name: EntityCounts :many
SELECT language,
       COUNT(*) FILTER (WHERE usable) AS usable,
       COUNT(*) FILTER (WHERE NOT usable) AS unusable
FROM entity
GROUP BY language
ORDER BY language;

-- CountEntitiesUpdatedSince counts the entity rows written at or after a point
-- in time: the rows an initial entity sync in progress has written so far.
-- name: CountEntitiesUpdatedSince :one
SELECT COUNT(*) FROM entity WHERE updated >= @since;

-- GetJobLock reads a job lock: which replica holds it and when the holder
-- last renewed it.
-- name: GetJobLock :one
SELECT holder, touched, iteration FROM job_lock WHERE name = @name;
