package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const channel = "onp_events"

// Publisher emits events inside the caller's transaction.
type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, ev ports.Event) error
}

type SQLPublisher struct{}

func (SQLPublisher) Publish(ctx context.Context, tx pgx.Tx, ev ports.Event) error {
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "SELECT pg_notify($1, $2)", channel, string(b))
	return err
}

type Handler func(context.Context, ports.Event)

// Bus listens for events and fans out to in-process handlers. Notifications
// are hints, not a source of truth; consumers must reconcile with the DB.
type Bus struct {
	pool     *pgxpool.Pool
	log      *slog.Logger
	mu       sync.RWMutex
	handlers map[string][]Handler
	cancel   context.CancelFunc
	started  atomic.Bool
	done     chan struct{}
}

func NewBus(pool *pgxpool.Pool, log *slog.Logger) *Bus {
	return &Bus{pool: pool, log: log, handlers: map[string][]Handler{}, done: make(chan struct{})}
}

func (b *Bus) Subscribe(kind string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[kind] = append(b.handlers[kind], h)
}

func (b *Bus) Start(ctx context.Context) {
	ctx, b.cancel = context.WithCancel(ctx)
	b.started.Store(true)
	go b.loop(ctx)
}

// Close stops the listener. It is safe on a bus that was never started: the
// composition root may build and discard a graph without running it.
func (b *Bus) Close() {
	if b.cancel != nil {
		b.cancel()
	}
	if !b.started.Load() {
		return
	}
	<-b.done
}

func (b *Bus) loop(ctx context.Context) {
	defer close(b.done)
	backoff := time.Second
	for ctx.Err() == nil {
		if err := b.listen(ctx); err != nil && ctx.Err() == nil {
			b.log.WarnContext(ctx, "event listener disconnected", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
	}
}

func (b *Bus) listen(ctx context.Context) error {
	conn, err := b.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return err
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var ev ports.Event
		if err := json.Unmarshal([]byte(n.Payload), &ev); err != nil {
			b.log.WarnContext(ctx, "ignoring malformed event", "error", err)
			continue
		}
		b.dispatch(ctx, ev)
	}
}

func (b *Bus) dispatch(ctx context.Context, ev ports.Event) {
	b.mu.RLock()
	handlers := append([]Handler(nil), b.handlers[ev.Kind]...)
	b.mu.RUnlock()
	for _, h := range handlers {
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					b.log.ErrorContext(ctx, "event handler panic", "kind", ev.Kind, "panic", rec)
				}
			}()
			h(ctx, ev)
		}()
	}
}
