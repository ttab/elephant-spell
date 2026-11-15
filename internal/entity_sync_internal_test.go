package internal

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/repository"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
	"github.com/ttab/eltest"
	"github.com/twitchtv/twirp"
)

// fakeDocuments is the repository at the generated client interface: an
// eventlog to follow, documents by uuid and version, and a listing of the
// documents by their usable status head. Anything else the interface has
// panics, as the sync must not call it.
type fakeDocuments struct {
	repository.Documents

	m    sync.Mutex
	log  []*repository.EventlogItem
	docs map[string]map[int64]*newsdoc.Document
	errs map[string]error
	gets []*repository.GetDocumentRequest

	// heads is the usable status head of each document, -1 for an
	// unpublish.
	heads map[string]int64
	// lists are the listing requests, in order.
	lists []*repository.ListDocumentsRequest
	// pageCap cuts listing pages short of the requested limit, as the
	// repository's cap on the size of a page does. Zero leaves them.
	pageCap int
	// listFailAfter fails every listing call after this many have
	// succeeded, with listErr. Negative never fails.
	listFailAfter int
	listErr       error
}

func newFakeDocuments() *fakeDocuments {
	return &fakeDocuments{
		docs:          make(map[string]map[int64]*newsdoc.Document),
		errs:          make(map[string]error),
		heads:         make(map[string]int64),
		listFailAfter: -1,
	}
}

// store stores a document version without an event, and points its usable
// head at it.
func (f *fakeDocuments) store(doc *newsdoc.Document, version int64) {
	f.m.Lock()
	defer f.m.Unlock()

	if f.docs[doc.Uuid] == nil {
		f.docs[doc.Uuid] = make(map[int64]*newsdoc.Document)
	}

	f.docs[doc.Uuid][version] = doc
	f.heads[doc.Uuid] = version
}

// setHead points a document's usable head at a version, -1 to unpublish.
func (f *fakeDocuments) setHead(id uuid.UUID, version int64) {
	f.m.Lock()
	defer f.m.Unlock()

	f.heads[id.String()] = version
}

// listCalls returns the listing requests made so far.
func (f *fakeDocuments) listCalls() []*repository.ListDocumentsRequest {
	f.m.Lock()
	defer f.m.Unlock()

	return slices.Clone(f.lists)
}

// publish stores a document version and appends the usable status event
// that points at it.
func (f *fakeDocuments) publish(doc *newsdoc.Document, version int64) int64 {
	f.store(doc, version)

	return f.append(&repository.EventlogItem{
		Event:   eventStatus,
		Uuid:    doc.Uuid,
		Type:    doc.Type,
		Status:  statusUsable,
		Version: version,
	})
}

// append adds an event to the log, numbering it, and returns its id.
func (f *fakeDocuments) append(item *repository.EventlogItem) int64 {
	f.m.Lock()
	defer f.m.Unlock()

	item.Id = int64(len(f.log) + 1)

	if item.Timestamp == "" {
		item.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}

	f.log = append(f.log, item)

	return item.Id
}

// fetches returns the versions of uuid that have been fetched, in order.
func (f *fakeDocuments) fetches(id string) []int64 {
	f.m.Lock()
	defer f.m.Unlock()

	var versions []int64

	for _, g := range f.gets {
		if g.Uuid == id {
			versions = append(versions, g.Version)
		}
	}

	return versions
}

