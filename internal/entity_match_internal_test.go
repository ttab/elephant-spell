package internal

import (
	"bytes"
	"fmt"
	"log/slog"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/postgres"
)

// entityCheck returns a Swedish spellchecker that recognises the entities in
// a new index, and the index.
func entityCheck(t *testing.T, entities ...Entity) (*Spellcheck, *EntityIndex) {
	t.Helper()

	x := NewEntityIndex(slog.New(slog.DiscardHandler))

	for _, e := range entities {
		x.Set(e)
	}

	return newCasingCheck(t, WithEntityIndex(x)), x
}

// testEntity returns an entity with a fixed uuid derived from n, so that the
// uuid ordering of a test is predictable.
func testEntity(n int, language, title, description string, names ...string) Entity {
	return Entity{
		UUID:        uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", n)),
		Type:        "core/person",
		Language:    language,
		Title:       title,
		Description: description,
		Names:       append([]string{title}, names...),
	}
}

// check runs a check that asks for suggestions.
func check(
	t *testing.T, c *Spellcheck, text string, customOnly bool,
	accepted *AcceptedPhrases,
) *spell.Misspelled {
	t.Helper()

	res, err := c.Check(t.Context(), text, true, customOnly, accepted)
	if err != nil {
		t.Fatalf("check %q: %v", text, err)
	}

	return res
}

// findEntry returns the reported entry with exactly this text, or nil.
func findEntry(res *spell.Misspelled, text string) *spell.MisspelledEntry {
	for _, e := range res.Entries {
		if e.Text == text {
			return e
		}
	}

	return nil
}

// entityTexts returns the texts reported at LEVEL_ENTITY.
func entityTexts(res *spell.Misspelled) []string {
	var out []string

	for _, e := range res.Entries {
		if e.Level == spell.CorrectionLevel_LEVEL_ENTITY {
			out = append(out, e.Text)
		}
	}

	return out
}

// candidateUUIDs returns the uuids of an entry's suggestions, in order.
func candidateUUIDs(e *spell.MisspelledEntry) []string {
	var out []string

	for _, s := range e.Suggestions {
		out = append(out, s.Uuid)
	}

	return out
}

func uuidOf(n int) string {
	return fmt.Sprintf("00000000-0000-0000-0000-%012d", n)
}

