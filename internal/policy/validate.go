package policy

import (
	"encoding/json"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// MaxRoleNameLength bounds a role display name.
	MaxRoleNameLength = 100
	// MaxPredicateDepth bounds the stored row-predicate DSL, mirroring the
	// query DSL contract.
	MaxPredicateDepth = 5
)

// ValidateRoleName checks a role display name.
func ValidateRoleName(name string) error {
	trimmed := strings.TrimSpace(name)
	switch {
	case trimmed == "":
		return fieldError("name", "name is required")
	case utf8.RuneCountInString(trimmed) > MaxRoleNameLength:
		return fieldError("name", "name is too long")
	}
	return nil
}

// ParsePredicate validates a row predicate against the filter DSL shape and
// returns its normalized map form. An absent predicate yields nil.
func ParsePredicate(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var node any
	if err := json.Unmarshal(raw, &node); err != nil {
		return nil, fieldError("row_predicate", "row_predicate must be a filter object")
	}
	if node == nil {
		return nil, nil
	}
	if err := validatePredicateNode(node, 1); err != nil {
		return nil, err
	}
	return node.(map[string]any), nil
}

func validatePredicateNode(node any, depth int) error {
	if depth > MaxPredicateDepth {
		return fieldError("row_predicate", "row_predicate is nested too deeply")
	}
	m, ok := node.(map[string]any)
	if !ok {
		return fieldError("row_predicate", "row_predicate nodes must be objects")
	}
	groupKeys := 0
	for _, key := range []string{"and", "or", "not"} {
		if _, ok := m[key]; ok {
			groupKeys++
		}
	}
	switch {
	case groupKeys > 1:
		return fieldError("row_predicate", "a filter group takes exactly one of and/or/not")
	case groupKeys == 1:
		for key := range m {
			if key != "and" && key != "or" && key != "not" {
				return fieldError("row_predicate", "unexpected key in filter group: "+key)
			}
		}
		if not, ok := m["not"]; ok {
			return validatePredicateNode(not, depth+1)
		}
		for _, key := range []string{"and", "or"} {
			value, present := m[key]
			if !present {
				continue
			}
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return fieldError("row_predicate", key+" must be a non-empty array")
			}
			for _, child := range list {
				if err := validatePredicateNode(child, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		return fieldError("row_predicate", "a filter group takes exactly one of and/or/not")
	default:
		for key := range m {
			if key != "field" && key != "op" && key != "value" {
				return fieldError("row_predicate", "unexpected key in filter leaf: "+key)
			}
		}
		field, _ := m["field"].(string)
		op, _ := m["op"].(string)
		if strings.TrimSpace(field) == "" {
			return fieldError("row_predicate", "filter leaf requires a field id")
		}
		if strings.TrimSpace(op) == "" {
			return fieldError("row_predicate", "filter leaf requires an operator")
		}
		return nil
	}
}

// ParseFieldPerms validates explicit field permission overrides.
func ParseFieldPerms(raw json.RawMessage) (FieldPerms, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fieldError("field_perms", "field_perms must be an object")
	}
	out := make(FieldPerms, len(entries))
	for fieldID, entry := range entries {
		if strings.TrimSpace(fieldID) == "" {
			return nil, fieldError("field_perms", "field id is required")
		}
		var perm FieldPerm
		if err := json.Unmarshal(entry, &perm); err != nil {
			return nil, fieldError("field_perms", "field permissions must be {read, write} booleans")
		}
		out[fieldID] = perm
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ReferencedFields lists the field IDs a scoped role depends on: every field
// in its row predicate plus every field it overrides.
func ReferencedFields(predicate map[string]any, perms FieldPerms) []string {
	set := map[string]struct{}{}
	collectPredicateFields(predicate, set)
	for fieldID := range perms {
		set[fieldID] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for fieldID := range set {
		out = append(out, fieldID)
	}
	sort.Strings(out)
	return out
}

func collectPredicateFields(node any, set map[string]struct{}) {
	switch n := node.(type) {
	case map[string]any:
		if field, ok := n["field"].(string); ok && field != "" {
			set[field] = struct{}{}
		}
		for _, key := range []string{"and", "or"} {
			if list, ok := n[key].([]any); ok {
				for _, child := range list {
					collectPredicateFields(child, set)
				}
			}
		}
		if not, ok := n["not"]; ok {
			collectPredicateFields(not, set)
		}
	case []any:
		for _, child := range n {
			collectPredicateFields(child, set)
		}
	}
}

// ValidateBindingForRole checks everything that does not need the database:
// principal shape, the binding resource types and the scope restriction that
// keeps row/field restrictions on tables. A view binding is the narrowest
// level: it may only carry view actions and never a row predicate or field
// permissions (D2.6).
func ValidateBindingForRole(role Role, b RoleBinding) error {
	switch b.PrincipalType {
	case PrincipalUser, PrincipalGroup:
	default:
		return fieldError("principal_type", "principal_type must be user or group")
	}
	if strings.TrimSpace(b.PrincipalID) == "" {
		return fieldError("principal_id", "principal_id is required")
	}
	switch b.ResourceType {
	case BindApp, BindTable, BindView:
	default:
		return errUnsupportedResourceType(string(b.ResourceType))
	}
	if strings.TrimSpace(b.ResourceID) == "" {
		return fieldError("resource_id", "resource_id is required")
	}
	if b.ResourceType == BindView {
		return validateViewBinding(role)
	}
	if b.ResourceType == BindApp && role.HasScopedPermissions() {
		return errPermissionScope()
	}
	return nil
}

// validateViewBinding keeps a view binding inside its ceiling: only the view
// family, and no row predicate or field override. A role that also declares
// table or record actions would otherwise turn a view grant into a record
// grant, which D2.6 and D8.3 forbid.
func validateViewBinding(role Role) error {
	if role.HasScopedPermissions() {
		return errViewBindingScope()
	}
	for rt, actions := range role.Permissions {
		if rt == ResourceView || len(actions) == 0 {
			continue
		}
		return errViewBindingPermissions(string(rt))
	}
	return nil
}
