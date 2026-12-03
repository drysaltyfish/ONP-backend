package jobs_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestLeaseRecoveryRequeuesACrashedJob is the crashed-worker scenario: the
// attempt stops renewing its lease, the sweep requeues the job, another worker
// of the same pool runs it, and the abandoned attempt cannot overwrite the
// newer state when it finally returns.
//
// Both attempts run in one Service on purpose: ownership is a fact of the row
// (worker_id and lease_until), not of the process, so a second process is not
// needed to state the rule. The workers of one pool carry distinct worker ids,
// exactly like two processes do.
func TestLeaseRecoveryRequeuesACrashedJob(t *testing.T) {
	h := newHarness(t)
	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	firstRelease := make(chan struct{})
	secondRelease := make(chan struct{})
	// Both attempts are released by the test itself; the cleanup releases them
	// again only if the test failed before it did, so a blocked handler can never
	// outlive the pool teardown.
	var firstOnce, secondOnce sync.Once
	releaseFirst := func() { firstOnce.Do(func() { close(firstRelease) }) }
	releaseSecond := func() { secondOnce.Do(func() { close(secondRelease) }) }
	t.Cleanup(releaseFirst)
	t.Cleanup(releaseSecond)
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		if run.Job.Attempt == 1 {
			close(firstEntered)
			// The abandoned attempt ignores the cancellation on purpose: it
			// returns after the job was already recovered.
			<-firstRelease
			return map[string]any{"winner": "abandoned"}, nil
		}
		close(secondEntered)
		<-secondRelease
		return map[string]any{"winner": "restarted"}, nil
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitFor(job.ID, func(current jobs.Job) bool { return current.Status == jobs.StatusRunning })
	<-firstEntered

	// The first attempt stopped renewing: two hours later its lease is long
	// gone. The frozen clock makes the expiry a state, not a race.
	h.clk.Set(h.clk.Now().Add(2 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.Recovered != 1 {
		t.Fatalf("recovered = %d, want 1", result.Recovered)
	}
	recovered, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get recovered job: %v", err)
	}
	if recovered.Status != jobs.StatusPending {
		t.Fatalf("recovered status = %s, want pending", recovered.Status)
	}
	if recovered.WorkerID != "" || recovered.LeaseUntil != nil {
		t.Fatalf("a requeued job has no lease: worker=%q lease=%v", recovered.WorkerID, recovered.LeaseUntil)
	}

	// The other worker of the pool claims the recovered attempt and starts it.
	h.waitFor(job.ID, func(current jobs.Job) bool {
		return current.Status == jobs.StatusRunning && current.Attempt == 2
	})
	<-secondEntered

	// The abandoned attempt returns first. Neither its result nor its terminal
	// state may land on the row the second attempt holds.
	releaseFirst()
	time.Sleep(waitBudget(300 * time.Millisecond))
	current, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get running job: %v", err)
	}
	if current.Status != jobs.StatusRunning || current.Attempt != 2 {
		t.Fatalf("the abandoned attempt overwrote the running attempt: %+v", current)
	}

	// The second attempt finishes and keeps the row.
	releaseSecond()
	done := h.waitStatus(job.ID, jobs.StatusSucceeded)
	if done.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", done.Attempt)
	}
	if done.Result["winner"] != "restarted" {
		t.Fatalf("result = %v, want the result of the restarted attempt", done.Result)
	}
}

// TestLeaseRecoveryFailsAJobThatExhaustedItsAttempts: with no attempt left the
// sweep fails the job instead of requeueing it, so it never spins forever.
func TestLeaseRecoveryFailsAJobThatExhaustedItsAttempts(t *testing.T) {
	h := newHarness(t)
	entered := make(chan struct{})
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport, MaxAttempts: 1})
	h.waitStatus(job.ID, jobs.StatusRunning)
	<-entered
	// The worker stops without recording a terminal state: the lease is the
	// only thing that still knows about the job.
	h.svc.Close()

	h.clk.Set(h.clk.Now().Add(2 * time.Minute))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.Failed != 1 || result.Recovered != 0 {
		t.Fatalf("sweep = %+v, want one failed job and no recovery", result)
	}
	failed, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if failed.Status != jobs.StatusFailed {
		t.Fatalf("status = %s, want failed", failed.Status)
	}
	if failed.Error == nil || failed.Error.Code != "job.lease_expired" {
		t.Fatalf("error = %+v, want job.lease_expired", failed.Error)
	}
}

