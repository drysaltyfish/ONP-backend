package search

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestFragmentsLocateTheTermWithContext pins the highlight shape: a plain text
// fragment around the first occurrence, with the term intact, bounded by the
// configured context and marked as a cut when the surrounding text was dropped.
func TestFragmentsLocateTheTermWithContext(t *testing.T) {
	text := strings.Repeat("前期准备。", 20) + "网协维枢报销流程" + strings.Repeat("后续跟进。", 20)
	found := fragments(text, []string{"网协", "报销"}, 12, 3)
	if len(found) == 0 {
		t.Fatalf("Fragments() returned nothing for a matching text")
	}
	if !strings.Contains(found[0], "网协维枢报销流程") {
		t.Fatalf("first fragment = %q, want the matched text", found[0])
	}
	if !strings.HasPrefix(found[0], "…") || !strings.HasSuffix(found[0], "…") {
		t.Fatalf("fragment = %q, want both ends marked as cut", found[0])
	}
	if utf8.RuneCountInString(found[0]) > 2*12+utf8.RuneCountInString("网协维枢报销流程")+2 {
		t.Fatalf("fragment %q is longer than the bounded context", found[0])
	}
}

// TestFragmentsAreEmptyWithoutAMatch keeps a non-matching field out of the
// response instead of sending a fragment of unrelated text.
func TestFragmentsAreEmptyWithoutAMatch(t *testing.T) {
	if got := fragments("完全无关的内容", []string{"报销"}, 12, 3); len(got) != 0 {
		t.Fatalf("Fragments() = %v, want no fragment", got)
	}
	if got := fragments("", []string{"报销"}, 12, 3); len(got) != 0 {
		t.Fatalf("Fragments(\"\") = %v, want no fragment", got)
	}
}

// TestFragmentsMatchLatinTextCaseInsensitively keeps a lower-cased index token
// able to highlight its original spelling.
func TestFragmentsMatchLatinTextCaseInsensitively(t *testing.T) {
	found := fragments("Quarterly Report of ONP", []string{"onp"}, 8, 2)
	if len(found) != 1 || !strings.Contains(found[0], "ONP") {
		t.Fatalf("Fragments() = %v, want the original spelling ONP", found)
	}
}

// TestFragmentsCapAndDeduplicate pins the response bound: one fragment per
// occurrence up to the limit, and never two overlapping pieces of one region.
func TestFragmentsCapAndDeduplicate(t *testing.T) {
	text := "报销单据一号。报销单据二号。报销单据三号。报销单据四号。"
	got := fragments(text, []string{"报销"}, 4, 2)
	if len(got) != 2 {
		t.Fatalf("Fragments() returned %d fragments, want the cap of 2: %v", len(got), got)
	}
	if got[0] == got[1] {
		t.Fatalf("Fragments() repeated the same fragment: %v", got)
	}
}
