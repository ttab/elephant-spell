package internal

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/blevesearch/segment"
	"github.com/dghubble/trie"
	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/hunspell"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine"
)

type Phrase struct {
	Text           string
	Description    string
	CommonMistakes []string
	Level          postgres.EntryLevel
	Forms          map[string]string
	// Status mirrors the custom entry's moderation status (e.g. "accepted" or
	// "pending"). It is surfaced on corrections so clients can flag matches
	// based on unreviewed entries.
	Status string
	// CaseSensitive controls whether the entry only matches with its exact
	// casing. When false (the default) the text, common mistakes and forms are
	// matched case-insensitively, and suggestions take on the leading-capital
	// style of the matched input.
	CaseSensitive bool
	// Guards are optional context conditions: the entry is only flagged when the
	// neighbouring words satisfy them. Cheap to evaluate since the trie has
	// already located the match.
	Guards guards
}

// SpellcheckOption configures a Spellcheck.
type SpellcheckOption func(s *Spellcheck)

// WithMaxExpansions sets the most strings an entry's common mistakes may
// expand to, all of its patterns together. The default is
// DefaultMaxExpansions.
func WithMaxExpansions(n int) SpellcheckOption {
	return func(s *Spellcheck) {
		s.maxExpansions = n
	}
}

// WithEntityIndex sets the entity index whose names Check recognises. The
// index is shared by every spellchecker in the process; without one, Check
// recognises no entities.
func WithEntityIndex(x *EntityIndex) SpellcheckOption {
	return func(s *Spellcheck) {
		s.entities = x
	}
}

// WithSpellcheckLogger sets the logger that reports common mistakes
// AddPhrase skips. The default is slog.Default().
func WithSpellcheckLogger(logger *slog.Logger) SpellcheckOption {
	return func(s *Spellcheck) {
		s.logger = logger
	}
}

func NewSpellcheck(
	lang string, checker *hunspell.Checker, opts ...SpellcheckOption,
) (*Spellcheck, error) {
	s := Spellcheck{
		lang:          lang,
		logger:        slog.Default(),
		maxExpansions: DefaultMaxExpansions,
		trie:          trie.NewRuneTrie(),
		mistakeTrie:   trie.NewRuneTrie(),
		ciTrie:        trie.NewRuneTrie(),
		ciMistakeTrie: trie.NewRuneTrie(),
		entries:       make(map[string]*Phrase),
		words:         make(map[string]*wordClaim),
		hunspell:      checker,
		rules:         make(map[int64]*compiledRule),
	}

	for _, opt := range opts {
		opt(&s)
	}

	return &s, nil
}

type Spellcheck struct {
	lang   string
	logger *slog.Logger
	// maxExpansions is the most strings an entry's common mistakes may
	// expand to.
	maxExpansions int
	m             sync.RWMutex
	// trie and mistakeTrie hold case-sensitive entries, keyed by exact text.
	// Every key holds a []*Phrase of all the entries that claim it.
	trie        *trie.RuneTrie
	mistakeTrie *trie.RuneTrie
	// ciTrie and ciMistakeTrie hold case-insensitive entries, keyed by their
	// case-folded text so lookups can match any casing.
	ciTrie        *trie.RuneTrie
	ciMistakeTrie *trie.RuneTrie
	// entries holds every loaded entry by its exact database text, which is
	// what identifies an entry: the primary key is (language, entry) and
	// case-sensitive, so "Polen" and "polen" are two entries.
	entries map[string]*Phrase
	// words reference-counts the words the entries have added to hunspell.
	words    map[string]*wordClaim
	hunspell *hunspell.Checker
	// rules holds user-defined pattern rules keyed by rule id.
	rules map[int64]*compiledRule
	// entities is the process-wide entity index, or nil when no entities
	// are recognised.
	entities *EntityIndex
}

// AddRule compiles and registers a user-defined rule, replacing any existing
// rule with the same id.
func (s *Spellcheck) AddRule(def RuleDef) error {
	r, err := compileRule(def)
	if err != nil {
		return fmt.Errorf("compile rule %d: %w", def.ID, err)
	}

	s.m.Lock()
	s.rules[def.ID] = r
	s.m.Unlock()

	return nil
}

// RemoveRule drops a user-defined rule by id.
func (s *Spellcheck) RemoveRule(id int64) {
	s.m.Lock()
	delete(s.rules, id)
	s.m.Unlock()
}

// ctxCheckInterval is how many phrases the trie pass matches between checks of
// the context.
const ctxCheckInterval = 1024

// candidateMatch is a potential correction together with its byte span in the
// source, so overlapping matches can be resolved before they are reported.
type candidateMatch struct {
	start int
	end   int
	entry *spell.MisspelledEntry
	// entity is set on an entity recognition, whose entry merges with any
	// other correction reported for the same text.
	entity bool
}

