package records

import (
	"encoding/json"
	"math/big"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// RowPredicate is one stored row predicate: the filter DSL of a role, already
// parsed from JSON.
//
// The zero value is an absent boundary: it does not narrow the row set. It is
// never "deny all", and an authorization layer that means "no reader" must not
// hand an empty predicate down, because both the read compiler and the
// in-process interpreter treat it as unrestricted. Restricts is the single place
// that decision is made, so a consumer asks the type instead of re-deriving the
// meaning from len(map) — the zero value used to be silently "allow every row"
// at fourteen call sites.
type RowPredicate map[string]any

// Restricts reports whether the predicate narrows the row set. A predicate that
// does not restrict is an absent boundary, not an empty one.
func (p RowPredicate) Restricts() bool { return len(p) > 0 }

// MatchesPredicate evaluates a stored row predicate against one record's data.
// It is the in-process adapter of the operator semantics table below; ticket 11
// reuses it to decide whether a link target row falls inside the caller's read
// scope, so the read and write paths never disagree about a predicate.
//
// A predicate that cannot be evaluated (unknown field, operator not declared for
// the field type, malformed value) never matches, which denies the write
// instead of silently widening the scope.
func MatchesPredicate(registry *fieldtype.Registry, fields []data.Field, cellData map[string]any, predicate RowPredicate) bool {
	byID := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
	}
	return matchesPredicate(registry, byID, cellData, predicate)
}

func matchesPredicate(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, predicate RowPredicate) bool {
	if !predicate.Restricts() {
		return true
	}
	return matchNode(registry, fields, cellData, predicate)
}

func matchNode(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, node map[string]any) bool {
	if len(node) == 0 {
		return true
	}
	if children, ok := node["and"]; ok {
		list, ok := children.([]any)
		if !ok {
			return false
		}
		for _, child := range list {
			childNode, ok := child.(map[string]any)
			if !ok || !matchNode(registry, fields, cellData, childNode) {
				return false
			}
		}
		return true
	}
	if children, ok := node["or"]; ok {
		list, ok := children.([]any)
		if !ok {
			return false
		}
		for _, child := range list {
			childNode, ok := child.(map[string]any)
			if ok && matchNode(registry, fields, cellData, childNode) {
				return true
			}
		}
		return false
	}
	if child, ok := node["not"]; ok {
		childNode, ok := child.(map[string]any)
		if !ok {
			return false
		}
		return !matchNode(registry, fields, cellData, childNode)
	}
	return matchLeaf(registry, fields, cellData, node)
}

// matchLeaf evaluates one leaf through the shared semantics table: the operator
// is resolved for the field type and its comparison value is normalized exactly
// as the SQL adapter normalizes it, so the two engines answer the same question.
func matchLeaf(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, node map[string]any) bool {
	fieldID, _ := node["field"].(string)
	op, _ := node["op"].(string)
	field, known := fields[fieldID]
	if !known || op == "" {
		return false
	}
	rule, ok := Resolve(registry, field, Op(op))
	if !ok {
		return false
	}
	operand, _, ok := NormalizeOperand(registry, field, rule, node["value"])
	if !ok {
		return false
	}
	return MatchCell(registry, field, rule, cellData[fieldID], operand)
}

// ---------------------------------------------------------------------------
// The operator semantics table.
//
// One row states what one operator means on one value kind: the evaluation
// primitive and, for the negation-shaped operators, whether the result is
// negated. The primitive is engine independent, which is what lets the two
// adapters stay apart and still agree: the in-process matcher (this file) and
// the SQL compiler (package query, predicate.go) each implement exactly the
// primitives, never an operator of their own.
//
// Adding an operator that reuses a primitive is one row here plus the operator
// matrix entry of fieldtype; it never needs a new branch in an adapter.

// Op is one operator of the filter DSL. The values are fieldtype's wire
// identifiers, so a stored predicate keeps the documented spelling.
type Op string

