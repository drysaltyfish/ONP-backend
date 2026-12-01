package query

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/oklog/ulid/v2"
)

// AST bounds of the filter DSL (spec.md §6).
const (
	maxFilterDepth = 5
	maxFilterNodes = 100
)

// catalog is the field metadata one query compiles against: the active fields
// of the table, the subset the caller may read and the type registry that
// decides which operators and casts apply.
type catalog struct {
	list     []data.Field
	byID     map[string]data.Field
	readable map[string]struct{}
	registry *fieldtype.Registry
	// tableID and tenantID identify the table being read. The lookup filter
	// compiler needs them to correlate the relation edges with the source row.
	tableID  string
	tenantID string
	// lookups holds the resolved target of each lookup field the filter or the
	// row predicate references. A missing entry means the target could not be
	// observed, so the value is null for every row.
	lookups map[string]lookupTarget
}

func newCatalog(fields []data.Field, registry *fieldtype.Registry) *catalog {
	c := &catalog{
		list:     fields,
		byID:     make(map[string]data.Field, len(fields)),
		readable: make(map[string]struct{}, len(fields)),
		registry: registry,
	}
	for _, field := range fields {
		c.byID[field.ID] = field
		c.readable[field.ID] = struct{}{}
	}
	return c
}

// ids lists the field IDs of the catalogue in table order.
func (c *catalog) ids() []string {
	out := make([]string, 0, len(c.list))
	for _, field := range c.list {
		out = append(out, field.ID)
	}
	return out
}

// restrict replaces the readable set with the effective readable fields of the
// caller's authorization description.
func (c *catalog) restrict(readable []string) {
	set := make(map[string]struct{}, len(readable))
	for _, fieldID := range readable {
		if _, known := c.byID[fieldID]; known {
			set[fieldID] = struct{}{}
		}
	}
	c.readable = set
}

func (c *catalog) isReadable(fieldID string) bool {
	_, ok := c.readable[fieldID]
	return ok
}

// compileOptions selects which field checks one compilation applies. The
// caller's filter and sort must reference readable fields; the stored row
// predicate is compiled without that check so a predicate on an unreadable
// field still scopes the rows.
type compileOptions struct {
	enforceReadable bool
}

// clause is one parameterized SQL fragment. Placeholders are numbered from
// $1 inside this clause; the caller rebases them when it concatenates
// fragments by keeping one argument list per compiled query.
type clause struct {
	sql  string
	args []any
}

// compileFilter compiles one filter AST.
//
// A nil predicate is an absent boundary and compiles to no clause at all. An
// empty object is not the same thing: it is a malformed AST node and stays a
// 422 for every caller (an empty filter object is a client mistake, not a
// filter). The stored-predicate entry normalizes an empty stored predicate to
// nil before it reaches this function, which is what keeps
// records.RowPredicate.Restricts() and this compiler in agreement — both read
// the zero value as "no boundary", and neither invents a deny-all.
func (c *catalog) compileFilter(predicate records.RowPredicate, opts compileOptions) (clause, error) {
	if predicate == nil {
		return clause{}, nil
	}
	cp := &compiler{cat: c, opts: opts}
	// The AST walker takes the unnamed map type: a named map assertion would
	// fail on every node.
	sql, err := cp.node(map[string]any(predicate), 1)
	if err != nil {
		return clause{}, err
	}
	return clause{sql: sql, args: cp.args}, nil
}

// compiler accumulates the arguments of one fragment so every user value
// reaches SQL as a parameter.
type compiler struct {
	cat   *catalog
	opts  compileOptions
	args  []any
	nodes int
}

var groupKeys = []string{"and", "or", "not"}
var leafKeys = []string{"field", "op", "value"}

