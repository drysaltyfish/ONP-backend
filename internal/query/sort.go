package query

import (
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// SortKey is one requested sort key of the query body.
type SortKey struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

// sort directions.
const (
	directionAsc  = "asc"
	directionDesc = "desc"
	maxSortKeys   = 3
)

// sortTerm is one compiled ORDER BY term. The record ID is always the last
// term, which makes every page deterministic.
type sortTerm struct {
	// name is the field ID, or "id" / "created_at" for the implicit terms.
	name      string
	direction string
	expr      string
	kind      termKind
}

// termKind selects the cast a keyset comparison needs.
type termKind int

const (
	termText termKind = iota
	termNumeric
	termTimestamp
	termID
)

// cast renders the parameter cast of one comparison. The timestamp and numeric
// keyset parameters arrive as text, so they are cast explicitly instead of
// relying on the driver's type negotiation.
func (t sortTerm) cast() string {
	switch t.kind {
	case termNumeric:
		return "::text::numeric"
	case termTimestamp:
		return "::timestamptz"
	default:
		return ""
	}
}

// sortSpec is one compiled ORDER BY clause plus the signature a cursor is
// bound to.
type sortSpec struct {
	terms     []sortTerm
	order     string
	signature []string
}

// compileSort validates the requested keys against the field catalogue and
// renders the ORDER BY clause. Unspecified keys mean "creation time, then ID";
// the record ID is always appended as the stable tiebreak and nulls always
// sort last, whichever direction a key uses.
func (c *catalog) compileSort(keys []SortKey) (sortSpec, error) {
	if len(keys) > maxSortKeys {
		return sortSpec{}, errSortShape("at most 3 sort keys are allowed")
	}
	terms := make([]sortTerm, 0, len(keys)+1)
	if len(keys) == 0 {
		terms = append(terms, sortTerm{name: "created_at", direction: directionAsc, expr: "created_at", kind: termTimestamp})
	}
	for _, key := range keys {
		direction := strings.ToLower(strings.TrimSpace(key.Direction))
		if direction != directionAsc && direction != directionDesc {
			return sortSpec{}, errSortShape("direction must be asc or desc")
		}
		if !validFieldID(key.Field) {
			return sortSpec{}, errSortShape("sort field must be a field id")
		}
		field, known := c.byID[key.Field]
		if !known || !c.isReadable(key.Field) {
			return sortSpec{}, policy.FieldForbidden([]string{key.Field})
		}
		if !sortableField(field) {
			return sortSpec{}, errSortNotSupported(field.ID)
		}
		terms = append(terms, sortTerm{
			name: field.ID, direction: direction, expr: sortExpression(field), kind: termKindOf(field),
		})
	}
	terms = append(terms, sortTerm{name: "id", direction: directionAsc, expr: "id", kind: termID})
	spec := sortSpec{terms: terms, signature: make([]string, 0, len(terms))}
	parts := make([]string, 0, len(terms))
	for _, term := range terms {
		parts = append(parts, term.expr+" "+strings.ToUpper(term.direction)+" NULLS LAST")
		spec.signature = append(spec.signature, term.name+":"+term.direction)
	}
	spec.order = strings.Join(parts, ", ")
	return spec, nil
}

// sortableField reports whether the type takes part in the M1 sort whitelist.
// Multi-select arrays and checkboxes are not orderable, and a link has no
// meaningful order of the referenced records (ticket 11); every other type sorts
// by its stored form.
func sortableField(field data.Field) bool {
	switch field.Type {
	case fieldtype.MultiSelect, fieldtype.Checkbox, fieldtype.Link, fieldtype.DuplexLink,
		// A lookup value is computed per row out of another table, so it has no
		// stored form to order by: 422 validation.sort_not_supported.
		fieldtype.Lookup:
		return false
	default:
		return true
	}
}

func isNumericField(t fieldtype.Type) bool {
	return t == fieldtype.Number || t == fieldtype.AutoNumber
}

func termKindOf(field data.Field) termKind {
	if isNumericField(field.Type) {
		return termNumeric
	}
	return termText
}

// sortExpression renders the stored value of one field as an orderable
// expression. Numbers cast to numeric so "10" sorts after "9"; a person field
// sorts by its first id; everything else sorts by its canonical text form,
// which is chronological for the canonical date and timestamp layouts.
func sortExpression(field data.Field) string {
	quoted := quoteField(field.ID)
	if isNumericField(field.Type) {
		return "(data->>" + quoted + ")::numeric"
	}
	if field.Type == fieldtype.User && multipleValue(field) {
		return "(data->" + quoted + "->>0)"
	}
	return "data->>" + quoted
}

func errSortShape(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("sort", reason)}}
	return e
}

func errSortNotSupported(fieldID string) *errs.Error {
	e := errs.New("validation.sort_not_supported", 422, "this field type cannot be sorted")
	e.Details = map[string]any{"field": fieldID}
	return e
}
