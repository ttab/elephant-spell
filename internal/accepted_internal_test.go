package internal

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
)

// TestNewAcceptedPhrases covers how a request's accepted list becomes a set:
// case-folded and trimmed, blank phrases dropped, phrases longer than the
// phrase window ignored and counted, and the count and byte limits refused.
func TestNewAcceptedPhrases(t *testing.T) {
	fiveWords := "ett två tre fyra fem"
	sixWords := "ett två tre fyra fem sex"

	accepted, ignored, err := NewAcceptedPhrases([]string{
		"  Mexico City ", "", "   ", "ANNA", fiveWords, sixWords,
	})
	if err != nil {
		t.Fatalf("build accepted phrases: %v", err)
	}

	if ignored != 1 {
		t.Errorf("ignored = %d, want 1 (the six-word phrase)", ignored)
	}

	for text, want := range map[string]bool{
		"Mexico City":                  true,
		"mexico city":                  true,
		"anna":                         true,
		"Anna":                         true,
		"Ett två tre fyra fem":         true,
		sixWords:                       false,
		"Mexico":                       false,
		" Mexico City ":                false,
		strings.ToUpper("mexico city"): true,
	} {
		if got := accepted.Contains(text); got != want {
			t.Errorf("Contains(%q) = %v, want %v", text, got, want)
		}
	}

	none, ignored, err := NewAcceptedPhrases([]string{" ", sixWords})
	if err != nil {
		t.Fatalf("build accepted phrases: %v", err)
	}

	if none != nil || ignored != 1 {
		t.Errorf("got %v, %d ignored; want nil, 1 ignored", none, ignored)
	}

	var limitErr *AcceptedLimitError

	_, _, err = NewAcceptedPhrases(make([]string, MaxAcceptedPhrases+1))
	if !errors.As(err, &limitErr) {
		t.Errorf("too many phrases: got %v, want an AcceptedLimitError", err)
	}

	_, _, err = NewAcceptedPhrases(
		[]string{strings.Repeat("a", MaxAcceptedPhraseBytes+1)})
	if !errors.As(err, &limitErr) {
		t.Errorf("long phrase: got %v, want an AcceptedLimitError", err)
	}

	_, _, err = NewAcceptedPhrases(slices.Repeat(
		[]string{strings.Repeat("a", MaxAcceptedPhraseBytes)},
		MaxAcceptedPhrases))
	if err != nil {
		t.Errorf("phrases at the limits: %v", err)
	}
}

func mustAccepted(t *testing.T, phrases ...string) *AcceptedPhrases {
	t.Helper()

	a, _, err := NewAcceptedPhrases(phrases)
	if err != nil {
		t.Fatalf("build accepted phrases: %v", err)
	}

	return a
}

func entryTexts(res *spell.Misspelled) []string {
	var out []string

	for _, e := range res.Entries {
		out = append(out, e.Text)
	}

	return out
}