func (cp *compiler) node(raw any, depth int) (string, error) {
	node, ok := raw.(map[string]any)
	if !ok || len(node) == 0 {
		return "", errFilterShape("a filter node must be a non-empty object")
	}
	cp.nodes++
	if cp.nodes > maxFilterNodes {
		return "", errFilterShape("a filter may not contain more than 100 nodes")
	}
	if depth > maxFilterDepth {
		return "", errFilterShape("a filter may not nest deeper than 5 levels")
	}
	groups := make([]string, 0, 1)
	for _, key := range groupKeys {
		if _, present := node[key]; present {
			groups = append(groups, key)
		}
	}
	leaves := 0
	for _, key := range leafKeys {
		if _, present := node[key]; present {
			leaves++
		}
	}
	if len(groups) > 1 {
		return "", errFilterShape("a filter node carries exactly one of and/or/not")
	}
	if len(groups) == 1 && leaves > 0 {
		return "", errFilterShape("a filter node is either a group or a leaf")
	}
	if len(groups) == 0 {
		if err := onlyKeys(node, leafKeys); err != nil {
			return "", err
		}
		return cp.leaf(node)
	}
	if err := onlyKeys(node, groups); err != nil {
		return "", err
	}
	return cp.group(groups[0], node[groups[0]], depth)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func onlyKeys(node map[string]any, allowed []string) error {
	for key := range node {
		if !containsString(allowed, key) {
			return errFilterShape("unknown filter member: " + key)
		}
	}
	return nil
}

func (cp *compiler) group(kind string, raw any, depth int) (string, error) {
	if kind == "not" {
		child, err := cp.node(raw, depth+1)
		if err != nil {
			return "", err
		}
		// A comparison over a missing key is SQL NULL; coalescing the child at
		// the negation keeps three-valued logic from swallowing the row, so NOT
		// behaves as the complement of the in-process interpreter. AND and OR do
		// not need it (NULL is already non-true there), and leaving them
		// unwrapped keeps the column expressions extractable as index conditions.
		return "(NOT COALESCE(" + child + ", false))", nil
	}
	children, ok := raw.([]any)
	if !ok {
		return "", errFilterShape(kind + " takes an array of nodes")
	}
	if len(children) == 0 {
		return "", errFilterShape(kind + " needs at least one child")
	}
	parts := make([]string, 0, len(children))
	for _, child := range children {
		compiled, err := cp.node(child, depth+1)
		if err != nil {
			return "", err
		}
		parts = append(parts, "("+compiled+")")
	}
	joiner := " AND "
	if kind == "or" {
		joiner = " OR "
	}
	return "(" + strings.Join(parts, joiner) + ")", nil
}

// leaf compiles one leaf. The field reference and the operator are validated
// here; the operator semantics and the comparison value come from the shared
// table, rendered by the SQL adapter in predicate.go.
func (cp *compiler) leaf(node map[string]any) (string, error) {
	rawField, _ := node["field"].(string)
	if !validFieldID(rawField) {
		return "", errFilterShape("field must be a field id")
	}
	field, known := cp.cat.byID[rawField]
	if !known || (cp.opts.enforceReadable && !cp.cat.isReadable(rawField)) {
		// An absent field and an unreadable field answer identically so the
		// error cannot be used to probe which fields exist.
		return "", errFieldForbidden([]string{rawField})
	}
	op, _ := node["op"].(string)
	if op == "" {
		return "", errFilterShape("op is required on a filter leaf")
	}
	if field.Type == fieldtype.Lookup {
		// A lookup has no stored cell: the comparison is compiled into an
		// EXISTS over the relation edges and the target rows.
		return cp.lookupLeaf(field, node)
	}
	rule, ok := records.Resolve(cp.cat.registry, field, records.Op(op))
	if !ok {
		return "", errOperatorNotSupported(field.ID, op)
	}
	value, hasValue := node["value"]
	if hasValue && value == nil {
		hasValue = false
	}
	if rule.TakesValue() && !hasValue {
		return "", errFilterValue(field.ID, "value is required for operator "+op)
	}
	if !rule.TakesValue() && hasValue {
		return "", errFilterValue(field.ID, op+" takes no value")
	}
	return cp.compileLeaf(field, rule, value)
}

// validFieldID reports whether a client supplied field ID has the shape of a
// stored ID. Anything else is a validation failure, not a lookup miss.
func validFieldID(value string) bool {
	if len(value) != 26 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' {
			continue
		}
		// Crockford base32: I, L, O and U are not part of the alphabet.
		if c >= 'A' && c <= 'Z' && c != 'I' && c != 'L' && c != 'O' && c != 'U' {
			continue
		}
		return false
	}
	if _, err := ulid.Parse(value); err != nil {
		return false
	}
	return true
}

func (cp *compiler) arg(value any) string {
	cp.args = append(cp.args, value)
	return fmt.Sprintf("$%d", len(cp.args))
}

// scalarComparator maps a comparison operator to its SQL symbol.
func scalarComparator(op string) (string, bool) {
	switch op {
	case fieldtype.OpEq:
		return "=", true
	case fieldtype.OpNeq:
		return "<>", true
	case fieldtype.OpGt:
		return ">", true
	case fieldtype.OpGte:
		return ">=", true
	case fieldtype.OpLt:
		return "<", true
	case fieldtype.OpLte:
		return "<=", true
	default:
		return "", false
	}
}

// numericTextOf renders a JSON number or numeric string as its decimal text. It
// is also the shape a stored numeric cell takes, which is why the result page
// decoder (store.go) reads it here.
func numericTextOf(value any) (string, bool) {
	switch typed := value.(type) {
	case json.Number:
		return typed.String(), true
	case string:
		return typed, true
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(typed), 'f', -1, 32), true
	case int:
		return strconv.Itoa(typed), true
	case int64:
		return strconv.FormatInt(typed, 10), true
	default:
		return "", false
	}
}

func errFilterShape(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("filter", reason)}}
	return e
}

func errFilterValue(fieldID, reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError(fieldID, reason)}}
	return e
}

func errOperatorNotSupported(fieldID, op string) *errs.Error {
	e := errs.New("validation.operator_not_supported", 422, "the operator is not supported by this field type")
	e.Details = map[string]any{"field": fieldID, "op": op}
	return e
}

func errFieldForbidden(fields []string) *errs.Error {
	e := errs.Forbidden("field.forbidden", "the caller may not read these fields")
	e.Details = map[string]any{"fields": fields}
	return e
}