func (f *fakeDocuments) Eventlog(
	ctx context.Context, req *repository.GetEventlogRequest,
) (*repository.GetEventlogResponse, error) {
	f.m.Lock()

	if req.After == -1 {
		defer f.m.Unlock()

		if len(f.log) == 0 {
			return &repository.GetEventlogResponse{}, nil
		}

		return &repository.GetEventlogResponse{
			Items: f.log[len(f.log)-1:],
		}, nil
	}

	var items []*repository.EventlogItem

	for _, item := range f.log {
		if item.Id > req.After && len(items) < 100 {
			items = append(items, item)
		}
	}

	f.m.Unlock()

	if len(items) == 0 && req.WaitMs > 0 {
		// A short wait stands in for the long poll, so that the
		// follower neither spins nor holds a test up.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}

	return &repository.GetEventlogResponse{Items: items}, nil
}

func (f *fakeDocuments) CompactedEventlog(
	_ context.Context, req *repository.GetCompactedEventlogRequest,
) (*repository.GetCompactedEventlogResponse, error) {
	f.m.Lock()
	defer f.m.Unlock()

	var items []*repository.EventlogItem

	for _, item := range f.log {
		if item.Id > req.After && item.Id <= req.Until {
			items = append(items, item)
		}
	}

	return &repository.GetCompactedEventlogResponse{Items: items}, nil
}

func (f *fakeDocuments) Get(
	_ context.Context, req *repository.GetDocumentRequest,
) (*repository.GetDocumentResponse, error) {
	f.m.Lock()
	defer f.m.Unlock()

	f.gets = append(f.gets, req)

	err := f.errs[req.Uuid]
	if err != nil {
		return nil, err
	}

	doc, ok := f.docs[req.Uuid][req.Version]
	if !ok {
		return nil, twirp.NotFoundError("no such document version")
	}

	return &repository.GetDocumentResponse{
		Document: doc,
		Version:  req.Version,
	}, nil
}

// ListDocuments lists, selector by selector, the documents of the
// selector's type whose usable head points at a version, in uuid order, with
// the version the head points at. The cursor is "<selector>/<last uuid>";
// anything else is refused the way the repository refuses a cursor it does
// not know.
func (f *fakeDocuments) ListDocuments(
	_ context.Context, req *repository.ListDocumentsRequest,
) (*repository.ListDocumentsResponse, error) {
	f.m.Lock()
	defer f.m.Unlock()

	f.lists = append(f.lists, req)

	if f.listFailAfter >= 0 && len(f.lists) > f.listFailAfter {
		return nil, f.listErr
	}

	var (
		fromSel  int
		fromUUID string
	)

	if req.After != "" {
		sel, last, ok := strings.Cut(req.After, "/")
		n, err := strconv.Atoi(sel)

		if !ok || err != nil || n >= len(req.Selectors) {
			return nil, twirp.InvalidArgumentError("after",
				"the cursor doesn't match the selectors")
		}

		fromSel, fromUUID = n, last
	}

	limit := int(req.Limit)
	if f.pageCap > 0 && f.pageCap < limit {
		limit = f.pageCap
	}

	var res repository.ListDocumentsResponse

	for si := fromSel; si < len(req.Selectors); si++ {
		sel := req.Selectors[si]

		if sel.Status != statusUsable || req.Version != repository.ListVersion_LIST_VERSION_SELECTED {
			return nil, twirp.InvalidArgumentError("selectors",
				"the fake only lists usable heads")
		}

		var ids []string

		for id, v := range f.heads {
			if v < 1 || f.docs[id][v].Type != sel.Type {
				continue
			}

			if si == fromSel && id <= fromUUID {
				continue
			}

			ids = append(ids, id)
		}

		slices.Sort(ids)

		for _, id := range ids {
			if len(res.Items) == limit {
				var last string

				if prev := res.Items[len(res.Items)-1]; prev.Selector == int64(si) {
					last = prev.Uuid
				}

				res.Next = strconv.Itoa(si) + "/" + last

				return &res, nil
			}

			v := f.heads[id]

			res.Items = append(res.Items, &repository.ListDocumentsItem{
				Uuid:     id,
				Type:     sel.Type,
				Version:  v,
				Selector: int64(si),
				Document: f.docs[id][v],
			})
		}
	}

	return &res, nil
}

// entityDoc builds an entity document.
func entityDoc(
	id uuid.UUID, docType, title string, meta ...*newsdoc.Block,
) *newsdoc.Document {
	return &newsdoc.Document{
		Uuid:     id.String(),
		Type:     docType,
		Title:    title,
		Language: "sv-se",
		Meta:     meta,
	}
}

func alias(title string) *newsdoc.Block {
	return &newsdoc.Block{Type: blockAlias, Title: title}
}

func definition(role, text string) *newsdoc.Block {
	return &newsdoc.Block{
		Type: blockDefinition, Role: role,
		Data: map[string]string{dataText: text},
	}
}

func personBlock(title string) *newsdoc.Block {
	return &newsdoc.Block{
		Type: blockPerson,
		Data: map[string]string{dataTitle: title},
	}
}

// TestEntityFromDocument checks the shared field extraction: names from the
// title and the alias titles, and the description chain of each type.
func TestEntityFromDocument(t *testing.T) {
	id := uuid.New()

	cases := []struct {
		name            string
		doc             *newsdoc.Document
		wantNames       []string
		wantDescription string
		wantErr         bool
	}{
		{
			name: "names are the title and the aliases, trimmed and deduplicated",
			doc: entityDoc(id, TypePerson, " Anna Andersson ",
				alias("Anna A."), alias(" "), alias("Anna Andersson"),
				alias("anna andersson"),
				&newsdoc.Block{Type: "core/note", Title: "Not a name"}),
			wantNames: []string{"Anna Andersson", "Anna A.", "anna andersson"},
		},
		{
			name: "a person leads with the title",
			doc: entityDoc(id, TypePerson, "Anna Andersson",
				definition(roleLong, "Anna Andersson är en längdskidåkare."),
				definition(roleShort, "längdskidåkare"),
				personBlock(" statsminister ")),
			wantNames:       []string{"Anna Andersson"},
			wantDescription: "statsminister",
		},
		{
			name: "a person with an empty title block falls back to the short definition",
			doc: entityDoc(id, TypePerson, "Anna Andersson",
				&newsdoc.Block{Type: blockPerson},
				personBlock(""),
				definition(roleLong, "lång"),
				definition(roleShort, "kort")),
			wantNames:       []string{"Anna Andersson"},
			wantDescription: "kort",
		},
		{
			name: "a person with only a long definition",
			doc: entityDoc(id, TypePerson, "Anna Andersson",
				definition(roleShort, " "),
				definition(roleLong, "lång")),
			wantNames:       []string{"Anna Andersson"},
			wantDescription: "lång",
		},
		{
			name: "a place has no title step",
			doc: entityDoc(id, TypePlace, "By",
				personBlock("statsminister"),
				definition(roleLong, "en by i Dalarna")),
			wantNames:       []string{"By"},
			wantDescription: "en by i Dalarna",
		},
		{
			name: "an organisation prefers the short definition",
			doc: entityDoc(id, TypeOrganisation, "Bra",
				definition(roleLong, "Brottsförebyggande rådet är en myndighet."),
				definition(roleShort, "myndighet")),
			wantNames:       []string{"Bra"},
			wantDescription: "myndighet",
		},
		{
			name:      "nothing in the chain leaves the description empty",
			doc:       entityDoc(id, TypeOrganisation, "Bra"),
			wantNames: []string{"Bra"},
		},
		{
			name:    "no title",
			doc:     entityDoc(id, TypePerson, " "),
			wantErr: true,
		},
		{
			name:    "not an entity type",
			doc:     entityDoc(id, "core/article", "Rubrik"),
			wantErr: true,
		},
		{
			name: "invalid uuid",
			doc: &newsdoc.Document{
				Uuid: "nope", Type: TypePerson, Title: "Anna",
			},
			wantErr: true,
		},
		{
			name:    "no document",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, err := entityFromDocument(tc.doc)
			if tc.wantErr {
				if !errors.Is(err, errInvalidEntity) {
					t.Fatalf("error = %v, want an invalid entity error", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("extract entity: %v", err)
			}

			if e.UUID != id || e.Type != tc.doc.Type || e.Language != "sv-se" {
				t.Errorf("entity = %+v", e)
			}

			if e.Title != tc.wantNames[0] {
				t.Errorf("title = %q, want %q", e.Title, tc.wantNames[0])
			}

			if !slices.Equal(e.Names, tc.wantNames) {
				t.Errorf("names = %q, want %q", e.Names, tc.wantNames)
			}

			if e.Description != tc.wantDescription {
				t.Errorf("description = %q, want %q",
					e.Description, tc.wantDescription)
			}
		})
	}

	t.Run("the language is lowercased", func(t *testing.T) {
		doc := entityDoc(id, TypePlace, "Oslo")
		doc.Language = "nb-NO"

		e, err := entityFromDocument(doc)
		if err != nil {
			t.Fatalf("extract entity: %v", err)
		}

		if e.Language != "nb-no" {
			t.Errorf("language = %q, want nb-no", e.Language)
		}
	})
}

// syncApp is an entity replica with a repository client and the entity sync
// metrics registered against reg.
func syncApp(
	t *testing.T, pool *pgxpool.Pool, docs *fakeDocuments,
	reg prometheus.Registerer,
) *Application {
	t.Helper()

	app := entityReplica(t, pool)
	app.documents = docs
	app.p.Registerer = reg

	m, err := newEntitySyncMetrics(reg)
	eltest.Must(t, err, "register entity sync metrics")

	app.metrics = &Metrics{EntitySync: m}

	return app
}

// syncedEvents reads the local eventlog after a cursor as
// "entry/deleted" strings.
func syncedEvents(t *testing.T, app *Application, after int64) []string {
	t.Helper()

	rows, err := app.q.ReadEventlog(t.Context(), postgres.ReadEventlogParams{
		After: after,
		Limit: 1000,
	})
	eltest.Must(t, err, "read the local eventlog")

	var events []string

	for _, r := range rows {
		if r.Kind != eventKindEntity {
			t.Errorf("event %d has kind %q", r.ID, r.Kind)
		}

		events = append(events, r.Language+" "+r.Entry+" "+
			strconv.FormatBool(r.Deleted))
	}

	return events
}

func storedPosition(t *testing.T, app *Application) (EntityEventlogState, bool) {
	t.Helper()

	var state EntityEventlogState

	err := loadSyncState(t.Context(), app.q, SyncStateEntityEventlog, &state)
	if errors.Is(err, errNoSyncState) {
		return state, false
	}

	eltest.Must(t, err, "load the entity sync position")

	return state, true
}

// TestEntitySyncEvents checks what the follower does with each kind of
// repository event, as the design's table has it, that one batch is written
// in one transaction with its local eventlog events and position, and that a
// replica draining the local eventlog ends up with the published entities.
func TestEntitySyncEvents(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	reg := prometheus.NewPedanticRegistry()
	app := syncApp(t, pool, docs, reg)
	q := app.q

	var (
		anna      = uuid.New() // published at version 2
		hidden    = uuid.New() // unpublished, has a row
		neverRow  = uuid.New() // unpublished, no row
		deleted   = uuid.New() // delete_document, has a row
		denied    = uuid.New() // the service account may not read it
		gone      = uuid.New() // usable, but the fetch finds it gone
		untitled  = uuid.New() // a document with no title
		article   = uuid.New() // not an entity type
		otherLang = uuid.New() // published in a language with no dictionary
	)

	storeEntity(t, q, hidden, "sv-se", "Dold", true)
	storeEntity(t, q, deleted, "sv-se", "Borta", true)
	storeEntity(t, q, gone, "sv-se", "Försvunnen", true)

	cursor, err := q.GetLastEventID(t.Context())
	eltest.Must(t, err, "read the last local event id")

	// Version 1 is a draft title that was never published; the usable
	// status points at version 2, and version 3 is a later draft.
	docs.docs[anna.String()] = map[int64]*newsdoc.Document{
		1: entityDoc(anna, TypePerson, "Ana Andersson"),
		2: entityDoc(anna, TypePerson, "Anna Andersson",
			alias("Anna A"), personBlock("längdskidåkare")),
		3: entityDoc(anna, TypePerson, "Anna Andersson-Berg"),
	}

	olaf := entityDoc(otherLang, TypePerson, "Olaf Scholz")
	olaf.Language = "de-de"
	docs.docs[otherLang.String()] = map[int64]*newsdoc.Document{4: olaf}

	docs.docs[untitled.String()] = map[int64]*newsdoc.Document{
		1: entityDoc(untitled, TypePlace, ""),
	}

	docs.docs[article.String()] = map[int64]*newsdoc.Document{
		1: {Uuid: article.String(), Type: "core/article", Title: "Rubrik"},
	}

	docs.errs[denied.String()] = twirp.NewError(
		twirp.PermissionDenied, "no access")

	status := func(id uuid.UUID, docType, status string, version int64) *repository.EventlogItem {
		return &repository.EventlogItem{
			Event: eventStatus, Uuid: id.String(), Type: docType,
			Status: status, Version: version,
		}
	}

	items := []*repository.EventlogItem{
		status(anna, TypePerson, statusUsable, 2),
		{Event: "document", Uuid: anna.String(), Type: TypePerson, Version: 3},
		status(anna, TypePerson, "done", 3),
		status(article, "core/article", statusUsable, 1),
		status(hidden, TypePerson, statusUsable, -1),
		status(neverRow, TypePlace, statusUsable, -1),
		{Event: eventDeleteDocument, Uuid: deleted.String(), Type: TypeOrganisation},
		status(denied, TypePerson, statusUsable, 1),
		status(gone, TypePerson, statusUsable, 5),
		status(untitled, TypePlace, statusUsable, 1),
		status(otherLang, TypePerson, statusUsable, 4),
		{Event: eventStatus, Uuid: "not-a-uuid", Type: TypePerson, Status: statusUsable, Version: 1},
	}

	for i, item := range items {
		item.Id = int64(100 + i)
		item.Timestamp = time.Date(2026, 11, 1, 12, 0, i, 0, time.UTC).
			Format(time.RFC3339)
	}

	next := EntityEventlogState{Position: 200, CaughtUp: true}

	err = app.syncEntityEvents(t.Context(), items, next)
	eltest.Must(t, err, "sync the batch")

	// Exactly the version the usable status points at is fetched, and
	// nothing is fetched for a document event, another status or another
	// document type.
	if got := docs.fetches(anna.String()); !slices.Equal(got, []int64{2}) {
		t.Errorf("fetched versions of the entity = %v, want [2]", got)
	}

	if got := docs.fetches(article.String()); len(got) != 0 {
		t.Errorf("fetched the article: %v", got)
	}

	row, err := q.GetEntity(t.Context(), anna)
	eltest.Must(t, err, "read the published entity")

	if row.Title != "Anna Andersson" || !row.Usable ||
		row.Description != "längdskidåkare" ||
		!slices.Equal(row.Names, []string{"Anna Andersson", "Anna A"}) {
		t.Errorf("published entity row = %+v", row)
	}

	row, err = q.GetEntity(t.Context(), hidden)
	eltest.Must(t, err, "read the unpublished entity")

	if row.Usable {
		t.Error("the unpublished entity is still usable")
	}

	for name, id := range map[string]uuid.UUID{
		"the unpublished entity with no row": neverRow,
		"the deleted entity":                 deleted,
		"the denied entity":                  denied,
		"the entity the fetch found gone":    gone,
		"the untitled entity":                untitled,
		"the article":                        article,
	} {
		_, err := q.GetEntity(t.Context(), id)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("%s has a row: %v", name, err)
		}
	}

	_, err = q.GetEntity(t.Context(), otherLang)
	eltest.Must(t, err, "read the entity in a language with no dictionary")

	// One local event per changed entity, and none for what changed
	// nothing.
	wantEvents := []string{
		"sv-se " + anna.String() + " false",
		"sv-se " + hidden.String() + " false",
		"sv-se " + deleted.String() + " true",
		"sv-se " + gone.String() + " true",
		"de-de " + otherLang.String() + " false",
	}

	if got := syncedEvents(t, app, cursor); !slices.Equal(got, wantEvents) {
		t.Errorf("local events =\n%q\nwant\n%q", got, wantEvents)
	}

	state, ok := storedPosition(t, app)
	if !ok || state != next {
		t.Errorf("stored position = %+v (%v), want %+v", state, ok, next)
	}

	// A replica that drains the local eventlog mirrors the result.
	replica := entityReplica(t, pool)

	err = replica.preloadEntities(t.Context())
	eltest.Must(t, err, "preload the replica")

	wantLookup(t, replica.entities, "Anna Andersson", anna)
	wantLookup(t, replica.entities, "Anna A", anna)
	wantLookup(t, replica.entities, "Olaf Scholz", otherLang)
	wantLookup(t, replica.entities, "Dold")
	wantLookup(t, replica.entities, "Borta")
	wantLookup(t, replica.entities, "Ana Andersson")

	for _, c := range []struct {
		docType, event, outcome string
		want                    float64
	}{
		{"person", "status", outcomeUpserted, 2},
		{"person", "document", outcomeIgnored, 1},
		{"person", "status", outcomeIgnored, 1},
		{"other", "status", outcomeIgnored, 1},
		{"person", "status", outcomeUnpublished, 1},
		{"place", "status", outcomeUnpublished, 1},
		{"organisation", "delete_document", outcomeDeleted, 1},
		{"person", "status", outcomeDenied, 1},
		{"person", "status", outcomeDeleted, 1},
		{"place", "status", outcomeInvalid, 1},
		{"person", "status", outcomeInvalid, 1},
	} {
		got := testutil.ToFloat64(app.metrics.EntitySync.events.
			WithLabelValues(c.docType, c.event, c.outcome))
		if got != c.want {
			t.Errorf("events{type=%q,event=%q,outcome=%q} = %v, want %v",
				c.docType, c.event, c.outcome, got, c.want)
		}
	}

	wantTime := time.Date(2026, 11, 1, 12, 0, len(items)-1, 0, time.UTC)

	if got := testutil.ToFloat64(app.metrics.EntitySync.eventTime); got != float64(wantTime.Unix()) {
		t.Errorf("event timestamp = %v, want %v", got, wantTime.Unix())
	}

	problems, err := testutil.GatherAndLint(reg)
	eltest.Must(t, err, "gather metrics")

	for _, p := range problems {
		t.Errorf("metric %s: %s", p.Metric, p.Text)
	}
}

// TestEntitySyncFetchFailure checks that a fetch that may succeed on a retry
// fails the batch before anything is written, so that the batch is redone
// from the stored position.
func TestEntitySyncFetchFailure(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	app := syncApp(t, pool, docs, prometheus.NewRegistry())
	q := app.q

	deleted := uuid.New()
	storeEntity(t, q, deleted, "sv-se", "Borta", true)

	unreadable := uuid.New()
	docs.errs[unreadable.String()] = twirp.NewError(
		twirp.Unavailable, "repository down")

	cursor, err := q.GetLastEventID(t.Context())
	eltest.Must(t, err, "read the last local event id")

	err = app.syncEntityEvents(t.Context(), []*repository.EventlogItem{
		{Id: 1, Event: eventDeleteDocument, Uuid: deleted.String(), Type: TypePerson},
		{
			Id: 2, Event: eventStatus, Uuid: unreadable.String(),
			Type: TypePerson, Status: statusUsable, Version: 1,
		},
	}, EntityEventlogState{Position: 2, CaughtUp: true})
	if err == nil {
		t.Fatal("the batch did not fail")
	}

	_, err = q.GetEntity(t.Context(), deleted)
	eltest.Must(t, err, "the deleted entity's row is still there")

	if got := syncedEvents(t, app, cursor); len(got) != 0 {
		t.Errorf("local events were written: %q", got)
	}

	if state, ok := storedPosition(t, app); ok {
		t.Errorf("a position was stored: %+v", state)
	}
}

// TestEntitySyncBatchRows checks that a fetched entity is filed under the uuid
// the repository event names, even when the document says otherwise, and that
// every row a batch writes is stamped with the database's clock, the same
// time the batch's position is stored at, so that the initial sync's sweep
// never compares a replica's clock with the database's.
func TestEntitySyncBatchRows(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	app := syncApp(t, pool, docs, prometheus.NewRegistry())
	q := app.q

	var (
		filed  = uuid.New()
		inside = uuid.New()
		hidden = uuid.New()
	)

	storeEntity(t, q, hidden, "sv-se", "Dold", true)

	docs.docs[filed.String()] = map[int64]*newsdoc.Document{
		1: entityDoc(inside, TypePlace, "Kiruna"),
	}

	err := app.syncEntityEvents(t.Context(), []*repository.EventlogItem{
		{
			Id: 1, Event: eventStatus, Uuid: filed.String(),
			Type: TypePlace, Status: statusUsable, Version: 1,
		},
		{
			Id: 2, Event: eventStatus, Uuid: hidden.String(),
			Type: TypePerson, Status: statusUsable, Version: -1,
		},
	}, EntityEventlogState{Position: 2, CaughtUp: true})
	eltest.Must(t, err, "sync the batch")

	row, err := q.GetEntity(t.Context(), filed)
	eltest.Must(t, err, "read the entity under the event's uuid")

	if row.Title != "Kiruna" {
		t.Errorf("entity title = %q, want Kiruna", row.Title)
	}

	_, err = q.GetEntity(t.Context(), inside)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the document's own uuid has a row: %v", err)
	}

	stored, err := q.GetSyncStateRow(t.Context(), SyncStateEntityEventlog)
	eltest.Must(t, err, "read the stored position")

	for name, id := range map[string]uuid.UUID{
		"the upserted entity":    filed,
		"the unpublished entity": hidden,
	} {
		row, err := q.GetEntity(t.Context(), id)
		eltest.Must(t, err, "read %s", name)

		if !row.Updated.Time.Equal(stored.Updated.Time) {
			t.Errorf("%s was stamped %v, not the transaction's %v",
				name, row.Updated.Time, stored.Updated.Time)
		}
	}
}

