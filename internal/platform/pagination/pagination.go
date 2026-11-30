package pagination

import (
	"net/http"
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

type Params struct {
	Limit  int
	Offset *int
	Cursor string
}

func Parse(r *http.Request, provider LimitProvider, tenantID string) (Params, error) {
	q := r.URL.Query()
	if q.Has("offset") && q.Has("cursor") {
		return Params{}, errs.Invalid("offset and cursor are mutually exclusive")
	}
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
			return Params{}, limitError("limit must be a positive integer")
		}
		limit = n
	}
	if limit > effective {
		return Params{}, errs.New("limit.page_size_exceeded", http.StatusUnprocessableEntity, "limit exceeds effective page size")
	}
	p := Params{Limit: limit, Cursor: q.Get("cursor")}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return Params{}, limitError("offset must be a non-negative integer")
		}
		p.Offset = &n
	}
	return p, nil
}

func limitError(msg string) error {
	e := errs.Invalid(msg)
	e.Details = map[string]any{"fields": []map[string]any{{"field": "limit", "reason": msg}}}
	return e
}
