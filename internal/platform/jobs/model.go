// Package jobs is the asynchronous task framework of the service: the job
// state machine, the worker pool with its lease, the retry and expiry rules,
// and the local artifact store the download endpoint serves.
//
// The package is a platform slice, not a feature slice: import, export, audit
// export, table restore and search reindex all run through it and only supply
// a Handler. A job is the operational fact of an execution; whether the
// business data was written is decided by the caller's transaction, never by
// the job status.
package jobs

import (
	"time"
)

// Kind is the job type. It is fixed by the schema CHECK constraint: a new
// capability adds a kind here and in a migration, not an untyped string.
type Kind string

const (
	KindImport        Kind = "import"
	KindExport        Kind = "export"
	KindAuditExport   Kind = "audit_export"
	KindTableRestore  Kind = "table_restore"
	KindSearchReindex Kind = "search_reindex"
)

// Valid reports whether k is one of the registered job types.
func (k Kind) Valid() bool {
	switch k {
	case KindImport, KindExport, KindAuditExport, KindTableRestore, KindSearchReindex:
		return true
	default:
		return false
	}
}

// Status is the job state. The machine is:
//
//	pending → running → succeeded | failed | cancelled
//	pending → cancelled | expired
//	running → cancelled | expired
//
// A terminal status is final: retrying a failed job creates a new attempt (a
// new row) instead of moving the old one back to pending, so the history of an
// execution is never rewritten.
type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	StatusExpired   Status = "expired"
)

// Terminal reports whether s is a final status.
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusCancelled, StatusExpired:
		return true
	default:
		return false
	}
}

// transitions is the complete status machine: the only legal targets of each
// status. Every write path asks canTransition first and the UPDATE itself
// carries the expected source status, so a stale writer (a worker whose lease
// was recovered) can never overwrite a state it no longer owns.
var transitions = map[Status][]Status{
	StatusPending: {StatusRunning, StatusCancelled, StatusExpired},
	StatusRunning: {StatusSucceeded, StatusFailed, StatusCancelled, StatusExpired},
}

// canTransition reports whether from → to is a legal move.
func canTransition(from, to Status) bool {
	for _, candidate := range transitions[from] {
		if candidate == to {
			return true
		}
	}
	return false
}

// JobError is the failure a job records. Code is the API error code of the
// failure (validation.invalid, job.lease_expired, …), so an operator can tell
// a rejected input from a crashed worker without reading logs.
type JobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Job is one job row as the API exposes it. Tenant, creator, params and the
// lease columns are deliberately absent from the JSON: they are operational
// details of the server, not of the caller's resource.
type Job struct {
	ID          string         `json:"id"`
	TenantID    string         `json:"-"`
	CreatedBy   string         `json:"-"`
	Type        Kind           `json:"type"`
	Status      Status         `json:"status"`
	Params      map[string]any `json:"-"`
	Progress    int            `json:"progress"`
	Phase       string         `json:"phase"`
	Attempt     int            `json:"attempt"`
	MaxAttempts int            `json:"max_attempts"`
	WorkerID    string         `json:"-"`
	LeaseUntil  *time.Time     `json:"-"`
	Error       *JobError      `json:"error"`
	Result      map[string]any `json:"result"`
	CreatedAt   time.Time      `json:"created_at"`
	StartedAt   *time.Time     `json:"started_at"`
	FinishedAt  *time.Time     `json:"finished_at"`
	ExpiresAt   time.Time      `json:"expires_at"`
	// DownloadURL is derived on read: the content endpoint of the job's first
	// live artifact, or empty when the job produced none.
	DownloadURL string `json:"download_url"`
}

// Filter is the read filter of List. Every member narrows the read; the zero
// value lists the caller tenant's jobs of every type and table.
type Filter struct {
	// TenantID is the tenant that owns the jobs. Empty reads the tenant of the
	// request context, so an endpoint cannot list another tenant's tasks by
	// accident.
	TenantID string
	// Kind restricts the list to one job type; empty lists every type.
	Kind Kind
	// TableID keeps the jobs whose parameters name the table; empty keeps every
	// table.
	TableID string
	// Limit and Offset page the newest first. A non-positive Limit uses
	// defaultListLimit.
	Limit  int
	Offset int
}

// ArtifactKind is the sort of output a job produced.
type ArtifactKind string

const (
	ArtifactDryRunReport ArtifactKind = "dry_run_report"
	ArtifactExport       ArtifactKind = "export"
	ArtifactAuditExport  ArtifactKind = "audit_export"
)

// Valid reports whether k is one of the registered artifact kinds.
func (k ArtifactKind) Valid() bool {
	switch k {
	case ArtifactDryRunReport, ArtifactExport, ArtifactAuditExport:
		return true
	default:
		return false
	}
}

// Artifact is one stored output of a job. The storage path and the deletion
// stamp stay server-side: a caller addresses an artifact by id only.
type Artifact struct {
	ID             string       `json:"id"`
	TenantID       string       `json:"-"`
	JobID          string       `json:"job_id"`
	Kind           ArtifactKind `json:"kind"`
	Filename       string       `json:"filename"`
	ContentType    string       `json:"content_type"`
	ByteSize       int64        `json:"byte_size"`
	ChecksumSHA256 string       `json:"checksum_sha256"`
	CreatedAt      time.Time    `json:"created_at"`
	ExpiresAt      time.Time    `json:"expires_at"`
	DownloadURL    string       `json:"download_url"`

	storagePath string
	deletedAt   *time.Time
}

// Expired reports whether the artifact is past its retention window.
func (a Artifact) Expired(now time.Time) bool {
	return a.deletedAt != nil || !a.ExpiresAt.After(now)
}
