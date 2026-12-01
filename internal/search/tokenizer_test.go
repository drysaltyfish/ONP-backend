package search_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/search"
)

// newTokenizer builds a tokenizer over the embedded dictionary, optionally
// loading a business dictionary file exactly like the composition does.
func newTokenizer(t *testing.T, dictPath string) *search.Tokenizer {
	t.Helper()
	tok, err := search.NewTokenizer(search.Options{DictPath: dictPath})
	if err != nil {
		t.Fatalf("build tokenizer: %v", err)
	}
	return tok
}

// hasToken reports whether tokens contains want.
func hasToken(tokens []string, want string) bool {
	for _, token := range tokens {
		if token == want {
			return true
		}
	}
	return false
}

// TestTokensKeepWordsAndDropPunctuation pins the index side of the token space:
// every token carries a letter or a digit, so the space joined form never sends
// punctuation to to_tsvector (spec D7.2).
func TestTokensKeepWordsAndDropPunctuation(t *testing.T) {
	tok := newTokenizer(t, "")
	tokens := tok.Tokens("报销流程，单据！ https://example.com/a?b=1")
	for _, want := range []string{"报销", "流程", "https", "example", "com"} {
		if !hasToken(tokens, want) {
			t.Fatalf("Tokens() = %v, want the word %q", tokens, want)
		}
	}
	for _, token := range tokens {
		if !strings.ContainsFunc(token, func(r rune) bool {
			return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 127
		}) {
			t.Fatalf("Tokens() kept a punctuation token %q: %v", token, tokens)
		}
		if token == " " || token == "，" || token == "！" || token == "." || token == "/" {
			t.Fatalf("Tokens() kept the punctuation %q", token)
		}
	}
	// The same token is indexed once, so the joined string stays short.
	duplicated := tok.Tokens("报销报销报销")
	seen := map[string]int{}
	for _, token := range duplicated {
		seen[token]++
	}
	for token, count := range seen {
		if count > 1 {
			t.Fatalf("Tokens() repeated %q %d times: %v", token, count, duplicated)
		}
	}
}

// TestQueryTokensDropStopWordsAndQuestionFillers pins the conservative filter
// of the query side: the closed lists of function words and question fillers
// never become search terms, so a natural question is not ANDed to nothing.
func TestQueryTokensDropStopWordsAndQuestionFillers(t *testing.T) {
	tok := newTokenizer(t, "")
	got := tok.QueryTokens("怎么申请报销")
	if len(got) != 2 || got[0] != "申请" || got[1] != "报销" {
		t.Fatalf("QueryTokens(%q) = %v, want [申请 报销]", "怎么申请报销", got)
	}
	for _, filler := range []string{"哪些", "怎么", "为什么", "如何", "什么"} {
		if hasToken(tok.QueryTokens(filler), filler) {
			t.Fatalf("QueryTokens(%q) kept the question filler", filler)
		}
	}
	for _, filler := range []string{"的", "了", "有", "是", "在"} {
		if hasToken(tok.QueryTokens(filler), filler) {
			t.Fatalf("QueryTokens(%q) kept the stop word", filler)
		}
	}
}

// TestQueryTokensKeepASingleCharacter locks the single character policy of the
// product: a one character query that is not a function word is searched as a
// term instead of being dropped (docs/search.md).
func TestQueryTokensKeepASingleCharacter(t *testing.T) {
	tok := newTokenizer(t, "")
	if got := tok.QueryTokens("枢"); len(got) != 1 || got[0] != "枢" {
		t.Fatalf("QueryTokens(%q) = %v, want the single character", "枢", got)
	}
	if got := tok.QueryTokens("的"); len(got) != 0 {
		t.Fatalf("QueryTokens(%q) = %v, want no term", "的", got)
	}
}

// TestIndexAndQueryShareOneTokenSpace pins the reason both sides use one
// tokenizer: every query term of a phrase is a token of the indexed text.
func TestIndexAndQueryShareOneTokenSpace(t *testing.T) {
	tok := newTokenizer(t, "")
	indexed := tok.Tokens("网协维枢报销流程说明")
	for _, term := range tok.QueryTokens("网协维枢") {
		if !hasToken(indexed, term) {
			t.Fatalf("query term %q is not an index token of %v", term, indexed)
		}
	}
}

// TestBusinessDictionaryKeepsAProperNounWhole pins SEARCH_DICT_PATH: a business
// word loaded from the dictionary is one token on both sides instead of being
// split into characters.
func TestBusinessDictionaryKeepsAProperNounWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "business.txt")
	if err := os.WriteFile(path, []byte("网协维枢 100000 n\n"), 0o600); err != nil {
		t.Fatalf("write dictionary: %v", err)
	}
	tok := newTokenizer(t, path)
	indexed := tok.Tokens("网协维枢报销流程")
	if !hasToken(indexed, "网协维枢") {
		t.Fatalf("Tokens() = %v, want the dictionary word 网协维枢", indexed)
	}
	if got := tok.QueryTokens("网协维枢"); len(got) != 1 || got[0] != "网协维枢" {
		t.Fatalf("QueryTokens() = %v, want [网协维枢]", got)
	}
}

// TestModelTracksTheDictionary pins the versioned token space: a different
// dictionary is a different search model, which is what triggers a rebuild.
func TestModelTracksTheDictionary(t *testing.T) {
	base := newTokenizer(t, "")
	if base.Model() == "" || !strings.Contains(base.Model(), "rules/") {
		t.Fatalf("Model() = %q, want a versioned token space", base.Model())
	}
	path := filepath.Join(t.TempDir(), "business.txt")
	if err := os.WriteFile(path, []byte("网协维枢 100000 n\n"), 0o600); err != nil {
		t.Fatalf("write dictionary: %v", err)
	}
	withDict := newTokenizer(t, path)
	if withDict.Model() == base.Model() {
		t.Fatalf("a loaded dictionary must change Model(), both are %q", base.Model())
	}
	// The same inputs describe the same token space, so a restart without a
	// change does not rebuild.
	if again := newTokenizer(t, path); again.Model() != withDict.Model() {
		t.Fatalf("Model() is not stable: %q vs %q", again.Model(), withDict.Model())
	}
}

// TestDefaultIsTheProcessWideTokenizer pins the single construction: the
// service gets one tokenizer per process and every request shares it.
func TestDefaultIsTheProcessWideTokenizer(t *testing.T) {
	first, err := search.Default()
	if err != nil {
		t.Fatalf("Default(): %v", err)
	}
	second, err := search.Default()
	if err != nil {
		t.Fatalf("Default() again: %v", err)
	}
	if first != second {
		t.Fatalf("Default() built a second tokenizer")
	}
}