// The operator vocabulary. It mirrors fieldtype.OpSet; the matrix of which
// operator a field type accepts stays in the registry declaration.
const (
	OpEq         Op = fieldtype.OpEq
	OpNeq        Op = fieldtype.OpNeq
	OpContains   Op = fieldtype.OpContains
	OpStartsWith Op = fieldtype.OpStartsWith
	OpEndsWith   Op = fieldtype.OpEndsWith
	OpGt         Op = fieldtype.OpGt
	OpGte        Op = fieldtype.OpGte
	OpLt         Op = fieldtype.OpLt
	OpLte        Op = fieldtype.OpLte
	OpBetween    Op = fieldtype.OpBetween
	OpIsEmpty    Op = fieldtype.OpIsEmpty
	OpIsNotEmpty Op = fieldtype.OpIsNotEmpty
	OpHasMember  Op = fieldtype.OpHasMember
	OpHasAny     Op = fieldtype.OpHasAny
	OpHasAll     Op = fieldtype.OpHasAll
)

// Primitive is the engine independent evaluation shape of one operator.
type Primitive uint8

const (
	// PrimCompare is an ordered comparison (= <> > >= < <=) of one scalar.
	PrimCompare Primitive = iota
	// PrimBetween is an inclusive range over two ordered bounds.
	PrimBetween
	// PrimContains, PrimStartsWith and PrimEndsWith are the case-insensitive
	// text searches.
	PrimContains
	PrimStartsWith
	PrimEndsWith
	// PrimMemberAny is "the cell holds any of the wanted members": has_member
	// and has_any, and the equality test of a multi-value relation.
	PrimMemberAny
	// PrimMemberAll is "the cell holds every wanted member": has_all.
	PrimMemberAll
	// PrimEmpty and PrimNotEmpty report whether the cell holds no value.
	PrimEmpty
	PrimNotEmpty
)

// OperatorRule is one row of the semantics table as the adapters see it.
type OperatorRule struct {
	op     Op
	prim   Primitive
	negate bool
}

// Op returns the operator of the row.
func (r OperatorRule) Op() Op { return r.op }

// Primitive returns the evaluation primitive both adapters implement.
func (r OperatorRule) Primitive() Primitive { return r.prim }

// Negate reports whether the primitive result is negated (the neq of a
// membership test).
func (r OperatorRule) Negate() bool { return r.negate }

// TakesValue reports whether the operator carries a comparison value.
func (r OperatorRule) TakesValue() bool { return r.prim != PrimEmpty && r.prim != PrimNotEmpty }

// TakesRange reports whether the comparison value is a pair of bounds.
func (r OperatorRule) TakesRange() bool { return r.prim == PrimBetween }

// The value-kind families the table is keyed by. A field type maps to its kind
// through the registry, so a new field type inherits the semantics of its kind
// instead of re-implementing them.
var (
	// scalarKinds compare one scalar value with eq and neq.
	scalarKinds = []fieldtype.ValueKind{
		fieldtype.KindText, fieldtype.KindOptionID, fieldtype.KindDecimal,
		fieldtype.KindInteger, fieldtype.KindDate, fieldtype.KindTimestamp,
		fieldtype.KindBool, fieldtype.KindUserID, fieldtype.KindLinkID,
	}
	// orderedKinds compare in order and accept a range.
	orderedKinds = []fieldtype.ValueKind{
		fieldtype.KindDecimal, fieldtype.KindInteger, fieldtype.KindDate, fieldtype.KindTimestamp,
	}
	textSearchKinds = []fieldtype.ValueKind{fieldtype.KindText}
	memberKinds     = []fieldtype.ValueKind{
		fieldtype.KindOptionIDs, fieldtype.KindUserID, fieldtype.KindUserIDs, fieldtype.KindLinkIDs,
	}
	allMemberKinds = []fieldtype.ValueKind{fieldtype.KindOptionIDs, fieldtype.KindLinkIDs}
	// relationIDsKinds test one id against a multi-value relation cell: eq and
	// neq are membership of that one id, not a scalar comparison of the whole
	// cell.
	relationIDsKinds = []fieldtype.ValueKind{fieldtype.KindLinkIDs}
	emptyTestKinds   = []fieldtype.ValueKind{
		fieldtype.KindText, fieldtype.KindOptionID, fieldtype.KindOptionIDs,
		fieldtype.KindDecimal, fieldtype.KindInteger, fieldtype.KindDate,
		fieldtype.KindTimestamp, fieldtype.KindBool, fieldtype.KindUserID,
		fieldtype.KindUserIDs, fieldtype.KindLinkID, fieldtype.KindLinkIDs,
		// A lookup stores no cell, so the in-process adapter can only answer
		// the empty tests; comparisons need the relation target (ticket 09's
		// read compiler resolves them into an EXISTS).
		fieldtype.KindLookup,
	}
)