// ruleCandidates runs the user rules over the text and returns every match as a
// candidate with its span. It returns the context's error if the context ends
// between two rules. The caller must hold at least a read lock.
func (s *Spellcheck) ruleCandidates(
	ctx context.Context, text string, withSuggestions bool,
) ([]candidateMatch, error) {
	if len(s.rules) == 0 {
		return nil, nil
	}

	var cands []candidateMatch

	for _, r := range s.rules {
		err := ctx.Err()
		if err != nil {
			return nil, err
		}

		for _, m := range matchRule(text, r) {
			level := s.correctionLevel(r.level, "rule", r.name)

			e := spell.MisspelledEntry{
				Text:   text[m.start:m.end],
				Level:  level,
				Status: r.status,
			}

			if withSuggestions && m.suggestion != "" {
				e.Suggestions = append(e.Suggestions, &spell.Suggestion{
					Text:        m.suggestion,
					Description: r.description,
				})
			}

			cands = append(cands, candidateMatch{
				start: m.start, end: m.end, entry: &e,
			})
		}
	}

	return cands, nil
}

// resolveLongest applies longest-match-wins: it returns a keep flag per
// candidate, accepting matches from longest to shortest and dropping any that
// overlap an already-accepted, strictly longer match. Equal-length overlaps are
// both kept (e.g. a word that is valid yet also carries a softer suggestion).
// Ties break towards the earlier candidate. Candidates are never empty.
//
// The candidates are taken one length at a time, longest first. A candidate
// is kept if it overlaps none of the matches accepted at greater lengths,
// which is the same as not overlapping the area they cover; the matches it
// keeps are added to that area once its whole length has been taken, so that
// equal-length matches never suppress each other. The area is tracked over
// the segments between the candidates' distinct offsets, which keeps the
// whole resolution at O(n log n).
func resolveLongest(cands []candidateMatch) []bool {
	keep := make([]bool, len(cands))

	points := make([]int, 0, 2*len(cands))
	for _, c := range cands {
		points = append(points, c.start, c.end)
	}

	slices.Sort(points)
	points = slices.Compact(points)

	segmentOf := func(offset int) int {
		i, _ := slices.BinarySearch(points, offset)

		return i
	}

	area := newCoverage(len(points))

	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}

	slices.SortStableFunc(order, func(a, b int) int {
		la := cands[a].end - cands[a].start

		lb := cands[b].end - cands[b].start
		if la != lb {
			return lb - la
		}

		return a - b
	})

	for lo := 0; lo < len(order); {
		clen := cands[order[lo]].end - cands[order[lo]].start

		hi := lo
		for hi < len(order) &&
			cands[order[hi]].end-cands[order[hi]].start == clen {
			hi++
		}

		for _, idx := range order[lo:hi] {
			c := cands[idx]

			keep[idx] = !area.any(segmentOf(c.start), segmentOf(c.end))
		}

		for _, idx := range order[lo:hi] {
			if keep[idx] {
				c := cands[idx]

				area.cover(segmentOf(c.start), segmentOf(c.end))
			}
		}

		lo = hi
	}

	return keep
}

// coverage tracks which of n segments are covered, with covering and
// querying a range of segments in O(log n) per segment changed or query.
type coverage struct {
	// counts is a Fenwick tree over the covered segments.
	counts []int
	// next[i] leads to the first uncovered segment at or after i, so that
	// covering a range only visits each segment once.
	next []int
}

func newCoverage(n int) *coverage {
	next := make([]int, n+1)
	for i := range next {
		next[i] = i
	}

	return &coverage{
		counts: make([]int, n+1),
		next:   next,
	}
}

// uncovered returns the first uncovered segment at or after i.
func (c *coverage) uncovered(i int) int {
	root := i
	for c.next[root] != root {
		root = c.next[root]
	}

	for c.next[i] != root {
		c.next[i], i = root, c.next[i]
	}

	return root
}

// cover marks the segments lo to hi-1 as covered.
func (c *coverage) cover(lo, hi int) {
	for i := c.uncovered(lo); i < hi; i = c.uncovered(i) {
		for j := i + 1; j < len(c.counts); j += j & -j {
			c.counts[j]++
		}

		c.next[i] = i + 1
	}
}

// coveredBefore returns the number of covered segments before i.
func (c *coverage) coveredBefore(i int) int {
	var n int

	for ; i > 0; i -= i & -i {
		n += c.counts[i]
	}

	return n
}

// any reports whether any of the segments lo to hi-1 is covered.
func (c *coverage) any(lo, hi int) bool {
	return c.coveredBefore(hi)-c.coveredBefore(lo) > 0
}

