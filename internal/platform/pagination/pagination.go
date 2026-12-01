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

// Params is the legacy three-field form. It lets a caller take Limit and
// Offset and drop Cursor without the compiler objecting, which is why new
// handlers use Offset or Keyset instead. It stays until the remaining call
// sites have migrated.
type Params struct {
	Limit  int
	Offset *int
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

// CursorUnsupported builds the 422 a resource returns when the request asked
// for a pagination form that resource does not implement. param names the
// offending query parameter.
func CursorUnsupported(param string) *errs.Error {
	return errs.New("pagination.cursor_unsupported", http.StatusUnprocessableEntity, param+" pagination is not supported by this resource")
}

// Parse is the legacy entry point; see Params.
func Parse(r *http.Request, provider LimitProvider, tenantID string) (Params, error) {
	q := r.URL.Query()
	if q.Has("offset") && q.Has("cursor") {
		return Params{}, errs.Invalid("offset and cursor are mutually exclusive")
	}
	limit, err := resolveLimit(q, provider, tenantID)
	if err != nil {
		return Params{}, err
	}
	offset, err := resolveOffset(q)
	if err != nil {
		return Params{}, err
	}
	p := Params{Limit: limit, Cursor: q.Get("cursor")}
	if q.Get("offset") != "" {
		p.Offset = &offset
	}
	return p, nil
}

// resolveLimit is the single page-size resolver behind Parse, Offset and
// Keyset: protocol cap, default size, tenant override that may only lower
// the cap.
func resolveLimit(q url.Values, provider LimitProvider, tenantID string) (int, error) {
	effective := ProtocolMax
	if provider != nil {
		if v := provider.PageLimit(tenantID); v > 0 && v < ProtocolMax {
			effective = v
		}
	}
	limit := DefaultSize
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return 0, limitError("limit must be a positive integer")
		}
		limit = n
	}
	if limit > effective {
		return 0, errs.New("limit.page_size_exceeded", http.StatusUnprocessableEntity, "limit exceeds effective page size")
	}
	return limit, nil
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
