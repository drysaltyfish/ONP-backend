package io

import (
	"context"
	"os"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/records"
)

// Filesystem failures of this slice are returned as they are: the HTTP edge and
// the job error both classify an untyped error as internal.error, and the
// errs.Internal whitelist of docs/agents/persistence.md §3 has no room for a
// second classifier. The one filesystem failure with its own code is a staged
// upload that disappeared (errFileMissing).

// Defaults of the import path when the configuration service is absent.
const (
	// DefaultImportFileBytes is the documented default of
	// limit.import_file_bytes: 50 MiB.
	DefaultImportFileBytes = 50 * 1024 * 1024
	// DefaultImportRows is the documented default of limit.import_rows.
	DefaultImportRows = 100_000
	// ProtocolMaxUploadBytes is the request-body cap of the upload route. It is
	// the protocol ceiling of a single request, not the tenant limit: the handler
	// enforces limit.import_file_bytes on top of it, so the 413 an oversized file
	// gets is the tenant limit and not the transport one.
	ProtocolMaxUploadBytes = 1024 * 1024 * 1024
	// stagingTTL is how long a staged upload may sit before an opportunistic
	// sweep removes it. A job that never runs (cancelled while pending, or a
	// process that died after staging) would otherwise leak the bytes.
	stagingTTL = 24 * time.Hour
	// importLockTimeout bounds how long one import waits for the table row lock.
	// The import holds that lock until commit, so a second import of the same
	// table answers 409 records.table_busy instead of queueing behind it for the
	// whole run (ticket 26, item 1). It is the shared bulk bound so the restore
	// path and the import path cannot drift apart.
	importLockTimeout = records.DefaultBulkLockTimeout
)

// importLimits is the effective limits provider, or nil when the slice was
// built without a configuration service.
func (s *Service) importLimits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// importFileBytes is the effective limit.import_file_bytes of one tenant.
func (s *Service) importFileBytes(tenantID string) int64 {
	if l := s.importLimits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportFileBytes); value > 0 {
			return value
		}
	}
	return DefaultImportFileBytes
}

// importRows is the effective limit.import_rows of one tenant.
func (s *Service) importRows(tenantID string) int64 {
	if l := s.importLimits(); l != nil {
		if value := l.Limit(tenantID, configsvc.KeyImportRows); value > 0 {
			return value
		}
	}
	return DefaultImportRows
}

// now is the injected clock in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// stagedInput is the Staging handle of one import attempt. The uploaded bytes
// belong to the attempt until its outcome is known: a failed attempt keeps them,
// because POST /v1/jobs/{id}/retry re-runs the same file_path; a succeeded or
// cancelled attempt removes them. The 24h sweep is the last resort for a job
// whose process died before any outcome was recorded.
type stagedInput struct {
	svc  *Service
	path string
}

// Release applies the terminal outcome to the staged bytes. The framework calls
// it only after the terminal state was written by the owner of the row.
func (in stagedInput) Release(ctx context.Context, outcome jobs.Outcome) error {
	if outcome.Status == jobs.StatusFailed {
		in.svc.log.InfoContext(ctx, "staged import kept for a retry", "path", in.path)
		return nil
	}
	return in.svc.removeStaged(ctx, in.path)
}

// guardImportRetry is the retry guard of jobs.KindImport: a retry re-runs the
// original parameters, so the staged upload it names must still exist. The file
// is touched so the staging sweep gives the new attempt a full window instead of
// reclaiming an upload that is about to be consumed.
func (s *Service) guardImportRetry(_ context.Context, job jobs.Job) error {
	path := stringParam(job.Params, "file_path")
	if path == "" || !s.underStaging(path) {
		return errStagedFileMissing()
	}
	now := s.now()
	if err := os.Chtimes(path, now, now); err != nil {
		if os.IsNotExist(err) {
			return errStagedFileMissing()
		}
		// The filesystem failure is returned as it is: the HTTP edge classifies
		// an untyped error as internal.error (see the package note at the top).
		return err
	}
	return nil
}