// runeOffsets converts byte offsets in a text to rune offsets.
type runeOffsets struct {
	bytes []int
	runes []int
}

// newRuneOffsets counts the runes before each of the byte offsets in one
// pass over the text.
func newRuneOffsets(text string, offsets []int) *runeOffsets {
	slices.Sort(offsets)
	offsets = slices.Compact(offsets)

	runes := make([]int, len(offsets))

	var pos, n int

	for i, o := range offsets {
		n += utf8.RuneCountInString(text[pos:o])
		pos = o
		runes[i] = n
	}

	return &runeOffsets{bytes: offsets, runes: runes}
}

// at returns the rune offset of a byte offset given to newRuneOffsets.
func (r *runeOffsets) at(offset int) int64 {
	i, _ := slices.BinarySearch(r.bytes, offset)

	return int64(r.runes[i])
}

// spanKey identifies a span reported for an entry text.
type spanKey struct {
	text       string
	start, end int64
}

// ruleSuggestions returns the suggestions produced by matching the rules
// against a phrase, used for on-demand suggestion lookups. The caller must hold
// at least a read lock.
func (s *Spellcheck) ruleSuggestions(text string) []*spell.Suggestion {
	var out []*spell.Suggestion

	add := func(r *compiledRule) {
		for _, m := range matchRule(text, r) {
			if m.suggestion != "" {
				out = append(out, &spell.Suggestion{
					Text:        m.suggestion,
					Description: r.description,
				})
			}
		}
	}

	for _, r := range s.rules {
		add(r)
	}

	return out
}

// leadingCaseVariants returns every miscasing of text formed by lowercasing the
// leading letter of one or more capitalised words (excluding the original). For
// "Mexico City" that is "mexico City", "Mexico city" and "mexico city".
func leadingCaseVariants(text string) []string {
	runes := []rune(text)

	var starts []int // rune indices of upper-case word-leading letters

	inWord := false

	for i, r := range runes {
		letter := unicode.IsLetter(r)

		switch {
		case letter && !inWord:
			if unicode.IsUpper(r) {
				starts = append(starts, i)
			}

			inWord = true
		case !letter:
			inWord = false
		}
	}

	// Bound the combinatorial expansion; proper nouns are short.
	if len(starts) == 0 || len(starts) > 6 {
		return nil
	}

	var out []string

	for mask := 1; mask < (1 << len(starts)); mask++ {
		v := make([]rune, len(runes))
		copy(v, runes)

		for b := range starts {
			if mask&(1<<b) != 0 {
				v[starts[b]] = unicode.ToLower(v[starts[b]])
			}
		}

		out = append(out, string(v))
	}

	return out
}

// dedupeStrings returns in-order unique values.
func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))

	var out []string

	for _, s := range in {
		if seen[s] {
			continue
		}

		seen[s] = true

		out = append(out, s)
	}

	return out
}

// foldKey normalises a key for case-insensitive matching.
func foldKey(s string) string {
	return strings.ToLower(s)
}

// tries returns the valid-phrase and mistake tries plus the key normaliser to
// use for a phrase, depending on whether it is case-sensitive.
func (s *Spellcheck) tries(caseSensitive bool) (
	valid, mistake *trie.RuneTrie, key func(string) string,
) {
	if caseSensitive {
		return s.trie, s.mistakeTrie, func(x string) string {
			return x
		}
	}

	return s.ciTrie, s.ciMistakeTrie, foldKey
}

// wordClaim tracks the entries that have added a word to hunspell.
type wordClaim struct {
	// refs is the number of entries claiming the word.
	refs int
	// known records that hunspell already accepted the word before the first
	// claim, typically because it is in the base dictionary. Such a word is
	// never added or removed: hunspell's Remove marks a word forbidden, so
	// removing it would make a base dictionary word, and its inflections,
	// misspelled.
	known bool
}

// claimWord registers an entry's claim on a word, adding it to hunspell on
// the first claim unless hunspell already accepts it.
func (s *Spellcheck) claimWord(word string) {
	c, ok := s.words[word]
	if !ok {
		// The update has to be applied whatever the caller's
		// context, so this waits for a handle without a deadline.
		known, err := s.hunspell.Spell(context.Background(), word)
		if err != nil {
			// Spell only fails when its context ends, and this
			// one never does.
			panic(fmt.Errorf("check word %q: %w", word, err))
		}

		c = &wordClaim{known: known}
		s.words[word] = c

		if !c.known {
			s.hunspell.Add(word)
		}
	}

	c.refs++
}

// releaseWord drops an entry's claim on a word, removing it from hunspell when
// the last claim on a word the entries added goes away.
func (s *Spellcheck) releaseWord(word string) {
	c, ok := s.words[word]
	if !ok {
		return
	}

	c.refs--
	if c.refs > 0 {
		return
	}

	delete(s.words, word)

	if !c.known {
		s.hunspell.Remove(word)
	}
}

