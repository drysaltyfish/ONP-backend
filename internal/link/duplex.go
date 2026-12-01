package link

import (
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
)

const (
	// propertySymmetryOf names the mirror field of a bidirectional relation.
	// The forward field and its mirror point at each other through this member.
	// It is the persisted property key, not part of the package interface.
	propertySymmetryOf = "symmetry_of"
	// DuplexTypeLabel is the display name of the bidirectional relation type.
	DuplexTypeLabel = "双向关联"
	// maxDuplexMembers bounds one duplex cell. It matches the other multi-value
	// types so a client cannot build a cell larger than a page.
	maxDuplexMembers = fieldtype.MaxMembers
)

// RegisterDuplexFieldType registers the bidirectional relation type in reg.
// Registering the same type twice is an error: a duplicated registration is a
// composition bug.
//
// The type is multi-value (an ordered, de-duplicated array of target record
// ids) and declares itself neither primary, unique nor comparable, so the
// generic field-definition checks reject those flags without a special case.
func RegisterDuplexFieldType(reg *fieldtype.Registry) error {
	if reg == nil {
		return errors.New("link: a field type registry is required")
	}
	return reg.Register(fieldtype.Registration{
		Type:  fieldtype.DuplexLink,
		Label: DuplexTypeLabel,
		Kind:  fieldtype.KindLinkIDs,
		// A duplex cell is an id array: the GIN index on the stored value serves
		// the membership filters without a per-type expression.
		Index:      fieldtype.IndexGIN,
		Comparable: false,
		Operators: []string{
			fieldtype.OpEq, fieldtype.OpNeq, fieldtype.OpIsEmpty, fieldtype.OpIsNotEmpty,
			fieldtype.OpHasMember, fieldtype.OpHasAll,
		},
		PrimaryAllowed:    false,
		UniqueAllowed:     false,
		RequiredAllowed:   true,
		Default:           map[string]any{},
		NormalizeProperty: normalizeDuplexProperty,
		NormalizeValue:    normalizeDuplexValue,
	})
}

// SymmetryOf returns the mirror field of a bidirectional relation field.
func SymmetryOf(field data.Field) (string, bool) {
	if field.Type != fieldtype.DuplexLink {
		return "", false
	}
	symmetry, ok := field.Property[propertySymmetryOf].(string)
	if !ok || symmetry == "" {
		return "", false
	}
	return symmetry, true
}

// normalizeDuplexProperty validates and canonicalizes the property object. The
// target table is required; symmetry_of is generated when the mirror field
// exists and is only accepted so a client can echo a definition back.
func normalizeDuplexProperty(input map[string]any) (map[string]any, error) {
	var invalid []fieldtype.AttributeError
	for key := range input {
		if key == PropertyTargetTableID || key == propertySymmetryOf {
			continue
		}
		invalid = append(invalid, fieldtype.AttributeError{
			Attribute: "property." + key,
			Reason:    "unknown attribute for this field type",
		})
	}
	out := map[string]any{}
	switch raw, present := input[PropertyTargetTableID]; {
	case !present:
		invalid = append(invalid, fieldtype.AttributeError{
			Attribute: "property." + PropertyTargetTableID,
			Reason:    "target_table_id is required",
		})
	default:
		text, ok := raw.(string)
		switch {
		case !ok || strings.TrimSpace(text) == "", !idgen.Valid(strings.TrimSpace(text)):
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + PropertyTargetTableID,
				Reason:    "must be a data table id",
			})
		default:
			out[PropertyTargetTableID] = strings.TrimSpace(text)
		}
	}
	if raw, present := input[propertySymmetryOf]; present {
		text, ok := raw.(string)
		if !ok || !idgen.Valid(strings.TrimSpace(text)) {
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + propertySymmetryOf,
				Reason:    "must be a field id",
			})
		} else {
			out[propertySymmetryOf] = strings.TrimSpace(text)
		}
	}
	if len(invalid) > 0 {
		sort.Slice(invalid, func(i, j int) bool { return invalid[i].Attribute < invalid[j].Attribute })
		return nil, &fieldtype.ValidationError{Errors: invalid}
	}
	return out, nil
}

// normalizeDuplexValue validates one cell value. It accepts the stored id array
// and the read shape of {id,...} members, always stores a de-duplicated array
// ordered by target id (so the same set always renders the same way) and clears
// the cell for an empty set.
func normalizeDuplexValue(raw any, _ fieldtype.ValueContext) (any, error) {
	ids, ok := relationIDs(raw)
	if !ok {
		return nil, &fieldtype.ValueError{Type: fieldtype.DuplexLink, Reason: "must be an array of record ids"}
	}
	if len(ids) > maxDuplexMembers {
		return nil, &fieldtype.ValueError{Type: fieldtype.DuplexLink,
			Reason: "must contain at most " + strconv.Itoa(maxDuplexMembers) + " targets"}
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		text := strings.TrimSpace(id)
		if text == "" {
			return nil, &fieldtype.ValueError{Type: fieldtype.DuplexLink, Reason: "record ids must not be empty"}
		}
		if _, duplicate := seen[text]; duplicate {
			continue
		}
		seen[text] = struct{}{}
		out = append(out, text)
	}
	if len(out) == 0 {
		return nil, nil
	}
	sort.Strings(out)
	return out, nil
}

// relationIDs reads a stored or submitted relation value as a list of ids. It
// accepts a single id, an id array, the {id,...} read shape and a mixed array
// of both, which is what the read path hands back after a summary round trip.
func relationIDs(raw any) ([]string, bool) {
	switch value := raw.(type) {
	case []string:
		return value, true
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			id, ok := relationID(item)
			if !ok {
				return nil, false
			}
			out = append(out, id)
		}
		return out, true
	default:
		id, ok := relationID(raw)
		if !ok {
			return nil, false
		}
		return []string{id}, true
	}
}

// relationID reads one relation member: a plain id or an object carrying one.
func relationID(raw any) (string, bool) {
	switch value := raw.(type) {
	case string:
		return value, true
	case map[string]any:
		text, ok := value["id"].(string)
		if !ok {
			return "", false
		}
		return text, true
	default:
		return "", false
	}
}

// storedIDs renders one stored relation cell as the target ids it references.
func storedIDs(value any) []string {
	ids, ok := relationIDs(value)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if text := strings.TrimSpace(id); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// IsRelation reports whether a field stores its value in the edge table.
func IsRelation(field data.Field) bool {
	return field.Type == fieldtype.Link || field.Type == fieldtype.DuplexLink
}
