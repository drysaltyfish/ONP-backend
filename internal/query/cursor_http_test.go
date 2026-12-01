package query_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestCursorPageMatchesOffsetPage pins the equivalence the shared codec must
// not change: the second page walked by cursor is the second page by offset.
func TestCursorPageMatchesOffsetPage(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 6)

	byOffset := h.get("/v1/tables/"+f.table+"/records?limit=2&offset=2", f.tenant, f.owner)
	if byOffset.status != http.StatusOK {
		t.Fatalf("offset page = %d %s", byOffset.status, byOffset.raw)
	}
	first := h.get("/v1/tables/"+f.table+"/records?limit=2", f.tenant, f.owner)
	cursor, _ := first.body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page carries no next_cursor: %s", first.raw)
	}
	byCursor := h.get("/v1/tables/"+f.table+"/records?limit=2&cursor="+url.QueryEscape(cursor), f.tenant, f.owner)
	if byCursor.status != http.StatusOK {
		t.Fatalf("cursor page = %d %s", byCursor.status, byCursor.raw)
	}
	if got, want := recordIDs(byCursor), recordIDs(byOffset); !equalIDs(got, want) {
		t.Fatalf("cursor page = %v, offset page = %v", got, want)
	}
	if _, present := byCursor.body["total"]; present {
		t.Fatalf("cursor mode must not report a total: %s", byCursor.raw)
	}
}

// TestQueryBodyCursorMatchesOffsetPage checks the same equivalence through
// records:query, whose cursor arrives in the body.
func TestQueryBodyCursorMatchesOffsetPage(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 6)

	byOffset := h.queryRecords(f.table, f.tenant, f.owner, map[string]any{"limit": 2, "offset": 2})
	if byOffset.status != http.StatusOK {
		t.Fatalf("offset query = %d %s", byOffset.status, byOffset.raw)
	}
	first := h.queryRecords(f.table, f.tenant, f.owner, map[string]any{"limit": 2})
	cursor, _ := first.body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first query page carries no next_cursor: %s", first.raw)
	}
	byCursor := h.queryRecords(f.table, f.tenant, f.owner, map[string]any{"limit": 2, "cursor": cursor})
	if byCursor.status != http.StatusOK {
		t.Fatalf("cursor query = %d %s", byCursor.status, byCursor.raw)
	}
	if got, want := recordIDs(byCursor), recordIDs(byOffset); !equalIDs(got, want) {
		t.Fatalf("cursor query = %v, offset query = %v", got, want)
	}
}

// TestCursorRejectsTamperedAndMalformedTokens keeps a forged cursor a 422:
// the cursor is signed, so one flipped byte must not move the read window.
func TestCursorRejectsTamperedAndMalformedTokens(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 3)

	first := h.get("/v1/tables/"+f.table+"/records?limit=2", f.tenant, f.owner)
	cursor, _ := first.body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page carries no next_cursor: %s", first.raw)
	}
	parts := strings.Split(cursor, ".")
	if len(parts) != 3 {
		t.Fatalf("cursor %q does not carry three parts", cursor)
	}

	// One flipped payload byte: the signature no longer covers the body.
	flipped := []byte(parts[1])
	flipped[len(flipped)/2] ^= 0x01
	forged := parts[0] + "." + string(flipped) + "." + parts[2]
	assertInvalidPaginationCursor(t, h.get("/v1/tables/"+f.table+"/records?limit=2&cursor="+url.QueryEscape(forged), f.tenant, f.owner))

	// A valid body with a foreign signature is refused for the same reason.
	swapped := parts[0] + "." + parts[1] + "." + strings.Repeat("A", len(parts[2]))
	assertInvalidPaginationCursor(t, h.get("/v1/tables/"+f.table+"/records?limit=2&cursor="+url.QueryEscape(swapped), f.tenant, f.owner))

	// A token that is not the wire format at all.
	assertInvalidPaginationCursor(t, h.get("/v1/tables/"+f.table+"/records?limit=2&cursor=not-a-cursor", f.tenant, f.owner))
}

func assertInvalidPaginationCursor(t *testing.T, res apiResponse) {
	t.Helper()
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("cursor page = %d %s, want 422 validation.invalid", res.status, res.raw)
	}
}

func equalIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
