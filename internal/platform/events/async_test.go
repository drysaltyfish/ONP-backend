package events_test

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

// publish commits one event the way a slice does: pg_notify inside the
// caller's transaction.
func publish(t *testing.T, pool *pgxpool.Pool, ev ports.Event) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// blockedBus starts a bus whose authz.changed handler blocks until the test
// releases it, and waits until the listener really delivered that kind.
// release is idempotent and stop releases the handler, cancels the listener
// and closes the bus.
func blockedBus(t *testing.T, pool *pgxpool.Pool) (bus *events.Bus, release func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bus = events.NewBus(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	bus.Start(ctx)
	releaseCh := make(chan struct{})
	var once sync.Once
	entered := make(chan struct{}, 1)
	bus.Subscribe("authz.changed", func(context.Context, ports.Event) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-releaseCh
	})
	release = func() { once.Do(func() { close(releaseCh) }) }
	t.Cleanup(func() {
		release()
		cancel()
		bus.Close()
	})
	// LISTEN is established asynchronously: republish until the slow kind is
	// picked up, which also proves the bus is live before the assertion.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("the bus never delivered authz.changed")
		}
		publish(t, pool, ports.Event{Kind: "authz.changed", TenantID: "t1"})
		select {
		case <-entered:
			return bus, release
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// TestSlowHandlerDoesNotBlockOtherKinds pins the async boundary of the bus:
// one kind whose handler is slow must not stop the delivery of the other
// kinds. The revocation and the configuration hot-reload of the platform ride
// this bus, so a blocked authz handler used to stall the whole process.
func TestSlowHandlerDoesNotBlockOtherKinds(t *testing.T) {
	pool := testutil.Pool(t)
	bus, _ := blockedBus(t, pool)

	configSeen := make(chan ports.Event, 4)
	bus.Subscribe("config.changed", func(_ context.Context, ev ports.Event) { configSeen <- ev })

	// The authz handler is blocked. Another kind must still be delivered while
	// it is; a synchronous dispatch would hold the notification loop here.
	publish(t, pool, ports.Event{Kind: "config.changed", TenantID: "t1"})
	select {
	case ev := <-configSeen:
		if ev.TenantID != "t1" {
			t.Fatalf("config.changed tenant = %q", ev.TenantID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("config.changed was not delivered while the authz.changed handler was blocked")
	}
}

// TestFullQueueDoesNotBlockTheProducer pins the backpressure policy: when one
// kind cannot be consumed, the listener keeps reading and the excess is merged
// or dropped, never allowed to block the notification loop.
func TestFullQueueDoesNotBlockTheProducer(t *testing.T) {
	pool := testutil.Pool(t)
	bus, release := blockedBus(t, pool)

	fast := make(chan ports.Event, 4)
	bus.Subscribe("config.changed", func(_ context.Context, ev ports.Event) { fast <- ev })

	// Overflow the queue of the blocked kind.
	for i := 0; i < 300; i++ {
		publish(t, pool, ports.Event{Kind: "authz.changed", TenantID: "t1"})
	}
	// An unrelated kind still flows: the producer never waits for a full queue.
	publish(t, pool, ports.Event{Kind: "config.changed", TenantID: "t1"})
	select {
	case <-fast:
	case <-time.After(3 * time.Second):
		t.Fatal("config.changed was not delivered after the authz.changed queue overflowed")
	}

	// The loss is accounted for instead of being silent, and the pending set
	// stays bounded by the queue depth.
	stats := kindStats(bus, "authz.changed")
	if stats.Merged+stats.Dropped == 0 {
		t.Fatalf("the overflow was not accounted for: %+v", stats)
	}
	if stats.Depth > events.DefaultQueueDepth || stats.MaxDepth > events.DefaultQueueDepth {
		t.Fatalf("depth = %d, max = %d, want at most %d", stats.Depth, stats.MaxDepth, events.DefaultQueueDepth)
	}

	// Once the handler is released the backlog drains and the age of the
	// handled events is measured: the metric the alert threshold reads.
	release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		stats = kindStats(bus, "authz.changed")
		if stats.Depth == 0 && stats.Handled > 0 && stats.MaxLag > 0 {
			// Every queued event was handed to the handler: the queue is the
			// only place an event waits, merges and drops included a published
			// event that never entered it.
			if stats.Queued != stats.Handled {
				t.Fatalf("queued = %d, handled = %d, want equal", stats.Queued, stats.Handled)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the backlog did not drain with a measured lag: %+v", stats)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kindStats returns the counters of one kind.
func kindStats(bus *events.Bus, kind string) events.KindStats {
	for _, stats := range bus.Stats() {
		if stats.Kind == kind {
			return stats
		}
	}
	return events.KindStats{Kind: kind}
}
