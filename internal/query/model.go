// Package query owns the record read path: the filter DSL compiler, the sort
// and pagination pipeline, the permission-aware field projection, the opaque
// keyset cursor and the read-only snapshot entry the collaboration slice (10)
// reuses. It never writes to the database.
//
// See .scratch/m1-core/issues/08-query-pagination.md and spec.md §6.
package query

import (
	"context"
	"errors"
	"log/slog"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReadSeam is the narrow seam the query pipeline needs from the record write
// slice: the resolved read scope of a table and the single-record read. The
// *records.Service implementation already authorizes, hides out-of-predicate
// rows and trims unreadable fields.
type ReadSeam interface {
	ReadScope(ctx context.Context, tableID string) (records.ReadScope, error)
	GetRecordInScope(ctx context.Context, scope records.ReadScope, recordID string) (records.Record, error)
}

// ResultDecorator expands stored cell values into the read shape their field
// type needs, after the response projection has trimmed the records. Ticket 11
// expands link ids into {id,label,dangling}.
//
// It runs on the projected records and on the active field list of the table,
// and it may only rewrite values already present in a record: a field the caller
// may not read (or a view hid) never causes a target read. It must not change
// which records or fields the response contains.
type ResultDecorator interface {
	Decorate(ctx context.Context, table data.Table, fields []data.Field, items []records.Record) error
}

// Deps is the composition input of the query service.
type Deps struct {
	Pool    *pgxpool.Pool
	Log     *slog.Logger
	Records ReadSeam
	// Config supplies limit.page_size. A nil service keeps the protocol cap.
	Config *configsvc.Service
	// Registry is the field type registry. It is required: the filter compiler
	// and the row predicate read the same declarations the write path
	// normalizes with (ticket 06).
	Registry *fieldtype.Registry
	// CursorSecret signs the opaque cursors. Startup fails without it.
	CursorSecret []byte
	// Decorator expands stored values after projection (ticket 11 link
	// summaries). The zero value returns the stored values unchanged.
	Decorator ResultDecorator
	// Searcher is the token space and readiness gate of the full-table search
	// (ticket 17). It has no dependency cycle (search does not import this
	// package), so it is required constructor input: a nil one fails here
	// instead of leaving the endpoint answering a request-time 500.
	Searcher Searcher
}

// Service is the record read service.
type Service struct {
	pool      *pgxpool.Pool
	log       *slog.Logger
	records   ReadSeam
	config    *configsvc.Service
	registry  *fieldtype.Registry
	secret    []byte
	decorator ResultDecorator
	// searcher is the full-table search seam of ticket 17.
	searcher Searcher
}

// MinCursorSecretBytes is the minimum signing key length accepted at startup.
const MinCursorSecretBytes = 32

// New builds the read service. A missing or too short cursor secret is a
// configuration error: an unsigned cursor would let a caller forge a sort
// position or move across tables.
func New(d Deps) (*Service, error) {
	if len(d.CursorSecret) < MinCursorSecretBytes {
		return nil, errors.New("query: CURSOR_SECRET must be at least 32 bytes")
	}
	if d.Records == nil {
		return nil, errors.New("query: the record read seam is required")
	}
	if d.Pool == nil {
		return nil, errors.New("query: a database pool is required")
	}
	if d.Registry == nil {
		return nil, errors.New("query: a field type registry is required")
	}
	if d.Searcher == nil {
		return nil, errors.New("query: the search seam is required")
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	registry := d.Registry
	return &Service{
		pool: d.Pool, log: log, records: d.Records, config: d.Config,
		registry: registry, secret: d.CursorSecret, decorator: d.Decorator,
		searcher: d.Searcher,
	}, nil
}

// SetDecorator replaces the result decorator of an already built service. The
// production graph passes it through Deps; the link slice's statement-count
// harness uses this setter to swap in a counting querier, because the decorator
// it replaces reads through the pool.
func (s *Service) SetDecorator(d ResultDecorator) { s.decorator = d }

// decorate expands stored values into their read shape on already projected
// records.
func (s *Service) decorate(ctx context.Context, table data.Table, fields []data.Field, items []records.Record) error {
	if s.decorator == nil || len(items) == 0 {
		return nil
	}
	return s.decorator.Decorate(ctx, table, fields, items)
}

// Request is one read request. Fields is the strict caller selection: an
// unsupported or unreadable field is a 403. Mask is the lenient visible-field
// restriction views (09) pass: it can only narrow what the caller may read.
// GroupOrder is the group dimension list of a grouped view read (ticket 06): it
// is derived on the server from a validated view configuration and never comes
// from a request body.
type Request struct {
	Filter map[string]any
	Sort   []SortKey
	// GroupOrder orders the rows by the stored value of each group dimension
	// first, using the expression the aggregate buckets are ordered by, so a
	// flat page and its group summary walk the keys in the same order. It is
	// offset-only: a grouped read refuses a cursor.
	GroupOrder []string
	// Limit is the requested page size; zero means the default of 100, and a
	// default converges to the tenant cap instead of being judged against it.
	Limit  int
	Offset *int
	Cursor string
	Fields []string
	Mask   []string
}

// Page is one page of records plus the pagination metadata of the mode it was
// read in.
type Page struct {
	Items      []records.Record
	Total      *int
	NextCursor string
}

// Snapshot is one page read inside the caller's transaction together with the
// table sequence observed in that snapshot.
type Snapshot struct {
	TableID    string
	Seq        int64
	Items      []records.Record
	Total      *int
	NextCursor string
}

// errPredicateUnevaluable reports a stored row predicate this compiler cannot
// evaluate. The read still succeeds, but no row is inside the scope: the
// predicate is a filter like any other, and an unevaluable filter must deny
// rather than widen (the write path takes the same position).
var errPredicateUnevaluable = errors.New("query: the row predicate cannot be evaluated")

// PrepareScope resolves the read context of one page read: the table the caller
// authenticated, its active fields and the caller's effective authorization
// (with the row predicate and the readable field set that come with it).
//
// It is the read half of Page and the entry a caller uses when it must resolve
// the scope once and then read inside it: a view read already has the table and
// the plan, and handing the table id to a page entry that resolved the scope
// again would resolve the same read context twice in one request (ticket 20c).
func (s *Service) PrepareScope(ctx context.Context, tableID string) (records.ReadScope, error) {
	return s.records.ReadScope(ctx, tableID)
}

// PageInScope reads one page inside an already prepared read scope. It never
// resolves the scope again, so a caller that prepared one scope for several
// page reads (the view records read prepares it for its own read) keeps the same
// policy, field catalogue and row predicate for all of them.
//
// A zero scope is refused as an internal error: it is a caller that forgot to
// prepare, and reading with it would answer an empty page instead of naming the
// defect (SnapshotPage takes the same position for its own entry).
func (s *Service) PageInScope(ctx context.Context, scope records.ReadScope, req Request) (Page, error) {
	if scope.Table.ID == "" {
		// A caller that skipped PrepareScope broke the port's contract, so the
		// fault names the seam (errs.Port) instead of joining the generic
		// errs.Internal ratchet: a new Internal site would raise a budget that may
		// only shrink (M2-20a).
		return Page{}, errs.Port(errors.New("query: page needs a prepared scope"))
	}
	return s.pageScope(ctx, s.pool, scope, req)
}

// Page reads one page of the table the caller may read. It is PrepareScope and
// PageInScope composed, so a caller that only reads one page keeps the original
// entry and its error codes.
func (s *Service) Page(ctx context.Context, tableID string, req Request) (Page, error) {
	scope, err := s.PrepareScope(ctx, tableID)
	if err != nil {
		return Page{}, err
	}
	return s.PageInScope(ctx, scope, req)
}

// catalog builds the field catalogue of one read scope and narrows it to the
// fields the caller may read.
func (s *Service) catalog(scope records.ReadScope) *catalog {
	cat := newCatalog(scope.Fields, s.registry)
	cat.restrict(scope.Desc.ReadableFields)
	cat.tableID = scope.Table.ID
	cat.tenantID = scope.Table.TenantID
	return cat
}

// pageLimit is the effective page cap of the tenant.
func (s *Service) pageLimit(tenantID string) int {
	provider := configsvc.PageLimitProvider(s.config)
	if provider == nil {
		return protocolMax
	}
	value := provider.PageLimit(tenantID)
	if value <= 0 || value > protocolMax {
		return protocolMax
	}
	return value
}