// TestCheckEntityCasing pins that an entity name is only recognised in its
// stored casing: the person "Sten" is not the stone "sten", the village "By"
// is not the word "by", and the organisation "Bra" is not the word "bra".
// The price is sentence-initial position, where the ordinary word is
// capitalised and recognised, and the lowercased name, which is not.
func TestCheckEntityCasing(t *testing.T) {
	c, _ := entityCheck(t,
		testEntity(1, "sv-se", "Sten", "programledare"),
		testEntity(2, "sv-se", "By", "by i Avesta kommun"),
		testEntity(3, "sv-se", "Bra", "flygbolag"),
		testEntity(4, "sv-se", "Zlatan Ibrahimović", "fotbollsspelare"),
	)

	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{"lower-case stone", "Hon kastade en sten i sjön.", nil},
		{"person", "Hon ringde Sten i går.", []string{"Sten"}},
		{"lower-case village word", "Han bor i en liten by.", nil},
		{"village", "Han bor i By utanför Avesta.", []string{"By"}},
		{"lower-case good", "Det gick bra för henne.", nil},
		{"organisation", "Hon flög med Bra till Umeå.", []string{"Bra"}},
		{"all capitals", "STEN OCH BY", nil},
		// The accepted trade: a capitalised ordinary word at the start
		// of a sentence is recognised.
		{"sentence-initial stone", "Sten är tyngre än trä.", []string{"Sten"}},
		{"sentence-initial good", "Bra jobbat! Sten kom.", []string{"Bra", "Sten"}},
		// And a miscased name is not recognised.
		{"miscased name", "Vi såg zlatan ibrahimović spela.", nil},
		{"name", "Vi såg Zlatan Ibrahimović spela.", []string{"Zlatan Ibrahimović"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := entityTexts(check(t, c, tc.input, true, nil))
			if !slices.Equal(got, tc.want) {
				t.Errorf("entities in %q = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

// TestCheckEntityCandidates covers what a recognised name carries: one
// suggestion per candidate with the title, description, uuid and raw type,
// the own language first with others only as a fallback, ordered by title
// and then uuid without promoting described candidates, and at most ten.
func TestCheckEntityCandidates(t *testing.T) {
	entities := []Entity{
		testEntity(3, "sv-se", "Anna Andersson", "regionråd (S), Region Skåne"),
		testEntity(1, "sv-se", "Anna Andersson", ""),
		testEntity(2, "nb-no", "Anna Andersson", "norsk skiskytter"),
		testEntity(4, "en-gb", "Marjorie Taylor Greene", "US politician"),
		testEntity(5, "nb-no", "Kari Nordmann", "b"),
		testEntity(6, "da-dk", "Kari Nordmann", "a"),
		// Matched by an alias, suggested by its title.
		testEntity(7, "sv-se", "Zlatan Ibrahimović", "fotbollsspelare", "Zlatan"),
	}

	// Two entities known by one alias, whose uuid order is the opposite
	// of their title order.
	entities = append(entities,
		testEntity(21, "sv-se", "Karl Berg", "", "Kalle"),
		testEntity(22, "sv-se", "Anders Kalle", "", "Kalle"),
	)

	place := testEntity(8, "sv-se", "Stockholm", "huvudstad")
	place.Type = "core/place"
	entities = append(entities, place)

	// Twelve entities share a name; the candidates stop at ten.
	for i := range 12 {
		entities = append(entities, testEntity(100+i, "sv-se", "Erik Svensson",
			fmt.Sprintf("Erik nummer %d", i)))
	}

	c, _ := entityCheck(t, entities...)

	t.Run("own language only", func(t *testing.T) {
		e := findEntry(check(t, c, "Det sa Anna Andersson.", true, nil),
			"Anna Andersson")
		if e == nil {
			t.Fatal("Anna Andersson not reported")
		}

		// Same title, so uuid order; the undescribed candidate is not
		// put last.
		want := []string{uuidOf(1), uuidOf(3)}
		if got := candidateUUIDs(e); !slices.Equal(got, want) {
			t.Errorf("candidates = %v, want %v", got, want)
		}
	})

	t.Run("ordered by title", func(t *testing.T) {
		e := findEntry(check(t, c, "Det sa Kalle.", true, nil), "Kalle")
		if e == nil {
			t.Fatal("Kalle not reported")
		}

		want := []string{uuidOf(22), uuidOf(21)}
		if got := candidateUUIDs(e); !slices.Equal(got, want) {
			t.Errorf("candidates = %v, want %v", got, want)
		}
	})

	t.Run("fallback to every language", func(t *testing.T) {
		res := check(t, c, "Det sa Marjorie Taylor Greene och Kari Nordmann.",
			true, nil)

		e := findEntry(res, "Marjorie Taylor Greene")
		if e == nil {
			t.Fatal("Marjorie Taylor Greene not reported")
		}

		if got := candidateUUIDs(e); !slices.Equal(got, []string{uuidOf(4)}) {
			t.Errorf("candidates = %v", got)
		}

		e = findEntry(res, "Kari Nordmann")
		if e == nil {
			t.Fatal("Kari Nordmann not reported")
		}

		want := []string{uuidOf(5), uuidOf(6)}
		if got := candidateUUIDs(e); !slices.Equal(got, want) {
			t.Errorf("fallback candidates = %v, want %v", got, want)
		}
	})

	t.Run("fields", func(t *testing.T) {
		e := findEntry(check(t, c, "Hon bor i Stockholm.", true, nil),
			"Stockholm")
		if e == nil {
			t.Fatal("Stockholm not reported")
		}

		if e.Level != spell.CorrectionLevel_LEVEL_ENTITY {
			t.Errorf("level = %v", e.Level)
		}

		if len(e.Suggestions) != 1 {
			t.Fatalf("suggestions = %v", e.Suggestions)
		}

		s := e.Suggestions[0]
		if s.Text != "Stockholm" || s.Description != "huvudstad" ||
			s.Uuid != uuidOf(8) || s.Type != "core/place" {
			t.Errorf("suggestion = %+v", s)
		}
	})

	t.Run("alias suggests the title", func(t *testing.T) {
		e := findEntry(check(t, c, "Mål av Zlatan igen.", true, nil), "Zlatan")
		if e == nil {
			t.Fatal("Zlatan not reported")
		}

		if len(e.Suggestions) != 1 || e.Suggestions[0].Text != "Zlatan Ibrahimović" {
			t.Errorf("suggestions = %v", e.Suggestions)
		}
	})

	t.Run("capped at ten", func(t *testing.T) {
		e := findEntry(check(t, c, "Det sa Erik Svensson.", true, nil),
			"Erik Svensson")
		if e == nil {
			t.Fatal("Erik Svensson not reported")
		}

		var want []string
		for i := range MaxEntityCandidates {
			want = append(want, uuidOf(100+i))
		}

		if got := candidateUUIDs(e); !slices.Equal(got, want) {
			t.Errorf("candidates = %v, want %v", got, want)
		}
	})

	t.Run("without suggestions", func(t *testing.T) {
		res, err := c.Check(t.Context(), "Hon bor i Stockholm.", false, true, nil)
		if err != nil {
			t.Fatalf("check: %v", err)
		}

		e := findEntry(res, "Stockholm")
		if e == nil || len(e.Suggestions) != 1 {
			t.Errorf("entity without its candidate: %v", e)
		}
	})
}

// TestCheckEntityRecognition covers recognition: a name is reported whether
// or not hunspell knows it, an unknown name stops arriving as one error per
// word, and custom_only keeps entities.
func TestCheckEntityRecognition(t *testing.T) {
	plain := newCasingCheck(t)

	c, _ := entityCheck(t,
		testEntity(1, "sv-se", "Zlorp Blargson", "påhittad"),
		testEntity(2, "sv-se", "Stockholm", "huvudstad"),
	)

	const text = "Zlorp Blargson flyttade till Stockholm."

	before := entryTexts(check(t, plain, text, false, nil))
	if !slices.Contains(before, "Zlorp") || slices.Contains(before, "Stockholm") {
		t.Fatalf("precondition: hunspell reports %v", before)
	}

	res := check(t, c, text, false, nil)

	for _, e := range res.Entries {
		if e.Level == spell.CorrectionLevel_LEVEL_ERROR {
			t.Errorf("hunspell still reports %q", e.Text)
		}
	}

	want := []string{"Zlorp Blargson", "Stockholm"}
	if got := entityTexts(res); !slices.Equal(got, want) {
		t.Errorf("entities = %v, want %v", got, want)
	}

	if got := entityTexts(check(t, c, text, true, nil)); !slices.Equal(got, want) {
		t.Errorf("custom-only entities = %v, want %v", got, want)
	}
}

// TestCheckEntityResolution covers entities in longest-match resolution: a
// name suppresses shorter corrections and shorter names inside it, and a
// longer accepted phrase or an accepted name suppresses it.
func TestCheckEntityResolution(t *testing.T) {
	c, _ := entityCheck(t,
		testEntity(1, "sv-se", "Mexico City", "huvudstad"),
		testEntity(2, "sv-se", "Anna Andersson", "längdskidåkare"),
		testEntity(3, "sv-se", "Anna", "kunglighet"),
		testEntity(4, "sv-se", "Sten", "programledare"),
	)

	err := c.AddRule(RuleDef{
		ID:          1,
		Name:        "mexico",
		Pattern:     "Mexico",
		Replacement: "Mexiko",
		Level:       postgres.EntryLevelError,
		Status:      "accepted",
	})
	if err != nil {
		t.Fatalf("add rule: %v", err)
	}

	t.Run("rule outside the name", func(t *testing.T) {
		got := entryTexts(check(t, c, "Hon flög till Mexico.", true, nil))
		if !slices.Equal(got, []string{"Mexico"}) {
			t.Errorf("reported %v", got)
		}
	})

	t.Run("name suppresses the rule", func(t *testing.T) {
		res := check(t, c, "Hon flög till Mexico City.", true, nil)

		if got := entryTexts(res); !slices.Equal(got, []string{"Mexico City"}) {
			t.Errorf("reported %v", got)
		}

		if e := findEntry(res, "Mexico City"); e.Level != spell.CorrectionLevel_LEVEL_ENTITY {
			t.Errorf("level = %v", e.Level)
		}
	})

	t.Run("longer name suppresses shorter name", func(t *testing.T) {
		res := check(t, c, "Det sa Anna Andersson, inte Anna.", true, nil)

		want := []string{"Anna Andersson", "Anna"}
		if got := entryTexts(res); !slices.Equal(got, want) {
			t.Fatalf("reported %v, want %v", got, want)
		}

		// "Anna" is reported for its own occurrence only.
		anna := findEntry(res, "Anna")
		if len(anna.Spans) != 1 || anna.Spans[0].Start != 28 {
			t.Errorf("Anna spans = %v", anna.Spans)
		}
	})

	t.Run("accepted name", func(t *testing.T) {
		res := check(t, c, "Det sa Anna Andersson och Sten.", true,
			mustAccepted(t, "anna andersson", "STEN"))

		if got := entryTexts(res); len(got) != 0 {
			t.Errorf("accepted names reported: %v", got)
		}
	})

	t.Run("longer accepted phrase", func(t *testing.T) {
		res := check(t, c, "Hon heter Sten Sture.", true,
			mustAccepted(t, "Sten Sture"))

		if got := entryTexts(res); len(got) != 0 {
			t.Errorf("name inside an accepted phrase reported: %v", got)
		}
	})
}

// TestCheckEntityMerge covers an entity and another correction on the same
// text: one entry carries both, the correction's suggestions first, at
// LEVEL_ERROR if either is an error and at LEVEL_ENTITY over a suggestion.
func TestCheckEntityMerge(t *testing.T) {
	c, _ := entityCheck(t,
		testEntity(1, "sv-se", "Kina", "land"),
		testEntity(2, "sv-se", "Bryssel", "huvudstad"),
		testEntity(3, "sv-se", "Mexico", "land"),
		testEntity(4, "sv-se", "Mexico City", "huvudstad"),
	)

	c.AddPhrase(Phrase{
		Text:           "Folkrepubliken Kina",
		CommonMistakes: []string{"Kina"},
		Level:          postgres.EntryLevelSuggestion,
		Status:         "pending",
	})
	c.AddPhrase(Phrase{
		Text:           "Bryssels",
		CommonMistakes: []string{"Bryssel"},
		Level:          postgres.EntryLevelError,
		Status:         "accepted",
	})

	// A case-sensitive entry registers its lowered variants as mistakes;
	// an entity never does.
	c.AddPhrase(Phrase{
		Text:          "Mexico City",
		CaseSensitive: true,
		Level:         postgres.EntryLevelError,
		Status:        "accepted",
	})

	err := c.AddRule(RuleDef{
		ID:          1,
		Name:        "mexico",
		Pattern:     "Mexico",
		Replacement: "Mexiko",
		Level:       postgres.EntryLevelError,
		Status:      "accepted",
	})
	if err != nil {
		t.Fatalf("add rule: %v", err)
	}

	cases := []struct {
		name   string
		input  string
		text   string
		level  spell.CorrectionLevel
		status string
		// suggestions as text/uuid pairs.
		suggestions []string
	}{
		{
			name: "entity wins over a suggestion", input: "Resan gick till Kina.",
			text: "Kina", level: spell.CorrectionLevel_LEVEL_ENTITY,
			status:      "pending",
			suggestions: []string{"Folkrepubliken Kina/", "Kina/" + uuidOf(1)},
		},
		{
			name: "entity loses to an error", input: "Mötet var i Bryssel.",
			text: "Bryssel", level: spell.CorrectionLevel_LEVEL_ERROR,
			status:      "accepted",
			suggestions: []string{"Bryssels/", "Bryssel/" + uuidOf(2)},
		},
		{
			name: "entity loses to an error rule", input: "Resan gick till Mexico.",
			text: "Mexico", level: spell.CorrectionLevel_LEVEL_ERROR,
			status:      "accepted",
			suggestions: []string{"Mexico/" + uuidOf(3), "Mexiko/"},
		},
		{
			name: "valid entry stays silent", input: "Resan gick till Mexico City.",
			text: "Mexico City", level: spell.CorrectionLevel_LEVEL_ENTITY,
			suggestions: []string{"Mexico City/" + uuidOf(4)},
		},
		{
			name:  "lowered name is the entry's casing correction",
			input: "Resan gick till mexico city.",
			text:  "mexico city", level: spell.CorrectionLevel_LEVEL_ERROR,
			status:      "accepted",
			suggestions: []string{"Mexico City/"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := check(t, c, tc.input, true, nil)

			if len(res.Entries) != 1 {
				t.Fatalf("reported %v, want one entry", entryTexts(res))
			}

			e := res.Entries[0]

			if e.Text != tc.text || e.Level != tc.level || e.Status != tc.status {
				t.Errorf("entry = %q %v %q, want %q %v %q",
					e.Text, e.Level, e.Status, tc.text, tc.level, tc.status)
			}

			if len(e.Spans) != 1 {
				t.Errorf("spans = %v, want one", e.Spans)
			}

			var got []string
			for _, s := range e.Suggestions {
				got = append(got, s.Text+"/"+s.Uuid)
			}

			if !slices.Equal(got, tc.suggestions) {
				t.Errorf("suggestions = %v, want %v", got, tc.suggestions)
			}
		})
	}
}

// TestCheckEntityIndexChanges checks that a check sees the index as it is
// when the check runs.
func TestCheckEntityIndexChanges(t *testing.T) {
	c, x := entityCheck(t)

	const text = "Vi ringde Sten."

	if got := entityTexts(check(t, c, text, true, nil)); len(got) != 0 {
		t.Fatalf("precondition: %v", got)
	}

	sten := testEntity(1, "sv-se", "Sten", "programledare")
	x.Set(sten)

	if got := entityTexts(check(t, c, text, true, nil)); !slices.Equal(got, []string{"Sten"}) {
		t.Errorf("after set: %v", got)
	}

	x.Remove(sten.UUID)

	if got := entityTexts(check(t, c, text, true, nil)); len(got) != 0 {
		t.Errorf("after remove: %v", got)
	}
}

// TestCheckUnknownLevel checks that a stored level Check does not know is
// logged and reported as an error, not silently as LEVEL_UNSPECIFIED.
func TestCheckUnknownLevel(t *testing.T) {
	var logs bytes.Buffer

	c := newCasingCheck(t, WithSpellcheckLogger(
		slog.New(slog.NewTextHandler(&logs, nil))))

	c.AddPhrase(Phrase{
		Text:           "emellan",
		CommonMistakes: []string{"emmellan"},
		Level:          postgres.EntryLevel("bogus"),
	})

	err := c.AddRule(RuleDef{
		ID:          1,
		Name:        "dash",
		Pattern:     "{digit}-{digit}",
		Replacement: "{1}–{2}",
		Level:       postgres.EntryLevel("bogus"),
	})
	if err != nil {
		t.Fatalf("add rule: %v", err)
	}

	res := check(t, c, "Det var emmellan 3-5 procent.", true, nil)

	if len(res.Entries) != 2 {
		t.Fatalf("reported %v", entryTexts(res))
	}

	for _, e := range res.Entries {
		if e.Level != spell.CorrectionLevel_LEVEL_ERROR {
			t.Errorf("%q reported at %v", e.Text, e.Level)
		}
	}

	if n := bytes.Count(logs.Bytes(), []byte("unknown level")); n != 2 {
		t.Errorf("logged %d unknown levels, want 2:\n%s", n, logs.String())
	}
}
