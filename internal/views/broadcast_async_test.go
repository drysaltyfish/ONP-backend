package views_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/views"
)

// gatedSink is an EventSink that holds every committed view change until the
// test releases it. It stands for the fan-out of a view frame, whose cost today
// grows with the number of subscribers of the table: a PATCH must not pay it.
type gatedSink struct {
	entered chan views.ViewEvent
	release chan struct{}
}

func newGatedSink() *gatedSink {
	return &gatedSink{entered: make(chan views.ViewEvent, 8), release: make(chan struct{})}
}

func (s *gatedSink) PublishViewEvent(_ context.Context, ev views.ViewEvent) error {
	select {
	case s.entered <- ev:
	default:
	}
	<-s.release
	return nil
}

// pacedSink stands for a fan-out whose cost is proportional to the number of
// subscribers of the table.
type pacedSink struct {
	perSubscriber time.Duration
	subscribers   int
}

func (s *pacedSink) PublishViewEvent(context.Context, views.ViewEvent) error {
	time.Sleep(time.Duration(s.subscribers) * s.perSubscriber)
	return nil
}

// viewFixture creates one view through the HTTP surface and returns it.
func viewFixture(t *testing.T, h *harness) (tenant, owner, viewID string) {
	t.Helper()
	tnt := h.tenant()
	tenant, owner = tnt.TenantID, tnt.UserID
	_, tableID := h.workTable(tnt)
	created := h.createView(tableID, tenant, owner, map[string]any{
		"name": "异步广播", "type": "grid",
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create view: %d %s", created.status, created.raw)
	}
	viewID, _ = created.body["id"].(string)
	if viewID == "" {
		t.Fatalf("create view: no id in %s", created.raw)
	}
	return tenant, owner, viewID
}

// TestViewPatchDoesNotWaitForTheBroadcast pins the async boundary of the view
// configuration channel: the PATCH commits, enqueues the frame and answers; the
// fan-out to the subscribers happens off the request thread. The request used
// to pay two queries per subscriber before it could return, so the latency of a
// configuration change grew with the popularity of the table.
func TestViewPatchDoesNotWaitForTheBroadcast(t *testing.T) {
	h := newHarness(t)
	tenant, owner, viewID := viewFixture(t, h)

	sink := newGatedSink()
	defer close(sink.release)
	h.Runtime.Views.SetEventSink(sink)

	type outcome struct {
		res apiResponse
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := h.send(request{
			method: http.MethodPatch, path: "/v1/views/" + viewID,
			body:   map[string]any{"name": "异步广播-改"},
			tenant: tenant, user: owner,
		})
		done <- outcome{res: res, err: err}
	}()

	// The broadcast is attempted, and it is still held by the sink.
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the committed view change was never published")
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("patch view: %v", got.err)
		}
		if got.res.status != http.StatusOK {
			t.Fatalf("patch view: %d %s", got.res.status, got.res.raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PATCH waited for the view broadcast: the request thread must only enqueue")
	}
}

// TestViewPatchLatencyDoesNotScaleWithSubscribers pins the consequence of the
// async boundary: the latency of a committed configuration change is the commit
// plus an enqueue, not 2 x subscribers x round trip. A synchronous fan-out would
// cost 100 subscribers x 5 ms = 500 ms in the request.
func TestViewPatchLatencyDoesNotScaleWithSubscribers(t *testing.T) {
	h := newHarness(t)
	tenant, owner, viewID := viewFixture(t, h)

	latency := map[int]time.Duration{}
	for _, subscribers := range []int{1, 100} {
		h.Runtime.Views.SetEventSink(&pacedSink{perSubscriber: 5 * time.Millisecond, subscribers: subscribers})
		start := time.Now()
		res := h.patchView(viewID, tenant, owner, map[string]any{"name": "异步广播-" + time.Duration(subscribers).String()})
		latency[subscribers] = time.Since(start)
		if res.status != http.StatusOK {
			t.Fatalf("patch view with %d subscribers: %d %s", subscribers, res.status, res.raw)
		}
	}
	bound := 3 * latency[1]
	if bound < 50*time.Millisecond {
		// The floor absorbs scheduler noise on a shared machine; a synchronous
		// fan-out is an order of magnitude above it either way.
		bound = 50 * time.Millisecond
	}
	if latency[100] > bound {
		t.Fatalf("PATCH latency = %s with 100 subscribers, %s with 1 (bound %s): the broadcast is still on the request thread",
			latency[100], latency[1], bound)
	}
}