// TestCheckAccepted covers the three points where Check honours the accepted
// phrases: as a known-good span in the longest-match resolution, as a
// suppression when corrections are reported, and as a mask over the hunspell
// pass.
func TestCheckAccepted(t *testing.T) {
	check := newCasingCheck(t)

	err := check.AddRule(RuleDef{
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

	check.AddPhrase(Phrase{
		Text:           "and",
		CommonMistakes: []string{"anka"},
		Status:         "accepted",
		Level:          postgres.EntryLevelError,
	})

	cases := []struct {
		name       string
		input      string
		accepted   []string
		customOnly bool
		// flagged must be reported without accepted and not with it.
		flagged []string
		// still must be reported in both cases.
		still []string
	}{
		{
			// The rule matches "Mexico", which is not itself accepted,
			// so only the longer known-good span can stop it.
			name:       "known-good span suppresses a shorter rule match",
			input:      "Vi for till Mexico City i fjol.",
			accepted:   []string{"mexico city"},
			customOnly: true,
			flagged:    []string{"Mexico"},
		},
		{
			name:       "known-good span suppresses a shorter entry match",
			input:      "Han heter Kalle Anka.",
			accepted:   []string{"KALLE ANKA"},
			customOnly: true,
			flagged:    []string{"Anka"},
		},
		{
			// An accepted span only suppresses strictly shorter
			// matches, so a rule on exactly the accepted text is
			// stopped when it is reported.
			name:       "a correction of accepted text is not reported",
			input:      "Mexico är fint.",
			accepted:   []string{"MEXICO"},
			customOnly: true,
			flagged:    []string{"Mexico"},
		},
		{
			name:       "an accepted phrase hides its words from hunspell",
			input:      "Vi träffade Zlorp Blargson och Qwyrt.",
			accepted:   []string{"zlorp blargson"},
			customOnly: false,
			flagged:    []string{"Zlorp", "Blargson"},
			still:      []string{"Qwyrt"},
		},
		{
			name:       "a five-word phrase is matched as a unit",
			input:      "Zlorp Blargson Qwyrt Vlimp Draxx.",
			accepted:   []string{"zlorp blargson qwyrt vlimp draxx"},
			customOnly: false,
			flagged:    []string{"Zlorp", "Blargson", "Qwyrt", "Vlimp", "Draxx"},
		},
		{
			// A six-word phrase is longer than the phrase window, so
			// it is ignored and its words are checked as usual.
			name:       "a six-word phrase is ignored",
			input:      "Zlorp Blargson Qwyrt Vlimp Draxx Fnorb.",
			accepted:   []string{"zlorp blargson qwyrt vlimp draxx fnorb"},
			customOnly: false,
			still: []string{
				"Zlorp", "Blargson", "Qwyrt", "Vlimp", "Draxx", "Fnorb",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			without, err := check.Check(t.Context(), tc.input, true,
				tc.customOnly, nil)
			if err != nil {
				t.Fatalf("check without accepted: %v", err)
			}

			with, err := check.Check(t.Context(), tc.input, true,
				tc.customOnly, mustAccepted(t, tc.accepted...))
			if err != nil {
				t.Fatalf("check with accepted: %v", err)
			}

			before, after := entryTexts(without), entryTexts(with)

			for _, text := range tc.flagged {
				if !slices.Contains(before, text) {
					t.Errorf("precondition: %q not reported without"+
						" accepted, got %v", text, before)
				}

				if slices.Contains(after, text) {
					t.Errorf("%q reported although accepted, got %v",
						text, after)
				}
			}

			for _, text := range tc.still {
				if !slices.Contains(before, text) ||
					!slices.Contains(after, text) {
					t.Errorf("%q should be reported in both checks,"+
						" got %v and %v", text, before, after)
				}
			}
		})
	}
}

// TestTextAccepted covers the accepted list on the Text RPC: it applies to
// every text in the request, a list over the limits is refused, and phrases
// too long to match are ignored and counted.
func TestTextAccepted(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()
	languages := map[string]*Spellcheck{"sv-se": newCasingCheck(t)}

	metrics, err := NewMetrics(reg, languages,
		NewEntityIndex(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatalf("register metrics: %v", err)
	}

	app := &Application{languages: languages, metrics: metrics}

	ctx := elephantine.SetAuthInfo(t.Context(), &elephantine.AuthInfo{})

	res, err := app.Text(ctx, &spell.TextRequest{
		Language: "sv-se",
		Text: []string{
			"Vi träffade Zlorp.",
			"Sedan kom zlorp och Qwyrt.",
		},
		Accepted: []string{
			"Zlorp",
			"ett två tre fyra fem sex",
			"sju åtta nio tio elva tolv",
		},
	})
	if err != nil {
		t.Fatalf("text: %v", err)
	}

	for i, m := range res.Misspelled {
		texts := entryTexts(m)

		if slices.ContainsFunc(texts, func(s string) bool {
			return strings.EqualFold(s, "zlorp")
		}) {
			t.Errorf("text %d reports the accepted word: %v", i+1, texts)
		}
	}

	if texts := entryTexts(res.Misspelled[1]); !slices.Contains(texts, "Qwyrt") {
		t.Errorf("text 2 should still report Qwyrt, got %v", texts)
	}

	got, ok := gatheredValue(t, reg, "spell_accepted_ignored_total", "sv-se")
	if !ok || got != 2 {
		t.Errorf("spell_accepted_ignored_total = %v (gathered %v), want 2",
			got, ok)
	}

	_, err = app.Text(ctx, &spell.TextRequest{
		Language: "sv-se",
		Text:     []string{"Hej."},
		Accepted: make([]string, MaxAcceptedPhrases+1),
	})

	var cErr *connect.Error
	if !errors.As(err, &cErr) || cErr.Code() != connect.CodeInvalidArgument {
		t.Errorf("too many accepted phrases: got %v, want invalid argument",
			err)
	}
}
