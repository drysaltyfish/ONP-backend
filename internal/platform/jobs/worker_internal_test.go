package jobs

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

// lostLease is the in-memory Lease of an attempt whose row was recovered: the
// heartbeat asks to renew, hears that the row is gone, and stops the handler.
// It is the double the recovery case no longer needs a second Service instance
// for: ownership is a Lease fact, not a process fact.
type lostLease struct {
	att      *attempt
	store    *recordingStore
	released []Outcome
}

func (l *lostLease) Renew(context.Context) error {
	// A recovered lease: mark the attempt lost and cancel its handler, exactly
	// like the real heartbeat does when the row is no longer owned.
	l.att.lose()
	return ErrLeaseLost
}

func (l *lostLease) Owned(context.Context) (bool, error) { return false, nil }

func (l *lostLease) Progress(context.Context, int, string) error { return nil }

func (l *lostLease) Release(_ context.Context, outcome Outcome) error {
	l.released = append(l.released, outcome)
	return nil
}

func (l *lostLease) Artifacts() ArtifactStore { return l.store }

// recordingStore counts the artifact discards of one attempt.
type recordingStore struct {
	discarded int
	ids       []string
}

func (s *recordingStore) Discard(_ context.Context, id string) error {
	s.discarded++
	s.ids = append(s.ids, id)
	return nil
}

func (s *recordingStore) DiscardAll(context.Context) error {
	s.discarded++
	return nil
}

// recordingStaging counts the staging releases of one attempt.
type recordingStaging struct {
	released []Outcome
}

func (s *recordingStaging) Release(_ context.Context, outcome Outcome) error {
	s.released = append(s.released, outcome)
	return nil
}

// TestLostLeaseWritesNoTerminalState states the rule of a recovered attempt at
// the Lease seam: the handler returns a result, but the attempt no longer owns
// the row, so it writes no terminal state and releases neither its staged input
// nor anything else a newer attempt depends on.
func TestLostLeaseWritesNoTerminalState(t *testing.T) {
	svc := New(Deps{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		// A short lease so the heartbeat runs immediately instead of after the
		// production ten seconds.
		Lease: 6 * time.Millisecond,
	})
	var lease *lostLease
	svc.leaseFactory = func(_ Job, _ string, att *attempt) Lease {
		lease = &lostLease{att: att, store: &recordingStore{}}
		return lease
	}
	staging := &recordingStaging{}
	svc.Register(KindExport, func(ctx context.Context, run *Run) (map[string]any, error) {
		run.KeepStaging(staging)
		<-ctx.Done()
		// The handler ignores the cancellation and reports success: the lease,
		// not the handler, decides that the result is worthless.
		return map[string]any{"winner": "abandoned"}, nil
	})
	job := Job{ID: "job-lost", TenantID: "tenant-1", Type: KindExport, Status: StatusRunning, Attempt: 1}

	svc.execute(context.Background(), "worker-1", job)

	if len(lease.released) != 0 {
		t.Fatalf("a lost attempt wrote %d terminal outcomes, want 0", len(lease.released))
	}
	if lease.store.discarded != 1 {
		t.Fatalf("artifact discards = %d, want the outputs of the attempt removed", lease.store.discarded)
	}
	if len(staging.released) != 0 {
		t.Fatalf("a lost attempt released the staged input %v, want it kept for the newer attempt", staging.released)
	}
}