// TestExpireLeavesASucceededJobAlone: only running jobs are recovered; a
// finished one keeps its result however old its lease stamp is.
func TestExpireLeavesASucceededJobAlone(t *testing.T) {
	h := newHarness(t)
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusSucceeded)

	h.clk.Set(h.clk.Now().Add(2 * 24 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.Recovered != 0 || result.Failed != 0 {
		t.Fatalf("sweep = %+v, want no recovery", result)
	}
	still, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if still.Status != jobs.StatusSucceeded || still.Attempt != 1 {
		t.Fatalf("job = %s/attempt %d, want succeeded/attempt 1", still.Status, still.Attempt)
	}
}

// TestExpireFailsAnAbandonedPendingJob: a pending job past its record deadline
// can never run, so the sweep closes it instead of leaving it pending forever.
func TestExpireFailsAnAbandonedPendingJob(t *testing.T) {
	h := newHarness(t)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.clk.Set(h.clk.Now().Add(31 * 24 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.ExpiredJobs != 1 {
		t.Fatalf("expired jobs = %d, want 1", result.ExpiredJobs)
	}
	expired, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if expired.Status != jobs.StatusExpired {
		t.Fatalf("status = %s, want expired", expired.Status)
	}
	if expired.Error == nil || expired.Error.Code != "job.expired" {
		t.Fatalf("error = %+v, want job.expired", expired.Error)
	}
}

// TestTenantConcurrencyKeepsOneJobRunning limits one tenant to a single
// execution, so a bulk import cannot occupy the whole pool.
func TestTenantConcurrencyKeepsOneJobRunning(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		<-release
		return map[string]any{"ok": true}, nil
	})
	h.start()
	first := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	second := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(first.ID, jobs.StatusRunning)

	time.Sleep(waitBudget(700 * time.Millisecond))
	pending, err := h.svc.Get(h.ctx(), second.ID)
	if err != nil {
		t.Fatalf("get second job: %v", err)
	}
	if pending.Status != jobs.StatusPending {
		t.Fatalf("second job = %s, want pending while the tenant runs one job", pending.Status)
	}

	close(release)
	h.waitStatus(first.ID, jobs.StatusSucceeded)
	h.waitStatus(second.ID, jobs.StatusSucceeded)
}

// TestProgressKeepsTheCancellingPhase pins the companion fix of ADR-0015
// decision 6: the cancel request is stored as phase=cancelling first, and a
// progress write that lands afterwards still records the progress but leaves the
// phase alone. It must not report a lost lease either, because the row is still
// running under this worker; reporting ErrLeaseLost there would turn a normal
// cancellation into a lease recovery.
//
// The handler parks on the test's own channel after it observed the
// cancellation, so the order "cancel stored, then progress" is a state the test
// decides instead of a race: the write happens only after the cancel response
// was read back from the row.
func TestProgressKeepsTheCancellingPhase(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	cancelStored := make(chan struct{})
	progressed := make(chan error, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		close(started)
		<-ctx.Done()
		// The cancellation is observable through the context before the cancel
		// request finished its own write; wait for the row to carry the phase. The
		// timeout only keeps a failed assertion from parking this handler through
		// the pool's teardown.
		select {
		case <-cancelStored:
		case <-time.After(waitBudget(5 * time.Second)):
			return nil, ctx.Err()
		}
		// A fresh context on purpose: the attempt is winding down, and the window
		// under test is the progress write itself, not the cancelled handler
		// context. The lease is the only gate that decides whether this may write.
		progressed <- run.Lease().Progress(context.Background(), 42, "restoring")
		<-release
		return nil, ctx.Err()
	})
	h.start()
	t.Cleanup(unblock)
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusRunning)
	<-started

	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d, want 200", res.StatusCode)
	}
	if phase := decodeJob(t, res).Phase; phase != "cancelling" {
		t.Fatalf("phase = %q, want cancelling after the cancel request", phase)
	}
	close(cancelStored)

	var progressErr error
	select {
	case progressErr = <-progressed:
	case <-time.After(waitBudget(5 * time.Second)):
		t.Fatal("the handler never reported progress")
	}
	if progressErr != nil {
		t.Fatalf("a progress write the owner still owns returned %v, want nil", progressErr)
	}
	parked, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job %s: %v", job.ID, err)
	}
	if parked.Progress != 42 {
		t.Fatalf("progress = %d, want the written 42", parked.Progress)
	}
	if parked.Phase != "cancelling" {
		t.Fatalf("phase = %q, want cancelling to survive the progress write", parked.Phase)
	}
	if parked.Status != jobs.StatusRunning {
		t.Fatalf("status = %s, want running while the handler winds down", parked.Status)
	}

	unblock()
	cancelled := h.waitStatus(job.ID, jobs.StatusCancelled)
	if cancelled.Phase != "cancelled" {
		t.Fatalf("terminal phase = %q, want cancelled", cancelled.Phase)
	}
}
