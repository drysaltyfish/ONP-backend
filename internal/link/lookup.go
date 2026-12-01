package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

const (
	// PropertyLinkFieldID names the relation field a lookup resolves through. It
	// must be a link or duplex_link field of the same table.
	PropertyLinkFieldID = "link_field_id"
	// PropertyTargetFieldID names the field of the relation target table the
	// lookup reads.
	PropertyTargetFieldID = "target_field_id"
	// lookupTypeLabel is the display name of the lookup type. It is not
	// exported: the registry's Label is the public surface.
	lookupTypeLabel = "查找引用"
	// lookupHops is the number of relation hops a lookup may resolve. The M2
	// contract allows exactly one: a lookup of a lookup is a chain and is
	// rejected with validation.link_depth_exceeded.
	lookupHops = 1
)

// RegisterLookupFieldType registers the read-only lookup type in reg.
// Registering the same type twice is an error: a duplicated registration is a
// composition bug.
//
// The type stores no cell. It is server assigned, which makes the record write
// path reject a client write to the cell with field.readonly, and it declares
// the whole filter operator vocabulary because the effective whitelist is the
// target field type: the query compiler narrows it once the target is resolved
// (ticket 09).
func RegisterLookupFieldType(reg *fieldtype.Registry) error {
	if reg == nil {
		return errors.New("link: a field type registry is required")
	}
	return reg.Register(fieldtype.Registration{
		Type:  fieldtype.Lookup,
		Label: lookupTypeLabel,
		Kind:  fieldtype.KindLookup,
		// Nothing is stored, so the data layer creates no value index for it.
		Index:      fieldtype.IndexNone,
		Comparable: false,
		// The target field decides which operators apply; see the doc comment.
		Operators:         append([]string(nil), fieldtype.OpSet...),
		PrimaryAllowed:    false,
		UniqueAllowed:     false,
		RequiredAllowed:   false,
		ServerAssigned:    true,
		Default:           map[string]any{},
		NormalizeProperty: normalizeLookupProperty,
		NormalizeValue:    normalizeLookupValue,
	})
}

// LookupSource returns the relation field and the target field a lookup reads.
// A definition that lost either attribute is not a usable lookup.
func LookupSource(field data.Field) (linkFieldID, targetFieldID string, ok bool) {
	if field.Type != fieldtype.Lookup {
		return "", "", false
	}
	linkFieldID, _ = field.Property[PropertyLinkFieldID].(string)
	targetFieldID, _ = field.Property[PropertyTargetFieldID].(string)
	if !idgen.Valid(linkFieldID) || !idgen.Valid(targetFieldID) {
		return "", "", false
	}
	return linkFieldID, targetFieldID, true
}

// lookupFields lists the lookup fields of a table.
func lookupFields(fields []data.Field) []data.Field {
	out := make([]data.Field, 0, 1)
	for _, field := range fields {
		if field.Type == fieldtype.Lookup {
			out = append(out, field)
		}
	}
	return out
}

// normalizeProperty validates and canonicalizes the property object. Both
// attributes must name a field id; whether those fields exist, live in the
// right tables and keep the relation one hop deep is checked inside the schema
// transaction by the definition hook.
func normalizeLookupProperty(input map[string]any) (map[string]any, error) {
	invalid := make([]fieldtype.AttributeError, 0, 2)
	for key := range input {
		if key == PropertyLinkFieldID || key == PropertyTargetFieldID {
			continue
		}
		invalid = append(invalid, fieldtype.AttributeError{
			Attribute: "property." + key,
			Reason:    "unknown attribute for this field type",
		})
	}
	out := map[string]any{}
	for _, attribute := range []string{PropertyLinkFieldID, PropertyTargetFieldID} {
		raw, present := input[attribute]
		if !present {
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + attribute,
				Reason:    attribute + " is required",
			})
			continue
		}
		text, ok := raw.(string)
		if !ok || !idgen.Valid(strings.TrimSpace(text)) {
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + attribute,
				Reason:    "must be a field id",
			})
			continue
		}
		out[attribute] = strings.TrimSpace(text)
	}
	if len(invalid) > 0 {
		sort.Slice(invalid, func(i, j int) bool { return invalid[i].Attribute < invalid[j].Attribute })
		return nil, &fieldtype.ValidationError{Errors: invalid}
	}
	return out, nil
}

// normalizeLookupValue never accepts a value: a lookup cell is computed on
// read. The record write path rejects the write before normalization (the type
// is server assigned); this normalizer is the second line of defence.
func normalizeLookupValue(any, fieldtype.ValueContext) (any, error) {
	return nil, &fieldtype.ValueError{Type: fieldtype.Lookup,
		Reason: "a lookup value is computed on read and cannot be written"}
}

// storedDefinition is one field definition read straight from the schema table.
type storedDefinition struct {
	tableID  string
	typ      fieldtype.Type
	property map[string]any
}

// loadStoredDefinition reads one live field definition of the tenant. A field
// that does not exist is reported as not found, never as an error.
func loadStoredDefinition(ctx context.Context, tx pgx.Tx, tenantID, fieldID string) (storedDefinition, bool, error) {
	var tableID, rawType string
	var rawProperty []byte
	err := tx.QueryRow(ctx,
		"SELECT table_id, type, property FROM fields WHERE id=$1 AND tenant_id=$2",
		fieldID, tenantID).Scan(&tableID, &rawType, &rawProperty)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedDefinition{}, false, nil
	}
	if _, err := db.One("field", rawType, err); err != nil {
		return storedDefinition{}, false, err
	}
	property := map[string]any{}
	if len(rawProperty) > 0 {
		if err := json.Unmarshal(rawProperty, &property); err != nil {
			return storedDefinition{}, false, errs.Internal(err)
		}
	}
	return storedDefinition{tableID: tableID, typ: fieldtype.Type(rawType), property: property}, true, nil
}

