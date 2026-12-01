package search

import (
	"strings"
	"unicode/utf8"
)

// fragments locates the query terms in one stored text value and returns the
// highlight pieces of the response: a plain fragment around each hit, at most
// maxFragments of them, at most radius runes of context on each side. The match
// runs in Go instead of ts_headline so the fragment is built from the derived
// text the caller may already read, with no second tokenizer in the database
// (spec D7.2).
//
// Matching is case-insensitive and keeps the original spelling: the index is
// lower-cased, the fragment is not. Overlapping occurrences share one fragment,
// and a fragment whose context was cut at either end is marked with an ellipsis.
func fragments(text string, terms []string, radius, maxFragments int) []string {
	if text == "" || len(terms) == 0 || maxFragments <= 0 {
		return nil
	}
	if radius < 0 {
		radius = 0
	}
	haystack := strings.ToLower(text)
	// runeOffset converts a byte offset of the lower-cased text into a rune
	// offset, because the context is counted in characters, not bytes.
	runeAt := func(byteOffset int) int { return utf8.RuneCountInString(haystack[:byteOffset]) }
	runes := []rune(text)
	total := len(runes)

	type span struct{ start, end int }
	spans := make([]span, 0, maxFragments)
	for _, term := range terms {
		needle := strings.ToLower(strings.TrimSpace(term))
		if needle == "" {
			continue
		}
		from := 0
		for len(spans) < maxFragments {
			at := strings.Index(haystack[from:], needle)
			if at < 0 {
				break
			}
			start := runeAt(from + at)
			end := start + utf8.RuneCountInString(needle)
			spans = append(spans, span{start: start, end: end})
			from += at + len(needle)
		}
		if len(spans) >= maxFragments {
			break
		}
	}
	if len(spans) == 0 {
		return nil
	}

	out := make([]string, 0, len(spans))
	for _, s := range spans {
		start := s.start - radius
		if start < 0 {
			start = 0
		}
		end := s.end + radius
		if end > total {
			end = total
		}
		if len(out) > 0 {
			// Overlapping context is one region, not two fragments of the same
			// sentence: the caller only needs each hit once.
			last := out[len(out)-1]
			if strings.Contains(last, string(runes[start:end])) {
				continue
			}
		}
		fragment := string(runes[start:end])
		if start > 0 {
			fragment = "…" + fragment
		}
		if end < total {
			fragment += "…"
		}
		out = append(out, fragment)
	}
	return out
}

// The highlight bounds of the search response: the fragment carries at most this
// many characters of context on each side, and one field contributes at most
// this many fragments (spec D7.2: the highlight is built in Go).
const (
	highlightRadius       = 24
	highlightMaxFragments = 3
)
