package pagination_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

type provider int

func (p provider) PageLimit(string) int { return int(p) }

func TestOffsetRejectsMutuallyExclusiveCursor(t *testing.T) {
	r := httptest.NewRequest("GET", "/?offset=1&cursor=x", nil)
	assertCode(t, func() error { _, err := pagination.Offset(r, nil, ""); return err }(), "pagination.cursor_unsupported")
}

func TestOffsetEffectiveLimit(t *testing.T) {
	r := httptest.NewRequest("GET", "/?limit=600", nil)
	if _, err := pagination.Offset(r, provider(500), ""); err == nil {
		t.Fatal("expected page limit error")
	}
	r = httptest.NewRequest("GET", "/?limit=600", nil)
	if _, err := pagination.Offset(r, nil, ""); err != nil {
		t.Fatalf("protocol max should allow 600: %v", err)
	}
}

// assertCode fails unless err is a typed error carrying want and 422.
func assertCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", want)
	}
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected typed error, got %v", err)
	}
	if e.Code != want {
		t.Fatalf("code = %q, want %q", e.Code, want)
	}
	if e.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", e.Status)
	}
}

func TestOffsetRejectsCursor(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/?cursor=abc", nil)
	_, err := pagination.Offset(r, nil, "")
	assertCode(t, err, "pagination.cursor_unsupported")
}

func TestOffsetRejectsEmptyCursor(t *testing.T) {
	// ?cursor with no value still asks for a form this resource cannot serve.
	r := httptest.NewRequest(http.MethodGet, "/?cursor=", nil)
	_, err := pagination.Offset(r, nil, "")
	assertCode(t, err, "pagination.cursor_unsupported")
}

func TestKeysetRejectsOffset(t *testing.T) {
	for _, query := range []string{"/?offset=10", "/?offset=0", "/?offset="} {
		t.Run(query, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, query, nil)
			_, err := pagination.Keyset(r, nil, "")
			assertCode(t, err, "pagination.cursor_unsupported")
		})
	}
}

func TestOffsetParsesOffset(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/?offset=7", nil)
	got, err := pagination.Offset(r, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Offset != 7 {
		t.Fatalf("offset = %d, want 7", got.Offset)
	}
	// An absent offset means the first page.
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	got, err = pagination.Offset(r, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Offset != 0 {
		t.Fatalf("offset = %d, want 0", got.Offset)
	}
}

func TestOffsetRejectsInvalidOffset(t *testing.T) {
	for _, query := range []string{"/?offset=-1", "/?offset=abc", "/?offset=1.5"} {
		t.Run(query, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, query, nil)
			_, err := pagination.Offset(r, nil, "")
			assertCode(t, err, "validation.invalid")
		})
	}
}

func TestKeysetParsesCursor(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/?cursor=abc", nil)
	got, err := pagination.Keyset(r, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Cursor != "abc" {
		t.Fatalf("cursor = %q, want abc", got.Cursor)
	}
	// No cursor means the first page.
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	got, err = pagination.Keyset(r, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Cursor != "" {
		t.Fatalf("cursor = %q, want empty", got.Cursor)
	}
}

// TestEntriesResolveLimit pins the page-size contract both entries share:
// protocol cap 1000, default 100, tenant override may only lower the cap, and
// the default converges to a lowered cap instead of being treated as a request.
func TestEntriesResolveLimit(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		provider pagination.LimitProvider
		want     int
		code     string
	}{
		{name: "default", query: "/", want: 100},
		{name: "explicit", query: "/?limit=250", want: 250},
		{name: "protocol max", query: "/?limit=1000", want: 1000},
		{name: "protocol overflow", query: "/?limit=1001", code: "limit.page_size_exceeded"},
		{name: "tenant lower", query: "/?limit=500", provider: provider(500), want: 500},
		{name: "tenant lower exceeded", query: "/?limit=501", provider: provider(500), code: "limit.page_size_exceeded"},
		{name: "tenant below default", query: "/", provider: provider(50), want: 50},
		{name: "tenant below default explicit over", query: "/?limit=60", provider: provider(50), code: "limit.page_size_exceeded"},
		{name: "tenant above default", query: "/", provider: provider(500), want: 100},
		{name: "tenant cannot raise cap", query: "/?limit=1000", provider: provider(5000), want: 1000},
		{name: "not a number", query: "/?limit=abc", code: "validation.invalid"},
		{name: "zero", query: "/?limit=0", code: "validation.invalid"},
		{name: "negative", query: "/?limit=-10", code: "validation.invalid"},
	}
	for _, tc := range cases {
		t.Run("offset/"+tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.query, nil)
			got, err := pagination.Offset(r, tc.provider, "t1")
			if tc.code != "" {
				assertCode(t, err, tc.code)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Limit != tc.want {
				t.Fatalf("limit = %d, want %d", got.Limit, tc.want)
			}
		})
		t.Run("keyset/"+tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.query, nil)
			got, err := pagination.Keyset(r, tc.provider, "t1")
			if tc.code != "" {
				assertCode(t, err, tc.code)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Limit != tc.want {
				t.Fatalf("limit = %d, want %d", got.Limit, tc.want)
			}
		})
	}
}

