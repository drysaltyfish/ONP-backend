package policy

// SystemRole names one of the four roles every app is created with.
type SystemRole string

const (
	SystemOwner  SystemRole = "owner"
	SystemAdmin  SystemRole = "admin"
	SystemEditor SystemRole = "editor"
	SystemReader SystemRole = "reader"
)

var systemRoleNames = map[SystemRole]string{
	SystemOwner:  "所有者",
	SystemAdmin:  "管理员",
	SystemEditor: "编辑者",
	SystemReader: "阅读者",
}

var systemRoleOrder = []SystemRole{SystemOwner, SystemAdmin, SystemEditor, SystemReader}

// SystemRoles lists the four seeded roles in presentation order.
func SystemRoles() []SystemRole {
	out := make([]SystemRole, len(systemRoleOrder))
	copy(out, systemRoleOrder)
	return out
}

// SystemRoleName returns the display name of a seeded role.
func SystemRoleName(r SystemRole) string { return systemRoleNames[r] }

// SystemRolePermissions returns the declared permissions of a seeded role:
//
//   - owner: every registered action, including role management and both
//     comment actions;
//   - admin: app read, table/view management, every record action, role
//     management, but not app manage;
//   - editor: app read, table create/read/update, view manage, record
//     create/read/update, both comment actions;
//   - reader: read only, plus comment:create: a reader may discuss what it can
//     read but never edit or delete someone else's comment.
func SystemRolePermissions(r SystemRole) Permissions {
	switch r {
	case SystemOwner:
		// "every action" is declared as manage; the effective set is expanded
		// when a decision is made.
		return Permissions{
			ResourceApp:    {ActionManage},
			ResourceTable:  {ActionManage},
			ResourceView:   {ActionManage},
			ResourceRecord: impliable(ResourceRecord, ActionManage),
			ResourceRole:   {ActionManage},
		}
	case SystemAdmin:
		return Permissions{
			ResourceApp:    {ActionRead},
			ResourceTable:  {ActionManage},
			ResourceView:   {ActionManage},
			ResourceRecord: impliable(ResourceRecord, ActionManage),
			ResourceRole:   {ActionManage},
		}
	case SystemEditor:
		return Permissions{
			ResourceApp:    {ActionRead},
			ResourceTable:  {ActionRead, ActionCreate, ActionUpdate, ActionCommentCreate, ActionCommentManage},
			ResourceView:   {ActionManage},
			ResourceRecord: {ActionRead, ActionCreate, ActionUpdate},
		}
	case SystemReader:
		return Permissions{
			ResourceApp:    {ActionRead},
			ResourceTable:  {ActionRead, ActionCommentCreate},
			ResourceView:   {ActionRead},
			ResourceRecord: {ActionRead},
		}
	default:
		return Permissions{}
	}
}

// impliable returns the declared action when the family registers it, and the
// implied set otherwise (records have no manage action of their own).
func impliable(rt ResourceType, a Action) []Action {
	if IsRegistered(rt, a) {
		for _, registered := range registry[rt] {
			if registered == a {
				return []Action{a}
			}
		}
	}
	return ImpliedActions(rt, []Action{a})
}
