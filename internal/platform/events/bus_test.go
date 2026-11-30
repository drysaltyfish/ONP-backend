package events_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestPublishSubscribe(t *testing.T) {
	pool := testutil.Pool(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := events.NewBus(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	bus.Start(ctx)
	defer bus.Close()
	got := make(chan ports.Event, 1)
	bus.Subscribe("authz.changed", func(_ context.Context, ev ports.Event) { got <- ev })
	// LISTEN is established asynchronously; retry until it is received.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := (events.SQLPublisher{}).Publish(ctx, tx, ports.Event{Kind: "authz.changed", TenantID: "t1", Version: 1}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case ev := <-got:
			if ev.TenantID != "t1" {
				t.Fatalf("tenant = %s", ev.TenantID)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("event not received")
}