// operatorTable is the single semantics table. Rows must be disjoint on
// (kind, op): the first match wins.
var operatorTable = []operatorRule{
	{op: OpEq, prim: PrimCompare, kinds: scalarKinds},
	{op: OpNeq, prim: PrimCompare, kinds: scalarKinds},
	{op: OpEq, prim: PrimMemberAny, kinds: relationIDsKinds},
	{op: OpNeq, prim: PrimMemberAny, negate: true, kinds: relationIDsKinds},
	{op: OpGt, prim: PrimCompare, kinds: orderedKinds},
	{op: OpGte, prim: PrimCompare, kinds: orderedKinds},
	{op: OpLt, prim: PrimCompare, kinds: orderedKinds},
	{op: OpLte, prim: PrimCompare, kinds: orderedKinds},
	{op: OpBetween, prim: PrimBetween, kinds: orderedKinds},
	{op: OpContains, prim: PrimContains, kinds: textSearchKinds},
	{op: OpStartsWith, prim: PrimStartsWith, kinds: textSearchKinds},
	{op: OpEndsWith, prim: PrimEndsWith, kinds: textSearchKinds},
	{op: OpHasMember, prim: PrimMemberAny, kinds: memberKinds},
	{op: OpHasAny, prim: PrimMemberAny, kinds: memberKinds},
	{op: OpHasAll, prim: PrimMemberAll, kinds: allMemberKinds},
	{op: OpIsEmpty, prim: PrimEmpty, kinds: emptyTestKinds},
	{op: OpIsNotEmpty, prim: PrimNotEmpty, kinds: emptyTestKinds},
}

type operatorRule struct {
	op     Op
	prim   Primitive
	negate bool
	kinds  []fieldtype.ValueKind
}

// Resolve returns the semantics of one operator on one field: the declared
// operator matrix of the field type decides whether it applies at all, and the
// table row of its value kind decides what it means.
//
// A false result means the predicate cannot be evaluated against this field:
// the SQL adapter answers 422 validation.operator_not_supported and the
// in-process adapter denies the row.
func Resolve(registry *fieldtype.Registry, field data.Field, op Op) (OperatorRule, bool) {
	if registry == nil || !SupportsOperator(registry, field, op) {
		return OperatorRule{}, false
	}
	rule, ok := ruleForKind(registry.Kind(field.Type), op)
	if !ok {
		return OperatorRule{}, false
	}
	return OperatorRule{op: rule.op, prim: rule.prim, negate: rule.negate}, true
}

// SupportsOperator reports whether the operator applies to the field: the
// declared matrix of its type, plus the documented rule of docs/queries.md that
// the server-maintained creator/editor fields answer membership like person
// fields.
func SupportsOperator(registry *fieldtype.Registry, field data.Field, op Op) bool {
	if registry != nil && registry.SupportsOperator(field.Type, string(op)) {
		return true
	}
	if field.Type == fieldtype.CreatedBy || field.Type == fieldtype.UpdatedBy {
		return op == OpHasMember
	}
	return false
}

// ruleForKind finds the table row of one (value kind, operator) pair.
func ruleForKind(kind fieldtype.ValueKind, op Op) (operatorRule, bool) {
	for _, rule := range operatorTable {
		if rule.op != op {
			continue
		}
		for _, accepted := range rule.kinds {
			if accepted == kind {
				return rule, true
			}
		}
	}
	return operatorRule{}, false
}

// ---------------------------------------------------------------------------
// Operand normalization: the comparison value, canonicalized once for both
// engines.

// NormalizeOperand validates and canonicalizes one comparison value. The
// returned value is the engine independent form: canonical decimal text for
// numbers, canonical UTC text for dates, the option ID for a select comparison,
// the member list for a membership test.
//
// A false result carries the reason the field type cannot accept the value; the
// SQL adapter turns it into a 422 and the in-process adapter denies the row
// (an unevaluable predicate never widens the scope).
func NormalizeOperand(registry *fieldtype.Registry, field data.Field, rule OperatorRule, raw any) (any, string, bool) {
	if !rule.TakesValue() {
		return nil, "", true
	}
	if registry == nil {
		return nil, "the field type registry is not configured", false
	}
	kind := registry.Kind(field.Type)
	switch rule.prim {
	case PrimCompare:
		return normalizeScalar(registry, field, kind, rule.op, raw)
	case PrimBetween:
		return normalizeRange(registry, field, kind, raw)
	case PrimContains, PrimStartsWith, PrimEndsWith:
		text, ok := raw.(string)
		if !ok {
			return nil, string(rule.op) + " needs a string value", false
		}
		return text, "", true
	case PrimMemberAny, PrimMemberAll:
		return normalizeMembers(registry, field, kind, raw)
	default:
		return nil, "the operator is not supported by this field type", false
	}
}

