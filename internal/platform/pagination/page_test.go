package pagination_test

import (
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

type row struct {
	ID string `json:"id"`
}

func decodePage(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return body
}

func TestNewOffsetPageFillsTotalOnly(t *testing.T) {
	page := pagination.NewOffsetPage([]row{{ID: "a"}}, 3)

	if page.Total == nil || *page.Total != 3 {
		t.Fatalf("total = %v, want 3", page.Total)
	}
	if page.NextCursor != "" {
		t.Fatalf("next_cursor = %q, want empty", page.NextCursor)
	}
	if len(page.Items) != 1 {
		t.Fatalf("items = %#v", page.Items)
	}

	body := decodePage(t, page)
	if _, ok := body["items"]; !ok {
		t.Fatal("items must be present")
	}
	var total int
	if err := json.Unmarshal(body["total"], &total); err != nil {
		t.Fatalf("total: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if _, ok := body["next_cursor"]; ok {
		t.Fatalf("next_cursor must be absent in an offset page: %s", body["next_cursor"])
	}
}

func TestNewKeysetPageFillsCursorOnly(t *testing.T) {
	page := pagination.NewKeysetPage([]row{{ID: "a"}}, "cursor-1", true)

	if page.Total != nil {
		t.Fatalf("total = %v, want nil", *page.Total)
	}
	if page.NextCursor != "cursor-1" {
		t.Fatalf("next_cursor = %q, want cursor-1", page.NextCursor)
	}

	body := decodePage(t, page)
	if _, ok := body["total"]; ok {
		t.Fatalf("total must be absent in a keyset page: %s", body["total"])
	}
	var next string
	if err := json.Unmarshal(body["next_cursor"], &next); err != nil {
		t.Fatalf("next_cursor: %v", err)
	}
	if next != "cursor-1" {
		t.Fatalf("next_cursor = %q, want cursor-1", next)
	}
}

func TestNewKeysetPageLastPageDropsCursor(t *testing.T) {
	page := pagination.NewKeysetPage([]row{{ID: "a"}}, "cursor-1", false)

	if page.NextCursor != "" {
		t.Fatalf("next_cursor = %q, want empty on last page", page.NextCursor)
	}
	body := decodePage(t, page)
	if _, ok := body["next_cursor"]; ok {
		t.Fatalf("next_cursor must be absent on last page: %s", body["next_cursor"])
	}
}

// TestNewItemsPageOmitsTotalAndCursor pins the items-only envelope: a resource
// that has never reported a total must not start doing so.
func TestNewItemsPageOmitsTotalAndCursor(t *testing.T) {
	page := pagination.NewItemsPage([]row{{ID: "a"}})

	if page.Total != nil {
		t.Fatalf("total = %d, want nil", *page.Total)
	}
	if page.NextCursor != "" {
		t.Fatalf("next_cursor = %q, want empty", page.NextCursor)
	}

	body := decodePage(t, page)
	if _, ok := body["total"]; ok {
		t.Fatalf("total must be absent in an items-only page: %s", body["total"])
	}
	if _, ok := body["next_cursor"]; ok {
		t.Fatalf("next_cursor must be absent in an items-only page: %s", body["next_cursor"])
	}
	var items []row
	if err := json.Unmarshal(body["items"], &items); err != nil {
		t.Fatalf("items: %v", err)
	}
	if len(items) != 1 || items[0].ID != "a" {
		t.Fatalf("items = %#v", items)
	}
}

// TestNewBothPageReportsTotalAndCursor pins the both-form envelope: an offset
// first page hands the keyset walk its cursor, so both members appear together.
func TestNewBothPageReportsTotalAndCursor(t *testing.T) {
	total := 3
	page := pagination.NewBothPage([]row{{ID: "a"}}, &total, "cursor-1")

	if page.Total == nil || *page.Total != 3 {
		t.Fatalf("total = %v, want 3", page.Total)
	}
	if page.NextCursor != "cursor-1" {
		t.Fatalf("next_cursor = %q, want cursor-1", page.NextCursor)
	}

	body := decodePage(t, page)
	if _, ok := body["total"]; !ok {
		t.Fatal("total must be present")
	}
	if _, ok := body["next_cursor"]; !ok {
		t.Fatal("next_cursor must be present")
	}
}

// TestNewBothPageKeepsAbsentMembersAbsent: a keyset page has no total to
// report, so the constructor must not invent one.
func TestNewBothPageKeepsAbsentMembersAbsent(t *testing.T) {
	page := pagination.NewBothPage([]row{{ID: "a"}}, nil, "cursor-2")

	if page.Total != nil {
		t.Fatalf("total = %d, want nil", *page.Total)
	}
	body := decodePage(t, page)
	if _, ok := body["total"]; ok {
		t.Fatalf("total must be absent: %s", body["total"])
	}
	if _, ok := body["next_cursor"]; !ok {
		t.Fatal("next_cursor must be present")
	}
}
