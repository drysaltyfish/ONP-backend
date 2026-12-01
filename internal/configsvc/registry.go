package configsvc

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// ValueType is the transport shape of one configuration value.
type ValueType string

const (
	TypeInt    ValueType = "int"
	TypeBool   ValueType = "bool"
	TypeEnum   ValueType = "enum"
	TypeString ValueType = "string"
)

// Configuration keys with dedicated limits logic. The limits service and the
// admin limits view both address these exact keys; there is no second store.
const (
	KeyAppCount          = "limit.app_count"
	KeyTableCount        = "limit.table_count"
	KeyFieldCount        = "limit.field_count"
	KeyRecordCount       = "limit.record_count"
	KeyTextLength        = "limit.text_length"
	KeyOptionCount       = "limit.option_count"
	KeyBatchSize         = "limit.batch_size"
	KeyPageSize          = "limit.page_size"
	KeyViewCount         = "limit.view_count"
	KeyCollabConnections = "limit.collab_connections"
	KeyRateTenant        = "limit.rate_tenant"
	KeyRateUser          = "limit.rate_user"

	// KeyMentionsPerComment caps how many principals one comment may name. A
	// group mention is charged one slot per member it expands to, so the cap
	// bounds the identity and record reads a single @ can trigger instead of
	// the size of the submitted array alone (ticket 19).
	KeyMentionsPerComment = "limit.mentions_per_comment"

	KeyMessageBytes         = "collab.message_bytes"
	KeyInboundPerSecond     = "collab.inbound_per_second"
	KeyQueueMessages        = "collab.queue_messages"
	KeyQueueBytes           = "collab.queue_bytes"
	KeySnapshotChunkRecords = "collab.snapshot_chunk_records"
	KeyResumeMaxOps         = "collab.resume_max_ops"
	KeyRetentionHours       = "collab.retention_hours"

	KeyAuditRetentionDays   = "audit.retention_days"
	KeyHistoryRetentionDays = "history.retention_days"
	KeyRequestTimeout       = "request.timeout_seconds"
	KeyAppCreatePolicy      = "app.create_policy"

	// KeyImportFileBytes caps one multipart import upload. The upload route of
	// the import slice reads it per request, so it is hot-updatable like the
	// other limit keys.
	KeyImportFileBytes = "limit.import_file_bytes"

	// KeyImportRows caps the data rows of one import. The import slice reads it
	// when it counts the staged file, so an oversized file is a 422 of the
	// upload rather than a failed job.
	KeyImportRows = "limit.import_rows"

	// KeyConvertRows caps how many stored values one synchronous field
	// definition change may rewrite. Above it the request is refused with 422
	// limit.convert_rows_exceeded before the first batch, so a type change can
	// never be the whole-table load it used to be (ticket 14).
	KeyConvertRows = "limit.convert_rows"

	// KeyConvertBatch is the keyset page size of one field conversion: values
	// are read, converted and written back one batch at a time, so memory stays
	// bounded by the batch instead of the table (ticket 14).
	KeyConvertBatch = "limit.convert_batch"

	// KeyJobsWorkers and KeyJobsTenantConcurrency are the two worker knobs of
	// the job framework. Their names are owned by that package.
	KeyJobsWorkers           = jobs.KeyWorkers
	KeyJobsTenantConcurrency = jobs.KeyTenantConcurrency

	// KeySearchModel is the token space the full-table search index of one tenant
	// was built with (M2 ticket 17, spec D7.3). It is a runtime fact, not a knob:
	// the reindex job writes it, and the search service compares it with the
	// model of the running process to decide between "search" and "rebuild
	// required". The value is the versioned token space string
	// "<tokenizer>+dict/<hash>+rules/<version>".
	KeySearchModel = "search.model"
)

// FeatureKey is the configuration key behind a feature switch.
func FeatureKey(name string) string { return "feature." + name }

// Spec declares one registered configuration key.
type Spec struct {
	Key               string
	Type              ValueType
	Default           any
	Min               int64
	Max               int64
	Enum              []string
	TenantOverridable bool
	// CappedByGlobal marks a limit-shaped key: a tenant override may only lower
	// the effective global value, never raise it (FEATURES §6.1, F-PLT-004).
	// A write above the ceiling is rejected, and a pre-existing override above a
	// lowered global resolves to the global value on read (spec ticket 16, D9).
	CappedByGlobal bool
}

// Registry is the immutable key registry. It is safe for concurrent use.
type Registry struct {
	byKey    map[string]Spec
	keys     []string
	features []string
}

const (
	maxCount     = 10_000_000
	maxTextBytes = 1_000_000
	maxRate      = 100_000
)

// DefaultRegistry returns the built-in registry of M1 keys and defaults.
func DefaultRegistry() *Registry { return defaultRegistry }

var defaultRegistry = NewRegistry()

