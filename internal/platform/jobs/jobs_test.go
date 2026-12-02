package jobs_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestSubmitQueuesAPendingJob states the submission contract: a job is created
// pending, attempt 0, with the documented retention and the fields the REST
// contract exposes.
func TestSubmitQueuesAPendingJob(t *testing.T) {
	h := newHarness(t)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport, Params: map[string]any{"format": "csv"}})
	if job.ID == "" {
		t.Fatal("submit returned no id")
	}
	if job.Status != jobs.StatusPending || job.Attempt != 0 || job.Progress != 0 {
		t.Fatalf("new job = %s/attempt %d/progress %d, want pending/0/0", job.Status, job.Attempt, job.Progress)
	}
	if job.MaxAttempts != jobs.DefaultMaxAttempts {
		t.Fatalf("max_attempts = %d, want %d", job.MaxAttempts, jobs.DefaultMaxAttempts)
	}
	if got := job.ExpiresAt.Sub(job.CreatedAt); got != jobs.JobRetention {
		t.Fatalf("expires_at - created_at = %v, want %v", got, jobs.JobRetention)
	}

	res := h.do(http.MethodGet, "/v1/jobs/"+job.ID)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET job = %d, want 200: %s", res.StatusCode, readAll(t, res))
	}
	payload := decodeJob(t, res)
	if payload.ID != job.ID || payload.Type != string(jobs.KindExport) || payload.Status != string(jobs.StatusPending) {
		t.Fatalf("job payload = %+v", payload)
	}
	if payload.Attempt != 0 || payload.MaxAttempts != jobs.DefaultMaxAttempts || payload.DownloadURL != "" {
		t.Fatalf("job payload = %+v, want attempt 0, max %d and no download url", payload, jobs.DefaultMaxAttempts)
	}
	if payload.StartedAt != nil || payload.FinishedAt != nil {
		t.Fatalf("a pending job has no start/finish time: %+v", payload)
	}
	if actions := h.auditActions(job.ID); len(actions) != 1 || actions[0] != "job.submit" {
		t.Fatalf("audit actions = %v, want [job.submit]", actions)
	}
}

// TestSubmitRejectsAnUnknownType: the type enum is part of the contract, so a
// caller mistake is a 422 rather than a job that fails later.
func TestSubmitRejectsAnUnknownType(t *testing.T) {
	h := newHarness(t)
	_, err := h.svc.Submit(h.ctx(), jobs.SubmitInput{Type: jobs.Kind("nonsense")})
	if err == nil {
		t.Fatal("submit accepted an unknown job type")
	}
	apiErr, ok := errs.As(err)
	if !ok || apiErr.Code != "validation.invalid" || apiErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("error = %v, want 422 validation.invalid", err)
	}
}

// TestGetHidesAnotherTenantsJob: the tenant filter is part of the read, so a
// foreign job is a 404 and not a leak of its existence.
func TestGetHidesAnotherTenantsJob(t *testing.T) {
	h := newHarness(t)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	other := h.stack.Seed().NewTenant()

	res := h.doAs(other.TenantID, other.UserID, http.MethodGet, "/v1/jobs/"+job.ID)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign job = %d, want 404", res.StatusCode)
	}
	if code := decodeError(t, res).Error.Code; code != "job.not_found" {
		t.Fatalf("code = %q, want job.not_found", code)
	}

	res = h.do(http.MethodGet, "/v1/jobs/01J0000000000000000000000ZZ")
	if res.StatusCode != http.StatusNotFound || decodeError(t, res).Error.Code != "job.not_found" {
		t.Fatalf("unknown job = %d, want 404 job.not_found", res.StatusCode)
	}
}

