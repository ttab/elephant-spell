package integration

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ttab/elephant-api/newsdoc"
	"github.com/ttab/elephant-api/repository"
	"github.com/twitchtv/twirp"
)

// FakeRepository stands in for the repository at the generated client
// interface: an eventlog the entity sync follows, the document versions it
// fetches and the listing of published documents the initial entity sync
// pages. Methods the sync must not call panic through the nil embedded
// interface.
type FakeRepository struct {
	repository.Documents

	m     sync.Mutex
	log   []*repository.EventlogItem
	docs  map[string]map[int64]*newsdoc.Document
	heads map[string]int64
}

// NewFakeRepository returns an empty repository.
func NewFakeRepository() *FakeRepository {
	return &FakeRepository{
		docs:  make(map[string]map[int64]*newsdoc.Document),
		heads: make(map[string]int64),
	}
}

// Store stores a document version and points its usable status head at it,
// without an event: a document published before the entity sync first runs.
func (r *FakeRepository) Store(doc *newsdoc.Document, version int64) {
	r.m.Lock()
	defer r.m.Unlock()

	if r.docs[doc.Uuid] == nil {
		r.docs[doc.Uuid] = make(map[int64]*newsdoc.Document)
	}

	r.docs[doc.Uuid][version] = doc
	r.heads[doc.Uuid] = version
}

// Publish stores a document version and appends the usable status event that
// points at it, returning the event id.
func (r *FakeRepository) Publish(doc *newsdoc.Document, version int64) int64 {
	r.Store(doc, version)

	return r.Append(&repository.EventlogItem{
		Event:   "status",
		Uuid:    doc.Uuid,
		Type:    doc.Type,
		Status:  "usable",
		Version: version,
	})
}

// Append numbers an event, adds it to the eventlog and returns its id.
func (r *FakeRepository) Append(item *repository.EventlogItem) int64 {
	r.m.Lock()
	defer r.m.Unlock()

	item.Id = int64(len(r.log) + 1)
	item.Timestamp = time.Now().UTC().Format(time.RFC3339)

	r.log = append(r.log, item)

	return item.Id
}

// Eventlog implements repository.Documents.
func (r *FakeRepository) Eventlog(
	ctx context.Context, req *repository.GetEventlogRequest,
) (*repository.GetEventlogResponse, error) {
	r.m.Lock()

	var items []*repository.EventlogItem

	switch {
	case req.After == -1 && len(r.log) > 0:
		items = r.log[len(r.log)-1:]
	case req.After >= 0:
		for _, item := range r.log {
			if item.Id > req.After {
				items = append(items, item)
			}
		}
	}

	r.m.Unlock()

	if len(items) == 0 && req.WaitMs > 0 {
		// A short wait stands in for the long poll.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}

	return &repository.GetEventlogResponse{Items: items}, nil
}

// CompactedEventlog implements repository.Documents.
func (r *FakeRepository) CompactedEventlog(
	_ context.Context, req *repository.GetCompactedEventlogRequest,
) (*repository.GetCompactedEventlogResponse, error) {
	r.m.Lock()
	defer r.m.Unlock()

	var items []*repository.EventlogItem

	for _, item := range r.log {
		if item.Id > req.After && item.Id <= req.Until {
			items = append(items, item)
		}
	}

	return &repository.GetCompactedEventlogResponse{Items: items}, nil
}

// Get implements repository.Documents.
func (r *FakeRepository) Get(
	_ context.Context, req *repository.GetDocumentRequest,
) (*repository.GetDocumentResponse, error) {
	r.m.Lock()
	defer r.m.Unlock()

	doc, ok := r.docs[req.Uuid][req.Version]
	if !ok {
		return nil, fmt.Errorf("get document: %w",
			twirp.NotFoundError("no such document version"))
	}

	return &repository.GetDocumentResponse{
		Document: doc,
		Version:  req.Version,
	}, nil
}

// ListDocuments implements repository.Documents in one page: every document
// of each selector's type whose usable head points at a version.
func (r *FakeRepository) ListDocuments(
	_ context.Context, req *repository.ListDocumentsRequest,
) (*repository.ListDocumentsResponse, error) {
	r.m.Lock()
	defer r.m.Unlock()

	if req.After != "" {
		return nil, fmt.Errorf("list documents: %w",
			twirp.InvalidArgumentError("after", "unknown cursor"))
	}

	var res repository.ListDocumentsResponse

	for i, sel := range req.Selectors {
		for id, v := range r.heads {
			doc := r.docs[id][v]
			if v < 1 || doc.Type != sel.Type {
				continue
			}

			res.Items = append(res.Items, &repository.ListDocumentsItem{
				Uuid:     id,
				Type:     doc.Type,
				Version:  v,
				Selector: int64(i),
				Document: doc,
			})
		}
	}

	return &res, nil
}
