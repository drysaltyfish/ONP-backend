package query

import (
	"context"

	"github.com/bitnp/onp-backend/internal/records"
)

// RowScopeClause implements records.RowScopeCompiler: it compiles the stored row
// predicate of one read scope into a parameterized SQL fragment over the records
// table, so the table-level restore (ADR-0016) narrows its rows with the same
// compiler the list, the aggregate and the export use.
//
// It reuses the existing entry points — the field catalogue, the lookup
// resolution and the predicate compiler — and adds no second engine: the
// fragment is the one catalog.scopeClause ANDs onto every read, minus the
// caller's filter (a restore has none).
//
// A predicate this compiler cannot evaluate becomes FALSE, not an empty
// fragment: an empty fragment lets every row through, and the stored predicate
// exists to scope rows out.
func (s *Service) RowScopeClause(ctx context.Context, scope records.ReadScope, firstArg int) (records.ScopeClause, error) {
	if !records.RowPredicate(scope.Desc.RowPredicate).Restricts() {
		// An absent boundary scopes nothing out; the read path makes the same
		// decision from Restricts.
		return records.ScopeClause{}, nil
	}
	cat := s.catalog(scope)
	if err := s.resolveLookups(ctx, cat, scope.Desc.RowPredicate); err != nil {
		// A metadata read that failed is not an unevaluable predicate: the
		// caller has to retry, not restore nothing.
		return records.ScopeClause{}, err
	}
	compiled, err := cat.compileFilter(scope.Desc.RowPredicate, compileOptions{})
	if err != nil {
		// The same position the read path takes for an unevaluable predicate:
		// no row is in scope, and the request still answers.
		s.log.WarnContext(ctx, "row predicate could not be compiled; no row is in scope",
			"table_id", scope.Table.ID, "error", err)
		return records.ScopeClause{SQL: "(FALSE)"}, nil
	}
	offset := firstArg - 1
	if offset < 0 {
		offset = 0
	}
	return records.ScopeClause{SQL: rebase(compiled.sql, offset), Args: compiled.args}, nil
}

// RowScopeClause is the compile-time assertion that the read service satisfies
// the seam the record slice holds.
var _ records.RowScopeCompiler = (*Service)(nil)