// hunspellWords returns the words a phrase adds to hunspell: its text and the
// targets of its forms, each once.
func hunspellWords(p *Phrase) []string {
	words := []string{p.Text}

	for _, correct := range p.Forms {
		words = append(words, correct)
	}

	return dedupeStrings(words)
}

// trieGet returns the entries stored under a key.
func trieGet(t *trie.RuneTrie, key string) []*Phrase {
	ps, _ := t.Get(key).([]*Phrase)

	return ps
}

// trieAdd adds an entry to the set stored under a key.
func trieAdd(t *trie.RuneTrie, key string, p *Phrase) {
	cur := trieGet(t, key)
	if slices.Contains(cur, p) {
		return
	}

	next := make([]*Phrase, 0, len(cur)+1)
	next = append(next, cur...)
	next = append(next, p)

	t.Put(key, next)
}

// trieRemove removes an entry from the set stored under a key, leaving any
// other entries on the key in place. An emptied key is cleared with
// Put(key, nil) instead of Delete(key) to work around a bug in dghubble/trie
// v0.1.0 where RuneTrie.Delete panics on multi-byte UTF-8 keys.
func trieRemove(t *trie.RuneTrie, key string, p *Phrase) {
	cur := trieGet(t, key)
	if !slices.Contains(cur, p) {
		return
	}

	next := slices.DeleteFunc(slices.Clone(cur), func(e *Phrase) bool {
		return e == p
	})

	if len(next) == 0 {
		t.Put(key, nil)

		return
	}

	t.Put(key, next)
}

// clearPhrase removes a stored entry's trie keys and hunspell claims. Other
// entries sharing a key or a word are left in place.
func (s *Spellcheck) clearPhrase(p *Phrase) {
	valid, mistake, key := s.tries(p.CaseSensitive)

	trieRemove(valid, key(p.Text), p)

	for _, cm := range p.CommonMistakes {
		trieRemove(mistake, key(cm), p)
	}

	for form, correct := range p.Forms {
		trieRemove(valid, key(correct), p)
		trieRemove(mistake, key(form), p)
	}

	for _, w := range hunspellWords(p) {
		s.releaseWord(w)
	}

	delete(s.entries, p.Text)
}

// AddPhrase adds an entry, replacing the entry with the same exact text if
// there is one.
//
// The common mistakes are expanded to at most the spellchecker's expansion
// limit in total. A common mistake that cannot be parsed, or that would take
// the entry over the limit, is skipped and logged.
func (s *Spellcheck) AddPhrase(p Phrase) {
	s.m.Lock()
	defer s.m.Unlock()

	var commonMistakes []string

	budget := s.maxExpansions

	// Expand the common mistakes to get all permutations.
	for _, cm := range p.CommonMistakes {
		expanded, err := Expand(cm, budget)
		if err != nil {
			s.logger.Warn("skip common mistake that cannot be expanded",
				"language", s.lang, "entry", p.Text,
				"common_mistake", cm, elephantine.LogKeyError, err)

			continue
		}

		budget -= len(expanded)

		commonMistakes = append(commonMistakes, expanded...)
	}

	// A case-sensitive entry is a fixed-casing form (typically a proper noun).
	// Treat the leading-letter miscasings as implicit common mistakes — both of
	// the correct form and of each listed mistake, so the casing correction is
	// symmetric — e.g. "mexico city"/"Mexico city" are corrected to
	// "Mexico City". The variants don't count towards the expansion limit,
	// but leadingCaseVariants makes at most 63 of each phrase, so an entry
	// has at most 64 × (limit + 1) mistake keys from its text and patterns.
	if p.CaseSensitive {
		var variants []string

		for _, base := range append([]string{p.Text}, commonMistakes...) {
			variants = append(variants, leadingCaseVariants(base)...)
		}

		commonMistakes = append(commonMistakes, variants...)
	}

	// Never register the correct form itself as a mistake.
	commonMistakes = slices.DeleteFunc(dedupeStrings(commonMistakes),
		func(m string) bool {
			return m == p.Text
		})

	p.CommonMistakes = commonMistakes

	// Claim the new version's words before the old version releases its own,
	// so a word both versions add is never removed from hunspell in between.
	for _, w := range hunspellWords(&p) {
		s.claimWord(w)
	}

	// Remove the previous version of this entry, so updates don't leave stale
	// keys behind.
	if old, ok := s.entries[p.Text]; ok {
		s.clearPhrase(old)
	}

	s.entries[p.Text] = &p

	valid, mistake, key := s.tries(p.CaseSensitive)

	trieAdd(valid, key(p.Text), &p)

	for _, m := range p.CommonMistakes {
		trieAdd(mistake, key(m), &p)
	}

	for form, correct := range p.Forms {
		trieAdd(valid, key(correct), &p)
		trieAdd(mistake, key(form), &p)
	}
}

