package policy

import (
	"sort"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// The comment actions are declared on the table family rather than on a family
// of their own: a comment belongs to one record of one table, so the grant that
// allows commenting is the table grant. A record binding therefore never
// carries them and comment is not a binding resource type.
const (
	// ActionCommentCreate allows publishing a comment on a record the caller
	// may read.
	ActionCommentCreate Action = "comment:create"
	// ActionCommentManage allows editing and deleting any comment of the table
	// and resolving any of its threads, not only the caller's own.
	ActionCommentManage Action = "comment:manage"
)

// Registered comment permissions.
var (
	PermTableCommentCreate = Permission{ResourceTable, ActionCommentCreate}
	PermTableCommentManage = Permission{ResourceTable, ActionCommentManage}
)

// registry declares every action a role may name for each resource family.
var registry = map[ResourceType][]Action{
	ResourceApp:    {ActionRead, ActionManage},
	ResourceTable:  {ActionRead, ActionCreate, ActionUpdate, ActionDelete, ActionManage, ActionCommentCreate, ActionCommentManage},
	ResourceView:   {ActionRead, ActionManage},
	ResourceRecord: {ActionRead, ActionCreate, ActionUpdate, ActionDelete},
	ResourceRole:   {ActionManage},
}

// RegisteredActions returns the declared actions of a resource family.
func RegisteredActions(rt ResourceType) []Action {
	declared, ok := registry[rt]
	if !ok {
		return nil
	}
	out := make([]Action, len(declared))
	copy(out, declared)
	return out
}

// IsRegistered reports whether a role may declare action on rt. manage is the
// universal implication and is accepted for every family.
func IsRegistered(rt ResourceType, a Action) bool {
	if _, ok := registry[rt]; !ok {
		return false
	}
	if a == ActionManage {
		return true
	}
	return containsAction(registry[rt], a)
}

// ImpliedActions expands manage into every declared action of the family and
// returns a deduplicated, sorted set.
func ImpliedActions(rt ResourceType, actions []Action) []Action {
	set := map[Action]struct{}{}
	for _, a := range actions {
		if a == ActionManage {
			// manage implies every declared action of the family; it is not a
			// registered action on families that do not declare it (records).
			for _, declared := range registry[rt] {
				set[declared] = struct{}{}
			}
			continue
		}
		if IsRegistered(rt, a) {
			set[a] = struct{}{}
		}
	}
	out := make([]Action, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ParsePermissions validates a client supplied permission map against the
// registry.
func ParsePermissions(in map[string][]string) (Permissions, error) {
	out := make(Permissions, len(in))
	for name, actions := range in {
		rt := ResourceType(name)
		if _, ok := registry[rt]; !ok {
			return nil, permissionError("unsupported resource type: " + name)
		}
		declared := make([]Action, 0, len(actions))
		for _, a := range actions {
			action := Action(a)
			if action == "" {
				return nil, permissionError("action is required")
			}
			if !IsRegistered(rt, action) {
				return nil, permissionError("unsupported action " + name + ":" + a)
			}
			declared = append(declared, action)
		}
		out[rt] = ImpliedActions(rt, declared)
	}
	return out, nil
}

// storedPermissions filters a stored map through the current registry without
// failing; it is only used when reading rows this package wrote.
func storedPermissions(in map[string][]string) Permissions {
	out := make(Permissions, len(in))
	for name, actions := range in {
		rt := ResourceType(name)
		if _, ok := registry[rt]; !ok {
			continue
		}
		declared := make([]Action, 0, len(actions))
		for _, a := range actions {
			declared = append(declared, Action(a))
		}
		out[rt] = ImpliedActions(rt, declared)
	}
	return out
}

func permissionError(reason string) error {
	return errs.Fields(reason, []map[string]any{errs.FieldError("permissions", reason)})
}
