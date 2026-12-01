package audit

import (
	"fmt"
	"sort"
	"strings"
)

// ActionSpec is one entry of the central audit action registry. Every slice
// that writes audit entries registers its action here instead of inventing
// names or summary shapes locally.
type ActionSpec struct {
	Name         string
	ResourceType string
	// AllowSystem permits an empty tenant for actions performed by the
	// platform itself (bootstrap, retention, migrations).
	AllowSystem bool
	// Fields whitelists the summary keys kept for this action. A nil list
	// keeps every non-sensitive key.
	Fields []string
}

// sensitiveKeys are stripped from every summary even when a caller supplies
// them. Audit rows are protected data, but secrets must never reach them.
var sensitiveKeys = map[string]struct{}{
	"password":      {},
	"password_hash": {},
	"new_password":  {},
	"token":         {},
	"access_token":  {},
	"refresh_token": {},
	"authorization": {},
	"cookie":        {},
	"headers":       {},
	"header":        {},
	"secret":        {},
	"client_secret": {},
	"private_key":   {},
	"api_key":       {},
	"body":          {},
}

// Registry is the immutable action whitelist used by the audit sink.
type Registry struct {
	specs map[string]ActionSpec
}

// NewRegistry builds a registry from explicit specs.
func NewRegistry(specs ...ActionSpec) *Registry {
	r := &Registry{specs: make(map[string]ActionSpec, len(specs))}
	for _, spec := range specs {
		// Duplicate registrations are programming errors; the last one wins so
		// that a slice can intentionally replace a placeholder.
		r.specs[spec.Name] = spec
	}
	return r
}

// Register adds or replaces one action.
func (r *Registry) Register(spec ActionSpec) {
	r.specs[spec.Name] = spec
}

// Lookup resolves one action.
func (r *Registry) Lookup(name string) (ActionSpec, bool) {
	spec, ok := r.specs[name]
	return spec, ok
}

// Names returns every registered action in deterministic order.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.specs))
	for name := range r.specs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Summarize validates the action and reduces before/after values to the
// explainable minimum registered for it.
func (r *Registry) Summarize(action string, before, after any) (any, any, error) {
	spec, ok := r.Lookup(action)
	if !ok {
		return nil, nil, fmt.Errorf("unregistered audit action %q", action)
	}
	return summarizeValue(spec, before), summarizeValue(spec, after), nil
}

