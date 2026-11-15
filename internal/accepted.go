package internal

import (
	"fmt"
	"strings"
)

// MaxAcceptedPhrases is the most phrases a TextRequest may list as accepted.
// A client sends its list with every check of a document, so the bound is
// generous for a document's worth of accepted names, but stops a request
// from making Check build an arbitrarily large set.
const MaxAcceptedPhrases = 1000

// MaxAcceptedPhraseBytes is the longest an accepted phrase may be, in bytes.
// Five words fit in it with room to spare; the bound exists so that counting
// a phrase's words never reads an unbounded string.
const MaxAcceptedPhraseBytes = 512

// AcceptedLimitError reports an accepted list that breaks one of the limits
// a client can check for itself: the number of phrases, or the length of one
// phrase in bytes. Its message reads as a continuation of the field name,
// "accepted".
type AcceptedLimitError struct {
	msg string
}

func (e *AcceptedLimitError) Error() string {
	return e.msg
}

// AcceptedPhrases is the set of words and phrases a caller has accepted
// locally, case-folded. It applies to every text of one request and is never
// stored. A nil set accepts nothing.
type AcceptedPhrases struct {
	set map[string]struct{}
}

// NewAcceptedPhrases builds the set of accepted phrases for a request. It
// returns an *AcceptedLimitError if there are more than MaxAcceptedPhrases
// phrases or a phrase is longer than MaxAcceptedPhraseBytes.
//
// Surrounding whitespace is trimmed, and a phrase without words is dropped.
// A phrase with more words than MaxPhraseWords is dropped too, and counted in
// the returned number of ignored phrases: the phrase window can never match
// it as a unit. It is ignored rather than refused because a client cannot
// count words the way the segmenter does, so it cannot tell such a phrase
// apart in advance, and refusing it would fail every check of the document
// over one acceptance.
func NewAcceptedPhrases(phrases []string) (*AcceptedPhrases, int, error) {
	if len(phrases) == 0 {
		return nil, 0, nil
	}

	if len(phrases) > MaxAcceptedPhrases {
		return nil, 0, &AcceptedLimitError{msg: fmt.Sprintf(
			"has %d phrases, more than the %d allowed",
			len(phrases), MaxAcceptedPhrases)}
	}

	a := AcceptedPhrases{
		set: make(map[string]struct{}, len(phrases)),
	}

	var ignored int

	for i, p := range phrases {
		if len(p) > MaxAcceptedPhraseBytes {
			return nil, 0, &AcceptedLimitError{msg: fmt.Sprintf(
				"phrase %d is %d bytes, more than the %d allowed",
				i+1, len(p), MaxAcceptedPhraseBytes)}
		}

		p = strings.TrimSpace(p)

		n, err := PhraseWordCount(p)
		if err != nil {
			return nil, 0, fmt.Errorf(
				"count words in accepted phrase %d: %w", i+1, err)
		}

		if n == 0 {
			continue
		}

		if n > MaxPhraseWords {
			ignored++

			continue
		}

		a.set[foldKey(p)] = struct{}{}
	}

	if len(a.set) == 0 {
		return nil, ignored, nil
	}

	return &a, ignored, nil
}

// Contains reports whether text, compared case-insensitively, is accepted.
func (a *AcceptedPhrases) Contains(text string) bool {
	if a == nil {
		return false
	}

	return a.containsFolded(foldKey(text))
}

// containsFolded reports whether a text already case-folded with foldKey is
// accepted.
func (a *AcceptedPhrases) containsFolded(folded string) bool {
	if a == nil {
		return false
	}

	_, ok := a.set[folded]

	return ok
}
