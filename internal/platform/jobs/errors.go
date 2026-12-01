package jobs

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the job and artifact surface. The codes are fixed by the
// ticket and the OpenAPI document; handlers only render them.

// errJobNotFound is the canonical 404: a job of another tenant, a deleted job
// and a missing id are indistinguishable from outside.
func errJobNotFound() *errs.Error {
	return errs.New("job.not_found", http.StatusNotFound, "job not found")
}

// errJobNotCancellable refuses to cancel a job that already reached a terminal
// status.
func errJobNotCancellable(status Status) *errs.Error {
	e := errs.New("job.not_cancellable", http.StatusConflict, "job is already finished")
	e.Details = map[string]any{"status": string(status)}
	return e
}

// errJobNotRetryable refuses a retry of a job that is not failed or whose
// attempts are exhausted.
func errJobNotRetryable(status Status, attempt, maxAttempts int) *errs.Error {
	e := errs.New("job.not_retryable", http.StatusConflict, "job cannot be retried")
	e.Details = map[string]any{
		"status": string(status), "attempt": attempt, "max_attempts": maxAttempts,
	}
	return e
}

// translateNotFound rewrites the generic 404 db.One classifies into the
// resource-specific code the contract requires. Every other error is returned
// unchanged, so the single database classifier stays in one place.
func translateNotFound(err error, target *errs.Error) error {
	if e, ok := errs.As(err); ok && e.Code == "resource.not_found" {
		return target
	}
	return err
}

// errArtifactNotFound is the canonical 404 for an unknown or foreign artifact.
func errArtifactNotFound() *errs.Error {
	return errs.New("artifact.not_found", http.StatusNotFound, "artifact not found")
}

// errArtifactExpired reports an artifact past its seven-day window: the row
// still exists (that is what distinguishes it from a 404) but the bytes are
// gone.
func errArtifactExpired() *errs.Error {
	return errs.New("artifact.expired", http.StatusGone, "artifact expired")
}
