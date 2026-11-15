-- Entities mirrored from the repository: one row per person, place or
-- organisation document, reduced to what spellchecking needs. Only usable
-- rows are matched; an unpublished entity keeps its row with usable false.
CREATE TABLE entity(
       uuid uuid PRIMARY KEY,
       type text NOT NULL,
       language text NOT NULL,
       title text NOT NULL,
       names text[] NOT NULL,
       description text NOT NULL DEFAULT '',
       usable boolean NOT NULL DEFAULT false,
       updated timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_entity_language ON entity(language);

-- Generic state for background followers, keyed by name, such as a
-- repository eventlog position or a resumable sync cursor.
CREATE TABLE sync_state(
       name text PRIMARY KEY,
       data jsonb NOT NULL,
       updated timestamptz NOT NULL DEFAULT now()
);

---- create above / drop below ----

DROP TABLE sync_state;
DROP TABLE entity;
