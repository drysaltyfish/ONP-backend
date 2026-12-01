// Package search owns the full-table search of the M2 presentation milestone:
// the process-wide tokenizer, the derived record_search index every record
// write maintains, and the background rebuild that keeps the index inside the
// token space of the running process.
//
// The package never reads records on the query path: the search endpoint lives
// in the record read slice (internal/query), which reuses the same projection,
// field trimming and row predicate as the record list. What this package owns is
// the token space (gse) and the index (record_search).
//
// See .scratch/m2-presentation/issues/17-search.md and spec.md D7.2/D7.3.
package search

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"unicode"

	"github.com/go-ego/gse"
)

const (
	// EnvDictPath names the optional business dictionary file. When it is set,
	// its words are added to the embedded dictionary before the tokenizer is
	// shared, so a business name stays one token on both the index and the query
	// side. A malformed file fails startup instead of silently searching a
	// smaller dictionary.
	EnvDictPath = "SEARCH_DICT_PATH"

	// RulesVersion identifies the token filter and query rules below. Changing
	// the punctuation filter, the stop word list or the question filler list must
	// bump it: the model version stored per tenant carries it, so a bump is what
	// makes an existing index rebuild instead of being searched with rules it was
	// not built with.
	RulesVersion = "1"

	// maxTokensPerField bounds one indexed field. A record_search row is a text
	// column under a GIN expression index; a pathological cell (a pasted
	// document) must not turn into a megabyte of lexemes. The cut happens at a
	// token boundary and is logged by the caller when it applies.
	maxTokensPerField = 4000
	// maxTokenBytes is the matching byte bound of one indexed field.
	maxTokenBytes = 64 * 1024
)

// stopTokens are the function words a natural language query carries. They are
// kept out of the query terms only: the index keeps them, because the index is
// also what a phrase query with a stop word would have to match.
var stopTokens = map[string]struct{}{
	"的": {}, "了": {}, "有": {}, "是": {}, "在": {},
}

// questionFillers are the question words of a natural language query
// ("怎么申请报销"). Filtering them is what keeps an AND query from collapsing to
// zero results; the list stays closed and conservative (spec D7.2).
var questionFillers = map[string]struct{}{
	"哪些": {}, "怎么": {}, "为什么": {}, "如何": {}, "什么": {},
	"哪": {}, "吗": {}, "呢": {}, "谁": {}, "多少": {}, "多久": {},
}

// Options are the construction inputs of one tokenizer.
type Options struct {
	// DictPath is the optional business dictionary file (SEARCH_DICT_PATH).
	DictPath string
}

// Tokenizer turns text into the token space of the index and of a query. One
// tokenizer is built per process and shared: the index writer and the query
// path must tokenize identically, and a per request segmenter would be both
// slow and a second token space (spec D7.2).
type Tokenizer struct {
	seg *gse.Segmenter
	// dict is the short hash of the business dictionary, or "embedded" when
	// none is loaded.
	dict  string
	model string
}

// NewTokenizer builds a tokenizer over the embedded dictionary, optionally
// loading a business dictionary file. SkipSubSeg is set before the dictionary
// is loaded: the sub-token index is only used by the search mode, and skipping
// it saves most of the dictionary memory (spec D7.2).
func NewTokenizer(opts Options) (*Tokenizer, error) {
	seg := &gse.Segmenter{SkipLog: true, SkipSubSeg: true}
	if err := seg.LoadDictEmbed(); err != nil {
		return nil, fmt.Errorf("search: load the embedded dictionary: %w", err)
	}
	dict := "embedded"
	if path := strings.TrimSpace(opts.DictPath); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("search: read %s: %w", EnvDictPath, err)
		}
		if err := seg.LoadDictStr(string(raw)); err != nil {
			return nil, fmt.Errorf("search: load %s: %w", EnvDictPath, err)
		}
		dict = hashDictionary(raw)
	}
	return &Tokenizer{seg: seg, dict: dict, model: modelOf(dict)}, nil
}

var (
	defaultOnce sync.Once
	defaultTok  *Tokenizer
	defaultErr  error
)

// Default returns the process-wide tokenizer, building it once. Composition
// calls it at startup so a broken dictionary fails the process instead of the
// first search.
func Default() (*Tokenizer, error) {
	defaultOnce.Do(func() {
		defaultTok, defaultErr = NewTokenizer(Options{DictPath: os.Getenv(EnvDictPath)})
	})
	return defaultTok, defaultErr
}

// Model is the identity of the token space: the tokenizer version, the
// dictionary hash and the rules version. A stored model that differs from it
// means the index was built by another tokenizer, so it is rebuilt (D7.3).
func (t *Tokenizer) Model() string {
	if t == nil {
		return ""
	}
	return t.model
}

// dictionaryHash is the short hash of the business dictionary in use.
func (t *Tokenizer) dictionaryHash() string {
	if t == nil {
		return ""
	}
	return t.dict
}

// Tokens segments one cell value into the index token space. Tokens are
// de-duplicated, keep their first-seen order and never carry punctuation: the
// storage form is these tokens joined with spaces (spec D7.2).
func (t *Tokenizer) Tokens(text string) []string {
	if t == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	cut := t.seg.Cut(text)
	out := make([]string, 0, len(cut))
	seen := make(map[string]struct{}, len(cut))
	bytes := 0
	for _, token := range cut {
		if !meaningful(token) {
			continue
		}
		if _, duplicate := seen[token]; duplicate {
			continue
		}
		if len(out) >= maxTokensPerField || bytes+len(token) > maxTokenBytes {
			break
		}
		seen[token] = struct{}{}
		out = append(out, token)
		bytes += len(token) + 1
	}
	return out
}

// QueryTokens segments one query and drops the function words and question
// fillers. An empty result means the query carried no search term at all, which
// the caller answers with an empty result instead of an empty tsquery.
func (t *Tokenizer) QueryTokens(query string) []string {
	tokens := t.Tokens(query)
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if _, stop := stopTokens[token]; stop {
			continue
		}
		if _, filler := questionFillers[token]; filler {
			continue
		}
		out = append(out, token)
	}
	return out
}

// meaningful reports whether a token carries a searchable character. A token
// made of whitespace, punctuation or symbols can never match the same string in
// another cell, so it is not indexed and not searched.
func meaningful(token string) bool {
	for _, r := range token {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// hashDictionary is the short hex hash of one dictionary file.
func hashDictionary(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// modelOf renders the versioned token space.
func modelOf(dict string) string {
	version := strings.TrimSpace(strings.SplitN(gse.GetVersion(), ",", 2)[0])
	return "gse/" + version + "+dict/" + dict + "+rules/" + RulesVersion
}