// NewRegistry builds the M1 registry. Every key listed in the configuration
// ticket is registered exactly once with its documented default and bounds.
func NewRegistry() *Registry {
	count := func(key string, def, min, max int64, tenant bool) Spec {
		return Spec{Key: key, Type: TypeInt, Default: def, Min: min, Max: max, TenantOverridable: tenant}
	}
	limit := func(key string, def, max int64) Spec {
		spec := count(key, def, 1, max, true)
		spec.CappedByGlobal = true
		return spec
	}
	specs := []Spec{
		limit(KeyAppCount, 200, maxCount),
		limit(KeyTableCount, 50, 1_000),
		limit(KeyFieldCount, 200, 1_000),
		limit(KeyRecordCount, 1_000_000, 100_000_000),
		limit(KeyTextLength, 100_000, maxTextBytes),
		limit(KeyOptionCount, 2_000, 100_000),
		limit(KeyBatchSize, 1_000, 1_000),
		// limit.page_size is a ceiling, not a page size: a request without ?limit
		// keeps pagination.DefaultSize, which converges to this ceiling. Lowering
		// it therefore never turns a plain list request into a 422; only an
		// explicit ?limit is judged against it (ticket 12).
		limit(KeyPageSize, 1_000, 1_000),
		limit(KeyViewCount, 50, 1_000),
		limit(KeyCollabConnections, 500, maxRate),
		limit(KeyRateTenant, 100, maxRate),
		limit(KeyRateUser, 20, maxRate),
		limit(KeyMessageBytes, 65_536, 10_485_760),
		limit(KeyInboundPerSecond, 50, maxRate),
		limit(KeyQueueMessages, 256, 65_536),
		limit(KeyQueueBytes, 1_048_576, 1_073_741_824),
		limit(KeySnapshotChunkRecords, 1_000, 100_000),
		limit(KeyResumeMaxOps, 10_000, 10_000_000),
		limit(KeyRetentionHours, 168, 8_760),
		limit(KeyImportFileBytes, 50*1024*1024, 1024*1024*1024),
		limit(KeyImportRows, 100_000, 1_000_000),
		// A field conversion streams its values in keyset batches. The row cap
		// matches the ticket 14 default and is deliberately far below the record
		// count limit: a larger conversion belongs to an async job, not one
		// request (ticket 14).
		limit(KeyConvertRows, 100_000, maxCount),
		limit(KeyConvertBatch, 1_000, 10_000),
		// The mention cap is deliberately far below the generic batch size: one
		// mention costs an identity read plus a full record read per expanded
		// principal, so a batch-sized cap would still allow a thousand of them
		// (ticket 19).
		limit(KeyMentionsPerComment, 50, 1_000),
		count(KeyJobsWorkers, jobs.DefaultWorkers, 1, 64, false),
		count(KeyJobsTenantConcurrency, jobs.DefaultTenantConcurrency, 1, 64, false),
		{Key: KeyAuditRetentionDays, Type: TypeInt, Default: int64(180), Min: 1, Max: 3_650},
		{Key: KeyHistoryRetentionDays, Type: TypeInt, Default: int64(180), Min: 1, Max: 3_650, TenantOverridable: true},
		{Key: KeyRequestTimeout, Type: TypeInt, Default: int64(30), Min: 1, Max: 300},
		{Key: KeyAppCreatePolicy, Type: TypeEnum, Default: "all_members", Enum: []string{"all_members", "tenant_admins"}, TenantOverridable: true},
		// The stored search model is per tenant: the index rows of one tenant are
		// rebuilt by that tenant's reindex job, and a platform-level value could
		// not describe a tenant halfway through a rebuild. An empty value means
		// "never needed a rebuild" (see migration 0018).
		{Key: KeySearchModel, Type: TypeString, Default: "", TenantOverridable: true},
	}
	features := []string{"ai", "workflow", "dashboard", "public_form", "spreadsheet_io"}
	for _, name := range features {
		specs = append(specs, Spec{Key: FeatureKey(name), Type: TypeBool, Default: false})
	}
	r := &Registry{byKey: make(map[string]Spec, len(specs)), features: features}
	for _, s := range specs {
		if _, dup := r.byKey[s.Key]; dup {
			panic("duplicate config key " + s.Key)
		}
		r.byKey[s.Key] = s
		r.keys = append(r.keys, s.Key)
	}
	sort.Strings(r.keys)
	return r
}

// Spec returns the declaration of one key.
func (r *Registry) Spec(key string) (Spec, bool) {
	s, ok := r.byKey[key]
	return s, ok
}

// Keys lists every registered key in stable order.
func (r *Registry) Keys() []string { return append([]string(nil), r.keys...) }

// FeatureNames lists the built-in feature switches in stable order.
func (r *Registry) FeatureNames() []string { return append([]string(nil), r.features...) }

// Normalize validates raw (decoded JSON) against the key declaration and
// returns its canonical Go representation.
func (r *Registry) Normalize(key string, raw any) (any, *errs.Error) {
	spec, ok := r.byKey[key]
	if !ok {
		return nil, invalidValue(key, "unknown configuration key")
	}
	switch spec.Type {
	case TypeBool:
		v, ok := raw.(bool)
		if !ok {
			return nil, invalidValue(key, "value must be a boolean")
		}
		return v, nil
	case TypeEnum:
		v, ok := raw.(string)
		if !ok {
			return nil, invalidValue(key, "value must be a string")
		}
		for _, allowed := range spec.Enum {
			if v == allowed {
				return v, nil
			}
		}
		return nil, invalidValue(key, "value must be one of "+joinEnum(spec.Enum))
	case TypeString:
		v, ok := raw.(string)
		if !ok {
			return nil, invalidValue(key, "value must be a string")
		}
		return v, nil
	case TypeInt:
		n, ok := asInt64(raw)
		if !ok {
			return nil, invalidValue(key, "value must be an integer")
		}
		if n < spec.Min || n > spec.Max {
			return nil, invalidValue(key, fmt.Sprintf("value must be between %d and %d", spec.Min, spec.Max))
		}
		return n, nil
	default:
		return nil, invalidValue(key, "unsupported value type")
	}
}

func asInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case float64:
		if float64(int64(v)) != v {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		n, err := strconv.ParseInt(string(v), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func joinEnum(values []string) string {
	out := ""
	for i, v := range values {
		if i > 0 {
			out += ", "
		}
		out += v
	}
	return out
}
