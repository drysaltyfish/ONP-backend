package query

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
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

func (c *catalog) compileFilter(node map[string]any, opts compileOptions) (clause, error) {
	if node == nil {
		return clause{}, nil
	}
	cp := &compiler{cat: c, opts: opts}
	sql, err := cp.node(node, 1)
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
	if field.Type == fieldtype.Lookup {
		// A lookup has no stored cell: the comparison is compiled into an
		// EXISTS over the relation edges and the target rows.
		return cp.lookupLeaf(field, node)
	}
	op, _ := node["op"].(string)
	if op == "" {
		return "", errFilterShape("op is required on a filter leaf")
	}
	if !operatorAllowed(cp.cat.registry, field, op) {
		return "", errOperatorNotSupported(field.ID, op)
	}
	value, hasValue := node["value"]
	if hasValue && value == nil {
		hasValue = false
	}
	if !hasValue && op != fieldtype.OpIsEmpty && op != fieldtype.OpIsNotEmpty {
		return "", errFilterValue(field.ID, "value is required for operator "+op)
	}
	if hasValue && (op == fieldtype.OpIsEmpty || op == fieldtype.OpIsNotEmpty) {
		return "", errFilterValue(field.ID, op+" takes no value")
	}
	return cp.buildLeaf(field, op, value)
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

func operatorAllowed(registry *fieldtype.Registry, field data.Field, op string) bool {
	if registry.SupportsOperator(field.Type, op) {
		return true
	}
	// The documented matrix treats the system user fields (creator/editor) as
	// person fields, so membership is accepted on single user ids too.
	if field.Type == fieldtype.CreatedBy || field.Type == fieldtype.UpdatedBy {
		return op == fieldtype.OpHasMember
	}
	return false
}

// buildLeaf renders one leaf as a parameterized fragment.
func (cp *compiler) buildLeaf(field data.Field, op string, value any) (string, error) {
	quoted := quoteField(field.ID)
	path := "data->" + quoted
	text := "data->>" + quoted
	switch op {
	case fieldtype.OpIsEmpty:
		return emptySQL(quoted), nil
	case fieldtype.OpIsNotEmpty:
		return "(NOT " + emptySQL(quoted) + ")", nil
	}
	kind := cp.cat.registry.Kind(field.Type)
	switch kind {
	case fieldtype.KindText, fieldtype.KindLinkID, fieldtype.KindOptionID, fieldtype.KindDate, fieldtype.KindTimestamp:
		return cp.compileScalarText(field, op, value, text)
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		return cp.compileNumeric(field, op, value, "("+text+")::numeric")
	case fieldtype.KindBool:
		return cp.compileBool(field, op, value, path)
	case fieldtype.KindOptionIDs, fieldtype.KindUserIDs:
		return cp.compileArray(field, op, value, path, text)
	case fieldtype.KindLinkIDs:
		return cp.compileLinkIDs(field, op, value, path)
	case fieldtype.KindUserID:
		return cp.compileSingleUser(field, op, value, path, text)
	default:
		return "", errOperatorNotSupported(field.ID, op)
	}
}

func (cp *compiler) compileScalarText(field data.Field, op string, value any, text string) (string, error) {
	if op == fieldtype.OpContains || op == fieldtype.OpStartsWith || op == fieldtype.OpEndsWith {
		needle, ok := value.(string)
		if !ok {
			return "", errFilterValue(field.ID, op+" needs a string value")
		}
		param := cp.arg(needle)
		switch op {
		case fieldtype.OpContains:
			return "(position(lower(" + param + ") in lower(" + text + ")) > 0)", nil
		case fieldtype.OpStartsWith:
			return "(left(lower(" + text + "), length(" + param + ")) = lower(" + param + "))", nil
		default:
			return "(right(lower(" + text + "), length(" + param + ")) = lower(" + param + "))", nil
		}
	}
	if op == fieldtype.OpBetween {
		bounds, err := cp.betweenValues(field, value)
		if err != nil {
			return "", err
		}
		if bounds[0] == nil || bounds[1] == nil {
			return "", errFilterValue(field.ID, "between needs two bounds")
		}
		return "(" + text + " >= " + cp.arg(bounds[0]) + " AND " + text + " <= " + cp.arg(bounds[1]) + ")", nil
	}
	normalized, err := cp.scalarValue(field, value)
	if err != nil {
		return "", err
	}
	comparator, ok := scalarComparator(op)
	if !ok {
		return "", errOperatorNotSupported(field.ID, op)
	}
	return "(" + text + " " + comparator + " " + cp.arg(normalized) + ")", nil
}

func (cp *compiler) compileNumeric(field data.Field, op string, value any, expr string) (string, error) {
	if op == fieldtype.OpBetween {
		bounds, err := cp.betweenValues(field, value)
		if err != nil {
			return "", err
		}
		if bounds[0] == nil || bounds[1] == nil {
			return "", errFilterValue(field.ID, "between needs two bounds")
		}
		return "(" + expr + " >= " + cp.arg(bounds[0]) + "::text::numeric AND " + expr + " <= " + cp.arg(bounds[1]) + "::text::numeric)", nil
	}
	normalized, err := cp.numericValue(field, value)
	if err != nil {
		return "", err
	}
	comparator, ok := scalarComparator(op)
	if !ok {
		return "", errOperatorNotSupported(field.ID, op)
	}
	return "(" + expr + " " + comparator + " " + cp.arg(normalized) + "::text::numeric)", nil
}

func (cp *compiler) compileBool(field data.Field, op string, value any, path string) (string, error) {
	flag, ok := value.(bool)
	if !ok {
		return "", errFilterValue(field.ID, "a checkbox comparison needs a boolean")
	}
	comparator, ok := scalarComparator(op)
	if !ok || op == fieldtype.OpGt || op == fieldtype.OpGte || op == fieldtype.OpLt || op == fieldtype.OpLte || op == fieldtype.OpBetween {
		return "", errOperatorNotSupported(field.ID, op)
	}
	return "((" + path + ") " + comparator + " to_jsonb(" + cp.arg(flag) + "::boolean))", nil
}

func (cp *compiler) compileSingleUser(field data.Field, op string, value any, path, text string) (string, error) {
	if op == fieldtype.OpHasMember || op == fieldtype.OpHasAny {
		members, err := cp.memberValues(field, value)
		if err != nil {
			return "", err
		}
		param := cp.arg(members)
		return "((" + text + " = ANY(" + param + "::text[])) OR (jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?| " + param + "::text[]))", nil
	}
	normalized, err := cp.scalarValue(field, value)
	if err != nil {
		return "", err
	}
	comparator, ok := scalarComparator(op)
	if !ok {
		return "", errOperatorNotSupported(field.ID, op)
	}
	return "(" + text + " " + comparator + " " + cp.arg(normalized) + ")", nil
}

func (cp *compiler) compileArray(field data.Field, op string, value any, path, text string) (string, error) {
	if op == fieldtype.OpHasMember || op == fieldtype.OpHasAny {
		members, err := cp.memberValues(field, value)
		if err != nil {
			return "", err
		}
		param := cp.arg(members)
		if cp.cat.registry.Kind(field.Type) == fieldtype.KindUserIDs {
			return "((" + text + " = ANY(" + param + "::text[])) OR (jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?| " + param + "::text[]))", nil
		}
		return "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?| " + param + "::text[])", nil
	}
	if op == fieldtype.OpHasAll {
		members, err := cp.memberValues(field, value)
		if err != nil {
			return "", err
		}
		return "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?& " + cp.arg(members) + "::text[])", nil
	}
	return "", errOperatorNotSupported(field.ID, op)
}

// compileLinkIDs renders a filter on a multi-value relation cell. The stored
// value is the derived id array, so eq/neq test membership of one id and the
// membership operators test the set: a filter never reads the edge table.
func (cp *compiler) compileLinkIDs(field data.Field, op string, value any, path string) (string, error) {
	switch op {
	case fieldtype.OpEq, fieldtype.OpNeq:
		text, ok := value.(string)
		if !ok {
			return "", errFilterValue(field.ID, "a relation comparison needs a record id")
		}
		param := cp.arg(strings.TrimSpace(text))
		contains := "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ? " + param + ")"
		if op == fieldtype.OpNeq {
			return "(NOT " + contains + ")", nil
		}
		return contains, nil
	case fieldtype.OpHasMember, fieldtype.OpHasAll:
		members, err := cp.memberValues(field, value)
		if err != nil {
			return "", err
		}
		param := cp.arg(members)
		if op == fieldtype.OpHasAll {
			return "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?& " + param + "::text[])", nil
		}
		return "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?| " + param + "::text[])", nil
	default:
		return "", errOperatorNotSupported(field.ID, op)
	}
}

// betweenValues normalizes the two bounds of a range operator. The documented
// shape is a two element array; the {from,to} object of the contract is
// accepted as well.
func (cp *compiler) betweenValues(field data.Field, value any) ([]any, error) {
	var raw []any
	switch typed := value.(type) {
	case []any:
		raw = typed
	case map[string]any:
		from, hasFrom := typed["from"]
		to, hasTo := typed["to"]
		if !hasFrom || !hasTo {
			return nil, errFilterValue(field.ID, "between needs from and to")
		}
		raw = []any{from, to}
	default:
		return nil, errFilterValue(field.ID, "between needs a two element range")
	}
	if len(raw) != 2 {
		return nil, errFilterValue(field.ID, "between needs exactly two bounds")
	}
	out := make([]any, 0, 2)
	for index, bound := range raw {
		if bound == nil {
			return nil, errFilterValue(field.ID, "between bounds must not be null")
		}
		var normalized any
		var err error
		if cp.cat.registry.Kind(field.Type) == fieldtype.KindDecimal || cp.cat.registry.Kind(field.Type) == fieldtype.KindInteger {
			normalized, err = cp.numericValue(field, bound)
		} else {
			normalized, err = cp.dateBound(field, bound, index == 1)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, normalized)
	}
	return out, nil
}

func (cp *compiler) scalarValue(field data.Field, value any) (any, error) {
	switch cp.cat.registry.Kind(field.Type) {
	case fieldtype.KindText:
		text, ok := value.(string)
		if !ok {
			return nil, errFilterValue(field.ID, "a text comparison needs a string value")
		}
		return text, nil
	case fieldtype.KindLinkID:
		// A link filter compares the stored target id, so the value is that id
		// string: an object with an id would be a write shape, not a filter.
		text, ok := value.(string)
		if !ok {
			return nil, errFilterValue(field.ID, "a link comparison needs a record id")
		}
		return strings.TrimSpace(text), nil
	case fieldtype.KindOptionID:
		text, ok := value.(string)
		if !ok {
			return nil, errFilterValue(field.ID, "a select comparison needs an option id or name")
		}
		optionID, ok := resolveOption(field.Options, text)
		if !ok {
			return nil, errFilterValue(field.ID, "unknown select option: "+text)
		}
		return optionID, nil
	case fieldtype.KindDate, fieldtype.KindTimestamp:
		return cp.dateBound(field, value, false)
	case fieldtype.KindBool:
		flag, ok := value.(bool)
		if !ok {
			return nil, errFilterValue(field.ID, "a checkbox comparison needs a boolean")
		}
		return flag, nil
	case fieldtype.KindUserID:
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, errFilterValue(field.ID, "a person comparison needs a user id")
		}
		return strings.TrimSpace(text), nil
	case fieldtype.KindOptionIDs, fieldtype.KindUserIDs:
		return nil, errFilterValue(field.ID, "this operator needs a list of values")
	default:
		return nil, errOperatorNotSupported(field.ID, "value")
	}
}