// TestCancelPendingJobTransitionsImmediately covers the first half of the
// cancel rule: a job no worker claimed is cancelled at once and audited.
func TestCancelPendingJobTransitionsImmediately(t *testing.T) {
	h := newHarness(t)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})

	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d, want 200", res.StatusCode)
	}
	payload := decodeJob(t, res)
	if payload.Status != string(jobs.StatusCancelled) {
		t.Fatalf("status = %q, want cancelled", payload.Status)
	}
	if payload.FinishedAt == nil {
		t.Fatal("a cancelled job has a finish time")
	}
	if actions := h.auditActions(job.ID); len(actions) != 2 || actions[1] != "job.cancel" {
		t.Fatalf("audit actions = %v, want job.submit then job.cancel", actions)
	}

	res = h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("second cancel = %d, want 409", res.StatusCode)
	}
	if code := decodeError(t, res).Error.Code; code != "job.not_cancellable" {
		t.Fatalf("code = %q, want job.not_cancellable", code)
	}
}

// TestRetryCreatesANewAttemptWhileKeepingTheOriginal covers the retry rule: a
// failed job is retried by queueing a new attempt, and the original record is
// left untouched.
func TestRetryCreatesANewAttemptWhileKeepingTheOriginal(t *testing.T) {
	h := newHarness(t)
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		return nil, errors.New("the export target is unreachable")
	})
	h.start()

	first := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	failed := h.waitStatus(first.ID, jobs.StatusFailed)
	if failed.Error == nil || failed.Error.Code != "job.failed" {
		t.Fatalf("failed job error = %+v, want job.failed", failed.Error)
	}
	if failed.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", failed.Attempt)
	}

	res := h.do(http.MethodPost, "/v1/jobs/"+first.ID+"/retry")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("retry = %d, want 200", res.StatusCode)
	}
	retried := decodeJob(t, res)
	if retried.ID == first.ID {
		t.Fatal("retry must queue a new attempt: the original record is history")
	}
	if retried.Status != string(jobs.StatusPending) || retried.Attempt != failed.Attempt {
		t.Fatalf("retried job = %s/attempt %d, want pending/attempt %d", retried.Status, retried.Attempt, failed.Attempt)
	}
	if retried.MaxAttempts != failed.MaxAttempts {
		t.Fatalf("retried max_attempts = %d, want %d", retried.MaxAttempts, failed.MaxAttempts)
	}
	if actions := h.auditActions(retried.ID); len(actions) == 0 || actions[0] != "job.submit" {
		t.Fatalf("retried job audit = %v, want a job.submit entry", actions)
	}

	original := h.waitStatus(first.ID, jobs.StatusFailed)
	if original.Attempt != failed.Attempt || original.FinishedAt == nil {
		t.Fatalf("the original record changed: %+v", original)
	}
}

// TestRetryRefusesAJobAtItsAttemptLimit: once the attempts are exhausted the
// only way forward is a new job.
func TestRetryRefusesAJobAtItsAttemptLimit(t *testing.T) {
	h := newHarness(t)
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		return nil, errors.New("still unreachable")
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport, MaxAttempts: 1})
	failed := h.waitStatus(job.ID, jobs.StatusFailed)
	if failed.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", failed.Attempt)
	}

	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/retry")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("retry at the attempt limit = %d, want 409", res.StatusCode)
	}
	if code := decodeError(t, res).Error.Code; code != "job.not_retryable" {
		t.Fatalf("code = %q, want job.not_retryable", code)
	}

	// A job that never failed is not retryable either.
	pending := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	res = h.do(http.MethodPost, "/v1/jobs/"+pending.ID+"/retry")
	if res.StatusCode != http.StatusConflict || decodeError(t, res).Error.Code != "job.not_retryable" {
		t.Fatalf("retry of a pending job = %d, want 409 job.not_retryable", res.StatusCode)
	}
}

// TestWorkerRunsAJobToSuccess is the happy path of the pool: claim, run,
// report the result and record the success.
func TestWorkerRunsAJobToSuccess(t *testing.T) {
	h := newHarness(t)
	var progress []int
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		if err := run.Progress(40, "collecting"); err != nil {
			return nil, err
		}
		progress = append(progress, 40)
		return map[string]any{"rows": 2}, nil
	})
	h.start()

	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	done := h.waitStatus(job.ID, jobs.StatusSucceeded)
	if done.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", done.Attempt)
	}
	if done.Progress != 100 {
		t.Fatalf("progress = %d, want 100", done.Progress)
	}
	if done.Result["rows"] != float64(2) && done.Result["rows"] != 2 {
		t.Fatalf("result = %v, want rows=2", done.Result)
	}
	if done.StartedAt == nil || done.FinishedAt == nil {
		t.Fatalf("a finished job has start and finish times: %+v", done)
	}
	if done.Error != nil {
		t.Fatalf("a successful job records no error: %+v", done.Error)
	}
	if len(progress) != 1 {
		t.Fatalf("handler progress calls = %v, want one", progress)
	}
	if actions := h.auditActions(job.ID); len(actions) != 2 || actions[1] != "job.succeed" {
		t.Fatalf("audit actions = %v, want job.submit then job.succeed", actions)
	}
}

