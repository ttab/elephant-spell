package internal

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ttab/elephant-api/spell"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// sizeArticle is a news article of about 3 KB in eight paragraphs, naming
// the people, places and organisations a political story does: some of them
// once, some several times, two of the names ambiguous.
var sizeArticle = []string{
	"Statsminister Ulf Kristersson presenterade på tisdagen regeringens " +
		"förslag om ett nytt försvarsanslag. Förslaget har förhandlats " +
		"fram med Sverigedemokraterna, Liberalerna och Kristdemokraterna.",
	"– Det här är den största satsningen på totalförsvaret sedan kalla " +
		"krigets dagar, sa Ulf Kristersson vid en pressträff i Rosenbad " +
		"i Stockholm.",
	"Oppositionsledaren Magdalena Andersson var kritisk till hur " +
		"satsningen ska finansieras. Socialdemokraterna vill i stället se " +
		"en tillfällig skatt på bankernas övervinster.",
	"Enligt Riksbanken riskerar en lånefinansierad satsning att driva " +
		"upp inflationen, men Finanspolitiska rådet har en annan bedömning.",
	"I Göteborg och Malmö väntar kommunerna fortfarande besked om hur " +
		"mycket av pengarna som ska gå till civilförsvaret. Sveriges " +
		"kommuner och regioner har krävt besked före sommaren.",
	"Regionrådet Anna Andersson säger att Region Skåne redan har börjat " +
		"planera för fler skyddsrum. Hon får medhåll av Erik Svensson, " +
		"som leder beredskapsarbetet i Västra Götalandsregionen.",
	"Försvarsminister Pål Jonson ska nästa vecka resa till Bryssel för " +
		"att träffa sina kolleger i Nato. Där väntas också " +
		"Europeiska unionen presentera ett eget paket.",
	"Volvo Cars och Saab har redan aviserat att de vill vara med när " +
		"försvarsindustrin byggs ut. Saab räknar med att anställa flera " +
		"tusen personer i Linköping de närmaste åren.",
}

// longDefinition is a definition of the length the repository holds for
// organisations and places: a paragraph of prose.
func longDefinition(subject string) string {
	return subject + " är en svensk aktör som omnämns ofta i nyheterna. " +
		strings.Repeat("Den har en lång historia och en bred verksamhet "+
			"som berör många delar av samhället, och den förekommer i "+
			"såväl politiska som ekonomiska sammanhang. ", 3)
}

// sizeEntities returns the entities named in sizeArticle on top of the
// synthetic benchmark index: persons with a short title, places and
// organisations with a long definition, three people named Anna Andersson
// and twelve named Erik Svensson.
func sizeEntities(tb testing.TB) *EntityIndex {
	tb.Helper()

	x := benchEntities(tb)

	add := func(i int, typ, title, description string) {
		x.Set(Entity{
			UUID:        uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "size-%d", i)),
			Type:        typ,
			Language:    "sv-se",
			Title:       title,
			Description: description,
			Names:       []string{title},
		})
	}

	persons := map[string]string{
		"Ulf Kristersson":     "statsminister (M)",
		"Magdalena Andersson": "partiledare (S)",
		"Pål Jonson":          "försvarsminister (M)",
	}

	organisations := []string{
		"Sverigedemokraterna", "Liberalerna", "Kristdemokraterna",
		"Socialdemokraterna", "Riksbanken", "Finanspolitiska rådet",
		"Sveriges kommuner och regioner", "Region Skåne",
		"Västra Götalandsregionen", "Nato", "Europeiska unionen",
		"Volvo Cars", "Saab",
	}

	places := []string{
		"Rosenbad", "Stockholm", "Göteborg", "Malmö", "Bryssel",
		"Linköping",
	}

	i := 0

	for title, description := range persons {
		add(i, "core/person", title, description)
		i++
	}

	for _, title := range organisations {
		add(i, "core/organisation", title, longDefinition(title))
		i++
	}

	for _, title := range places {
		add(i, "core/place", title, longDefinition(title))
		i++
	}

	for _, d := range []string{
		"regionråd (S), Region Skåne", "längdskidåkare", "",
	} {
		add(i, "core/person", "Anna Andersson", d)
		i++
	}

	for n := range 12 {
		add(i, "core/person", "Erik Svensson",
			fmt.Sprintf("beredskapsdirektör nummer %d", n))
		i++
	}

	return x
}

// BenchmarkTextResponseSize measures the size of a Text response over
// sizeArticle, checked paragraph by paragraph the way the editor sends it,
// with and without the entity index. It reports the protobuf and JSON sizes
// of one response, and how much of it is entity descriptions.
func BenchmarkTextResponseSize(b *testing.B) {
	plain := newCasingCheck(b)
	withEntities := newCasingCheck(b, WithEntityIndex(sizeEntities(b)))

	for _, ck := range []struct {
		name string
		c    *Spellcheck
	}{
		{"entities=0", plain},
		{"entities=50k", withEntities},
	} {
		b.Run(ck.name, func(b *testing.B) {
			var res *spell.TextResponse

			for b.Loop() {
				res = &spell.TextResponse{}

				for _, text := range sizeArticle {
					m, err := ck.c.Check(b.Context(), text, false, false, nil)
					if err != nil {
						b.Fatalf("check: %v", err)
					}

					res.Misspelled = append(res.Misspelled, m)
				}
			}

			js, err := protojson.Marshal(res)
			if err != nil {
				b.Fatalf("marshal json: %v", err)
			}

			var entities, candidates, descriptionBytes int

			for _, m := range res.Misspelled {
				for _, e := range m.Entries {
					if e.Level != spell.CorrectionLevel_LEVEL_ENTITY {
						continue
					}

					entities++

					for _, s := range e.Suggestions {
						candidates++
						descriptionBytes += len(s.Description)
					}
				}
			}

			b.ReportMetric(float64(proto.Size(res)), "proto-B")
			b.ReportMetric(float64(len(js)), "json-B")
			b.ReportMetric(float64(entities), "entities")
			b.ReportMetric(float64(candidates), "candidates")
			b.ReportMetric(float64(descriptionBytes), "description-B")
		})
	}
}
