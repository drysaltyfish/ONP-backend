package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const channel = "onp_events"

const (
	// DefaultQueueDepth is the pending-event capacity of one kind. A kind whose
	// consumer falls behind keeps at most this many events; the excess is merged
	// into a pending event of the same tenant or dropped and counted, because a
	// notification is a hint and the consumer reconciles with the database.
	DefaultQueueDepth = 128
	// defaultLagAlert is the age of an event whose handler completion is
	// reported as an alert: a revocation or a configuration change that reaches
	// its consumer later than this is a platform problem, not a slow tenant.
	defaultLagAlert = 5 * time.Second
)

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

// KindStats reports the dispatch counters of one event kind. Depth is the
// number of events waiting now, MaxLag the oldest event a handler has seen
// measured from its At field.
type KindStats struct {
	Kind     string
	Queued   int64
	Merged   int64
	Dropped  int64
	Handled  int64
	Depth    int
	MaxDepth int
	LastLag  time.Duration
	MaxLag   time.Duration
}

// kindQueue is the bounded pending set of one kind and its consumer.
type kindQueue struct {
	kind string
	cap  int

	mu      sync.Mutex
	items   []ports.Event
	queued  int64
	merged  int64
	dropped int64
	handled int64
	depth   int
	maxDeep int
	lastLag time.Duration
	maxLag  time.Duration
	wake    chan struct{}
	started bool
}

func newKindQueue(kind string, depth int) *kindQueue {
	if depth < 1 {
		depth = 1
	}
	return &kindQueue{kind: kind, cap: depth, wake: make(chan struct{}, 1)}
}

// push adds one event without blocking. A full queue merges the event into the
// pending event of the same tenant (the newest hint wins, the consumer reads
// the authoritative row) or drops it and counts the loss.
func (q *kindQueue) push(ev ports.Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) < q.cap {
		q.items = append(q.items, ev)
		q.queued++
		q.depth = len(q.items)
		if q.depth > q.maxDeep {
			q.maxDeep = q.depth
		}
		select {
		case q.wake <- struct{}{}:
		default:
		}
		return
	}
	for i := range q.items {
		if q.items[i].TenantID == ev.TenantID {
			q.items[i] = mergeEvent(q.items[i], ev)
			q.merged++
			return
		}
	}
	q.dropped++
}

// pop removes every pending event, oldest first.
func (q *kindQueue) pop() []ports.Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	out := q.items
	q.items = nil
	q.depth = 0
	return out
}

// record folds one handler completion into the counters.
func (q *kindQueue) record(lag time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handled++
	q.lastLag = lag
	if lag > q.maxLag {
		q.maxLag = lag
	}
}

func (q *kindQueue) stats() KindStats {
	q.mu.Lock()
	defer q.mu.Unlock()
	return KindStats{
		Kind: q.kind, Queued: q.queued, Merged: q.merged, Dropped: q.dropped,
		Handled: q.handled, Depth: q.depth, MaxDepth: q.maxDeep,
		LastLag: q.lastLag, MaxLag: q.maxLag,
	}
}

// mergeEvent folds a later hint into a pending one: the oldest At (the age of
// the oldest unhandled trigger), the newest version and the union of the
// affected subjects.
func mergeEvent(dst, src ports.Event) ports.Event {
	if !src.At.IsZero() && (dst.At.IsZero() || src.At.Before(dst.At)) {
		dst.At = src.At
	}
	if src.Version > dst.Version {
		dst.Version = src.Version
	}
	if src.TenantID != "" {
		dst.TenantID = src.TenantID
	}
	for _, subject := range src.Subjects {
		seen := false
		for _, existing := range dst.Subjects {
			if existing == subject {
				seen = true
				break
			}
		}
		if !seen {
			dst.Subjects = append(dst.Subjects, subject)
		}
	}
	return dst
}

