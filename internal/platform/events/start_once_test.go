package events_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestBusStartIsIdempotent pins the lifecycle of the bus: the composition root
// may start it more than once (a stack that is built and served again), and a
// second Start must not spawn a second listener that closes the same done
// channel. Close is likewise idempotent, because it is deferred on every path.
func TestBusStartIsIdempotent(t *testing.T) {
	pool := testutil.Pool(t)
	ctx, cancel := context.WithCancel(context.Background())
	bus := events.NewBus(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	bus.Start(ctx)
	bus.Start(ctx)
	bus.Close()
	// A listener that Start leaked keeps the context it was given; release it so
	// it reaches its deferred close, which is where the double close panics.
	cancel()
	bus.Close()
	time.Sleep(200 * time.Millisecond)
}
