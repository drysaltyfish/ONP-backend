// Package link owns the single-value relation field of M1 (ticket 11): the
// field type declaration registered through the public fieldtype seam, the
// definition-time target table check, the write-time target record check and
// the read-time {id,label,dangling} summary.
//
// The stored value is always one target record ID (a string); the summary is
// produced when a record is read, so a deleted target never forces a rewrite of
// the referencing records.
package link

import (
	"errors"
	"sort"
	"strings"
	"sync"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
)

const (
	// PropertyTargetTableID is the required property attribute of a link field.
	PropertyTargetTableID = "target_table_id"
	// typeLabel is the display name of the type. It is not exported: the
	// registry's Label is the public surface, and the constant only seeds it.
	typeLabel = "关联"
)

// RegisterFieldType registers the link type in reg. Registering the same type
// twice is an error: a duplicated registration is a composition bug, and the
// registry refuses to silently override a declaration.
//
// Composition calls this once, before the data, record and query services are
// built, so their value normalizers, index strategies and operator whitelists
// already see link.
func RegisterFieldType(reg *fieldtype.Registry) error {
	if reg == nil {
		return errors.New("link: a field type registry is required")
	}
	return reg.Register(fieldtype.Registration{
		Type:  fieldtype.Link,
		Label: typeLabel,
		Kind:  fieldtype.KindLinkID,
		// A link filter is an equality test on the stored id, so the canonical
		// text btree index serves eq/neq. Ordering stays unsupported.
		Index:             fieldtype.IndexBTreeText,
		Comparable:        false,
		Operators:         []string{fieldtype.OpEq, fieldtype.OpNeq, fieldtype.OpIsEmpty, fieldtype.OpIsNotEmpty},
		PrimaryAllowed:    false,
		UniqueAllowed:     false,
		RequiredAllowed:   true,
		Default:           map[string]any{},
		NormalizeProperty: normalizeProperty,
		NormalizeValue:    normalizeValue,
	})
}

// Install registers the relation types (link and duplex_link) in the
// process-wide registry exactly once. Root composition calls it before every
// service build, so a process that builds several graphs (tests) may call it
// repeatedly: later calls are no-ops. Tests that build their own registry use
// RegisterFieldType and RegisterDuplexFieldType.
func Install() error {
	installOnce.Do(func() {
		if installErr = RegisterFieldType(fieldtype.Default()); installErr != nil {
			return
		}
		if installErr = RegisterDuplexFieldType(fieldtype.Default()); installErr != nil {
			return
		}
		installErr = RegisterLookupFieldType(fieldtype.Default())
	})
	return installErr
}

var (
	installOnce sync.Once
	installErr  error
)

// TargetTableID returns the configured target table of a relation field: the
// single-value link type and the bidirectional duplex_link type.
func TargetTableID(field data.Field) (string, bool) {
	if !IsRelation(field) {
		return "", false
	}
	target, ok := field.Property[PropertyTargetTableID].(string)
	if !ok || target == "" {
		return "", false
	}
	return target, true
}

// normalizeProperty validates and canonicalizes the property object. The target
// table must be named; whether it exists, is active and belongs to the same
// tenant and application is checked in the write transaction by the data hook.
func normalizeProperty(input map[string]any) (map[string]any, error) {
	var invalid []fieldtype.AttributeError
	for key := range input {
		if key != PropertyTargetTableID {
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + key,
				Reason:    "unknown attribute for this field type",
			})
		}
	}
	var target string
	switch raw, present := input[PropertyTargetTableID]; {
	case !present:
		invalid = append(invalid, fieldtype.AttributeError{
			Attribute: "property." + PropertyTargetTableID,
			Reason:    "target_table_id is required",
		})
	default:
		text, ok := raw.(string)
		switch {
		case !ok || strings.TrimSpace(text) == "":
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + PropertyTargetTableID,
				Reason:    "must be a data table id",
			})
		case !idgen.Valid(text):
			invalid = append(invalid, fieldtype.AttributeError{
				Attribute: "property." + PropertyTargetTableID,
				Reason:    "must be a data table id",
			})
		default:
			target = text
		}
	}
	if len(invalid) > 0 {
		sort.Slice(invalid, func(i, j int) bool { return invalid[i].Attribute < invalid[j].Attribute })
		return nil, &fieldtype.ValidationError{Errors: invalid}
	}
	return map[string]any{PropertyTargetTableID: target}, nil
}

// normalizeValue validates one cell value. It accepts the stored id string or
// the read shape {id,...} and always stores the plain id; null clears the cell.
// The id shape itself is not validated here: the write path checks the target
// in the database and reports every unusable id the same way, so a malformed id
// cannot be distinguished from a missing or invisible one.
func normalizeValue(raw any, _ fieldtype.ValueContext) (any, error) {
	switch value := raw.(type) {
	case string:
		text := strings.TrimSpace(value)
		if text == "" {
			return nil, &fieldtype.ValueError{Type: fieldtype.Link, Reason: "must be a link target id"}
		}
		return text, nil
	case map[string]any:
		text, ok := value["id"].(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, &fieldtype.ValueError{Type: fieldtype.Link, Reason: "must be a link target id or an object carrying one"}
		}
		return strings.TrimSpace(text), nil
	default:
		return nil, &fieldtype.ValueError{Type: fieldtype.Link, Reason: "must be a link target id or an object carrying one"}
	}
}

// storedID renders one stored cell as the target id used for a summary.
func storedID(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return "", false
		}
		return typed, true
	case map[string]any:
		text, ok := typed["id"].(string)
		if !ok || text == "" {
			return "", false
		}
		return text, true
	default:
		return "", false
	}
}

// linkFields lists the link fields of a table together with their target table.
func linkFields(fields []data.Field) []linkField {
	out := make([]linkField, 0, 2)
	for _, field := range fields {
		target, ok := TargetTableID(field)
		if !ok {
			continue
		}
		out = append(out, linkField{field: field, target: target})
	}
	return out
}

// linkField is one link field of the source table.
type linkField struct {
	field  data.Field
	target string
}