// validateLookupDefinition checks the two attributes of one lookup definition:
// the relation field must be a live link or duplex_link of this table, the
// target field must be a live field of that relation target table, and neither
// of them may itself be a lookup (the M2 contract allows one hop only).
func validateLookupDefinition(ctx context.Context, tx pgx.Tx, table data.Table, input data.FieldInput) error {
	linkFieldID, _ := input.Property[PropertyLinkFieldID].(string)
	targetFieldID, _ := input.Property[PropertyTargetFieldID].(string)
	if !idgen.Valid(linkFieldID) {
		return errLookupProperty(PropertyLinkFieldID, "must be a field id")
	}
	if !idgen.Valid(targetFieldID) {
		return errLookupProperty(PropertyTargetFieldID, "must be a field id")
	}
	relation, found, err := loadStoredDefinition(ctx, tx, table.TenantID, linkFieldID)
	if err != nil {
		return err
	}
	if !found || relation.tableID != table.ID {
		return errLookupProperty(PropertyLinkFieldID, "must be a relation field of this table")
	}
	if relation.typ == fieldtype.Lookup {
		return errLinkDepthExceeded()
	}
	if relation.typ != fieldtype.Link && relation.typ != fieldtype.DuplexLink {
		return errLookupProperty(PropertyLinkFieldID, "must be a relation field of this table")
	}
	targetTable, _ := relation.property[PropertyTargetTableID].(string)
	if !idgen.Valid(targetTable) {
		return errLookupProperty(PropertyLinkFieldID, "the relation field has no target table")
	}
	target, found, err := loadStoredDefinition(ctx, tx, table.TenantID, targetFieldID)
	if err != nil {
		return err
	}
	if !found || target.tableID != targetTable {
		return errLookupProperty(PropertyTargetFieldID, "must be a field of the relation target table")
	}
	if target.typ == fieldtype.Lookup {
		// Resolving the target would need a second hop.
		return errLinkDepthExceeded()
	}
	return nil
}

// errLookupProperty reports a rejected lookup attribute as the canonical 422
// that names it, so a client can point at the member it must fix.
func errLookupProperty(attribute, reason string) *errs.Error {
	return errs.Fields("invalid lookup field property", []map[string]any{
		errs.FieldError("property."+attribute, reason),
	})
}

// errLinkDepthExceeded rejects a lookup that would resolve more than one
// relation hop.
func errLinkDepthExceeded() *errs.Error {
	e := errs.New("validation.link_depth_exceeded", http.StatusUnprocessableEntity,
		"a lookup field resolves at most one relation hop")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("property."+PropertyLinkFieldID,
			"a lookup field cannot resolve through another lookup field"),
	}}
	return e
}

// LookupValue is the read shape of one lookup cell: the target record the value
// came from, the target field value trimmed to what the caller may observe, and
// whether the target is gone.
//
// A single-value relation renders one object, a multi-value relation renders an
// array of them in the stored order. Value is null when the target field is
// unreadable, when the target row is outside the caller row predicate, or when
// the target is dangling: the cell never leaks whether a hidden row exists.
type LookupValue struct {
	ID       string `json:"id"`
	Value    any    `json:"value"`
	Dangling bool   `json:"dangling"`
}

// lookupFieldsByLink groups the lookup fields of a table by the relation field
// they resolve through, so one walk of the relation cells fills them all.
func lookupFieldsByLink(fields []data.Field) map[string][]data.Field {
	out := make(map[string][]data.Field, 1)
	for _, field := range fields {
		linkFieldID, _, ok := LookupSource(field)
		if !ok {
			continue
		}
		out[linkFieldID] = append(out[linkFieldID], field)
	}
	return out
}

// expandLookup renders one lookup cell from the ids of the relation cell it
// resolves through. An empty relation renders null: the cell carries no value.
func (d *Decorator) expandLookup(relation linkField, targetFieldID string, ids []string, state *targetState) any {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	if relation.field.Type != fieldtype.DuplexLink {
		return d.lookupValue(state, targetFieldID, ids[0])
	}
	values := make([]LookupValue, 0, len(ids))
	for _, id := range ids {
		values = append(values, d.lookupValue(state, targetFieldID, id))
	}
	return values
}

// lookupValue reads one target record out of the state the link expansion
// already loaded. It adds no statement: the same target rows serve both.
func (d *Decorator) lookupValue(state *targetState, targetFieldID, id string) LookupValue {
	out := LookupValue{ID: id}
	if state == nil || !state.alive {
		out.Dangling = true
		return out
	}
	if state.scope == nil {
		// The target table is not readable: the value stays null and the row is
		// not probed, exactly like the link summary label.
		return out
	}
	row, found := state.rows[id]
	if !found {
		out.Dangling = true
		return out
	}
	if !readableField(state.scope, targetFieldID) {
		return out
	}
	if !records.MatchesPredicate(d.registry, state.scope.Fields, row, state.scope.Desc.RowPredicate) {
		return out
	}
	out.Value = row[targetFieldID]
	return out
}

// readableField reports whether the caller may read one field of a resolved
// read scope.
func readableField(scope *records.ReadScope, fieldID string) bool {
	known := false
	for _, field := range scope.Fields {
		if field.ID == fieldID {
			known = true
			break
		}
	}
	if !known {
		return false
	}
	for _, readable := range scope.Desc.ReadableFields {
		if readable == fieldID {
			return true
		}
	}
	return false
}
