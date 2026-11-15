package internal

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephantine"
	"github.com/ttab/koonkie"
)

// Metric label names.
const (
	// labelLanguage is a supported language code, such as "sv-se". The
	// values are bounded by the embedded dictionaries.
	labelLanguage = "language"

	// languageOther is the language label value for an entity language
	// this build has no dictionary for. Entity languages come from the
	// repository, so they are bucketed rather than passed through.
	languageOther = "other"

	// labelType is a repository document type, shortened: person, place,
	// organisation or other.
	labelType = "type"
	// labelEvent is a repository eventlog event type: status,
	// delete_document, document or other.
	labelEvent = "event"
	// labelOutcome is what the entity sync did with an event, one of the
	// outcome* constants.
	labelOutcome = "outcome"

	// followerEntitySync is the follower label value of the entity sync on
	// koonkie's eventlog_follower_position.
	followerEntitySync = "entity_sync"
)

// Document type label values. Every repository event the entity sync sees is
// counted, so any type but the three entity types is other.
const (
	typeLabelPerson       = "person"
	typeLabelPlace        = "place"
	typeLabelOrganisation = "organisation"
	typeLabelOther        = "other"
)

func docTypeLabel(docType string) string {
	switch docType {
	case TypePerson:
		return typeLabelPerson
	case TypePlace:
		return typeLabelPlace
	case TypeOrganisation:
		return typeLabelOrganisation
	default:
		return typeLabelOther
	}
}

// Event type label values.
const (
	eventLabelStatus   = eventStatus
	eventLabelDelete   = eventDeleteDocument
	eventLabelDocument = "document"
	eventLabelOther    = "other"
)

func eventTypeLabel(event string) string {
	switch event {
	case eventStatus:
		return eventLabelStatus
	case eventDeleteDocument:
		return eventLabelDelete
	case eventLabelDocument:
		return eventLabelDocument
	default:
		return eventLabelOther
	}
}

// Metrics holds the collectors the service owns.
type Metrics struct {
	Hunspell *hunspellCollector

	// Entities reports the entity index.
	Entities *entityCollector

	// AcceptedIgnored counts the accepted phrases Text ignored because
	// they have more words than the phrase window, by language.
	AcceptedIgnored *prometheus.CounterVec

	// EntitySync reports the repository eventlog follower.
	EntitySync *EntitySyncMetrics
}

// NewMetrics registers every collector the service owns with reg.
func NewMetrics(
	reg prometheus.Registerer, languages map[string]*Spellcheck,
	entities *EntityIndex,
) (*Metrics, error) {
	h := elephantine.NewMetricsHelper(reg)

	m := Metrics{
		Hunspell: newHunspellCollector(languages),
		Entities: newEntityCollector(languages, entities),
	}

	h.Collector("hunspell_handles", m.Hunspell)
	h.Collector("entities", m.Entities)

	h.CounterVec(&m.AcceptedIgnored, prometheus.CounterOpts{
		Name: "spell_accepted_ignored_total",
		Help: "Accepted phrases a check ignored because they have more" +
			" words than the phrase window holds, so they cannot be" +
			" matched as a unit. Their words are still checked one by" +
			" one. A steady rate means a client is accepting spans" +
			" longer than spell can honour.",
	}, []string{labelLanguage})

	sync, err := newEntitySyncMetrics(reg)
	if err != nil {
		return nil, err
	}

	m.EntitySync = sync

	err = h.Err()
	if err != nil {
		return nil, fmt.Errorf("register collectors: %w", err)
	}

	return &m, nil
}

// EntitySyncMetrics covers the entity sync's repository eventlog follower.
// It is reported by the replica holding the entity-sync lock, so the series
// move between replicas on a deployment, and the gauges are NaN on a replica
// that does not hold it. Its methods do nothing on a nil receiver.
type EntitySyncMetrics struct {
	follower  *koonkie.PrometheusFollowerMetrics
	events    *prometheus.CounterVec
	eventTime prometheus.Gauge
	pollTime  prometheus.Gauge
	initial   *prometheus.CounterVec
}