// RemovePhrase removes the entry with exactly this text.
func (s *Spellcheck) RemovePhrase(text string) {
	s.m.Lock()
	defer s.m.Unlock()

	if old, ok := s.entries[text]; ok {
		s.clearPhrase(old)
	}
}

// lookupMistake returns the entries that have text as a common mistake or
// form, preferring case-sensitive entries, and whether they were found by
// the case-folded key. The caller must hold at least a read lock.
func (s *Spellcheck) lookupMistake(text string) ([]*Phrase, bool) {
	if ps := trieGet(s.mistakeTrie, text); len(ps) > 0 {
		return ps, false
	}

	return trieGet(s.ciMistakeTrie, foldKey(text)), true
}

// phraseSuggestions returns the suggestions an entry makes for a matched
// mistake.
func phraseSuggestions(p *Phrase, text string, ci bool) []*spell.Suggestion {
	var out []*spell.Suggestion

	if containsKey(p.CommonMistakes, text, ci) {
		out = append(out, &spell.Suggestion{
			Text:        matchLeadingCase(p.Text, text, ci),
			Description: p.Description,
		})
	}

	if formVal, isForm := lookupForm(p.Forms, text, ci); isForm {
		out = append(out, &spell.Suggestion{
			Text:        matchLeadingCase(formVal, text, ci),
			Description: p.Description,
		})
	}

	return out
}

// appendSuggestions appends the suggestions whose text is not already in
// list.
func appendSuggestions(
	list []*spell.Suggestion, add ...*spell.Suggestion,
) []*spell.Suggestion {
	for _, sg := range add {
		if slices.ContainsFunc(list, func(e *spell.Suggestion) bool {
			return e.Text == sg.Text
		}) {
			continue
		}

		list = append(list, sg)
	}

	return list
}