// normalizeScalar canonicalizes one ordered comparison value.
func normalizeScalar(registry *fieldtype.Registry, field data.Field, kind fieldtype.ValueKind, op Op, raw any) (any, string, bool) {
	switch kind {
	case fieldtype.KindText:
		text, ok := raw.(string)
		if !ok {
			return nil, "a text comparison needs a string value", false
		}
		return text, "", true
	case fieldtype.KindLinkID:
		text, ok := raw.(string)
		if !ok {
			return nil, "a link comparison needs a record id", false
		}
		return strings.TrimSpace(text), "", true
	case fieldtype.KindOptionID:
		text, ok := raw.(string)
		if !ok {
			return nil, "a select comparison needs an option id or name", false
		}
		optionID, found := resolveOption(field.Options, text)
		if !found {
			return nil, "unknown select option: " + text, false
		}
		return optionID, "", true
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		text, ok := numericTextOf(raw)
		if !ok {
			return nil, "a numeric comparison needs a number", false
		}
		canonical, ok := fieldtype.CanonicalDecimal(text)
		if !ok {
			return nil, "not a decimal number: " + text, false
		}
		return canonical, "", true
	case fieldtype.KindDate, fieldtype.KindTimestamp:
		return normalizeDateBound(registry, field, kind, raw, false)
	case fieldtype.KindBool:
		flag, ok := raw.(bool)
		if !ok {
			return nil, "a checkbox comparison needs a boolean", false
		}
		return flag, "", true
	case fieldtype.KindUserID:
		text, ok := raw.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, "a person comparison needs a user id", false
		}
		return strings.TrimSpace(text), "", true
	case fieldtype.KindOptionIDs, fieldtype.KindUserIDs:
		return nil, "this operator needs a list of values", false
	default:
		return nil, "the operator is not supported by this field type", false
	}
}

// normalizeRange canonicalizes the two bounds of a range operator. The
// documented shape is a two element array; the {from,to} object of the contract
// is accepted as well.
func normalizeRange(registry *fieldtype.Registry, field data.Field, kind fieldtype.ValueKind, raw any) (any, string, bool) {
	var rawBounds []any
	switch typed := raw.(type) {
	case []any:
		rawBounds = typed
	case map[string]any:
		from, hasFrom := typed["from"]
		to, hasTo := typed["to"]
		if !hasFrom || !hasTo {
			return nil, "between needs from and to", false
		}
		rawBounds = []any{from, to}
	default:
		return nil, "between needs a two element range", false
	}
	if len(rawBounds) != 2 {
		return nil, "between needs exactly two bounds", false
	}
	out := make([]any, 0, 2)
	for index, bound := range rawBounds {
		if bound == nil {
			return nil, "between bounds must not be null", false
		}
		var normalized any
		var reason string
		var ok bool
		switch kind {
		case fieldtype.KindDecimal, fieldtype.KindInteger:
			normalized, reason, ok = normalizeScalar(registry, field, kind, OpBetween, bound)
		case fieldtype.KindDate, fieldtype.KindTimestamp:
			normalized, reason, ok = normalizeDateBound(registry, field, kind, bound, index == 1)
		default:
			return nil, "this operator needs a list of values", false
		}
		if !ok {
			return nil, reason, false
		}
		out = append(out, normalized)
	}
	return out, "", true
}

