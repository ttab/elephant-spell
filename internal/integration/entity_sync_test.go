package integration_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/repository"
	spellapi "github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/internal"
	"github.com/ttab/elephant-spell/internal/integration"
)

// entityCorrection returns the LEVEL_ENTITY entry of a checked text, nil
// when there is none.
func entityCorrection(
	t *testing.T, stack *integration.Stack, text string,
) *spellapi.MisspelledEntry {
	t.Helper()

	res, err := stack.Check.Text(t.Context(), &spellapi.TextRequest{
		Language: "sv-se",
		Text:     []string{text},
	})
	if err != nil {
		t.Fatalf("check text: %v", err)
	}

	for _, e := range res.Misspelled[0].Entries {
		if e.Level == spellapi.CorrectionLevel_LEVEL_ENTITY {
			return e
		}
	}

	return nil
}

// syncStarted reports whether the entity sync has stored a repository
// eventlog position.
func syncStarted(t *testing.T, stack *integration.Stack) bool {
	t.Helper()

	var n int

	err := stack.Pool.QueryRow(t.Context(),
		`SELECT count(*) FROM sync_state WHERE name = $1`,
		internal.SyncStateEntityEventlog,
	).Scan(&n)
	if err != nil {
		t.Fatalf("read the entity sync position: %v", err)
	}

	return n > 0
}

// initialSyncDone reports whether the initial entity sync has completed.
func initialSyncDone(t *testing.T, stack *integration.Stack) bool {
	t.Helper()

	var n int

	err := stack.Pool.QueryRow(t.Context(),
		`SELECT count(*) FROM sync_state
		 WHERE name = $1 AND (data->>'done')::boolean`,
		internal.SyncStateEntityInitialSync,
	).Scan(&n)
	if err != nil {
		t.Fatalf("read the initial entity sync state: %v", err)
	}

	return n > 0
}

// TestInitialEntitySync starts a replica against a repository that already
// has a published entity, and checks that the initial sync's listing and
// reload event bring it to a check over the wire.
func TestInitialEntitySync(t *testing.T) {
	repo := integration.NewFakeRepository()

	place := uuid.New()

	repo.Store(&newsdoc.Document{
		Uuid:     place.String(),
		Type:     internal.TypePlace,
		Title:    "Glorbsund",
		Language: "sv-se",
	}, 3)

	stack := integration.NewStack(t, integration.WithRepository(repo))

	const text = "Vi åkte till Glorbsund i somras."

	var e *spellapi.MisspelledEntry

	integration.WaitFor(t, "the listed entity", func() bool {
		e = entityCorrection(t, stack, text)

		return e != nil
	})

	if e.Text != "Glorbsund" || len(e.Suggestions) != 1 ||
		e.Suggestions[0].Uuid != place.String() {
		t.Fatalf("entity correction = %+v", e)
	}

	if !initialSyncDone(t, stack) {
		t.Error("the entity is recognised but the initial sync is not done")
	}
}

// TestEntitySync publishes an entity in the repository and checks that it
// reaches a check over the wire: through the follower, the entity table, the
// local eventlog and the replica's entity index. A delete takes it out again.
func TestEntitySync(t *testing.T) {
	repo := integration.NewFakeRepository()
	stack := integration.NewStack(t, integration.WithRepository(repo))

	const text = "Det sa Zlorp Blargson i går."

	integration.WaitFor(t, "the initial entity sync", func() bool {
		return initialSyncDone(t, stack)
	})

	if e := entityCorrection(t, stack, text); e != nil {
		t.Fatalf("precondition: %q reported as an entity", e.Text)
	}

	person := uuid.New()

	repo.Publish(&newsdoc.Document{
		Uuid:     person.String(),
		Type:     internal.TypePerson,
		Title:    "Zlorp Blargson",
		Language: "sv-se",
		Meta: []*newsdoc.Block{{
			Type: "core/definition", Role: "short",
			Data: map[string]string{"text": "påhittad person"},
		}},
	}, 1)

	var e *spellapi.MisspelledEntry

	integration.WaitFor(t, "the published entity", func() bool {
		e = entityCorrection(t, stack, text)

		return e != nil
	})

	if e.Text != "Zlorp Blargson" || len(e.Suggestions) != 1 {
		t.Fatalf("entity correction = %+v", e)
	}

	s := e.Suggestions[0]

	if s.Uuid != person.String() || s.Type != internal.TypePerson ||
		s.Description != "påhittad person" {
		t.Errorf("entity candidate = %+v", s)
	}

	repo.Append(&repository.EventlogItem{
		Event: "delete_document",
		Uuid:  person.String(),
		Type:  internal.TypePerson,
	})

	integration.WaitFor(t, "the deleted entity to go", func() bool {
		return entityCorrection(t, stack, text) == nil
	})
}

// TestEntitySyncUnreachable starts a replica whose repository cannot be
// reached. It must start and serve checks all the same; the sync only fails
// and backs off.
func TestEntitySyncUnreachable(t *testing.T) {
	// Nothing listens on port 1.
	unreachable := repository.NewDocumentsProtobufClient(
		"http://127.0.0.1:1", http.DefaultClient)

	stack := integration.NewStack(t, integration.WithRepository(unreachable))

	_, err := stack.Check.Text(t.Context(), &spellapi.TextRequest{
		Language: "sv-se",
		Text:     []string{"hej"},
	})
	if err != nil {
		t.Fatalf("check text: %v", err)
	}

	if syncStarted(t, stack) {
		t.Error("the sync stored a position without a repository")
	}
}

// TestEntitySyncOff checks that without a repository the sync never runs: it
// takes no job lock, while the eventlog pruner beside it does.
func TestEntitySyncOff(t *testing.T) {
	stack := integration.NewStack(t)

	locked := func(name string) bool {
		var n int

		err := stack.Pool.QueryRow(t.Context(),
			`SELECT count(*) FROM job_lock WHERE name = $1`, name,
		).Scan(&n)
		if err != nil {
			t.Fatalf("read job locks: %v", err)
		}

		return n > 0
	}

	integration.WaitFor(t, "the eventlog pruner's lock", func() bool {
		return locked("eventlog-prune")
	})

	if locked(internal.EntitySyncLock) {
		t.Error("the entity sync took its job lock without a repository")
	}
}
