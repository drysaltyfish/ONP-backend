// Package policy is the single authorization layer of the product. It owns the
// action registry, roles and role bindings, the effective-permission
// calculation and the process-local decision cache. Handlers never write
// permission branches of their own; they ask Decide/Describe (see
// docs/api/openapi.yaml and spec.md §3).
package policy

import (
	"encoding/json"
	"sort"
	"time"
)

// ResourceType names one family of resources an action can target.
type ResourceType string

// The registry of resource types. M1 binds roles to apps and tables only;
// view actions are inherited from the app and table bindings.
const (
	ResourceApp    ResourceType = "app"
	ResourceTable  ResourceType = "table"
	ResourceView   ResourceType = "view"
	ResourceRecord ResourceType = "record"
	ResourceRole   ResourceType = "role"
)

// Action is one registered verb.
type Action string

const (
	ActionRead   Action = "read"
	ActionCreate Action = "create"
	ActionUpdate Action = "update"
	ActionDelete Action = "delete"
	ActionManage Action = "manage"
)

// Rejection codes are fixed by the specification.
const (
	CodePermDenied        = "perm.denied"
	CodeFieldForbidden    = "field.forbidden"
	CodeRowForbidden      = "perm.row_forbidden"
	CodeScopeInsufficient = "scope.insufficient"
)

// PrincipalType distinguishes direct user grants from group grants.
type PrincipalType string

const (
	PrincipalUser  PrincipalType = "user"
	PrincipalGroup PrincipalType = "group"
)

// BindingResourceType is the resource level a binding is attached to: an app,
// a table or (M2) one view. A view binding is the narrowest level: it can only
// grant view:read/view:manage and never widens records or fields.
type BindingResourceType string

const (
	BindApp   BindingResourceType = "app"
	BindTable BindingResourceType = "table"
	BindView  BindingResourceType = "view"
)

// Permission names one action on one resource family, for example
// table:create. A permission is independent of where the granting binding
// lives: an app-level binding grants table:create for every table of the app.
type Permission struct {
	Resource ResourceType
	Action   Action
}

func (p Permission) String() string { return string(p.Resource) + ":" + string(p.Action) }

// Registered M1 permissions. Role management is app scoped.
var (
	PermAppRead      = Permission{ResourceApp, ActionRead}
	PermAppManage    = Permission{ResourceApp, ActionManage}
	PermTableRead    = Permission{ResourceTable, ActionRead}
	PermTableCreate  = Permission{ResourceTable, ActionCreate}
	PermTableUpdate  = Permission{ResourceTable, ActionUpdate}
	PermTableDelete  = Permission{ResourceTable, ActionDelete}
	PermTableManage  = Permission{ResourceTable, ActionManage}
	PermViewRead     = Permission{ResourceView, ActionRead}
	PermViewManage   = Permission{ResourceView, ActionManage}
	PermRecordRead   = Permission{ResourceRecord, ActionRead}
	PermRecordCreate = Permission{ResourceRecord, ActionCreate}
	PermRecordUpdate = Permission{ResourceRecord, ActionUpdate}
	PermRecordDelete = Permission{ResourceRecord, ActionDelete}
	PermRoleManage   = Permission{ResourceRole, ActionManage}
)

// Permissions is the declared resource-type → actions map of a role.
type Permissions map[ResourceType][]Action

// MarshalJSON always emits an object, so an empty map never becomes null.
func (p Permissions) MarshalJSON() ([]byte, error) {
	out := make(map[string][]string, len(p))
	for rt, actions := range p {
		names := make([]string, 0, len(actions))
		for _, a := range actions {
			names = append(names, string(a))
		}
		sort.Strings(names)
		out[string(rt)] = names
	}
	return json.Marshal(out)
}

// UnmarshalJSON tolerates stored rows written before a registry change by
// dropping entries that are no longer registered.
func (p *Permissions) UnmarshalJSON(data []byte) error {
	var raw map[string][]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*p = storedPermissions(raw)
	return nil
}

