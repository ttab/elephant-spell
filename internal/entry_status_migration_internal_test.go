package internal

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ttab/elephant-spell/schema"
	"github.com/ttab/eltest"
)

// TestEntryStatusMigration checks that the entry_status migration maps every
// stored status other than "pending" to "accepted", for entries and rules, and
// that the column then refuses anything outside the enum. Anything other than
// "pending" already behaved as reviewed, so the blanket rule keeps the
// moderation queue exactly as it was.
func TestEntryStatusMigration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pg := eltest.NewPostgres(t, eltest.Postgres17_6)
	env := pg.Database(t, "spell", schema.Migrations, false)

	conn, err := pgx.Connect(ctx, env.PostgresURI)
	eltest.Must(t, err, "connect to the database")

	t.Cleanup(func() {
		err := conn.Close(context.Background())
		if err != nil {
			t.Errorf("close connection: %v", err)
		}
	})

	m := env.Migrator(ctx, t, conn)

	err = m.MigrateTo(ctx, 7)
	eltest.Must(t, err, "migrate to the version before entry_status")

	stored := map[string]string{
		"a": "pending",
		"b": "accepted",
		"c": "approved",
		"d": "Accepted",
		"e": "aproved",
	}

	for text, status := range stored {
		_, err := conn.Exec(ctx, `
INSERT INTO entry(language, entry, status, description)
VALUES ('sv-se', $1, $2, '')`, text, status)
		eltest.Must(t, err, "insert entry %q", text)

		_, err = conn.Exec(ctx, `
INSERT INTO rule(language, name, status, description, pattern, replacement)
VALUES ('sv-se', $1, $2, '', 'x', 'y')`, text, status)
		eltest.Must(t, err, "insert rule %q", text)
	}

	err = m.MigrateTo(ctx, 8)
	eltest.Must(t, err, "migrate to entry_status")

	for _, table := range []struct{ name, key string }{
		{"entry", "entry"}, {"rule", "name"},
	} {
		rows, err := conn.Query(ctx,
			"SELECT "+table.key+", status::text FROM "+table.name)
		eltest.Must(t, err, "read %s statuses", table.name)

		got := make(map[string]string)

		for rows.Next() {
			var key, status string

			err := rows.Scan(&key, &status)
			eltest.Must(t, err, "scan %s status", table.name)

			got[key] = status
		}

		eltest.Must(t, rows.Err(), "read %s statuses", table.name)

		for key, before := range stored {
			want := "accepted"
			if before == "pending" {
				want = "pending"
			}

			if got[key] != want {
				t.Errorf("%s %q: status %q became %q, want %q",
					table.name, key, before, got[key], want)
			}
		}

		_, err = conn.Exec(ctx,
			"UPDATE "+table.name+" SET status = 'approved'")
		if err == nil {
			t.Errorf("%s accepted the status \"approved\"", table.name)
		}
	}
}