// Check checks a text against the entries, the rules, the entity index and,
// unless customOnly is set, hunspell. It stops and returns the context's
// error when the context ends.
//
// Every entity name found in its exact casing is reported at LEVEL_ENTITY
// with its candidates (see entityCandidates), whether or not the text would
// otherwise have been flagged and whatever withSuggestions says: the
// candidates are what the correction is for. A name takes part in
// longest-match resolution and keeps its words from hunspell. customOnly does
// not suppress entities, which are a custom result.
//
// Nothing in accepted is reported. An accepted phrase is a known-good span
// that suppresses shorter corrections overlapping it, no correction whose
// text is accepted is reported, and the words of an accepted phrase never
// reach hunspell. A nil accepted accepts nothing.
func (s *Spellcheck) Check(
	ctx context.Context,
	text string,
	withSuggestions bool,
	customOnly bool,
	accepted *AcceptedPhrases,
) (*spell.Misspelled, error) {
	var res spell.Misspelled

	if text == "" {
		return &res, nil
	}

	// Phone numbers, email addresses and URLs are not words, and the
	// segmenter would hand their pieces to hunspell as if they were. Blank
	// them out before any pass runs, keeping the byte offsets intact so the
	// spans still address the source text.
	source := text
	masked := maskSpans(source, ignoredSpans(source))
	textData := []byte(masked)

	// Spans handled through the tries or accepted by the caller, hidden from
	// the hunspell pass.
	var handled []span

	s.m.RLock()

	var (
		entryCands []candidateMatch
		validCands []candidateMatch
	)

	var (
		ctxErr  error
		phrases int
	)

	// The entity index's read lock is taken once for the whole phrase
	// pass, alongside the spellchecker's own. Entity candidates are
	// worked out once per name in a check.
	unlockEntities := s.entities.rlock()
	entityCands := make(map[string][]*spell.Suggestion)

	err := EachPhrase(textData, MaxPhraseWords, func(m PhraseMatch) bool {
		phrases++

		if phrases%ctxCheckInterval == 0 {
			ctxErr = ctx.Err()
			if ctxErr != nil {
				return false
			}
		}

		text := m.Text
		folded := foldKey(text)

		// Check if the phrase has been marked as valid (case-sensitive exact
		// or case-insensitive folded), make sure that it doesn't get sent to
		// hunspell, but allow continued processing to get further suggestions.
		// A valid phrase is also a (silent) candidate so that, as a known-good
		// span, it suppresses shorter overlapping corrections — e.g. the valid
		// "Mexico City" stops the "Mexico"→"Mexiko" rule from firing inside it.
		// A phrase the caller has accepted is known-good in the same way, for
		// this request only.
		if accepted.containsFolded(folded) ||
			len(trieGet(s.trie, text)) > 0 || len(trieGet(s.ciTrie, folded)) > 0 {
			handled = append(handled, span{start: m.Start, end: m.End})
			validCands = append(validCands,
				candidateMatch{start: m.Start, end: m.End})
		}

		ps, ci := s.lookupMistake(text)

		entry := s.mistakeEntry(ps, masked, m.Start, m.End, text, ci,
			withSuggestions)
		if entry != nil {
			entryCands = append(entryCands, candidateMatch{
				start: m.Start, end: m.End, entry: entry,
			})

			handled = append(handled, span{start: m.Start, end: m.End})
		}

		// An entity name, in its exact casing, is reported whether or
		// not the text would otherwise have been flagged, and claims its
		// span from hunspell like a valid phrase. It joins the entry
		// candidates right after any correction on the same window, and
		// is merged with it when reported.
		ents := s.entities.lookupLocked(text)
		if len(ents) == 0 {
			return true
		}

		cands, ok := entityCands[text]
		if !ok {
			cands = entityCandidates(s.lang, ents)
			entityCands[text] = cands
		}

		entryCands = append(entryCands, candidateMatch{
			start: m.Start, end: m.End, entity: true,
			entry: &spell.MisspelledEntry{
				Text:        text,
				Level:       spell.CorrectionLevel_LEVEL_ENTITY,
				Suggestions: slices.Clip(cands),
			},
		})

		handled = append(handled, span{start: m.Start, end: m.End})

		return true
	})

	unlockEntities()

	// A segmenter error comes first; otherwise the context's, if it ended.
	err = cmp.Or(err, ctxErr)
	if err != nil {
		s.m.RUnlock()

		return nil, fmt.Errorf("match phrases: %w", err)
	}

	// Pattern rules match over the token stream rather than the trie windows,
	// so they run as a separate pass over the whole text.
	ruleCands, err := s.ruleCandidates(ctx, masked, withSuggestions)

	s.m.RUnlock()

	if err != nil {
		return nil, fmt.Errorf("match rules: %w", err)
	}

	// Longest-match-wins: a longer match suppresses any shorter one that
	// overlaps it, so e.g. a "Mexico City" casing correction takes precedence
	// over the "Mexico"→"Mexiko" rule on the same span. Survivors are reported
	// in reading order — entries first, then rules — deduplicated by text
	// (the response carries the spans, not offsets in the text itself).
	combined := make([]candidateMatch, 0,
		len(validCands)+len(entryCands)+len(ruleCands))
	combined = append(combined, validCands...)
	combined = append(combined, entryCands...)
	combined = append(combined, ruleCands...)

	keep := resolveLongest(combined)

	entryStart := len(validCands)
	ruleStart := entryStart + len(entryCands)

	// A correction whose text the caller has accepted is not reported, even
	// where nothing longer suppressed it: an accepted phrase only suppresses
	// strictly shorter matches, so a rule matching exactly the accepted text
	// survives resolution.
	if accepted != nil {
		for i := entryStart; i < len(combined); i++ {
			if keep[i] && accepted.Contains(combined[i].entry.Text) {
				keep[i] = false
			}
		}
	}

	// Emit survivors in reading order, one entry per distinct text, collecting
	// the span of every occurrence so the client can act on the exact positions
	// rather than searching for the text. The map is shared across the entry
	// and rule groups so a text matched by both a dictionary entry and a rule is
	// reported once, with the union of their spans.
	//
	// An entity recognition is the exception to reporting the first
	// correction for a text as it is: it merges with whatever else is
	// reported for the same text, so the one entry carries both the
	// corrections and the entity candidates, at the more urgent level.
	byText := make(map[string]*spell.MisspelledEntry)
	seenSpans := make(map[spanKey]bool)
	entityTexts := make(map[string]bool)

	// Report spans in character (rune) offsets, not bytes, so clients can map
	// them onto their own string model.
	var offsets []int

	for i, c := range combined[entryStart:] {
		if keep[entryStart+i] {
			offsets = append(offsets, c.start, c.end)
		}
	}

	runeOffset := newRuneOffsets(source, offsets)

	emit := func(lo, hi int) {
		for i := lo; i < hi; i++ {
			if !keep[i] {
				continue
			}

			c := combined[i]

			span := &spell.TextSpan{
				Start: runeOffset.at(c.start),
				End:   runeOffset.at(c.end),
			}

			key := spanKey{
				text: c.entry.Text, start: span.Start, end: span.End,
			}

			e, ok := byText[c.entry.Text]

			switch {
			case !ok:
				byText[c.entry.Text] = c.entry
				res.Entries = append(res.Entries, c.entry)
			case c.entity || entityTexts[c.entry.Text]:
				mergeCorrection(e, c.entry)
			}

			if c.entity {
				entityTexts[c.entry.Text] = true
			}

			if seenSpans[key] {
				continue
			}

			seenSpans[key] = true

			if !ok {
				e = c.entry
			}

			e.Spans = append(e.Spans, span)
		}
	}

	emit(entryStart, ruleStart)
	emit(ruleStart, len(combined))

	if customOnly {
		return &res, nil
	}

	// Blank out the occurrences handled through the tries, and only those:
	// the same letters inside another word are still that word's business.
	unhandled := []byte(maskSpans(masked, handled))

	seen := make(map[string]bool)

	err = segmentTokens(unhandled, func(t token) bool {
		if t.Type != segment.Letter {
			return true
		}

		// Hunspell is the slow part, so stop as soon as nobody is
		// waiting for the result.
		ctxErr = ctx.Err()
		if ctxErr != nil {
			return false
		}

		word := string(unhandled[t.Start:t.End])

		if seen[word] {
			return true
		}

		seen[word] = true

		correct, err := s.hunspell.Spell(ctx, word)
		if err != nil {
			ctxErr = err

			return false
		}

		if correct {
			return true
		}

		var suggestions []*spell.Suggestion

		if withSuggestions {
			hs, err := s.hunspell.Suggest(ctx, word)
			if err != nil {
				ctxErr = err

				return false
			}

			suggestions = make([]*spell.Suggestion, len(hs))

			for i, sugg := range hs {
				suggestions[i] = &spell.Suggestion{
					Text: sugg,
				}
			}
		}

		res.Entries = append(res.Entries, &spell.MisspelledEntry{
			Text:        word,
			Suggestions: suggestions,
			Level:       spell.CorrectionLevel_LEVEL_ERROR,
		})

		return true
	})

	err = cmp.Or(err, ctxErr)
	if err != nil {
		return nil, fmt.Errorf("check words: %w", err)
	}

	return &res, nil
}