func summarizeValue(spec ActionSpec, value any) any {
	if value == nil {
		return nil
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return value
	}
	allowed := map[string]struct{}{}
	for _, f := range spec.Fields {
		allowed[f] = struct{}{}
	}
	out := make(map[string]any, len(obj))
	for key, v := range obj {
		if _, secret := sensitiveKeys[strings.ToLower(key)]; secret {
			continue
		}
		if spec.Fields != nil {
			if _, ok := allowed[key]; !ok {
				continue
			}
		}
		out[key] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// configSummaryFields is the summary whitelist of the three configuration
// write actions. configsvc emits exactly this shape (see changeSummary): the
// scope metadata and a nested details map, so the concrete configuration keys
// never reach the top level of an audit summary.
var configSummaryFields = []string{"scope", "scope_id", "changed_keys", "version", "details"}

// DefaultRegistry is the registry shared by every slice. Later slices add
// their actions here so that names, resource types and summaries stay
// consistent.
func DefaultRegistry() *Registry {
	return NewRegistry(
		ActionSpec{Name: "auth.login", ResourceType: "user", AllowSystem: true, Fields: []string{"username", "outcome", "ip_hash"}},
		ActionSpec{Name: "auth.login_failed", ResourceType: "user", AllowSystem: true, Fields: []string{"username", "reason", "ip_hash"}},
		ActionSpec{Name: "auth.logout", ResourceType: "user", AllowSystem: true},
		ActionSpec{Name: "auth.refresh_reused", ResourceType: "refresh_token", AllowSystem: true},
		ActionSpec{Name: "tenant.create", ResourceType: "tenant", AllowSystem: true, Fields: []string{"name"}},
		ActionSpec{Name: "tenant.update", ResourceType: "tenant", AllowSystem: true, Fields: []string{"name", "status"}},
		ActionSpec{Name: "user.create", ResourceType: "user", AllowSystem: true, Fields: []string{"username", "email", "scopes"}},
		ActionSpec{Name: "user.update", ResourceType: "user", Fields: []string{"email", "status", "scopes", "group_ids"}},
		ActionSpec{Name: "user.password_reset", ResourceType: "user", Fields: []string{"revoked_refresh_tokens"}},
		ActionSpec{Name: "group.create", ResourceType: "group", Fields: []string{"name"}},
		ActionSpec{Name: "group.rename", ResourceType: "group", Fields: []string{"name"}},
		ActionSpec{Name: "group.delete", ResourceType: "group", Fields: []string{"name"}},
		ActionSpec{Name: "group.member_add", ResourceType: "group", Fields: []string{"user_ids", "applied"}},
		ActionSpec{Name: "group.member_remove", ResourceType: "group", Fields: []string{"user_ids", "removed"}},
		ActionSpec{Name: "role.create", ResourceType: "role", Fields: []string{"name", "scopes"}},
		ActionSpec{Name: "role.update", ResourceType: "role", Fields: []string{"name", "scopes"}},
		ActionSpec{Name: "role.delete", ResourceType: "role", Fields: []string{"name"}},
		ActionSpec{Name: "binding.add", ResourceType: "role_binding", Fields: []string{"role_id", "subject_type", "subject_id", "resource_type", "resource_id"}},
		ActionSpec{Name: "binding.remove", ResourceType: "role_binding", Fields: []string{"role_id", "subject_type", "subject_id", "resource_type", "resource_id"}},
		// The policy slice names its binding events role.binding.*; the
		// binding.add/remove entries above are kept for compatibility.
		ActionSpec{Name: "role.binding.create", ResourceType: "role_binding", Fields: []string{"app_id", "role_id", "principal_type", "principal_id", "resource_type", "resource_id"}},
		ActionSpec{Name: "role.binding.delete", ResourceType: "role_binding", Fields: []string{"app_id", "role_id", "principal_type", "principal_id", "resource_type", "resource_id"}},
		// Platform-scope configuration has no tenant, so these actions must
		// accept a tenantless event; without AllowSystem every global write
		// would roll back on its own audit entry.
		//
		// The summaries are metadata shaped: scope facts plus one details map
		// holding the configuration key/value pairs that actually moved.
		// Keeping the values one level down is what lets this whitelist stay
		// the sensitive-key and "explainable members" backstop instead of
		// being relaxed to admit arbitrary configuration keys.
		ActionSpec{Name: "config.write", ResourceType: "config", AllowSystem: true, Fields: configSummaryFields},
		ActionSpec{Name: "config.update", ResourceType: "config", AllowSystem: true, Fields: configSummaryFields},
		ActionSpec{Name: "config.rollback", ResourceType: "config", AllowSystem: true, Fields: configSummaryFields},
		ActionSpec{Name: "record.create", ResourceType: "record", Fields: []string{"table_id", "record_id", "fields"}},
		ActionSpec{Name: "record.update", ResourceType: "record", Fields: []string{"table_id", "record_id", "fields", "version", "previous_value", "value"}},
		ActionSpec{Name: "record.delete", ResourceType: "record", Fields: []string{"table_id", "record_id", "reason", "status"}},
		ActionSpec{Name: "record.restore", ResourceType: "record", Fields: []string{"table_id", "record_id", "reason", "status"}},
		ActionSpec{Name: "app.create", ResourceType: "app", Fields: []string{"name"}},
		ActionSpec{Name: "app.update", ResourceType: "app", Fields: []string{"name", "description"}},
		ActionSpec{Name: "app.delete", ResourceType: "app", Fields: []string{"name"}},
		ActionSpec{Name: "app.restore", ResourceType: "app", Fields: []string{"name"}},
		ActionSpec{Name: "table.create", ResourceType: "table", Fields: []string{"app_id", "name"}},
		ActionSpec{Name: "table.update", ResourceType: "table", Fields: []string{"name"}},
		ActionSpec{Name: "table.delete", ResourceType: "table", Fields: []string{"name"}},
		ActionSpec{Name: "table.restore", ResourceType: "table", Fields: []string{"name"}},
		ActionSpec{Name: "field.create", ResourceType: "field", Fields: []string{"table_id", "name", "type"}},
		ActionSpec{Name: "field.update", ResourceType: "field", Fields: []string{"table_id", "name", "type"}},
		ActionSpec{Name: "field.delete", ResourceType: "field", Fields: []string{"table_id", "name"}},
		ActionSpec{Name: "field.restore", ResourceType: "field", Fields: []string{"table_id", "name"}},
		ActionSpec{Name: "field.convert", ResourceType: "field", Fields: []string{"table_id", "name", "type", "from_type", "to_type"}},
		ActionSpec{Name: "field.reorder", ResourceType: "field", Fields: []string{"table_id", "field_ids"}},
		ActionSpec{Name: "view.create", ResourceType: "view", Fields: []string{"table_id", "name", "type"}},
		// view.update records the configuration diff (F-VEW-007): the version and
		// every configuration section a write changed, each on both sides. The
		// whitelist must name each section Config can carry, otherwise
		// summarizeValue drops the diff before it is stored — the same defect
		// ticket 15 fixed for the config.write actions.
		ActionSpec{Name: "view.update", ResourceType: "view", Fields: []string{
			"table_id", "name", "version",
			"filter", "sort", "group", "fields", "row_height",
			"date_field", "start_field", "end_field", "form",
		}},
		ActionSpec{Name: "view.delete", ResourceType: "view", Fields: []string{"table_id", "name"}},
		// M2 ticket 07 appends the comment actions here; the merge into
		// m2-integration re-sorts the registry as a whole. The body itself is
		// never summarized: "body" is a sensitive key and the summary keeps only
		// the identifiers of the discussion.
		ActionSpec{Name: "comment.create", ResourceType: "comment", Fields: []string{"table_id", "record_id", "parent_id", "field_id"}},
		ActionSpec{Name: "comment.update", ResourceType: "comment", Fields: []string{"table_id", "record_id", "resolved", "body_changed"}},
		ActionSpec{Name: "comment.delete", ResourceType: "comment", Fields: []string{"table_id", "record_id"}},
		// M2 ticket 13 appends the mention and inbox actions here. A mention
		// event reports whether the named principal was notified, which is the
		// audit fact of an @ that the recipient could not read; the notification
		// read event names the row it flipped.
		ActionSpec{Name: "comment.mention", ResourceType: "comment", Fields: []string{"table_id", "record_id", "principal_type", "principal_id", "notified"}},
		// The read event is one row per call for the batch it flipped (ticket 19):
		// the summary keeps the size of that batch, not the kind of each row.
		ActionSpec{Name: "notification.read", ResourceType: "notification", Fields: []string{"count"}},
		// M2 ticket 08 appends the history restore action here. A restore always
		// acts on a table (a record restore is a replay of one of its rows), so the
		// resource is the table and the summary names the replayed target and the
		// number of records and fields it changed.
		ActionSpec{Name: "history.restore", ResourceType: "table", Fields: []string{
			"table_id", "record_id", "scope", "target_seq", "target_time",
			"records_changed", "fields_changed", "warning_count", "fields", "version",
		}},
		// The job framework writes its events from background workers and the
		// maintenance sweep, which have no request context, so every job action
		// accepts a tenantless event.
		ActionSpec{Name: "job.submit", ResourceType: "job", AllowSystem: true, Fields: []string{"type", "max_attempts", "retry_of", "attempt"}},
		ActionSpec{Name: "job.succeed", ResourceType: "job", AllowSystem: true, Fields: []string{"type", "status", "attempt", "error"}},
		ActionSpec{Name: "job.fail", ResourceType: "job", AllowSystem: true, Fields: []string{"type", "status", "attempt", "error"}},
		ActionSpec{Name: "job.cancel", ResourceType: "job", AllowSystem: true, Fields: []string{"type", "status", "attempt", "reason"}},
		ActionSpec{Name: "artifact.expire", ResourceType: "artifact", AllowSystem: true, Fields: []string{"job_id", "byte_size"}},
		// M2 ticket 14 appends the import actions here. A bulk write suppresses
		// its per-record entries, so these four are the audit fact of an import:
		// the input hash and row count on submit, the outcome on success, the
		// API code on failure (never a message, which could quote a cell value)
		// and the rollback on cancellation. They run inside the job worker,
		// which has no request context, so they accept a tenantless event.
		ActionSpec{Name: "import.submit", ResourceType: "import", AllowSystem: true, Fields: []string{"table_id", "format", "filename", "file_sha256", "file_bytes", "rows", "dry_run", "columns"}},
		ActionSpec{Name: "import.succeed", ResourceType: "import", AllowSystem: true, Fields: []string{"table_id", "dry_run", "rows", "error_count", "artifact_id", "file_sha256"}},
		ActionSpec{Name: "import.fail", ResourceType: "import", AllowSystem: true, Fields: []string{"table_id", "file_sha256", "error"}},
		ActionSpec{Name: "import.cancel", ResourceType: "import", AllowSystem: true, Fields: []string{"table_id", "rows"}},
		// M2 ticket 15 appends the export actions here (the M2-19 review closed the
		// gap the first pass left: the export path was audited only through its
		// job events). The four events are the audit fact of one export: what was
		// asked (the table, the format and the projection), the produced artifact,
		// the API code of a failure (never a message, which could quote a cell
		// value) and the retention sweep that closed the download window. The
		// worker has no request context, so they accept a tenantless event.
		ActionSpec{Name: "export.submit", ResourceType: "export", AllowSystem: true, Fields: []string{"table_id", "format", "view_id", "fields", "filter"}},
		ActionSpec{Name: "export.succeed", ResourceType: "export", AllowSystem: true, Fields: []string{"table_id", "format", "rows", "artifact_id", "byte_size"}},
		ActionSpec{Name: "export.fail", ResourceType: "export", AllowSystem: true, Fields: []string{"table_id", "format", "error"}},
		ActionSpec{Name: "export.expire", ResourceType: "export", AllowSystem: true, Fields: []string{"job_id", "artifact_id", "byte_size"}},
		ActionSpec{Name: "audit.export", ResourceType: "audit", AllowSystem: true, Fields: []string{"filters", "rows", "bytes"}},
		ActionSpec{Name: "audit.purge", ResourceType: "audit", AllowSystem: true, Fields: []string{"retention_days", "deleted", "batches"}},
		// M2 ticket 10 appends the view sharing actions here. The summary keeps
		// the visibility, the whitelist and the token id, never a token secret:
		// "token" is a sensitive key and only the hash is stored anyway.
		ActionSpec{Name: "view.share.update", ResourceType: "view", Fields: []string{"visibility", "subjects"}},
		ActionSpec{Name: "view.share.token.create", ResourceType: "view", Fields: []string{"token_id", "expires_at"}},
		ActionSpec{Name: "view.share.token.revoke", ResourceType: "view", Fields: []string{"token_id"}},
		// M2 ticket 17 appends the search rebuild action here. A rebuild is a
		// platform operation that may run without a caller (the startup self
		// check), so the entry accepts a tenantless event and keeps the tenant it
		// rebuilt, the reason and the counts.
		ActionSpec{Name: "search.reindex", ResourceType: "search", AllowSystem: true, Fields: []string{"tenant_id", "reason", "model", "tables", "records"}},
	)
}