// Bus listens for events and fans out to in-process handlers. Notifications
// are hints, not a source of truth; consumers must reconcile with the DB.
//
// The listener only reads and routes: every kind has its own bounded queue and
// its own consumer, so a slow handler delays its own kind and nothing else, and
// a full queue never blocks the LISTEN goroutine (the one that also carries
// revocations and configuration changes).
type Bus struct {
	pool  *pgxpool.Pool
	log   *slog.Logger
	depth int
	lag   time.Duration

	// mu guards the lifecycle fields below as well as the handler and queue
	// maps: Start and Close set them from the composition root's goroutine
	// while the listener reads the queues.
	mu        sync.RWMutex
	handlers  map[string][]Handler
	queues    map[string]*kindQueue
	cancel    context.CancelFunc
	started   atomic.Bool
	closed    bool
	startOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

func NewBus(pool *pgxpool.Pool, log *slog.Logger) *Bus {
	return &Bus{
		pool: pool, log: log, depth: DefaultQueueDepth, lag: defaultLagAlert,
		handlers: map[string][]Handler{}, queues: map[string]*kindQueue{},
		done: make(chan struct{}),
	}
}

func (b *Bus) Subscribe(kind string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[kind] = append(b.handlers[kind], h)
}

// Start launches the listener and the per-kind consumers. It is idempotent,
// and it is terminal: a bus that was already closed stays closed.
//
// The guard is not cosmetic. A second Start used to overwrite b.cancel and run
// a second loop beside the first, and both loops close the same done channel on
// exit: the second close panics from a background goroutine, where no recover
// exists, so a doubled Start takes the whole process down when the bus closes.
func (b *Bus) Start(ctx context.Context) {
	b.startOnce.Do(func() {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return
		}
		listenCtx, cancel := context.WithCancel(ctx)
		b.cancel = cancel
		b.started.Store(true)
		b.mu.Unlock()
		go b.loop(listenCtx)
	})
}

// Close stops the listener and the consumers. It is safe on a bus that was
// never started (the composition root may build and discard a graph without
// running it) and on a bus that is already closed: the cancel func and the done
// channel are both idempotent, so a deferred Close on every path is safe.
func (b *Bus) Close() {
	b.mu.Lock()
	b.closed = true
	cancel := b.cancel
	started := b.started.Load()
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if !started {
		return
	}
	<-b.done
	b.wg.Wait()
}

// Stats reports the dispatcher counters of every kind that saw an event,
// sorted by kind: queue depth, merges, drops and the age of the handled
// events. It is the metric an operator reads; nothing here blocks.
func (b *Bus) Stats() []KindStats {
	b.mu.RLock()
	queues := make([]*kindQueue, 0, len(b.queues))
	for _, q := range b.queues {
		queues = append(queues, q)
	}
	b.mu.RUnlock()
	out := make([]KindStats, 0, len(queues))
	for _, q := range queues {
		out = append(out, q.stats())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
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
		b.submit(ctx, ev)
	}
}

// queueFor returns the dispatcher of one kind, creating and starting it on
// first use.
func (b *Bus) queueFor(ctx context.Context, kind string) *kindQueue {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.queues[kind]
	if q != nil {
		return q
	}
	q = newKindQueue(kind, b.depth)
	b.queues[kind] = q
	b.wg.Add(1)
	go b.consume(ctx, q)
	return q
}

// submit hands one event to the dispatcher of its kind. It never blocks: the
// immediate pending set is bounded and a loss is counted on the queue.
func (b *Bus) submit(ctx context.Context, ev ports.Event) {
	b.queueFor(ctx, ev.Kind).push(ev)
}

// consume runs the handlers of one kind in delivery order. A panic in one
// handler is logged and does not stop the consumer.
func (b *Bus) consume(ctx context.Context, q *kindQueue) {
	defer b.wg.Done()
	for {
		for _, ev := range q.pop() {
			if ctx.Err() != nil {
				return
			}
			b.run(ctx, ev)
			lag := time.Since(ev.At)
			if ev.At.IsZero() {
				lag = 0
			}
			q.record(lag)
			if lag > b.lag {
				b.log.WarnContext(ctx, "event handler lag exceeds the threshold",
					"kind", ev.Kind, "tenant_id", ev.TenantID, "version", ev.Version,
					"lag", lag.String(), "threshold", b.lag.String())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-q.wake:
		}
	}
}

// run executes every handler of one event kind, recovering a panic.
func (b *Bus) run(ctx context.Context, ev ports.Event) {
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