// TestWorkerFailsAJobWithoutAHandler: a job type whose handler is not
// registered in this process fails instead of sitting in the queue forever.
//
// The framework of the assembled application registers a handler for every job
// type its slices ship — ticket 17 registered search_reindex, the type this test
// used to stand for as "unhandled" — so the assertion owns a framework of its
// own. That keeps it about the framework rule (an unregistered type must not sit
// in the queue) and independent of which slices the composition happens to
// include.
func TestWorkerFailsAJobWithoutAHandler(t *testing.T) {
	h := newHarness(t)
	bare := h.bareService()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bare.Start(ctx)
	job, err := bare.Submit(h.ctx(), jobs.SubmitInput{Type: jobs.KindSearchReindex})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	deadline := time.Now().Add(waitBudget(15 * time.Second))
	var failed jobs.Job
	for time.Now().Before(deadline) {
		current, err := bare.Get(h.ctx(), job.ID)
		if err != nil {
			t.Fatalf("get job %s: %v", job.ID, err)
		}
		if current.Status == jobs.StatusFailed {
			failed = current
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if failed.ID == "" {
		t.Fatalf("job %s never failed", job.ID)
	}
	if failed.Error == nil || failed.Error.Code != "job.handler_unavailable" {
		t.Fatalf("error = %+v, want job.handler_unavailable", failed.Error)
	}
	if actions := h.auditActions(job.ID); len(actions) != 2 || actions[1] != "job.fail" {
		t.Fatalf("audit actions = %v, want job.submit then job.fail", actions)
	}
}

// TestRunningJobIsCancelledCooperatively is the second half of the cancel rule:
// the handler is stopped through its context and the job only becomes
// cancelled after the handler returned, so a rolled-back transaction is never
// recorded as a cancelled job with committed data.
//
// The intermediate state is observed while the test still owns the handler. The
// handler parks after it saw the cancellation and the test releases it only
// after reading cancelling; the cancel response is read back from the row, so a
// handler that is free to return at that moment races the worker's own terminal
// write and makes the response say cancelled. Parking the handler turns
// "winding down" into a state the test decides, not a timing window.
func TestRunningJobIsCancelledCooperatively(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	windingDown := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	h.svc.Register(jobs.KindImport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		close(started)
		<-ctx.Done()
		close(windingDown)
		<-release
		return nil, ctx.Err()
	})
	h.start()
	// Registered after h.start, so it runs before the worker is stopped: a failed
	// assertion can never leave the handler parked inside a cleanup that waits
	// for it.
	t.Cleanup(unblock)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindImport})
	h.waitStatus(job.ID, jobs.StatusRunning)
	<-started

	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d, want 200", res.StatusCode)
	}
	if phase := decodeJob(t, res).Phase; phase != "cancelling" {
		t.Fatalf("phase = %q, want cancelling while the handler winds down", phase)
	}
	select {
	case <-windingDown:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("the handler never observed the cancellation")
	}
	// The handler is in its wind-down and only this test can end it, so the
	// stored phase has to stay cancelling: the terminal write belongs to the
	// handler's return, not to the cancel request.
	parked, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job %s: %v", job.ID, err)
	}
	if parked.Status != jobs.StatusRunning || parked.Phase != "cancelling" {
		t.Fatalf("job while the handler winds down = %s/%s, want running/cancelling", parked.Status, parked.Phase)
	}
	unblock()
	cancelled := h.waitStatus(job.ID, jobs.StatusCancelled)
	if cancelled.Error != nil {
		t.Fatalf("a cancelled job is not a failed one: %+v", cancelled.Error)
	}
}