// Suggestions returns the suggestions for a word or phrase: the entries' and
// the rules', and, unless customOnly is set, hunspell's for a single word. It
// returns the context's error if the context ends while it waits for
// hunspell.
func (s *Spellcheck) Suggestions(
	ctx context.Context, text string, customOnly bool,
) ([]*spell.Suggestion, error) {
	var suggestions []*spell.Suggestion

	s.m.RLock()

	ps, ci := s.lookupMistake(text)

	for _, p := range ps {
		suggestions = appendSuggestions(suggestions,
			phraseSuggestions(p, text, ci)...)
	}

	// Pattern rules can also produce suggestions for the phrase, e.g. a number
	// range typed with a hyphen.
	suggestions = append(suggestions, s.ruleSuggestions(text)...)

	s.m.RUnlock()

	if customOnly {
		return suggestions, nil
	}

	// Don't bother running hunspell for phrases, single words only.
	if strings.Contains(text, " ") {
		return suggestions, nil
	}

	correct, err := s.hunspell.Spell(ctx, text)
	if err != nil {
		return nil, fmt.Errorf("check word: %w", err)
	}

	if correct {
		return suggestions, nil
	}

	hs, err := s.hunspell.Suggest(ctx, text)
	if err != nil {
		return nil, fmt.Errorf("suggest words: %w", err)
	}

	for _, sugg := range hs {
		suggestions = append(suggestions, &spell.Suggestion{
			Text: sugg,
		})
	}

	return suggestions, nil
}

// mistakeEntry builds the correction for an occurrence at source[start:end]
// of a key that the entries ps hold as a common mistake or form, or returns
// nil when every entry's context guards rule the occurrence out. Several
// entries on one key report together: the suggestions of all of them,
// deduplicated by text, and the level and status of the first entry with the
// most severe level.
func (s *Spellcheck) mistakeEntry(
	ps []*Phrase, source string, start, end int, text string, ci bool,
	withSuggestions bool,
) *spell.MisspelledEntry {
	var entry *spell.MisspelledEntry

	for _, p := range ps {
		// Honour the entry's context guards against this occurrence's
		// neighbours. The trie already located the match, so this only
		// looks at the words right next to it. A guarded-out occurrence is
		// skipped; the same phrase elsewhere can still match.
		if !p.Guards.pass(source, start, end) {
			continue
		}

		level := s.correctionLevel(p.Level, "entry", p.Text)

		switch {
		case entry == nil:
			entry = &spell.MisspelledEntry{
				Text:   text,
				Level:  level,
				Status: p.Status,
			}
		case entry.Level != spell.CorrectionLevel_LEVEL_ERROR &&
			level == spell.CorrectionLevel_LEVEL_ERROR:
			entry.Level = level
			entry.Status = p.Status
		}

		if withSuggestions {
			entry.Suggestions = appendSuggestions(entry.Suggestions,
				phraseSuggestions(p, text, ci)...)
		}
	}

	return entry
}

