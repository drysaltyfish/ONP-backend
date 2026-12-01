package configsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type store struct {
	pool *pgxpool.Pool
	reg  *Registry
}

type storedRow struct {
	Scope     string
	TenantID  string
	Key       string
	Value     any
	UpdatedAt time.Time
}

// rows loads every stored row that applies to one scope view. A tenant view
// sees its own overrides plus the global rows; the global view sees only
// global rows.
func (s *store) rows(ctx context.Context, tenantID string) ([]storedRow, error) {
	q := `SELECT scope, tenant_id, key, value, updated_at FROM configs
		WHERE scope = 'global' OR (scope = 'tenant' AND tenant_id = $1)
		ORDER BY scope`
	rows, err := s.pool.Query(ctx, q, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedRow
	for rows.Next() {
		var r storedRow
		var raw []byte
		if err := rows.Scan(&r.Scope, &r.TenantID, &r.Key, &raw, &r.UpdatedAt); err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&r.Value); err != nil {
			return nil, fmt.Errorf("decode config value %s: %w", r.Key, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// versions returns the highest committed version per scope for one view.
func (s *store) versions(ctx context.Context, tenantID string) (global, tenant int64, err error) {
	q := `SELECT scope, COALESCE(MAX(version), 0) FROM config_versions
		WHERE scope = 'global' OR (scope = 'tenant' AND tenant_id = $1)
		GROUP BY scope`
	rows, err := s.pool.Query(ctx, q, tenantID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var scope string
		var v int64
		if err := rows.Scan(&scope, &v); err != nil {
			return 0, 0, err
		}
		if scope == ScopeGlobal {
			global = v
		} else {
			tenant = v
		}
	}
	return global, tenant, rows.Err()
}

// allVersions reports the highest version of every scope, used by the
// reconciliation loop when a notification was lost.
func (s *store) allVersions(ctx context.Context) (map[string]int64, int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT scope, tenant_id, MAX(version) FROM config_versions GROUP BY scope, tenant_id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	perTenant := map[string]int64{}
	var global int64
	for rows.Next() {
		var scope, tenantID string
		var v int64
		if err := rows.Scan(&scope, &tenantID, &v); err != nil {
			return nil, 0, err
		}
		if scope == ScopeGlobal {
			global = v
			continue
		}
		perTenant[tenantID] = v
	}
	return perTenant, global, rows.Err()
}

// configVersionRow is one immutable stored snapshot and the scope it belongs to.
type configVersionRow struct {
	scope    string
	tenantID string
	snapshot map[string]any
}

// versionRow loads one immutable snapshot.
func (s *store) versionRow(ctx context.Context, version int64) (configVersionRow, error) {
	var row configVersionRow
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT scope, tenant_id, snapshot FROM config_versions WHERE version = $1`, version).
		Scan(&row.scope, &row.tenantID, &raw)
	if err != nil {
		return configVersionRow{}, err
	}
	row.snapshot = map[string]any{}
	if err := json.Unmarshal(raw, &row.snapshot); err != nil {
		return configVersionRow{}, fmt.Errorf("decode config snapshot: %w", err)
	}
	return row, nil
}

// history pages versions newest first.
func (s *store) history(ctx context.Context, scope, tenantID string, limit int) ([]Version, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT version, scope, tenant_id, actor_id, created_at, changes
		FROM config_versions WHERE scope = $1 AND tenant_id = $2
		ORDER BY version DESC LIMIT $3`, scope, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		var raw []byte
		if err := rows.Scan(&v.Version, &v.Scope, &v.TenantID, &v.ActorID, &v.CreatedAt, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &v.Changes)
		}
		if v.Changes == nil {
			v.Changes = []Change{}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

type applyInput struct {
	Scope     string
	TenantID  string
	Target    map[string]any
	Replace   bool
	ActorID   string
	Now       time.Time
	Action    string
	Audit     ports.AuditSink
	Publisher events.Publisher
	RequestID string
}

type applyResult struct {
	Version  int64
	Snapshot map[string]any
	Changes  []Change
}

// apply writes one scope atomically: advisory lock, diff, upsert, immutable
// version, audit and notification all commit together or not at all.
func (s *store) apply(ctx context.Context, tx pgx.Tx, in applyInput) (applyResult, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1)::bigint)`, in.Scope+"/"+in.TenantID); err != nil {
		return applyResult{}, err
	}
	before, err := scopeRows(ctx, tx, in.Scope, in.TenantID)
	if err != nil {
		return applyResult{}, err
	}
	for k, v := range before {
		if normalized, nerr := s.reg.Normalize(k, v); nerr == nil {
			before[k] = normalized
		}
	}
	after := map[string]any{}
	if !in.Replace {
		for k, v := range before {
			after[k] = v
		}
	}
	for k, v := range in.Target {
		if v == nil {
			delete(after, k)
			continue
		}
		after[k] = v
	}
	changes := diffValues(before, after)
	for k := range before {
		if _, ok := after[k]; ok {
			continue
		}
		if _, err := tx.Exec(ctx, `DELETE FROM configs WHERE scope=$1 AND tenant_id=$2 AND key=$3`, in.Scope, in.TenantID, k); err != nil {
			return applyResult{}, err
		}
	}
	for k, v := range after {
		encoded, err := json.Marshal(v)
		if err != nil {
			return applyResult{}, err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO configs (scope, tenant_id, key, value, updated_by, updated_at)
			VALUES ($1,$2,$3,$4::jsonb,$5,$6)
			ON CONFLICT (scope, tenant_id, key) DO UPDATE
			SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at`,
			in.Scope, in.TenantID, k, encoded, in.ActorID, in.Now); err != nil {
			return applyResult{}, err
		}
	}
	snapJSON, err := json.Marshal(after)
	if err != nil {
		return applyResult{}, err
	}
	changeJSON, err := json.Marshal(changes)
	if err != nil {
		return applyResult{}, err
	}
	var version int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO config_versions (scope, tenant_id, snapshot, changes, actor_id, created_at)
		VALUES ($1,$2,$3::jsonb,$4::jsonb,$5,$6) RETURNING version`,
		in.Scope, in.TenantID, snapJSON, changeJSON, in.ActorID, in.Now).Scan(&version); err != nil {
		return applyResult{}, err
	}
	if in.Audit != nil {
		ev := ports.AuditEvent{
			TenantID:     in.TenantID,
			ActorID:      in.ActorID,
			Action:       in.Action,
			ResourceType: "config",
			ResourceID:   in.Scope + "/" + in.TenantID,
			Before:       changeSummary(changes, in.Scope, in.TenantID, version, true),
			After:        changeSummary(changes, in.Scope, in.TenantID, version, false),
			RequestID:    in.RequestID,
			At:           in.Now,
		}
		if err := in.Audit.Record(ctx, tx, ev); err != nil {
			return applyResult{}, fmt.Errorf("record config audit: %w", err)
		}
	}
	if in.Publisher != nil {
		ev := ports.Event{Kind: EventConfigChanged, Version: version, At: in.Now}
		if in.Scope == ScopeTenant {
			ev.TenantID = in.TenantID
		}
		if err := in.Publisher.Publish(ctx, tx, ev); err != nil {
			return applyResult{}, fmt.Errorf("publish config change: %w", err)
		}
	}
	return applyResult{Version: version, Snapshot: after, Changes: changes}, nil
}

func scopeRows(ctx context.Context, tx pgx.Tx, scope, tenantID string) (map[string]any, error) {
	rows, err := tx.Query(ctx, `SELECT key, value FROM configs WHERE scope=$1 AND tenant_id=$2`, scope, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out[key] = v
	}
	return out, rows.Err()
}

func diffValues(before, after map[string]any) []Change {
	keys := map[string]struct{}{}
	for k := range before {
		keys[k] = struct{}{}
	}
	for k := range after {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	changes := make([]Change, 0, len(sorted))
	for _, k := range sorted {
		b, a := before[k], after[k]
		if equalValue(b, a) {
			continue
		}
		changes = append(changes, Change{Key: k, Before: b, After: a})
	}
	return changes
}

func equalValue(a, b any) bool { return reflect.DeepEqual(a, b) }

// changeSummary renders the audit-visible shape of one configuration write.
// The action whitelist (audit/actions.go) only admits fixed metadata names, so
// the concrete key/value pairs travel under details: the whitelist keeps
// filtering the top level, where the sensitive-key backstop and the "only
// explainable members" rule live, while an operator can still read what the
// write changed. version is the version this write created, i.e. the same
// fact config_versions records.
func changeSummary(changes []Change, scope, tenantID string, version int64, before bool) map[string]any {
	keys := make([]string, 0, len(changes))
	details := make(map[string]any, len(changes))
	for _, change := range changes {
		keys = append(keys, change.Key)
		if before {
			details[change.Key] = change.Before
		} else {
			details[change.Key] = change.After
		}
	}
	return map[string]any{
		"scope":        scope,
		"scope_id":     tenantID,
		"changed_keys": keys,
		"version":      version,
		"details":      details,
	}
}
