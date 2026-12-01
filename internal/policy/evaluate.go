package policy

import (
	"sort"
)

// FieldMode selects the field-level question asked of a role.
type FieldMode string

const (
	FieldRead  FieldMode = "read"
	FieldWrite FieldMode = "write"
)

// Evaluate is the pure authorization decision: it answers whether the subject
// holds perm on the resource, given only resolved grants. The database loader
// (Service.Decide) feeds it the grants of one subject.
func Evaluate(grants []Grant, sub Subject, res Resource, perm Permission) Decision {
	if tenantMismatch(sub, res) {
		return deny(CodePermDenied, "resource is outside the caller's tenant")
	}
	for _, g := range applicableGrants(grants, sub, res) {
		if grantAllows(g, perm) {
			return allow()
		}
	}
	return deny(CodePermDenied, "no role grants "+perm.String())
}

// CheckField answers the field-level question: the subject must hold the base
// record action, and no granting role may explicitly deny the field.
func CheckField(grants []Grant, sub Subject, res Resource, fieldID string, mode FieldMode) Decision {
	if tenantMismatch(sub, res) {
		return deny(CodePermDenied, "resource is outside the caller's tenant")
	}
	applicable := applicableGrants(grants, sub, res)
	var base Permission
	var allows func(Grant, string) bool
	switch mode {
	case FieldRead:
		base = PermRecordRead
		allows = readableField
	case FieldWrite:
		base = PermRecordUpdate
		allows = writableField
	default:
		return deny(CodePermDenied, "unknown field mode")
	}
	baseGranted := false
	for _, g := range applicable {
		if fieldBaseGranted(g, mode) {
			baseGranted = true
			if allows(g, fieldID) {
				return allow()
			}
		}
	}
	if !baseGranted {
		return deny(CodePermDenied, "no role grants "+base.String())
	}
	return deny(CodeFieldForbidden, "field is not "+string(mode)+"able")
}

// DescribeGrants derives the effective actions, the merged row predicate and
// the readable/writable field sets for one resource. fields is the candidate
// field list owned by the caller (the data-model slice); pass nil when only
// the action set is needed.
func DescribeGrants(grants []Grant, sub Subject, res Resource, fields []string) Description {
	desc := Description{Resource: res, Actions: map[ResourceType][]Action{}, OmittedFields: []string{}}
	if tenantMismatch(sub, res) {
		desc.OmittedFields = append(desc.OmittedFields, fields...)
		return desc
	}
	applicable := applicableGrants(grants, sub, res)

	sets := map[ResourceType]map[Action]struct{}{}
	var readers []Grant
	for _, g := range applicable {
		for rt, actions := range g.Permissions {
			if g.BindingResource == BindView && rt != ResourceView {
				// A view binding describes the view only; its role may not add
				// actions of another family to the effective set.
				continue
			}
			set, ok := sets[rt]
			if !ok {
				set = map[Action]struct{}{}
				sets[rt] = set
			}
			for _, a := range ImpliedActions(rt, actions) {
				set[a] = struct{}{}
			}
		}
		if g.BindingResource != BindView && fieldBaseGranted(g, FieldRead) {
			readers = append(readers, g)
		}
	}
	for rt, set := range sets {
		actions := make([]Action, 0, len(set))
		for a := range set {
			actions = append(actions, a)
		}
		sort.Slice(actions, func(i, j int) bool { return actions[i] < actions[j] })
		desc.Actions[rt] = actions
	}

	desc.RowPredicate = mergedPredicate(readers)

	desc.ReadableFields = make([]string, 0, len(fields))
	desc.WritableFields = make([]string, 0, len(fields))
	for _, fieldID := range fields {
		if anyGrant(applicable, func(g Grant) bool { return readableField(g, fieldID) }) {
			desc.ReadableFields = append(desc.ReadableFields, fieldID)
		} else {
			desc.OmittedFields = append(desc.OmittedFields, fieldID)
		}
		if anyGrant(applicable, func(g Grant) bool { return writableField(g, fieldID) }) {
			desc.WritableFields = append(desc.WritableFields, fieldID)
		}
	}
	return desc
}

// mergedPredicate ORs the predicates of every role that grants read. A role
// without a predicate grants unrestricted rows, which dominates the union.
func mergedPredicate(readers []Grant) map[string]any {
	var predicates []any
	for _, g := range readers {
		if len(g.RowPredicate) == 0 {
			return nil
		}
		predicates = append(predicates, g.RowPredicate)
	}
	switch len(predicates) {
	case 0:
		return nil
	case 1:
		return readers[0].RowPredicate
	default:
		return map[string]any{"or": predicates}
	}
}

// applicableGrants keeps the grants of this subject whose binding level
// covers the resource: app bindings cover every resource of the app, table
// bindings only their own table.
func applicableGrants(grants []Grant, sub Subject, res Resource) []Grant {
	out := make([]Grant, 0, len(grants))
	for _, g := range grants {
		if !principalMatches(g, sub) {
			continue
		}
		if !bindingCovers(g, res) {
			continue
		}
		out = append(out, g)
	}
	return out
}

func principalMatches(g Grant, sub Subject) bool {
	switch g.PrincipalType {
	case PrincipalUser:
		return g.PrincipalID == sub.UserID
	case PrincipalGroup:
		for _, id := range sub.GroupIDs {
			if id == g.PrincipalID {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func bindingCovers(g Grant, res Resource) bool {
	switch g.BindingResource {
	case BindApp:
		return res.AppID != "" && g.BindingResourceID == res.AppID
	case BindTable:
		return res.TableID != "" && g.BindingResourceID == res.TableID
	case BindView:
		// A view binding covers exactly the view it names; it never applies to
		// the table or to a sibling view.
		return res.ViewID != "" && g.BindingResourceID == res.ViewID
	default:
		return false
	}
}

func tenantMismatch(sub Subject, res Resource) bool {
	return res.TenantID != "" && sub.TenantID != "" && res.TenantID != sub.TenantID
}

func grantAllows(g Grant, perm Permission) bool {
	if g.BindingResource == BindView && perm.Resource != ResourceView {
		// The binding level is the ceiling: a stored view grant can never
		// widen table, record or field permissions, whatever its role declares
		// (D2.6/D8.3).
		return false
	}
	actions, ok := g.Permissions[perm.Resource]
	if !ok {
		return false
	}
	return containsAction(ImpliedActions(perm.Resource, actions), perm.Action)
}

// fieldBaseGranted reports whether the role grants the base action required to
// read or write fields at all.
func fieldBaseGranted(g Grant, mode FieldMode) bool {
	switch mode {
	case FieldRead:
		return grantAllows(g, PermRecordRead) || grantAllows(g, PermTableRead)
	case FieldWrite:
		return grantAllows(g, PermRecordCreate) || grantAllows(g, PermRecordUpdate)
	default:
		return false
	}
}

func anyGrant(grants []Grant, match func(Grant) bool) bool {
	for _, g := range grants {
		if match(g) {
			return true
		}
	}
	return false
}

func readableField(g Grant, fieldID string) bool {
	return fieldBaseGranted(g, FieldRead) && !g.FieldPerms.readDenied(fieldID)
}

func writableField(g Grant, fieldID string) bool {
	return fieldBaseGranted(g, FieldWrite) && !g.FieldPerms.writeDenied(fieldID)
}