// normalizeDateBound canonicalizes one date value. A date-only bound on a
// date-time field covers the whole day, so between stays an inclusive range and
// the day comparisons address the day start.
func normalizeDateBound(registry *fieldtype.Registry, field data.Field, kind fieldtype.ValueKind, raw any, upper bool) (any, string, bool) {
	text, ok := raw.(string)
	if !ok {
		return nil, "a date comparison needs a date string", false
	}
	normalized, err := registry.NormalizeValue(field.Type, field.ValueContext(), text)
	if err == nil && normalized != nil {
		return normalized, "", true
	}
	if (kind == fieldtype.KindTimestamp || fieldTypeIsDateTime(field)) && len(text) == len(fieldtype.DateLayout) {
		if _, parseErr := time.Parse(fieldtype.DateLayout, text); parseErr == nil {
			if upper {
				return text + "T23:59:59Z", "", true
			}
			return text + "T00:00:00Z", "", true
		}
	}
	return nil, "not a valid date: " + text, false
}

// normalizeMembers canonicalizes the wanted members of a membership test:
// option names become option IDs, duplicates collapse, and the order of the
// first occurrence is kept.
//
// A member that is not a known option is kept as the literal the predicate
// stored. A stored member list may outlive an option (the option was deleted
// after the predicate was saved), and the literal can only match a cell that
// still holds it, so it can never widen the scope. The declared option ID is
// opaque, which is why this is not a validation failure like a scalar select
// comparison.
func normalizeMembers(registry *fieldtype.Registry, field data.Field, kind fieldtype.ValueKind, raw any) (any, string, bool) {
	items, ok := stringValues(raw)
	if !ok || len(items) == 0 {
		return nil, "a membership comparison needs one or more values", false
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		normalized := item
		if kind == fieldtype.KindOptionIDs {
			if optionID, found := resolveOption(field.Options, item); found {
				normalized = optionID
			}
		}
		if _, duplicate := seen[normalized]; duplicate {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out, "", true
}

// ---------------------------------------------------------------------------
// The in-process adapter of the semantics table.

// MatchCell evaluates one leaf against one stored cell. operand is the value
// NormalizeOperand returned for the same rule, so both adapters compare the same
// canonical form.
func MatchCell(registry *fieldtype.Registry, field data.Field, rule OperatorRule, cell, operand any) bool {
	switch rule.prim {
	case PrimEmpty:
		return isEmptyValue(cell)
	case PrimNotEmpty:
		return !isEmptyValue(cell)
	}
	if !comparableCell(cell) {
		// A missing key or a JSON null never satisfies a comparison. An empty
		// string is a value (the SQL adapter compares it as text), and so is a
		// false checkbox or the number zero.
		return false
	}
	switch rule.prim {
	case PrimCompare:
		return compareAgainst(registry, field, cell, operand, rule.op)
	case PrimBetween:
		bounds, ok := operand.([]any)
		if !ok || len(bounds) != 2 {
			return false
		}
		return compareAgainst(registry, field, cell, bounds[0], OpGte) &&
			compareAgainst(registry, field, cell, bounds[1], OpLte)
	case PrimContains:
		return strings.Contains(strings.ToLower(textOf(cell)), strings.ToLower(textOf(operand)))
	case PrimStartsWith:
		return strings.HasPrefix(strings.ToLower(textOf(cell)), strings.ToLower(textOf(operand)))
	case PrimEndsWith:
		return strings.HasSuffix(strings.ToLower(textOf(cell)), strings.ToLower(textOf(operand)))
	case PrimMemberAny:
		found := memberAny(cell, operand)
		return found != rule.negate
	case PrimMemberAll:
		return memberAll(cell, operand)
	default:
		return false
	}
}

// comparableCell reports whether a cell can take part in a comparison. An empty
// string is comparable; a missing key, a JSON null and an empty array are not.
func comparableCell(cell any) bool {
	switch typed := cell.(type) {
	case nil:
		return false
	case []any:
		return len(typed) > 0
	case []string:
		return len(typed) > 0
	default:
		return true
	}
}

// compareAgainst orders one cell against one operand.
func compareAgainst(registry *fieldtype.Registry, field data.Field, cell, operand any, op Op) bool {
	comparison := compareValues(registry, field, cell, operand)
	switch op {
	case OpEq:
		return comparison == 0
	case OpNeq:
		return comparison != 0
	case OpGt:
		return comparison > 0
	case OpGte:
		return comparison >= 0
	case OpLt:
		return comparison < 0
	case OpLte:
		return comparison <= 0
	default:
		return false
	}
}

// memberAny reports whether the cell holds any of the wanted members.
func memberAny(cell, operand any) bool {
	for _, candidate := range memberList(operand) {
		if memberOf(cell, candidate) {
			return true
		}
	}
	return false
}

// memberAll reports whether the cell holds every wanted member. An empty want
// list is not a subset of anything (the SQL adapter refuses it as a value).
func memberAll(cell, operand any) bool {
	wanted := memberList(operand)
	if len(wanted) == 0 {
		return false
	}
	for _, candidate := range wanted {
		if !memberOf(cell, candidate) {
			return false
		}
	}
	return true
}

func memberList(operand any) []string {
	switch typed := operand.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			out = append(out, textOf(item))
		}
		return out
	case string:
		return []string{typed}
	default:
		return nil
	}
}