func newEntitySyncMetrics(reg prometheus.Registerer) (*EntitySyncMetrics, error) {
	var m EntitySyncMetrics

	h := elephantine.NewMetricsHelper(reg)

	h.CounterVec(&m.events, prometheus.CounterOpts{
		Name: "spell_entity_sync_events_total",
		Help: "Repository eventlog events the entity sync handled, by" +
			" document type, event type and what it did. The follower" +
			" position advances just as fast over events it skipped," +
			" so this is what tells work from motion. Any rate on" +
			" outcome=\"denied\" means the service account may not read" +
			" entity documents, typically because it is outside the" +
			" redaktionen unit: the sync then runs cleanly and mirrors" +
			" nothing.",
	}, []string{labelType, labelEvent, labelOutcome})

	h.CounterVec(&m.initial, prometheus.CounterOpts{
		Name: "spell_initial_entity_sync_entities_total",
		Help: "Entity documents the initial entity sync read from the" +
			" repository's document listing, by document type and what" +
			" it did with them: upserted or invalid. It only moves while" +
			" the initial sync runs, on the replica holding the" +
			" entity-sync lock, and the follower does not start until" +
			" the sync is done; a rate that stops before the" +
			" \"completed the initial entity sync\" log line means it" +
			" is stuck. Invalid documents have no title or a bad uuid" +
			" and are skipped.",
	}, []string{labelType, labelOutcome})

	h.Gauge(&m.eventTime, prometheus.GaugeOpts{
		Name: "spell_entity_sync_event_timestamp_seconds",
		Help: "Repository timestamp of the last event the entity sync" +
			" handled; time() minus it is the sync's lag. Read it with" +
			" spell_entity_sync_poll_timestamp_seconds: both stale means" +
			" the follower is stuck, a fresh poll with a stale event" +
			" means the repository eventlog is quiet. NaN on a replica" +
			" that does not hold the entity-sync lock.",
	})

	h.Gauge(&m.pollTime, prometheus.GaugeOpts{
		Name: "spell_entity_sync_poll_timestamp_seconds",
		Help: "When the entity sync last got a batch back from the" +
			" repository eventlog, empty or not. It should never be" +
			" much older than the ten second poll wait. NaN on a" +
			" replica that does not hold the entity-sync lock.",
	})

	err := h.Err()
	if err != nil {
		return nil, fmt.Errorf("register entity sync metrics: %w", err)
	}

	// koonkie registers its own eventlog_follower_position gauge, the
	// follower's repository eventlog position by follower and state.
	follower, err := koonkie.NewPrometheusFollowerMetrics(
		reg, followerEntitySync)
	if err != nil {
		return nil, fmt.Errorf("register follower metrics: %w", err)
	}

	m.follower = follower

	// Zero would read as "nothing since the epoch" on every replica that
	// is not following.
	m.idle()

	return &m, nil
}

// followerMetrics returns the follower position gauge for koonkie.
func (m *EntitySyncMetrics) followerMetrics() *koonkie.PrometheusFollowerMetrics {
	if m == nil {
		return nil
	}

	return m.follower
}

// idle blanks the gauges that only mean something on the replica holding
// the entity-sync lock.
func (m *EntitySyncMetrics) idle() {
	if m == nil {
		return
	}

	m.eventTime.Set(math.NaN())
	m.pollTime.Set(math.NaN())
}

// polled records a completed poll of the repository eventlog.
func (m *EntitySyncMetrics) polled(at time.Time) {
	if m == nil {
		return
	}

	m.pollTime.Set(float64(at.Unix()))
}

// handled records what the sync did with an event. The event timestamp is the
// repository's, in RFC 3339; an unparseable one leaves the gauge alone rather
// than moving it back to the zero time.
func (m *EntitySyncMetrics) handled(
	item *repository.EventlogItem, outcome string,
) {
	if m == nil {
		return
	}

	m.events.WithLabelValues(
		docTypeLabel(item.Type), eventTypeLabel(item.Event), outcome).Inc()

	ts, err := time.Parse(time.RFC3339, item.Timestamp)
	if err != nil {
		return
	}

	m.eventTime.Set(float64(ts.Unix()))
}

// initialSynced records an entity document the initial sync read.
func (m *EntitySyncMetrics) initialSynced(docType, outcome string) {
	if m == nil {
		return
	}

	m.initial.WithLabelValues(docTypeLabel(docType), outcome).Inc()
}

// hunspellCollector reports the state of each language's hunspell handle
// pool, read when the metrics are scraped.
type hunspellCollector struct {
	languages map[string]*Spellcheck
	codes     []string

	handles        *prometheus.Desc
	inUse          *prometheus.Desc
	waits          *prometheus.Desc
	waitSeconds    *prometheus.Desc
	canceledWaits  *prometheus.Desc
	createFailures *prometheus.Desc
}

