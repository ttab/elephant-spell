-- The moderation status was free text, and anything that was not exactly
-- 'pending' already behaved as reviewed: out of the moderation queue. Mapping
-- every such value to 'accepted' therefore keeps current behaviour exactly
-- while the enum closes the hole. The update has to come first: the cast
-- fails outright on any row holding a value outside the enum.
UPDATE entry SET status = 'accepted' WHERE status <> 'pending';
UPDATE rule SET status = 'accepted' WHERE status <> 'pending';

CREATE TYPE entry_status AS ENUM ('pending', 'accepted');

ALTER TABLE entry
      ALTER COLUMN status TYPE entry_status USING status::entry_status,
      ALTER COLUMN status SET NOT NULL,
      ALTER COLUMN status SET DEFAULT 'pending';

ALTER TABLE rule
      ALTER COLUMN status TYPE entry_status USING status::entry_status,
      ALTER COLUMN status SET NOT NULL,
      ALTER COLUMN status SET DEFAULT 'pending';

---- create above / drop below ----

-- Data backfill: the values that were mapped to 'accepted' aren't
-- recoverable, so the rollback only returns the columns to text.
ALTER TABLE entry
      ALTER COLUMN status DROP DEFAULT,
      ALTER COLUMN status TYPE text USING status::text;

ALTER TABLE rule
      ALTER COLUMN status DROP DEFAULT,
      ALTER COLUMN status TYPE text USING status::text;

DROP TYPE entry_status;