// correctionLevel converts a stored level to the level a correction is
// reported at. A level it does not know is logged and reported as an error,
// the most visible level, rather than as LEVEL_UNSPECIFIED, which a client
// may not render at all.
func (s *Spellcheck) correctionLevel(
	level postgres.EntryLevel, kind, name string,
) spell.CorrectionLevel {
	l, err := entryLevelToRPC(level)
	if err != nil {
		s.logger.Error("report correction with unknown level as an error",
			"language", s.lang, "kind", kind, "name", name,
			elephantine.LogKeyError, err)

		return spell.CorrectionLevel_LEVEL_ERROR
	}

	return l
}

// MaxEntityCandidates is the most candidate entities a recognised name is
// reported with.
const MaxEntityCandidates = 10

// entityCandidates returns the suggestions for a recognised entity name in a
// check in language: the entities in that language if there are any,
// otherwise every entity known by the name, ordered by title and then uuid
// and capped at MaxEntityCandidates. The suggestion is the title verbatim,
// whatever name matched.
//
// Own-language candidates come first by construction, since they are
// returned alone whenever there are any. Candidates with a description are
// deliberately not promoted.
func entityCandidates(language string, ents []*Entity) []*spell.Suggestion {
	pool := make([]*Entity, 0, len(ents))

	for _, e := range ents {
		if strings.EqualFold(e.Language, language) {
			pool = append(pool, e)
		}
	}

	if len(pool) == 0 {
		pool = append(pool, ents...)
	}

	slices.SortFunc(pool, func(a, b *Entity) int {
		return cmp.Or(
			strings.Compare(a.Title, b.Title),
			strings.Compare(a.UUID.String(), b.UUID.String()),
		)
	})

	pool = pool[:min(len(pool), MaxEntityCandidates)]

	out := make([]*spell.Suggestion, len(pool))

	for i, e := range pool {
		out[i] = &spell.Suggestion{
			Text:        e.Title,
			Description: e.Description,
			Uuid:        e.UUID.String(),
			Type:        e.Type,
		}
	}

	return out
}

// levelRank orders correction levels by urgency: an error before an entity,
// an entity before a suggestion.
func levelRank(level spell.CorrectionLevel) int {
	switch level {
	case spell.CorrectionLevel_LEVEL_ERROR:
		return 3
	case spell.CorrectionLevel_LEVEL_ENTITY:
		return 2
	case spell.CorrectionLevel_LEVEL_SUGGESTION:
		return 1
	default:
		return 0
	}
}

// mergeCorrection merges src, reported for the same text as dst, into dst
// when one of them is an entity recognition: dst gets the suggestions it
// does not already have, the more urgent of the two levels, and src's status
// if it has none of its own. Entity candidates share a text and differ by
// uuid, so suggestions are told apart by both.
func mergeCorrection(dst, src *spell.MisspelledEntry) {
	for _, sg := range src.Suggestions {
		if slices.ContainsFunc(dst.Suggestions, func(e *spell.Suggestion) bool {
			return e.Text == sg.Text && e.Uuid == sg.Uuid
		}) {
			continue
		}

		dst.Suggestions = append(dst.Suggestions, sg)
	}

	if levelRank(src.Level) > levelRank(dst.Level) {
		dst.Level = src.Level
	}

	if dst.Status == "" {
		dst.Status = src.Status
	}
}

// containsKey reports whether text matches one of keys, comparing
// case-insensitively when ci is set.
func containsKey(keys []string, text string, ci bool) bool {
	if !ci {
		return slices.Contains(keys, text)
	}

	folded := foldKey(text)

	for _, k := range keys {
		if foldKey(k) == folded {
			return true
		}
	}

	return false
}

// lookupForm finds the replacement for a form key, matching the key
// case-insensitively when ci is set.
func lookupForm(forms map[string]string, text string, ci bool) (string, bool) {
	if forms == nil {
		return "", false
	}

	if !ci {
		v, ok := forms[text]

		return v, ok
	}

	folded := foldKey(text)

	for k, v := range forms {
		if foldKey(k) == folded {
			return v, true
		}
	}

	return "", false
}

// matchLeadingCase adapts a suggestion to the leading-capital style of the
// matched input for case-insensitive matches, so a lowercase entry suggested
// for a sentence-initial word keeps its capital. It is a no-op for
// case-sensitive matches.
func matchLeadingCase(suggestion, input string, ci bool) string {
	if !ci || suggestion == "" || input == "" {
		return suggestion
	}

	in := []rune(input)
	sg := []rune(suggestion)

	if unicode.IsUpper(in[0]) && unicode.IsLower(sg[0]) {
		sg[0] = unicode.ToUpper(sg[0])

		return string(sg)
	}

	return suggestion
}