func newHunspellCollector(languages map[string]*Spellcheck) *hunspellCollector {
	labels := []string{labelLanguage}

	return &hunspellCollector{
		languages: languages,
		codes:     slices.Sorted(maps.Keys(languages)),
		handles: prometheus.NewDesc(
			"spell_hunspell_handles",
			"Hunspell handles loaded for the language. A language starts"+
				" with one and loads another, up to HUNSPELL_HANDLES,"+
				" each time a check finds every handle busy, so a value"+
				" above one means the language has seen concurrent load.",
			labels, nil),
		inUse: prometheus.NewDesc(
			"spell_hunspell_handles_in_use",
			"Hunspell handles currently lent to checks. Sitting at"+
				" spell_hunspell_handles means every handle is busy and"+
				" further checks for the language are queueing.",
			labels, nil),
		waits: prometheus.NewDesc(
			"spell_hunspell_handle_waits_total",
			"Hunspell calls that found every handle for the language busy"+
				" and had to wait for one. A sustained rate with the"+
				" language at its maximum handles means checks are"+
				" queueing for hunspell: raise HUNSPELL_HANDLES if the"+
				" replica has idle CPU, otherwise add replicas.",
			labels, nil),
		waitSeconds: prometheus.NewDesc(
			"spell_hunspell_handle_wait_seconds_total",
			"Total time hunspell calls have spent waiting for a handle."+
				" Divided by spell_hunspell_handle_waits_total it is the"+
				" average wait, which is added to the latency of every"+
				" check that waited.",
			labels, nil),
		canceledWaits: prometheus.NewDesc(
			"spell_hunspell_handle_canceled_waits_total",
			"Hunspell calls abandoned because the request ended before a"+
				" handle was free. A rate here is callers timing out on"+
				" the hunspell queue.",
			labels, nil),
		createFailures: prometheus.NewDesc(
			"spell_hunspell_handle_create_failures_total",
			"Failed attempts to load another hunspell handle. Any increase"+
				" means the language is stuck below its maximum handles;"+
				" the dictionary files are embedded, so look for a full"+
				" or unwritable temporary directory.",
			labels, nil),
	}
}

// Describe implements prometheus.Collector.
func (c *hunspellCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.handles, c.inUse, c.waits, c.waitSeconds,
		c.canceledWaits, c.createFailures,
	} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *hunspellCollector) Collect(ch chan<- prometheus.Metric) {
	for _, code := range c.codes {
		st := c.languages[code].hunspell.Stats()

		for _, v := range []struct {
			desc  *prometheus.Desc
			kind  prometheus.ValueType
			value float64
		}{
			{c.handles, prometheus.GaugeValue, float64(st.Handles)},
			{c.inUse, prometheus.GaugeValue, float64(st.InUse)},
			{c.waits, prometheus.CounterValue, float64(st.Waits)},
			{c.waitSeconds, prometheus.CounterValue, st.WaitDuration.Seconds()},
			{c.canceledWaits, prometheus.CounterValue, float64(st.CanceledWaits)},
			{c.createFailures, prometheus.CounterValue, float64(st.CreateFailures)},
		} {
			ch <- prometheus.MustNewConstMetric(v.desc, v.kind, v.value, code)
		}
	}
}

// entityCollector reports what the entity index holds, read when the metrics
// are scraped.
type entityCollector struct {
	index *EntityIndex
	codes []string

	loaded  *prometheus.Desc
	tooLong *prometheus.Desc
}

func newEntityCollector(
	languages map[string]*Spellcheck, index *EntityIndex,
) *entityCollector {
	labels := []string{labelLanguage}

	return &entityCollector{
		index: index,
		codes: slices.Sorted(maps.Keys(languages)),
		loaded: prometheus.NewDesc(
			"spell_entities_loaded",
			"Usable entities this replica holds, by the entity's language;"+
				" languages without a dictionary are reported as"+
				" \"other\". Replicas that disagree for long have not"+
				" applied the same entity events, and a value that drops"+
				" to zero after a reload means the entity table is empty"+
				" for the language.",
			labels, nil),
		tooLong: prometheus.NewDesc(
			"spell_entity_names_too_long",
			"Names of loaded entities with more words than the phrase"+
				" window holds. They are never matched as a unit, so the"+
				" entity is only found by its shorter names, if it has"+
				" any; the log names each one.",
			labels, nil),
	}
}

// Describe implements prometheus.Collector.
func (c *entityCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{c.loaded, c.tooLong} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *entityCollector) Collect(ch chan<- prometheus.Metric) {
	loaded, tooLong := c.index.Counts()

	for _, v := range []struct {
		desc   *prometheus.Desc
		counts map[string]int
	}{
		{c.loaded, loaded},
		{c.tooLong, tooLong},
	} {
		byLabel := make(map[string]int, len(c.codes)+1)

		for _, code := range c.codes {
			byLabel[code] = 0
		}

		byLabel[languageOther] = 0

		for language, n := range v.counts {
			if _, ok := byLabel[language]; !ok {
				language = languageOther
			}

			byLabel[language] += n
		}

		for _, label := range slices.Sorted(maps.Keys(byLabel)) {
			ch <- prometheus.MustNewConstMetric(v.desc,
				prometheus.GaugeValue, float64(byLabel[label]), label)
		}
	}
}
