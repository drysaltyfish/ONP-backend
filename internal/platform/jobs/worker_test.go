package jobs_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestLeaseRecoveryRequeuesACrashedJob is the crashed-worker scenario: the
// lease stops being renewed, the sweep requeues the job, another worker runs
// it, and the abandoned attempt cannot overwrite the newer state when it
// finally returns.
func TestLeaseRecoveryRequeuesACrashedJob(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	entered := make(chan struct{})

	// seam: 租约回收用例需要两个独立 Service 实例模拟「崩溃的进程」与「重启后的进程」，app.Build 只装配一个
	crashed := jobs.New(jobs.Deps{
		Pool: h.stack.Pool, Clock: h.clk, Audit: h.stack.Runtime.Audit,
		Limits: h.stack.Runtime.Config.Limits(), Dir: h.dir,
		// A one-hour lease with a twenty-minute heartbeat keeps the lease from
		// being renewed while the test advances the clock: the crash is then a
		// state, not a race.
		Lease: time.Hour,
	})
	crashed.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		close(entered)
		// The abandoned attempt ignores the context on purpose: it finishes
		// after the job was already recovered.
		<-release
		return map[string]any{"winner": "abandoned"}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	crashed.Start(ctx)
	job, err := crashed.Submit(h.ctx(), jobs.SubmitInput{Type: jobs.KindExport})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	h.waitFor(job.ID, func(current jobs.Job) bool { return current.Status == jobs.StatusRunning })
	<-entered

	// The worker stopped renewing: two hours later the lease has expired.
	h.clk.Set(h.clk.Now().Add(2 * time.Hour))

	// seam: 第二个实例模拟重启后的进程，租约回收后由它接手执行
	restarted := jobs.New(jobs.Deps{
		Pool: h.stack.Pool, Clock: h.clk, Audit: h.stack.Runtime.Audit,
		Limits: h.stack.Runtime.Config.Limits(), Dir: h.dir,
		Lease: time.Hour,
	})
	defer restarted.Close()
	restarted.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		return map[string]any{"winner": "restarted"}, nil
	})
	result, err := restarted.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.Recovered != 1 {
		t.Fatalf("recovered = %d, want 1", result.Recovered)
	}
	recovered, err := restarted.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get recovered job: %v", err)
	}
	if recovered.Status != jobs.StatusPending {
		t.Fatalf("recovered status = %s, want pending", recovered.Status)
	}
	if recovered.WorkerID != "" || recovered.LeaseUntil != nil {
		t.Fatalf("a requeued job has no lease: worker=%q lease=%v", recovered.WorkerID, recovered.LeaseUntil)
	}

	restarted.Start(ctx)
	done := h.waitFor(job.ID, func(current jobs.Job) bool { return current.Status == jobs.StatusSucceeded })
	if done.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", done.Attempt)
	}
	if done.Result["winner"] != "restarted" {
		t.Fatalf("result = %v, want the restarted attempt's result", done.Result)
	}

	// The abandoned attempt now returns. It must not rewrite the finished job.
	close(release)
	time.Sleep(300 * time.Millisecond)
	final, err := restarted.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get final job: %v", err)
	}
	if final.Status != jobs.StatusSucceeded || final.Attempt != 2 || final.Result["winner"] != "restarted" {
		t.Fatalf("the abandoned attempt overwrote the job: %+v", final)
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

	time.Sleep(700 * time.Millisecond)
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
