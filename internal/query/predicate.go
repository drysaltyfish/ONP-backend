package query

import (
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
)

// This file is the SQL adapter of the operator semantics table owned by package
// records. The table decides which operators apply to a field type, what each
// operator means and how its comparison value is canonicalized; this adapter only
// renders the primitives as parameterized SQL fragments. The in-process adapter
// in records/predicate.go implements the same primitives, so the read path and
// the write path cannot drift apart when an operator is added.
//
// Nothing here decides what an operator means: a new operator that reuses a
// primitive needs one row in the semantics table and no branch in this file.

// compileLeaf renders one leaf of the filter DSL. The operator is resolved for
// the field type, the comparison value is normalized once for both engines, and
// the primitive is rendered as a parameterized fragment.
func (cp *compiler) compileLeaf(field data.Field, rule records.OperatorRule, value any) (string, error) {
	operand, reason, ok := records.NormalizeOperand(cp.cat.registry, field, rule, value)
	if !ok {
		return "", errFilterValue(field.ID, reason)
	}
	return cp.renderLeaf(field, rule, operand)
}

// buildLeaf resolves and renders one operator by name. It is the entry the
// lookup compiler (lookup.go) uses on the resolved target field, where the
// operator whitelist belongs to the target type rather than to the lookup.
func (cp *compiler) buildLeaf(field data.Field, op string, value any) (string, error) {
	rule, ok := records.Resolve(cp.cat.registry, field, records.Op(op))
	if !ok {
		return "", errOperatorNotSupported(field.ID, op)
	}
	return cp.compileLeaf(field, rule, value)
}

// operatorAllowed reports whether the operator applies to the field: the
// declared matrix of the registry plus the documented person-field rule for the
// creator/editor fields, both owned by the shared semantics.
func operatorAllowed(registry *fieldtype.Registry, field data.Field, op string) bool {
	return records.SupportsOperator(registry, field, records.Op(op))
}

// renderLeaf renders one normalized leaf.
func (cp *compiler) renderLeaf(field data.Field, rule records.OperatorRule, operand any) (string, error) {
	quoted := quoteField(field.ID)
	path := "data->" + quoted
	text := "data->>" + quoted
	switch rule.Primitive() {
	case records.PrimEmpty:
		return emptySQL(quoted), nil
	case records.PrimNotEmpty:
		return "(NOT " + emptySQL(quoted) + ")", nil
	}
	kind := cp.cat.registry.Kind(field.Type)
	switch rule.Primitive() {
	case records.PrimCompare:
		return cp.renderCompare(field, kind, rule.Op(), operand, path, text)
	case records.PrimBetween:
		return cp.renderBetween(field, kind, operand, text)
	case records.PrimContains, records.PrimStartsWith, records.PrimEndsWith:
		return cp.renderTextSearch(field, rule.Primitive(), operand, text)
	case records.PrimMemberAny:
		return cp.renderMemberAny(field, kind, operand, path, text, rule.Negate())
	case records.PrimMemberAll:
		return cp.renderMemberAll(field, kind, operand, path)
	default:
		return "", errOperatorNotSupported(field.ID, string(rule.Op()))
	}
}

// renderCompare renders an ordered comparison of one scalar. Numbers cast both
// sides to numeric so "10" sorts after "9"; a checkbox compares its JSON value;
// everything else compares by its canonical text form.
func (cp *compiler) renderCompare(field data.Field, kind fieldtype.ValueKind, op records.Op, operand any, path, text string) (string, error) {
	comparator, ok := scalarComparator(string(op))
	if !ok {
		return "", errOperatorNotSupported(field.ID, string(op))
	}
	switch kind {
	case fieldtype.KindText, fieldtype.KindOptionID, fieldtype.KindDate,
		fieldtype.KindTimestamp, fieldtype.KindUserID, fieldtype.KindLinkID:
		return "(" + text + " " + comparator + " " + cp.arg(operand) + ")", nil
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		return "((" + text + ")::numeric " + comparator + " " + cp.arg(operand) + "::text::numeric)", nil
	case fieldtype.KindBool:
		return "((" + path + ") " + comparator + " to_jsonb(" + cp.arg(operand) + "::boolean))", nil
	default:
		return "", errOperatorNotSupported(field.ID, string(op))
	}
}