// FieldPerm is the explicit per-field override of one role. Nil values mean
// "no opinion", so only an explicit false cancels the role's own grant.
type FieldPerm struct {
	Read  *bool `json:"read,omitempty"`
	Write *bool `json:"write,omitempty"`
}

// FieldPerms maps field IDs to their explicit overrides.
type FieldPerms map[string]FieldPerm

func (f FieldPerms) readDenied(fieldID string) bool {
	p, ok := f[fieldID]
	return ok && p.Read != nil && !*p.Read
}

func (f FieldPerms) writeDenied(fieldID string) bool {
	p, ok := f[fieldID]
	return ok && p.Write != nil && !*p.Write
}

// Grant is one resolved binding: a role attached to a principal at an app or
// table level. Evaluate/DescribeGrants consume grants without touching the
// database, which keeps the decision matrix a pure function.
type Grant struct {
	BindingID         string
	PrincipalType     PrincipalType
	PrincipalID       string
	BindingResource   BindingResourceType
	BindingResourceID string
	RoleID            string
	RoleName          string
	System            bool
	Permissions       Permissions
	RowPredicate      map[string]any
	FieldPerms        FieldPerms
}

// Subject is a caller: one user plus the groups the user belongs to.
type Subject struct {
	TenantID string
	UserID   string
	GroupIDs []string
}

// Resource describes the located resource a decision is about. The caller
// loads it (tenant/app/table ownership) so the policy layer never depends on
// business packages. AppID is required for every decision; TableID must be set
// for table, view and record resources so table-level bindings can apply.
//
// ViewID is the identity of a view resource: a view decision uses the view id,
// not the table id it lives in (D2.6), so a view-level binding covers exactly
// one view while table bindings still cover every view of their table.
type Resource struct {
	Type     ResourceType
	ID       string
	TenantID string
	AppID    string
	TableID  string
	ViewID   string
}

// Decision is the outcome of one authorization question.
type Decision struct {
	Allowed bool
	Code    string
	Reason  string
}

func allow() Decision { return Decision{Allowed: true} }

func deny(code, reason string) Decision { return Decision{Code: code, Reason: reason} }

// Description is the effective authorization view of one resource: the
// actions granted per resource family, the merged row predicate and the
// readable/writable field sets the query layer must apply.
type Description struct {
	Resource       Resource
	Actions        map[ResourceType][]Action
	RowPredicate   map[string]any
	ReadableFields []string
	WritableFields []string
	OmittedFields  []string
}

// Can reports whether the description grants perm.
func (d Description) Can(rt ResourceType, a Action) bool {
	return containsAction(d.Actions[rt], a)
}

// Role is a named permission set owned by one app.
type Role struct {
	ID           string         `json:"id"`
	TenantID     string         `json:"-"`
	AppID        string         `json:"app_id"`
	Name         string         `json:"name"`
	System       bool           `json:"system"`
	Permissions  Permissions    `json:"permissions"`
	RowPredicate map[string]any `json:"row_predicate,omitempty"`
	FieldPerms   FieldPerms     `json:"field_perms,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"-"`
}

// HasScopedPermissions reports whether the role carries row or field
// restrictions; such roles may only be bound to a table.
func (r Role) HasScopedPermissions() bool {
	return len(r.RowPredicate) > 0 || len(r.FieldPerms) > 0
}

// RoleBinding attaches a role to a user or group on an app or table.
type RoleBinding struct {
	ID            string              `json:"id"`
	TenantID      string              `json:"-"`
	AppID         string              `json:"app_id"`
	RoleID        string              `json:"role_id"`
	PrincipalType PrincipalType       `json:"principal_type"`
	PrincipalID   string              `json:"principal_id"`
	ResourceType  BindingResourceType `json:"resource_type"`
	ResourceID    string              `json:"resource_id"`
	CreatedAt     time.Time           `json:"created_at"`
}

func containsAction(actions []Action, want Action) bool {
	for _, a := range actions {
		if a == want {
			return true
		}
	}
	return false
}
