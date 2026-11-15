package internal

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/dghubble/trie"
	"github.com/google/uuid"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
)

// Entity is a repository entity — a person, place or organisation document
// — reduced to what spellchecking needs. Entities are mirrored from the
// repository, never edited here.
type Entity struct {
	UUID uuid.UUID
	// Type is the document type: core/person, core/place or
	// core/organisation.
	Type     string
	Language string
	// Title is the canonical name, what a suggestion offers as text.
	Title string
	// Description tells two entities of the same name apart. Can be
	// empty.
	Description string
	// Names are the strings the entity is known by: its title and the
	// titles of its aliases, in their stored casing.
	Names []string
}

// entityFromRow converts a stored entity row.
func entityFromRow(row postgres.Entity) Entity {
	return Entity{
		UUID:        row.UUID,
		Type:        row.Type,
		Language:    row.Language,
		Title:       row.Title,
		Description: row.Description,
		Names:       row.Names,
	}
}

// indexedEntity is an entity as the index holds it: the entity, the trie
// keys it was registered under, and the names that could not be registered
// because they have more words than the phrase window.
type indexedEntity struct {
	*Entity

	keys    []string
	tooLong []string
}

// EntityIndex holds every loaded entity under its exact-cased names, for
// every language at once. One index is shared by the whole process: a check
// in one language falls back to entities in the others, so they cannot be
// partitioned by language. See docs/adr/0004-one-shared-entity-index.md.
//
// Readers take the read lock. Writers are serialised by their own mutex and
// take the write lock only for the moment they change what readers see, so
// a reload builds its new trie without blocking checks.
type EntityIndex struct {
	logger *slog.Logger

	// w serialises writers. A writer holding it may read the fields below
	// without the read lock, since only writers change them.
	w sync.Mutex

	// m guards the fields below against readers.
	m sync.RWMutex

	// trie maps an exact-cased name to the []*Entity known by it.
	trie     *trie.RuneTrie
	entities map[uuid.UUID]*indexedEntity

	// loaded counts the entities by language, and tooLong their names
	// that have more words than the phrase window.
	loaded  map[string]int
	tooLong map[string]int
}

// NewEntityIndex creates an empty entity index.
func NewEntityIndex(logger *slog.Logger) *EntityIndex {
	return &EntityIndex{
		logger:   logger,
		trie:     trie.NewRuneTrie(),
		entities: make(map[uuid.UUID]*indexedEntity),
		loaded:   make(map[string]int),
		tooLong:  make(map[string]int),
	}
}

// Set adds an entity, replacing the one with the same uuid if there is one.
func (x *EntityIndex) Set(e Entity) {
	x.w.Lock()
	defer x.w.Unlock()

	ie := x.prepare(e)

	x.m.Lock()
	defer x.m.Unlock()

	if old, ok := x.entities[e.UUID]; ok {
		x.remove(x.trie, old)
	}

	x.add(x.trie, ie)
}

// Remove removes the entity with this uuid, and reports whether there was
// one.
func (x *EntityIndex) Remove(id uuid.UUID) bool {
	x.w.Lock()
	defer x.w.Unlock()

	old, ok := x.entities[id]
	if !ok {
		return false
	}

	x.m.Lock()
	defer x.m.Unlock()

	x.remove(x.trie, old)

	return true
}

// ReplaceLanguage replaces every entity in language with entities. An entity
// in entities is taken out of whatever language it was in before, so a
// changed language moves it.
//
// The new state is built into a new trie while checks go on reading the
// current one, and swapped in under the write lock, so the rebuild does not
// block checks for its duration. Memory holds both tries until the swap.
func (x *EntityIndex) ReplaceLanguage(language string, entities []Entity) {
	x.w.Lock()
	defer x.w.Unlock()

	replaced := make(map[uuid.UUID]bool, len(entities))
	for _, e := range entities {
		replaced[e.UUID] = true
	}

	next := NewEntityIndex(x.logger)

	// The writer mutex is held, so the current state cannot change while
	// it is copied.
	for id, ie := range x.entities {
		if ie.Language == language || replaced[id] {
			continue
		}

		next.add(next.trie, ie)
	}

	for _, e := range entities {
		ie := x.prepare(e)

		if old, ok := next.entities[e.UUID]; ok {
			// The same uuid twice in one reload: the last one wins.
			next.remove(next.trie, old)
		}

		next.add(next.trie, ie)
	}

	x.m.Lock()
	defer x.m.Unlock()

	x.trie = next.trie
	x.entities = next.entities
	x.loaded = next.loaded
	x.tooLong = next.tooLong
}

// Lookup returns the entities known by exactly this name, in no particular
// order. The returned slice must not be modified.
func (x *EntityIndex) Lookup(name string) []*Entity {
	x.m.RLock()
	defer x.m.RUnlock()

	return entityTrieGet(x.trie, name)
}