func (cp *compiler) numericValue(field data.Field, value any) (string, error) {
	text, ok := numericTextOf(value)
	if !ok {
		return "", errFilterValue(field.ID, "a numeric comparison needs a number")
	}
	canonical, ok := fieldtype.CanonicalDecimal(text)
	if !ok {
		return "", errFilterValue(field.ID, "not a decimal number: "+text)
	}
	return canonical, nil
}

// dateBound canonicalizes one date value. A date-only bound on a date-time
// field covers the whole day, so between stays an inclusive range.
func (cp *compiler) dateBound(field data.Field, value any, upper bool) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", errFilterValue(field.ID, "a date comparison needs a date string")
	}
	normalized, err := cp.cat.registry.NormalizeValue(field.Type, field.ValueContext(), text)
	if err == nil && normalized != nil {
		return normalized.(string), nil
	}
	if fieldTypeIsDateTime(field) && len(text) == len(fieldtype.DateLayout) {
		if _, parseErr := timeParseDate(text); parseErr == nil {
			if upper {
				return text + "T23:59:59Z", nil
			}
			return text + "T00:00:00Z", nil
		}
	}
	return "", errFilterValue(field.ID, "not a valid date: "+text)
}

func (cp *compiler) memberValues(field data.Field, value any) ([]string, error) {
	items, ok := stringValues(value)
	if !ok || len(items) == 0 {
		return nil, errFilterValue(field.ID, "a membership comparison needs one or more values")
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		normalized := item
		if cp.cat.registry.Kind(field.Type) == fieldtype.KindOptionIDs {
			optionID, found := resolveOption(field.Options, item)
			if !found {
				return nil, errFilterValue(field.ID, "unknown select option: "+item)
			}
			normalized = optionID
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func (cp *compiler) arg(value any) string {
	cp.args = append(cp.args, value)
	return fmt.Sprintf("$%d", len(cp.args))
}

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

// resolveOption unifies an option id and an option name to the stored id.
func resolveOption(options []fieldtype.Option, value string) (string, bool) {
	if _, found := fieldtype.FindOption(options, value); found {
		return value, true
	}
	for _, option := range options {
		if strings.EqualFold(option.Name, value) {
			return option.ID, true
		}
	}
	return "", false
}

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

func stringValues(value any) ([]string, bool) {
	switch typed := value.(type) {
	case []string:
		return typed, true
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	case string:
		return []string{typed}, true
	default:
		return nil, false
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
