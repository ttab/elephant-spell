package internal

import (
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestMetrics registers the full metric set against a fresh registry and lints
// it.
func TestMetrics(t *testing.T) {
	reg := prometheus.NewPedanticRegistry()

	languages := map[string]*Spellcheck{
		"sv-se": newCasingCheck(t),
	}

	entities := NewEntityIndex(slog.New(slog.DiscardHandler))

	_, err := NewMetrics(reg, languages, entities)
	if err != nil {
		t.Fatalf("register metrics: %v", err)
	}

	problems, err := testutil.GatherAndLint(reg)
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}

	for _, p := range problems {
		t.Errorf("metric %s: %s", p.Metric, p.Text)
	}

	_, err = languages["sv-se"].Check(t.Context(), "en skolla", false, false, nil)
	if err != nil {
		t.Fatalf("check: %v", err)
	}

	entities.Set(Entity{
		UUID: uuid.New(), Language: "sv-se", Title: "Anna Andersson",
	})
	entities.Set(Entity{
		UUID: uuid.New(), Language: "sv-se",
		Title: "Kungliga Tekniska högskolan i Stockholm Sverige", Names: []string{"KTH"},
	})
	entities.Set(Entity{
		UUID: uuid.New(), Language: "de-de", Title: "Olaf Scholz",
	})

	// A single check never waits, so the language keeps its first handle.
	// Entities are counted by language, and a language without a
	// dictionary is reported as other.
	for name, want := range map[string]float64{
		"spell_hunspell_handles":            1,
		"spell_hunspell_handles_in_use":     0,
		"spell_hunspell_handle_waits_total": 0,
		"spell_entities_loaded":             2,
		"spell_entity_names_too_long":       1,
	} {
		wantGathered(t, reg, name, "sv-se", want)
	}

	wantGathered(t, reg, "spell_entities_loaded", languageOther, 1)
	wantGathered(t, reg, "spell_entity_names_too_long", languageOther, 0)
}

// wantGathered checks the value of the series name{language=lang}.
func wantGathered(
	t *testing.T, g prometheus.Gatherer, name string, lang string,
	want float64,
) {
	t.Helper()

	got, ok := gatheredValue(t, g, name, lang)
	if !ok {
		t.Errorf("%s{language=%q} was not gathered", name, lang)

		return
	}

	if got != want {
		t.Errorf("%s{language=%q} = %v, want %v", name, lang, got, want)
	}
}

// gatheredValue returns the value of the series name{language=lang}.
func gatheredValue(
	t *testing.T, g prometheus.Gatherer, name string, lang string,
) (float64, bool) {
	t.Helper()

	families, err := g.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}

	for _, f := range families {
		if f.GetName() != name {
			continue
		}

		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() != labelLanguage || l.GetValue() != lang {
					continue
				}

				if m.GetGauge() != nil {
					return m.GetGauge().GetValue(), true
				}

				return m.GetCounter().GetValue(), true
			}
		}
	}

	return 0, false
}
