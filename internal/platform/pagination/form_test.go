package pagination_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

func intPtr(n int) *int { return &n }

// TestFormCarriesTheResolvedRequest pins the shape the list services take:
// every entry resolves a request into one Form, and each entry leaves exactly
// the members its resource supports. A both-form request keeps an absent
// offset apart from ?offset=0 (ADR-0007): a nil Offset stays on the keyset
// first page, an explicit zero is an offset window like any other.
func TestFormCarriesTheResolvedRequest(t *testing.T) {
	t.Run("offset entry always resolves a window", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/?limit=5&offset=7", nil)
		p, err := pagination.Offset(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		form := p.Form()
		if form.Limit != 5 || form.Offset == nil || *form.Offset != 7 {
			t.Fatalf("form = %+v, want limit 5 offset 7", form)
		}
		if form.Cursor != "" || form.Keyset {
			t.Fatalf("an offset resource must not carry keyset members: %+v", form)
		}

		r = httptest.NewRequest(http.MethodGet, "/", nil)
		p, err = pagination.Offset(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		form = p.Form()
		if form.Offset == nil || *form.Offset != 0 {
			t.Fatalf("offset = %v, want a pointer to the first page", form.Offset)
		}
	})

	t.Run("keyset entry resolves the cursor", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/?cursor=abc&limit=5", nil)
		k, err := pagination.Keyset(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		form := k.Form()
		if form.Limit != 5 || form.Cursor != "abc" || !form.Keyset {
			t.Fatalf("form = %+v, want limit 5 cursor abc keyset", form)
		}
		if form.Offset != nil {
			t.Fatalf("a keyset resource has no offset: %v", *form.Offset)
		}
	})

	t.Run("both entry keeps nil apart from zero", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		both, err := pagination.ForBoth(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// Neither parameter is the keyset first page: the resource has no total
		// to count, so the form must not look like an offset window.
		if form := both.Form(); form.Offset != nil || !form.Keyset {
			t.Fatalf("form = %+v, want the keyset first page", form)
		}

		r = httptest.NewRequest(http.MethodGet, "/?offset=0", nil)
		both, err = pagination.ForBoth(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if form := both.Form(); form.Offset == nil || *form.Offset != 0 {
			t.Fatalf("form = %+v, want an explicit offset window at 0", form)
		}

		r = httptest.NewRequest(http.MethodGet, "/?cursor=abc", nil)
		both, err = pagination.ForBoth(r, nil, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if form := both.Form(); !form.Keyset || form.Cursor != "abc" || form.Offset != nil {
			t.Fatalf("form = %+v, want the keyset walk", form)
		}
	})

	t.Run("lowered tenant cap reaches the form", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		p, err := pagination.Offset(r, provider(50), "t1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if form := p.Form(); form.Limit != 50 {
			t.Fatalf("limit = %d, want the lowered cap 50", form.Limit)
		}
	})
}

// TestSliceWindowsTheLoadedList pins the in-memory read: the window is clamped
// to the list (an offset past the end is an empty page, not a 422), the total
// is the whole loaded list, and an absent offset reads the first page. The
// four hand-written min clamps collapse into this one.
func TestSliceWindowsTheLoadedList(t *testing.T) {
	items := []row{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	cases := []struct {
		name string
		form pagination.Form
		want []string
	}{
		{name: "first page", form: pagination.Form{Limit: 2}, want: []string{"a", "b"}},
		{name: "explicit zero", form: pagination.Form{Limit: 2, Offset: intPtr(0)}, want: []string{"a", "b"}},
		{name: "second page", form: pagination.Form{Limit: 2, Offset: intPtr(2)}, want: []string{"c"}},
		{name: "past the end", form: pagination.Form{Limit: 2, Offset: intPtr(9)}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := pagination.Slice(items, tc.form)
			if page.Total == nil || *page.Total != len(items) {
				t.Fatalf("total = %v, want the whole list %d", page.Total, len(items))
			}
			if page.NextCursor != "" {
				t.Fatalf("an in-memory page has no cursor: %q", page.NextCursor)
			}
			got := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				got = append(got, item.ID)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("items = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("items = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// TestSliceReportsAnEmptyWindowNotNil keeps the JSON of an empty page stable:
// an offset past the end must still report "items": [] and the total, exactly
// like the handlers did before the window moved into pagination.
func TestSliceReportsAnEmptyWindowNotNil(t *testing.T) {
	page := pagination.Slice([]row{{ID: "a"}}, pagination.Form{Limit: 10, Offset: intPtr(5)})
	if page.Items == nil {
		t.Fatal("items must be an empty slice, not nil")
	}
	if page.Total == nil || *page.Total != 1 {
		t.Fatalf("total = %v, want 1", page.Total)
	}
}