// memberOf reports whether one cell holds one member. A multi-value cell is an
// array; a single-value cell (a single person field) compares directly.
func memberOf(cell any, candidate string) bool {
	switch typed := cell.(type) {
	case nil:
		return false
	case string:
		return typed == candidate
	case []any:
		for _, item := range typed {
			if textOf(item) == candidate {
				return true
			}
		}
		return false
	case []string:
		for _, item := range typed {
			if item == candidate {
				return true
			}
		}
		return false
	default:
		return textOf(cell) == candidate
	}
}

// ---------------------------------------------------------------------------
// Value helpers shared by the in-process adapter.

// compareValues orders a stored value against a normalized operand. Numbers
// compare as exact decimals so "1.50" matches 1.5, and everything else compares
// by its canonical text form, which is chronological for the canonical date and
// timestamp layouts.
func compareValues(registry *fieldtype.Registry, field data.Field, current, target any) int {
	normalizedCurrent := normalizeForCompare(registry, field, current)
	normalizedTarget := normalizeForCompare(registry, field, target)
	if registry != nil {
		switch registry.Kind(field.Type) {
		case fieldtype.KindDecimal, fieldtype.KindInteger:
			left, okLeft := new(big.Rat).SetString(textOf(normalizedCurrent))
			right, okRight := new(big.Rat).SetString(textOf(normalizedTarget))
			if okLeft && okRight {
				return left.Cmp(right)
			}
		}
	}
	left, right := textOf(normalizedCurrent), textOf(normalizedTarget)
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

func normalizeForCompare(registry *fieldtype.Registry, field data.Field, raw any) any {
	if registry == nil || raw == nil {
		return raw
	}
	normalized, err := registry.NormalizeValue(field.Type, field.ValueContext(), raw)
	if err != nil || normalized == nil {
		return raw
	}
	return normalized
}

// isEmptyValue reports whether a cell holds no value. An empty string and an
// empty array are empty; a false checkbox and the number zero are values.
func isEmptyValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return typed == ""
	case []any:
		return len(typed) == 0
	case []string:
		return len(typed) == 0
	default:
		return false
	}
}

// textOf renders a scalar as its comparison text.
func textOf(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case int64:
		return big.NewInt(typed).String()
	case int:
		return big.NewInt(int64(typed)).String()
	case float64:
		return big.NewRat(int64(typed*1e6), 1e6).FloatString(6)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			parts = append(parts, textOf(item))
		}
		return strings.Join(parts, ",")
	case []string:
		return strings.Join(typed, ",")
	default:
		return ""
	}
}

// numericTextOf renders a JSON number or numeric string as its decimal text.
func numericTextOf(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case json.Number:
		return typed.String(), true
	case int:
		return big.NewInt(int64(typed)).String(), true
	case int64:
		return big.NewInt(typed).String(), true
	case float64:
		return new(big.Rat).SetFloat64(typed).FloatString(6), true
	case float32:
		return new(big.Rat).SetFloat64(float64(typed)).FloatString(6), true
	default:
		return "", false
	}
}

// stringValues accepts a single string, a decoded JSON array and a typed slice.
func stringValues(value any) ([]string, bool) {
	switch typed := value.(type) {
	case string:
		return []string{typed}, true
	case []string:
		out := make([]string, len(typed))
		copy(out, typed)
		return out, true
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
	default:
		return nil, false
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

// fieldTypeIsDateTime reports whether a date field stores a date-time.
func fieldTypeIsDateTime(field data.Field) bool {
	if field.Type == fieldtype.CreatedTime || field.Type == fieldtype.UpdatedTime {
		return true
	}
	format, _ := field.Property["format"].(string)
	return format == "datetime"
}