// TestEntitySyncFollow runs the sync against a repository eventlog: a first
// run lists what was published before it through the initial sync instead of
// replaying the history, starts following at the tail, published entities
// reach the entity table, and a restart resumes from the stored position
// rather than replaying it or listing again.
func TestEntitySyncFollow(t *testing.T) {
	pool := robustnessDB(t)
	docs := newFakeDocuments()
	app := syncApp(t, pool, docs, prometheus.NewRegistry())

	before := uuid.New()
	docs.publish(entityDoc(before, TypePerson, "Före Starten"), 1)

	tail := docs.append(&repository.EventlogItem{
		Event: "document", Uuid: before.String(), Type: TypePerson, Version: 2,
	})

	run := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() {
			done <- app.runEntitySync(ctx)
		}()

		return cancel, done
	}

	stop := func(cancel context.CancelFunc, done <-chan error) {
		cancel()

		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the sync stopped with %v", err)
		}
	}

	cancel, done := run()

	waitFor(t, "the start position", func() bool {
		state, ok := storedPosition(t, app)

		return ok && state.Position == tail && state.CaughtUp
	})

	anna := uuid.New()
	pos := docs.publish(entityDoc(anna, TypePerson, "Anna Andersson"), 1)

	waitFor(t, "the published entity", func() bool {
		state, _ := storedPosition(t, app)

		return state.Position == pos
	})

	_, err := app.q.GetEntity(t.Context(), anna)
	eltest.Must(t, err, "read the published entity")

	// The status page's lag is the age of the last applied event, which
	// the follower stores with its position.
	if state, _ := storedPosition(t, app); state.LastEvent.IsZero() {
		t.Error("the follower did not store the time of the last event")
	}

	_, err = app.q.GetEntity(t.Context(), before)
	eltest.Must(t, err, "read the entity the initial sync listed")

	if got := docs.fetches(before.String()); len(got) != 0 {
		t.Errorf("the history before the start was replayed: fetches %v", got)
	}

	if got := testutil.ToFloat64(app.metrics.EntitySync.pollTime); got == 0 {
		t.Error("no poll was recorded")
	}

	stop(cancel, done)

	pos = docs.append(&repository.EventlogItem{
		Event: eventDeleteDocument, Uuid: anna.String(), Type: TypePerson,
	})

	cancel, done = run()

	waitFor(t, "the delete after a restart", func() bool {
		state, _ := storedPosition(t, app)

		return state.Position == pos
	})

	stop(cancel, done)

	_, err = app.q.GetEntity(t.Context(), anna)
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("the deleted entity is still there: %v", err)
	}

	if got := docs.fetches(anna.String()); len(got) != 1 {
		t.Errorf("the entity was fetched %d times, want once", len(got))
	}

	if got := len(docs.listCalls()); got != 1 {
		t.Errorf("the repository was listed %d times, want once", got)
	}
}

// TestEntitySyncJobOff checks that the task opts out of the error group when
// there is no repository client.
func TestEntitySyncJobOff(t *testing.T) {
	app := entityReplica(t, nil)
	grace := elephantine.NewGracefulShutdown(
		slog.New(slog.DiscardHandler), time.Second)

	err := app.entitySyncJob(grace)(t.Context())
	if !errors.Is(err, elephantine.ErrTaskDisabled) {
		t.Fatalf("the task returned %v, want ErrTaskDisabled", err)
	}
}

// waitFor polls cond until it is true, failing the test after ten seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(20 * time.Millisecond)
	}
}
