package internal

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// lookupUUIDs returns the uuids of the entities known by name, sorted.
func lookupUUIDs(x *EntityIndex, name string) []uuid.UUID {
	var ids []uuid.UUID

	for _, e := range x.Lookup(name) {
		ids = append(ids, e.UUID)
	}

	slices.SortFunc(ids, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})

	return ids
}

func wantLookup(t *testing.T, x *EntityIndex, name string, want ...uuid.UUID) {
	t.Helper()

	slices.SortFunc(want, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})

	got := lookupUUIDs(x, name)
	if !slices.Equal(got, want) {
		t.Errorf("Lookup(%q) = %v, want %v", name, got, want)
	}
}

// TestEntityIndex covers the shared entity index: exact-cased names, names
// shared by several entities, replacing and removing an entity, multi-byte
// names, and names too long for the phrase window.
func TestEntityIndex(t *testing.T) {
	var logs bytes.Buffer

	x := NewEntityIndex(slog.New(slog.NewTextHandler(&logs, nil)))

	sten := uuid.New()
	anna1 := uuid.New()
	anna2 := uuid.New()
	zlatan := uuid.New()
	kth := uuid.New()

	x.Set(Entity{UUID: sten, Language: "sv-se", Title: "Sten"})
	x.Set(Entity{
		UUID: anna1, Language: "sv-se", Title: "Anna Andersson",
		Names: []string{"Anna Andersson", " Anna A. ", ""},
	})
	x.Set(Entity{UUID: anna2, Language: "nb-no", Title: "Anna Andersson"})
	x.Set(Entity{
		UUID: zlatan, Language: "sv-se", Title: "Zlatan Ibrahimović",
		Names: []string{"Ibrahimović"},
	})
	x.Set(Entity{
		UUID: kth, Language: "sv-se",
		Title: "Kungliga Tekniska högskolan i Stockholm Sverige",
		Names: []string{"KTH"},
	})

	t.Run("exact casing", func(t *testing.T) {
		wantLookup(t, x, "Sten", sten)
		wantLookup(t, x, "sten")
		wantLookup(t, x, "STEN")
	})

	t.Run("shared and trimmed names", func(t *testing.T) {
		wantLookup(t, x, "Anna Andersson", anna1, anna2)
		wantLookup(t, x, "Anna A.", anna1)
	})

	t.Run("names over the window", func(t *testing.T) {
		wantLookup(t, x, "KTH", kth)
		wantLookup(t, x,
			"Kungliga Tekniska högskolan i Stockholm Sverige")

		if !strings.Contains(logs.String(),
			"Kungliga Tekniska högskolan i Stockholm Sverige") {
			t.Errorf("no log line for the long name in:\n%s", logs.String())
		}

		loaded, tooLong := x.Counts()
		if loaded["sv-se"] != 4 || loaded["nb-no"] != 1 {
			t.Errorf("loaded = %v, want sv-se 4 and nb-no 1", loaded)
		}

		if tooLong["sv-se"] != 1 || len(tooLong) != 1 {
			t.Errorf("too long = %v, want sv-se 1", tooLong)
		}
	})

	t.Run("replace takes out the old names", func(t *testing.T) {
		x.Set(Entity{
			UUID: zlatan, Language: "sv-se", Title: "Zlatan",
			Description: "fotbollsspelare",
		})

		wantLookup(t, x, "Zlatan Ibrahimović")
		wantLookup(t, x, "Ibrahimović")
		wantLookup(t, x, "Zlatan", zlatan)

		e, ok := x.Get(zlatan)
		if !ok || e.Description != "fotbollsspelare" {
			t.Errorf("Get = %+v, %v, want the new version", e, ok)
		}
	})

	t.Run("remove", func(t *testing.T) {
		before := x.Lookup("Anna Andersson")

		if !x.Remove(anna2) {
			t.Fatal("Remove reported no entity")
		}

		if x.Remove(anna2) {
			t.Error("a second Remove reported an entity")
		}

		wantLookup(t, x, "Anna Andersson", anna1)

		// A reader still holding the old slice is not affected.
		if len(before) != 2 {
			t.Errorf("an earlier lookup changed to %d entities", len(before))
		}

		x.Remove(zlatan)
		wantLookup(t, x, "Zlatan")

		loaded, _ := x.Counts()
		if _, ok := loaded["nb-no"]; ok {
			t.Errorf("an emptied language is still counted: %v", loaded)
		}
	})
}

// TestEntityIndexReplaceLanguage checks that a reload replaces exactly one
// language's entities, moves an entity whose language changed, and leaves
// the other languages alone.
func TestEntityIndexReplaceLanguage(t *testing.T) {
	x := NewEntityIndex(slog.New(slog.DiscardHandler))

	kept := uuid.New()
	dropped := uuid.New()
	other := uuid.New()
	moved := uuid.New()
	added := uuid.New()

	x.Set(Entity{UUID: kept, Language: "sv-se", Title: "Åsa Öberg"})
	x.Set(Entity{UUID: dropped, Language: "sv-se", Title: "Sten"})
	x.Set(Entity{UUID: other, Language: "en-gb", Title: "Sten"})
	x.Set(Entity{UUID: moved, Language: "en-gb", Title: "Mexico City"})

	before := x.Lookup("Sten")

	x.ReplaceLanguage("sv-se", []Entity{
		{UUID: kept, Language: "sv-se", Title: "Åsa Öberg-Lind"},
		{UUID: moved, Language: "sv-se", Title: "Mexico City"},
		{UUID: added, Language: "sv-se", Title: "Bra"},
	})

	wantLookup(t, x, "Åsa Öberg")
	wantLookup(t, x, "Åsa Öberg-Lind", kept)
	wantLookup(t, x, "Sten", other)
	wantLookup(t, x, "Mexico City", moved)
	wantLookup(t, x, "Bra", added)

	if e, ok := x.Get(moved); !ok || e.Language != "sv-se" {
		t.Errorf("Get(moved) = %+v, %v, want it in sv-se", e, ok)
	}

	if len(before) != 2 {
		t.Errorf("a lookup made before the reload changed to %d entities",
			len(before))
	}

	loaded, _ := x.Counts()
	if loaded["sv-se"] != 3 || loaded["en-gb"] != 1 {
		t.Errorf("loaded = %v, want sv-se 3 and en-gb 1", loaded)
	}

	// Emptying a language through a reload.
	x.ReplaceLanguage("sv-se", nil)

	wantLookup(t, x, "Bra")
	wantLookup(t, x, "Sten", other)

	loaded, _ = x.Counts()
	if _, ok := loaded["sv-se"]; ok || loaded["en-gb"] != 1 {
		t.Errorf("loaded = %v, want only en-gb 1", loaded)
	}

	// The index keeps working after the swap.
	x.Set(Entity{UUID: added, Language: "sv-se", Title: "Bra"})
	wantLookup(t, x, "Bra", added)
}