// TestLoweredTenantCapDoesNotFailTheDefaultRequest pins the tenant-cap fix:
// a tenant that lowers limit.page_size must not turn every list request
// without ?limit into a 422. The default page size converges to the lowered
// cap, and only an explicitly requested limit is judged against it.
func TestLoweredTenantCapDoesNotFailTheDefaultRequest(t *testing.T) {
	// A request without ?limit resolves to min(DefaultSize, effective).
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	got, err := pagination.Offset(r, provider(50), "t1")
	if err != nil {
		t.Fatalf("a request without limit under a lowered cap must not fail: %v", err)
	}
	if got.Limit != 50 {
		t.Fatalf("limit = %d, want the lowered cap 50", got.Limit)
	}
	// The keyset entry shares the resolver, so it converges the same way.
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	keyset, err := pagination.Keyset(r, provider(50), "t1")
	if err != nil {
		t.Fatalf("keyset request without limit under a lowered cap must not fail: %v", err)
	}
	if keyset.Limit != 50 {
		t.Fatalf("keyset limit = %d, want the lowered cap 50", keyset.Limit)
	}

	// An explicit limit at the lowered cap is still accepted.
	r = httptest.NewRequest(http.MethodGet, "/?limit=50", nil)
	got, err = pagination.Offset(r, provider(50), "t1")
	if err != nil {
		t.Fatalf("explicit limit at the cap must be accepted: %v", err)
	}
	if got.Limit != 50 {
		t.Fatalf("limit = %d, want 50", got.Limit)
	}

	// An explicit limit above the lowered cap is still refused, and the
	// details name the requested value and the effective cap.
	r = httptest.NewRequest(http.MethodGet, "/?limit=60", nil)
	_, err = pagination.Offset(r, provider(50), "t1")
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected typed error, got %v", err)
	}
	if e.Code != "limit.page_size_exceeded" || e.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %s/%d, want limit.page_size_exceeded/422", e.Code, e.Status)
	}
	if current, _ := e.Details["current"].(int); current != 60 {
		t.Fatalf("details.current = %v, want 60", e.Details["current"])
	}
	if limit, _ := e.Details["limit"].(int); limit != 50 {
		t.Fatalf("details.limit = %v, want 50", e.Details["limit"])
	}
}

type bothWant struct {
	limit  int
	offset int
	cursor string
	keyset bool
}

// TestForBothRejectsBothForms pins the both-form entry: asking for offset and
// cursor at once is the validation failure clients already know. There is no
// priority rule.
func TestForBothRejectsBothForms(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/?offset=1&cursor=abc", nil)
	_, err := pagination.ForBoth(r, nil, "")
	e, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected typed error, got %v", err)
	}
	if e.Code != "validation.invalid" || e.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %s/%d, want validation.invalid/422", e.Code, e.Status)
	}
	if e.Message != "offset and cursor are mutually exclusive" {
		t.Fatalf("message = %q", e.Message)
	}
}

// TestForBothSelectsThePaginationForm pins the form the request picked: a
// cursor selects the keyset entry, everything else the offset entry.
func TestForBothSelectsThePaginationForm(t *testing.T) {
	cases := []struct {
		name        string
		query       string
		want        bothWant
		offsetGiven bool
	}{
		{name: "neither", query: "/", want: bothWant{limit: 100}},
		{name: "offset", query: "/?offset=7&limit=5", want: bothWant{limit: 5, offset: 7}, offsetGiven: true},
		{name: "offset zero", query: "/?offset=0", want: bothWant{limit: 100, offset: 0}, offsetGiven: true},
		{name: "cursor", query: "/?cursor=abc&limit=5", want: bothWant{limit: 5, cursor: "abc", keyset: true}},
		{name: "empty cursor", query: "/?cursor=", want: bothWant{limit: 100, keyset: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.query, nil)
			got, err := pagination.ForBoth(r, nil, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.Limit != tc.want.limit || got.Offset != tc.want.offset ||
				got.Cursor != tc.want.cursor || got.Keyset != tc.want.keyset {
				t.Fatalf("both = %+v, want %+v", got, tc.want)
			}
			// The service layer takes an optional offset: nil when the request
			// carried none, so a both-form resource stays on its keyset first
			// page, and a pointer to zero when it carried ?offset=0.
			pointer := got.OffsetPointer()
			if tc.offsetGiven {
				if pointer == nil || *pointer != tc.want.offset {
					t.Fatalf("offset pointer = %v, want %d", pointer, tc.want.offset)
				}
			} else if pointer != nil {
				t.Fatalf("offset pointer = %d, want nil", *pointer)
			}
		})
	}
}

// TestForBothDelegatesEntryValidation keeps the page-size and cursor rules of
// the two shared entries behind the both-form entry.
func TestForBothDelegatesEntryValidation(t *testing.T) {
	cases := []struct {
		name  string
		query string
		code  string
	}{
		{name: "cursor bad limit", query: "/?cursor=abc&limit=0", code: "validation.invalid"},
		{name: "offset over cap", query: "/?offset=1&limit=1001", code: "limit.page_size_exceeded"},
		{name: "cursor bad offset", query: "/?limit=1", code: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.query, nil)
			_, err := pagination.ForBoth(r, nil, "")
			if tc.code == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertCode(t, err, tc.code)
		})
	}
}

// TestCursorUnsupportedCarriesTheParam pins ADR-0007: refusing a pagination
// form names the offending parameter in details.fields.
func TestCursorUnsupportedCarriesTheParam(t *testing.T) {
	e := pagination.CursorUnsupported("offset")
	if e.Code != "pagination.cursor_unsupported" || e.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %s/%d", e.Code, e.Status)
	}
	fields, ok := e.Details["fields"].([]map[string]any)
	if !ok || len(fields) != 1 {
		t.Fatalf("details.fields = %#v, want one entry", e.Details["fields"])
	}
	if fields[0]["field"] != "offset" {
		t.Fatalf("field = %v, want offset", fields[0]["field"])
	}
	if reason, _ := fields[0]["reason"].(string); reason == "" {
		t.Fatal("details.fields must carry a reason")
	}
}
