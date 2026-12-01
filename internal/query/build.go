package query

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// plan is one compiled read: the WHERE clause with its arguments, the ORDER BY
// clause, the requested page and the identity of the sort the cursor is bound
// to.
type plan struct {
	where  string
	args   []any
	order  string
	spec   sortSpec
	limit  int
	offset *int
	// cursorMode reports the keyset mode: it has no total, only a next cursor.
	cursorMode bool
	// degraded lists the sort fields without an expression index: the query
	// stays correct, it just may sort sequentially.
	degraded []string
	// grouped reports a grouped view read: its page is offset-only, so the
	// hand-over cursor of an offset page is not issued.
	grouped bool
}

// build compiles the filter, the stored row predicate, the sort and the cursor
// of one request into a single parameterized plan. The row predicate is always
// ANDed on top of the caller filter, so no filter, sort or pagination parameter
// can widen what the caller may read.
func (c *catalog) build(secret []byte, tableID, tenantID string, req Request, predicate map[string]any, limit int, offset *int) (plan, error) {
	p := plan{limit: limit, offset: offset}
	scope, err := c.scopeClause(req.Filter, predicate)
	if err != nil {
		return plan{}, err
	}
	args := []any{tableID, tenantID}
	where := "table_id = $1 AND tenant_id = $2 AND deleted_at IS NULL"
	if scope.sql != "" {
		where += " AND " + rebase(scope.sql, len(args))
		args = append(args, scope.args...)
	}

	spec, err := c.compileSort(req.Sort)
	if err != nil {
		return plan{}, err
	}
	if req.Cursor != "" && len(req.GroupOrder) > 0 {
		// A grouped read is offset-only: the keyset tuple would have to carry the
		// group dimensions, and the response never hands over a cursor.
		return plan{}, pagination.CursorUnsupported("cursor")
	}
	spec, err = c.withGroupOrder(req.GroupOrder, spec)
	if err != nil {
		return plan{}, err
	}
	p.spec = spec
	p.order = spec.order
	p.grouped = len(req.GroupOrder) > 0
	for _, term := range spec.terms {
		if term.kind == termID || term.name == "created_at" {
			continue
		}
		if field, known := c.byID[term.name]; known && c.registry.IndexKind(field.Type) == fieldtype.IndexNone {
			p.degraded = append(p.degraded, term.name)
		}
	}

	if req.Cursor != "" {
		p.cursorMode = true
		payload, err := decodeCursor(secret, req.Cursor, tableID, spec.signature)
		if err != nil {
			return plan{}, err
		}
		keyset := keysetSQL(spec, payload.Keys, func(value any) string {
			args = append(args, value)
			return "$" + strconv.Itoa(len(args))
		})
		where += " AND (" + keyset + ")"
	}
	p.where = where
	p.args = args
	return p, nil
}

// scopeClause compiles the caller filter and the stored row predicate into one
// parameterized fragment. The record list and the aggregate path AND the same
// fragment onto their statement, so neither read can widen what the other
// hides; keeping one entry point is what makes that guarantee reviewable.
func (c *catalog) scopeClause(filter, predicate map[string]any) (clause, error) {
	compiled, err := c.compileFilter(filter, compileOptions{enforceReadable: true})
	if err != nil {
		return clause{}, err
	}
	if len(predicate) == 0 {
		// An unset predicate scopes nothing out; an empty object is how the
		// authorization slice represents "no restriction".
		predicate = nil
	}
	predicateClause, err := c.compileFilter(predicate, compileOptions{})
	if err != nil {
		return clause{}, fmt.Errorf("%w: %w", errPredicateUnevaluable, err)
	}
	// The two fragments are compiled by separate compilers, so each one numbers
	// its placeholders from $1. The predicate is rebased onto the arguments the
	// filter already collected before they are joined, otherwise both fragments
	// would keep the same numbers and the predicate would compare against the
	// caller's value.
	out := clause{}
	parts := make([]string, 0, 2)
	if compiled.sql != "" {
		parts = append(parts, compiled.sql)
		out.args = append(out.args, compiled.args...)
	}
	if predicateClause.sql != "" {
		parts = append(parts, rebase(predicateClause.sql, len(out.args)))
		out.args = append(out.args, predicateClause.args...)
	}
	out.sql = strings.Join(parts, " AND ")
	return out, nil
}

// keysetSQL renders the strict "after this row" condition of a cursor. Rows
// are ordered by the sort tuple and then by the record ID, which is unique per
// table, so a page never repeats a row that still exists.
func keysetSQL(spec sortSpec, keys []*string, push func(any) string) string {
	last := ""
	if len(keys) > 0 && keys[len(keys)-1] != nil {
		last = *keys[len(keys)-1]
	}
	condition := "(id > " + push(last) + ")"
	for i := len(spec.terms) - 2; i >= 0; i-- {
		term := spec.terms[i]
		if i >= len(keys) || keys[i] == nil {
			// The cursor sits on a null key value; with NULLS LAST every
			// non-null row already came before it.
			condition = "(" + term.expr + " IS NULL AND " + condition + ")"
			continue
		}
		placeholder := push(*keys[i]) + term.cast()
		comparator := ">"
		if term.direction == directionDesc {
			comparator = "<"
		}
		condition = "(" + term.expr + " " + comparator + " " + placeholder +
			" OR " + term.expr + " IS NULL" +
			" OR (" + term.expr + " = " + placeholder + " AND " + condition + "))"
	}
	return condition
}

var placeholderPattern = regexp.MustCompile(`\$([0-9]+)`)

// rebase moves the placeholders of one fragment after the arguments already
// collected, so fragments can be concatenated into one statement.
func rebase(fragment string, offset int) string {
	if offset == 0 {
		return fragment
	}
	return placeholderPattern.ReplaceAllStringFunc(fragment, func(match string) string {
		number, err := strconv.Atoi(strings.TrimPrefix(match, "$"))
		if err != nil {
			return match
		}
		return "$" + strconv.Itoa(number+offset)
	})
}