// renderBetween renders the inclusive range of one ordered value.
func (cp *compiler) renderBetween(field data.Field, kind fieldtype.ValueKind, operand any, text string) (string, error) {
	bounds, ok := operand.([]any)
	if !ok || len(bounds) != 2 {
		return "", errFilterValue(field.ID, "between needs two bounds")
	}
	switch kind {
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		expr := "(" + text + ")::numeric"
		return "(" + expr + " >= " + cp.arg(bounds[0]) + "::text::numeric AND " +
			expr + " <= " + cp.arg(bounds[1]) + "::text::numeric)", nil
	case fieldtype.KindDate, fieldtype.KindTimestamp:
		return "(" + text + " >= " + cp.arg(bounds[0]) + " AND " + text + " <= " + cp.arg(bounds[1]) + ")", nil
	default:
		return "", errOperatorNotSupported(field.ID, fieldtype.OpBetween)
	}
}

// renderTextSearch renders the case-insensitive text operators. position/left/
// right keep '%' and '_' literal, and the operand is a parameter, so a needle is
// never an SQL pattern.
func (cp *compiler) renderTextSearch(field data.Field, prim records.Primitive, operand any, text string) (string, error) {
	needle, ok := operand.(string)
	if !ok {
		return "", errFilterValue(field.ID, "the text search needs a string value")
	}
	param := cp.arg(needle)
	switch prim {
	case records.PrimContains:
		return "(position(lower(" + param + ") in lower(" + text + ")) > 0)", nil
	case records.PrimStartsWith:
		return "(left(lower(" + text + "), length(" + param + ")) = lower(" + param + "))", nil
	default:
		return "(right(lower(" + text + "), length(" + param + ")) = lower(" + param + "))", nil
	}
}

// renderMemberAny renders "the cell holds any of the wanted members". A single
// person cell may be stored as one id or as an array, so the id column is tested
// as well as the array members.
func (cp *compiler) renderMemberAny(field data.Field, kind fieldtype.ValueKind, operand any, path, text string, negate bool) (string, error) {
	members, ok := operand.([]string)
	if !ok || len(members) == 0 {
		return "", errFilterValue(field.ID, "a membership comparison needs one or more values")
	}
	param := cp.arg(members)
	var fragment string
	switch kind {
	case fieldtype.KindUserID, fieldtype.KindUserIDs:
		// A person cell may be stored as one id or as an array (a single person
		// field of the write path normalizes to a string), so both shapes are
		// tested.
		fragment = "((" + text + " = ANY(" + param + "::text[])) OR (jsonb_typeof(" + path + ") = 'array' AND (" +
			path + ") ?| " + param + "::text[]))"
	case fieldtype.KindOptionIDs, fieldtype.KindLinkIDs:
		fragment = "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?| " + param + "::text[])"
	default:
		return "", errOperatorNotSupported(field.ID, fieldtype.OpHasAny)
	}
	if negate {
		return "(NOT " + fragment + ")", nil
	}
	return fragment, nil
}

// renderMemberAll renders "the cell holds every wanted member".
func (cp *compiler) renderMemberAll(field data.Field, kind fieldtype.ValueKind, operand any, path string) (string, error) {
	members, ok := operand.([]string)
	if !ok || len(members) == 0 {
		return "", errFilterValue(field.ID, "a membership comparison needs one or more values")
	}
	switch kind {
	case fieldtype.KindOptionIDs, fieldtype.KindLinkIDs:
		return "(jsonb_typeof(" + path + ") = 'array' AND (" + path + ") ?& " + cp.arg(members) + "::text[])", nil
	default:
		return "", errOperatorNotSupported(field.ID, fieldtype.OpHasAll)
	}
}
