package pagination

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

const (
	ProtocolMax = 1000
	DefaultSize = 100
)

// LimitProvider returns the effective page cap for a tenant. It may only
// lower the protocol maximum.
type LimitProvider interface {
	PageLimit(tenantID string) int
}

// Both is the pagination state of a resource that serves both forms: the
// request picks one, never both.
type Both struct {
	Limit  int
	Offset int
	Cursor string
	// Keyset reports that the request selected the keyset entry by carrying a
	// cursor. Otherwise it selected the offset entry.
	Keyset bool

	// offsetGiven records whether the request carried a non-empty offset. The
	// service layer takes an optional offset, and an absent offset differs from
	// ?offset=0: a both-form resource whose request carries neither parameter
	// stays on its keyset first page, while ?offset=0 counts an offset window.
	// Only ForBoth fills it, through OffsetPointer.
	offsetGiven bool
}

// OffsetRequest is the pagination state of a resource that pages by offset.
type OffsetRequest struct {
	Limit  int
	Offset int
}

// KeysetRequest is the pagination state of a resource that pages by cursor.
type KeysetRequest struct {
	Limit  int
	Cursor string
}

// Offset resolves the page size and offset of an offset-paged list request.
// A cursor is rejected rather than ignored: a resource that pages by offset
// cannot honour it, and silently serving the first page would look to the
// client like the end of the list.
func Offset(r *http.Request, provider LimitProvider, tenantID string) (OffsetRequest, error) {
	q := r.URL.Query()
	if q.Has("cursor") {
		return OffsetRequest{}, CursorUnsupported("cursor")
	}
	limit, err := resolveLimit(q, provider, tenantID)
	if err != nil {
		return OffsetRequest{}, err
	}
	offset, err := resolveOffset(q)
	if err != nil {
		return OffsetRequest{}, err
	}
	return OffsetRequest{Limit: limit, Offset: offset}, nil
}

// Keyset resolves the page size and cursor of a keyset-paged list request.
// An offset is rejected for the mirror reason Offset rejects a cursor.
func Keyset(r *http.Request, provider LimitProvider, tenantID string) (KeysetRequest, error) {
	q := r.URL.Query()
	if q.Has("offset") {
		return KeysetRequest{}, CursorUnsupported("offset")
	}
	limit, err := resolveLimit(q, provider, tenantID)
	if err != nil {
		return KeysetRequest{}, err
	}
	return KeysetRequest{Limit: limit, Cursor: q.Get("cursor")}, nil
}

// ForBoth resolves the page size and the form of a list that serves both
// offset and keyset paging. A request carrying both parameters is a validation
// failure: there is no priority rule. A cursor selects the keyset entry and its
// validation, anything else the offset entry.
func ForBoth(r *http.Request, provider LimitProvider, tenantID string) (Both, error) {
	q := r.URL.Query()
	if q.Has("offset") && q.Has("cursor") {
		return Both{}, errs.Invalid("offset and cursor are mutually exclusive")
	}
	if q.Has("cursor") {
		keyset, err := Keyset(r, provider, tenantID)
		if err != nil {
			return Both{}, err
		}
		return Both{Limit: keyset.Limit, Cursor: keyset.Cursor, Keyset: true}, nil
	}
	offsetPage, err := Offset(r, provider, tenantID)
	if err != nil {
		return Both{}, err
	}
	return Both{
		Limit: offsetPage.Limit, Offset: offsetPage.Offset,
		offsetGiven: q.Get("offset") != "",
	}, nil
}

// OffsetPointer reports the requested offset as the optional value the service
// layer takes: nil when the request carried no offset, so a both-form resource
// starts on its keyset first page, and a pointer to zero when it carried
// ?offset=0, which is an offset window like any other.
func (b Both) OffsetPointer() *int {
	if !b.offsetGiven {
		return nil
	}
	offset := b.Offset
	return &offset
}

// CursorUnsupported builds the 422 a resource returns when the request asked
// for a pagination form that resource does not implement. param names the
// offending query parameter, which details.fields reports so a client knows
// which parameter to drop (ADR-0007).
func CursorUnsupported(param string) *errs.Error {
	reason := param + " pagination is not supported by this resource"
	e := errs.New("pagination.cursor_unsupported", http.StatusUnprocessableEntity, reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError(param, reason)}}
	return e
}

// resolveLimit is the single page-size resolver behind Offset and Keyset:
// protocol cap, default size, tenant override that may only lower the cap.
//
// The default page size is a server value, not a request: it converges to the
// effective cap (min of DefaultSize and the cap) instead of being judged
// against it. A tenant that lowers limit.page_size must keep every list request
// without ?limit working; only a limit the request carries can exceed the cap,
// and that stays a 422.
func resolveLimit(q url.Values, provider LimitProvider, tenantID string) (int, error) {
	effective := ProtocolMax
	if provider != nil {
		if v := provider.PageLimit(tenantID); v > 0 && v < ProtocolMax {
			effective = v
		}
	}
	limit := DefaultSize
	if limit > effective {
		limit = effective
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return 0, limitError("limit must be a positive integer")
		}
		if n > effective {
			return 0, PageSizeExceeded(n, effective)
		}
		limit = n
	}
	return limit, nil
}

// PageSizeExceeded is the 422 of a requested page size above the effective cap.
// It is exported so the resources that resolve their own page size (record
// history, search) reuse it instead of hand-writing the code and its details.
func PageSizeExceeded(current, limit int) *errs.Error {
	e := errs.New("limit.page_size_exceeded", http.StatusUnprocessableEntity,
		"limit exceeds effective page size")
	e.Details = map[string]any{"resource": "limit.page_size", "current": current, "limit": limit}
	return e
}

// resolveOffset returns 0 when the parameter is absent, meaning first page.
func resolveOffset(q url.Values) (int, error) {
	v := q.Get("offset")
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, limitError("offset must be a non-negative integer")
	}
	return n, nil
}

// limitError keeps the historical details shape: the offending value is
// reported under the "limit" field even when it is the offset parameter, so
// existing clients see no change.
func limitError(msg string) error {
	e := errs.Invalid(msg)
	e.Details = map[string]any{"fields": []map[string]any{{"field": "limit", "reason": msg}}}
	return e
}
