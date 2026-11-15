package internal

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ttab/elephant-spell/postgres"
)

// benchArticle is a news article of about 5 KB with a handful of common
// mistakes, a guarded mistake, number ranges for the dash rule and words that
// hunspell has to look at.
var benchArticle = strings.Repeat(
	"Regeringen presenterade på tisdagen sin budget för nästa år. "+
		"Finansministern sa tex att 12-15 miljarder kronor ska gå till "+
		"sjukvården, och att Mexico City inte är en förebild. "+
		"Oppositionen kallade förslaget för en ren valfläsk-budget och "+
		"menade att kommunerna får för lite pengar, emmellan 3-5 procent. "+
		"I Göteborg och Malmö väntar man sig nedskärningar redan i vår, "+
		"enligt en rapport från Sveriges kommuner och regioner. "+
		"Statsministern försvarade budgeten i riksdagen under eftermiddagen "+
		"och sa att den är ansvarsfull i ett svårt ekonomiskt läge. ",
	8)

// benchSpellcheck returns a checker loaded with entries, guarded entries and
// rules of the kind a real dictionary holds.
func benchSpellcheck(b *testing.B, opts ...SpellcheckOption) *Spellcheck {
	b.Helper()

	c := newCasingCheck(b, opts...)

	for i := range 500 {
		c.AddPhrase(Phrase{
			Text:           fmt.Sprintf("Ordet%d", i),
			CommonMistakes: []string{fmt.Sprintf("Ordett%d", i)},
			Level:          postgres.EntryLevelError,
		})
	}

	c.AddPhrase(Phrase{
		Text:           "till exempel",
		CommonMistakes: []string{"tex"},
		Level:          postgres.EntryLevelSuggestion,
		Guards:         compileGuards(nil, nil, []string{"en"}, nil, false),
	})
	c.AddPhrase(Phrase{
		Text:           "Mexiko",
		CommonMistakes: []string{"Mexico"},
		Level:          postgres.EntryLevelError,
		Guards:         compileGuards(nil, nil, nil, []string{"City"}, false),
	})
	c.AddPhrase(Phrase{
		Text:          "Mexico City",
		Level:         postgres.EntryLevelError,
		CaseSensitive: true,
	})
	c.AddPhrase(Phrase{
		Text:           "emellan",
		CommonMistakes: []string{"emmellan"},
		Level:          postgres.EntryLevelError,
	})

	err := c.AddRule(RuleDef{
		ID:          1,
		Name:        "dash",
		Pattern:     "{digit}-{digit}",
		Replacement: "{1}–{2}",
		Level:       postgres.EntryLevelError,
		Status:      "accepted",
	})
	if err != nil {
		b.Fatalf("add dash rule: %v", err)
	}

	err = c.AddRule(RuleDef{
		ID:          2,
		Name:        "kronor",
		Pattern:     "{digit} miljarder kronor",
		Replacement: "{1} mdr kr",
		Level:       postgres.EntryLevelSuggestion,
		Status:      "accepted",
		NotBefore:   []string{"över"},
	})
	if err != nil {
		b.Fatalf("add kronor rule: %v", err)
	}

	return c
}

// benchEntityCount is the size of the synthetic entity index, around what
// the repository holds.
const benchEntityCount = 50_000

var (
	benchGiven = []string{
		"Anna", "Erik", "Lars", "Karin", "Maria", "Johan", "Eva", "Per",
		"Sofia", "Anders", "Elin", "Mikael", "Sara", "Jonas", "Lena",
		"Magnus", "Ida", "Fredrik", "Emma", "Henrik",
	}
	benchFamily = []string{
		"Andersson", "Johansson", "Karlsson", "Nilsson", "Eriksson",
		"Larsson", "Olsson", "Persson", "Svensson", "Gustafsson",
		"Pettersson", "Jonsson", "Jansson", "Hansson", "Bengtsson",
	}
)

// benchEntities returns an index of benchEntityCount synthetic entities:
// mostly persons whose names are a given name, a family name and a
// numbered family name, so that the common names are shared by many
// entities, plus places and organisations named in benchArticle.
func benchEntities(tb testing.TB) *EntityIndex {
	tb.Helper()

	x := NewEntityIndex(slog.New(slog.DiscardHandler))

	named := []struct{ typ, title, description string }{
		{"core/place", "Göteborg", "stad i Västra Götalands län"},
		{"core/place", "Malmö", "stad i Skåne län"},
		{"core/place", "Mexico City", "huvudstad i Mexiko"},
		{
			"core/organisation", "Sveriges kommuner och regioner",
			"arbetsgivar- och intresseorganisation för kommuner och regioner",
		},
	}

	languages := []string{"sv-se", "sv-se", "sv-se", "en-gb", "nb-no"}

	var entities []Entity

	for i, n := range named {
		entities = append(entities, Entity{
			UUID:        uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "named-%d", i)),
			Type:        n.typ,
			Language:    "sv-se",
			Title:       n.title,
			Description: n.description,
			Names:       []string{n.title},
		})
	}

	for i := len(entities); i < benchEntityCount; i++ {
		given := benchGiven[i%len(benchGiven)]
		family := benchFamily[(i/len(benchGiven))%len(benchFamily)]

		title := fmt.Sprintf("%s %s", given, family)
		if i%3 != 0 {
			title = fmt.Sprintf("%s %s%d", given, family, i)
		}

		entities = append(entities, Entity{
			UUID:        uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "person-%d", i)),
			Type:        "core/person",
			Language:    languages[i%len(languages)],
			Title:       title,
			Description: fmt.Sprintf("person nummer %d", i),
			Names:       []string{title},
		})
	}

	for _, language := range []string{"sv-se", "en-gb", "nb-no"} {
		var batch []Entity

		for _, e := range entities {
			if e.Language == language {
				batch = append(batch, e)
			}
		}

		x.ReplaceLanguage(language, batch)
	}

	return x
}

// BenchmarkCheck measures Check on an article-sized text, and on the large
// texts that used to take quadratic time: many guarded hits, and many
// matches. Each case runs without entities and against an index of
// benchEntityCount entities, a few of them named in the article.
func BenchmarkCheck(b *testing.B) {
	plain := benchSpellcheck(b)
	withEntities := benchSpellcheck(b, WithEntityIndex(benchEntities(b)))

	cases := []struct {
		name       string
		text       string
		customOnly bool
	}{
		{"article/custom-only", benchArticle, true},
		{"article/full", benchArticle, false},
		{
			"guarded-hits-57KB/custom-only",
			strings.Repeat("Det här är en ganska vanlig mening med tex "+
				"några ord som alla finns. ", 800),
			true,
		},
		{
			"matches-8000/custom-only",
			strings.Repeat("emmellan ö ", 8000),
			true,
		},
	}

	checkers := []struct {
		name string
		c    *Spellcheck
	}{
		{"entities=0", plain},
		{"entities=50k", withEntities},
	}

	for _, tc := range cases {
		for _, ck := range checkers {
			b.Run(tc.name+"/"+ck.name, func(b *testing.B) {
				b.SetBytes(int64(len(tc.text)))
				b.ReportAllocs()

				for b.Loop() {
					_, err := ck.c.Check(b.Context(), tc.text, true,
						tc.customOnly, nil)
					if err != nil {
						b.Fatalf("check: %v", err)
					}
				}
			})
		}
	}
}