// rlock takes the read lock and returns its release, for a reader that
// looks up many names with lookupLocked. A nil index has nothing to lock.
func (x *EntityIndex) rlock() func() {
	if x == nil {
		return func() {}
	}

	x.m.RLock()

	return x.m.RUnlock
}

// lookupLocked is Lookup for a caller that already holds the read lock. A
// nil index knows no names.
func (x *EntityIndex) lookupLocked(name string) []*Entity {
	if x == nil {
		return nil
	}

	return entityTrieGet(x.trie, name)
}

// Get returns the loaded entity with this uuid.
func (x *EntityIndex) Get(id uuid.UUID) (*Entity, bool) {
	x.m.RLock()
	defer x.m.RUnlock()

	ie, ok := x.entities[id]
	if !ok {
		return nil, false
	}

	return ie.Entity, true
}

// Counts returns the number of entities loaded per language, and per
// language the number of their names that have more words than the phrase
// window and so are never matched.
func (x *EntityIndex) Counts() (loaded, tooLong map[string]int) {
	x.m.RLock()
	defer x.m.RUnlock()

	return maps.Clone(x.loaded), maps.Clone(x.tooLong)
}

// prepare works out the trie keys of an entity: its title and names,
// trimmed, without blanks and duplicates. A name with more words than the
// phrase window holds is kept out of the trie, since no window could ever
// match it, and logged; the entity is still loaded, and matches by its other
// names.
func (x *EntityIndex) prepare(e Entity) *indexedEntity {
	ie := indexedEntity{Entity: &e}

	seen := make(map[string]bool, len(e.Names)+1)

	for _, name := range append([]string{e.Title}, e.Names...) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}

		seen[name] = true

		words, err := PhraseWordCount(name)

		switch {
		case err != nil:
			x.logger.Warn("skip entity name that cannot be segmented",
				"uuid", e.UUID, "language", e.Language, "name", name,
				elephantine.LogKeyError, err)

			continue
		case words == 0:
			continue
		case words > MaxPhraseWords:
			x.logger.Warn("entity name is longer than the phrase window"+
				" and will not be matched",
				"uuid", e.UUID, "language", e.Language, "name", name,
				"words", words, "max_words", MaxPhraseWords)

			ie.tooLong = append(ie.tooLong, name)

			continue
		}

		ie.keys = append(ie.keys, name)
	}

	return &ie
}

// add registers a prepared entity in t and in the index's maps. The caller
// holds the write lock, or owns an index no reader can see.
func (x *EntityIndex) add(t *trie.RuneTrie, ie *indexedEntity) {
	for _, key := range ie.keys {
		entityTrieAdd(t, key, ie.Entity)
	}

	x.entities[ie.UUID] = ie
	x.loaded[ie.Language]++

	if len(ie.tooLong) > 0 {
		x.tooLong[ie.Language] += len(ie.tooLong)
	}
}

// remove takes a registered entity out of t and the index's maps. The caller
// holds the write lock, or owns an index no reader can see.
func (x *EntityIndex) remove(t *trie.RuneTrie, ie *indexedEntity) {
	for _, key := range ie.keys {
		entityTrieRemove(t, key, ie.Entity)
	}

	delete(x.entities, ie.UUID)

	decrement(x.loaded, ie.Language, 1)
	decrement(x.tooLong, ie.Language, len(ie.tooLong))
}

// decrement lowers a count, deleting it when it reaches zero so the map
// only holds the languages that have something in them.
func decrement(counts map[string]int, key string, n int) {
	if n == 0 {
		return
	}

	counts[key] -= n

	if counts[key] <= 0 {
		delete(counts, key)
	}
}

// entityTrieGet returns the entities stored under a name.
func entityTrieGet(t *trie.RuneTrie, key string) []*Entity {
	es, _ := t.Get(key).([]*Entity)

	return es
}

// entityTrieAdd adds an entity to the set stored under a name. The stored
// slice is never changed in place, so a reader holding one stays safe.
func entityTrieAdd(t *trie.RuneTrie, key string, e *Entity) {
	cur := entityTrieGet(t, key)

	next := make([]*Entity, 0, len(cur)+1)
	next = append(next, cur...)
	next = append(next, e)

	t.Put(key, next)
}

// entityTrieRemove removes an entity from the set stored under a name. An
// emptied name is cleared with Put(key, nil) rather than Delete(key), which
// panics on multi-byte UTF-8 keys in dghubble/trie v0.1.0; see trieRemove.
func entityTrieRemove(t *trie.RuneTrie, key string, e *Entity) {
	next := slices.DeleteFunc(slices.Clone(entityTrieGet(t, key)),
		func(c *Entity) bool {
			return c == e
		})

	if len(next) == 0 {
		t.Put(key, nil)

		return
	}

	t.Put(key, next)
}
