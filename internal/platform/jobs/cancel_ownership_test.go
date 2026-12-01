package jobs_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestForeignCancelLeavesTheRowUntouched: a cancel this worker cannot deliver is
// a conflict and nothing else. Writing phase=cancelling before checking who owns
// the attempt made the response and the stored fact disagree: the caller got a
// 409 while the row read as a job that was winding down.
func TestForeignCancelLeavesTheRowUntouched(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	h.svc.Register(jobs.KindImport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindImport})
	h.waitStatus(job.ID, jobs.StatusRunning)
	<-started
	before, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get running job: %v", err)
	}

	// A second process on the same database: it shares the pool and the clock
	// but owns no attempt, exactly like a worker of another instance.
	other := jobs.New(jobs.Deps{Pool: h.stack.Pool, Clock: h.clk, Audit: h.stack.Runtime.Audit, Dir: h.dir})
	_, err = other.Cancel(h.ctx(), job.ID)
	apiErr, ok := errs.As(err)
	if !ok || apiErr.Code != "job.not_cancellable" || apiErr.Status != http.StatusConflict {
		t.Fatalf("cancel of a job another worker owns = %v, want 409 job.not_cancellable", err)
	}

	after, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get running job: %v", err)
	}
	if after.Status != before.Status || after.Phase != before.Phase ||
		after.Attempt != before.Attempt || after.WorkerID != before.WorkerID {
		t.Fatalf("the foreign cancel changed the row it does not own: before %+v, after %+v", before, after)
	}
	if after.Phase == "cancelling" {
		t.Fatal("the row of another worker's job reads cancelling after a refused cancel")
	}
}
