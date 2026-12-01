package collab

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TableStore is the narrow seam the channel needs from the data-model slice.
// GetTable also authorizes table:read, which is exactly the handshake check.
// *data.Service implements it.
type TableStore interface {
	GetTable(ctx context.Context, tableID string) (data.Table, error)
	FieldsForTable(ctx context.Context, q db.Querier, tableID string) ([]data.Field, error)
}

// RecordService is the record write/read seam. ApplyCell is the only write
// entry: the collaboration channel has no SQL write path of its own.
// *records.Service implements it.
type RecordService interface {
	ApplyCell(ctx context.Context, req records.ApplyCellRequest) (records.ApplyCellResult, error)
	FieldValueAtVersion(ctx context.Context, tableID, recordID, fieldID string, version int64) (records.FieldValue, error)
	ReadScope(ctx context.Context, tableID string) (records.ReadScope, error)
	GetRecordInScope(ctx context.Context, scope records.ReadScope, recordID string) (records.Record, error)
}

// SnapshotReader is the read-only snapshot entry of the query slice.
// *query.Service implements it. PrepareSnapshot resolves the read scope outside
// the caller's transaction; the page read inside it takes no pool connection.
type SnapshotReader interface {
	PrepareSnapshot(ctx context.Context, table data.Table) (records.ReadScope, error)
	SnapshotPage(ctx context.Context, tx pgx.Tx, scope records.ReadScope, req query.Request) (query.Snapshot, error)
}

// Deps is the composition input of the collaboration channel.
type Deps struct {
	Pool   *pgxpool.Pool
	Log    *slog.Logger
	Clock  clock.Clock
	IDs    idgen.Generator
	Config *configsvc.Service
	Tables TableStore
	Record RecordService
	Query  SnapshotReader
	// Auth authenticates the handshake. The shared HTTP middleware cannot do
	// it because this channel answers every handshake failure with 403.
	Auth  server.Authenticator
	Alert ports.AlertSink
	// Heartbeat, Idle and GapFlush shorten the timings in tests.
	Heartbeat time.Duration
	Idle      time.Duration
	GapFlush  time.Duration
	// LimitsOverride is a test seam: when it reports a value the configsvc
	// snapshot is bypassed for that tenant.
	LimitsOverride func(tenantID string) (Limits, bool)
	// TextCompactUpdates and TextCompactBytes override the CRDT compaction
	// thresholds of spec D5.3 (200 deltas or 512 KiB). A test sets them small so
	// compaction is observable without writing hundreds of operations.
	TextCompactUpdates int
	TextCompactBytes   int64
	// ViewAccess filters the view configuration frames by the view:read
	// decision of the subscriber (ticket 12, D2.9). Nil delivers every view
	// frame to every subscriber of the table.
	ViewAccess ViewAccess
}

// Service is the collaboration channel.
type Service struct {
	pool   *pgxpool.Pool
	log    *slog.Logger
	clock  clock.Clock
	ids    idgen.Generator
	config *configsvc.Service
	store  *store
	data   TableStore
	record RecordService
	query  SnapshotReader
	auth   server.Authenticator
	alert  ports.AlertSink

	heartbeat time.Duration
	idle      time.Duration
	gapFlush  time.Duration
	limitsFn  func(tenantID string) (Limits, bool)
	upgrader  websocket.Upgrader

	// textCompactUpdates and textCompactBytes are the delta-log thresholds of
	// spec D5.3; textLocks serializes the documents of one cell.
	textCompactUpdates int
	textCompactBytes   int64
	textLocks          [textLockShards]sync.Mutex
	// viewAccess filters the view configuration frames (ticket 12).
	viewAccess ViewAccess

	mu       sync.Mutex
	hubs     map[string]*tableHub
	sessions map[string]*session
	byTenant map[string]int
	closed   bool

	// stale holds the sessions an event invalidated but a revalidation has not
	// re-decided yet, and revalidateCh queues them for the workers below. The
	// event goroutine only marks and enqueues: it never touches the database,
	// because a slow tenant must not hold the revocation stream (ticket 18).
	stale        map[string]struct{}
	revalidateCh chan *session

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// tableHub is the per-table subscriber set plus the sequencer that keeps the
// delivery order equal to the sequence order.
type tableHub struct {
	mu       sync.Mutex
	subs     map[string]*session
	next     int64
	pending  map[int64][]byte
	timer    *time.Timer
	lastSeen map[string]string
}

// errBackpressure reports that at least one subscriber could not accept a
// committed operation; records then marks the operation failed and alerts.
var errBackpressure = errors.New("collab: subscriber queue overflow")

const (
	// revalidateWorkers is the number of goroutines that re-decide the sessions
	// a revocation invalidated, and revalidateQueue is how many sessions may
	// wait for one. Both bound the database work one event can create: the
	// event goroutine (and with it every other kind on the bus) is never held
	// by a tenant with many connections.
	revalidateWorkers = 4
	revalidateQueue   = 1024
)

// New builds the collaboration channel. The service is ready to mount after
// New; Close stops the presence loop and closes every session.
func New(d Deps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	alert := ports.AlertOr(d.Alert, log)
	heartbeat := d.Heartbeat
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeat
	}
	idle := d.Idle
	if idle <= 0 {
		idle = DefaultIdle
	}
	gap := d.GapFlush
	if gap <= 0 {
		gap = DefaultGapFlush
	}
	textCompactUpdates := d.TextCompactUpdates
	if textCompactUpdates <= 0 {
		textCompactUpdates = crdt.DefaultCompactUpdates
	}
	textCompactBytes := d.TextCompactBytes
	if textCompactBytes <= 0 {
		textCompactBytes = crdt.DefaultCompactBytes
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		pool: d.Pool, log: log, clock: clk, ids: ids, config: d.Config, data: d.Tables,
		record: d.Record, query: d.Query, auth: d.Auth, alert: alert,
		heartbeat: heartbeat, idle: idle, gapFlush: gap, limitsFn: d.LimitsOverride,
		textCompactUpdates: textCompactUpdates, textCompactBytes: textCompactBytes,
		viewAccess:   d.ViewAccess,
		hubs:         map[string]*tableHub{},
		sessions:     map[string]*session{},
		byTenant:     map[string]int{},
		stale:        map[string]struct{}{},
		revalidateCh: make(chan *session, revalidateQueue),
		ctx:          ctx,
		cancel:       cancel,
	}
	s.store = &store{pool: d.Pool}
	s.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		// The access token is the credential of this channel (a browser cannot
		// set the Authorization header on a WebSocket handshake), so the origin
		// header is not the authorization boundary here. Deployments that serve
		// the client from another origin rely on that; the protocol document
		// notes the limitation.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.presenceLoop(ctx)
	}()
	for i := 0; i < revalidateWorkers; i++ {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.revalidateLoop(ctx)
		}()
	}
	return s
}

// now returns the injected clock time in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// limitsFor returns the effective limits of one tenant, honouring the test
// seam before the configuration snapshot.
func (s *Service) limitsFor(tenantID string) Limits {
	if s.limitsFn != nil {
		if l, ok := s.limitsFn(tenantID); ok {
			return withDefaults(l)
		}
	}
	return s.baseLimits(tenantID)
}

// withDefaults fills the zero members of an injected limit set.
func withDefaults(l Limits) Limits {
	d := Limits{
		MessageBytes: DefaultMessageBytes, InboundPerSecond: DefaultInboundPerSecond,
		QueueMessages: DefaultQueueMessages, QueueBytes: DefaultQueueBytes,
		SnapshotChunkRecords: DefaultSnapshotChunkRecords, ResumeMaxOps: DefaultResumeMaxOps,
		Retention: DefaultRetention,
	}
	if l.MessageBytes > 0 {
		d.MessageBytes = l.MessageBytes
	}
	if l.InboundPerSecond > 0 {
		d.InboundPerSecond = l.InboundPerSecond
	}
	if l.QueueMessages > 0 {
		d.QueueMessages = l.QueueMessages
	}
	if l.QueueBytes > 0 {
		d.QueueBytes = l.QueueBytes
	}
	if l.SnapshotChunkRecords > 0 {
		d.SnapshotChunkRecords = l.SnapshotChunkRecords
	}
	if d.SnapshotChunkRecords > MaxChunkRecords {
		d.SnapshotChunkRecords = MaxChunkRecords
	}
	if l.ResumeMaxOps > 0 {
		d.ResumeMaxOps = l.ResumeMaxOps
	}
	if l.Retention > 0 {
		d.Retention = l.Retention
	}
	return d
}

// baseLimits reads the effective collaboration limits from the configuration
// snapshot.
func (s *Service) baseLimits(tenantID string) Limits {
	out := Limits{
		MessageBytes: DefaultMessageBytes, InboundPerSecond: DefaultInboundPerSecond,
		QueueMessages: DefaultQueueMessages, QueueBytes: DefaultQueueBytes,
		SnapshotChunkRecords: DefaultSnapshotChunkRecords, ResumeMaxOps: DefaultResumeMaxOps,
		Retention: DefaultRetention,
	}
	if s.config == nil || s.config.Limits() == nil {
		return out
	}
	limits := s.config.Limits()
	value := func(key string, def int64) int64 {
		v := limits.Limit(tenantID, key)
		if v <= 0 {
			return def
		}
		return v
	}
	out.MessageBytes = int(value(configsvc.KeyMessageBytes, DefaultMessageBytes))
	out.InboundPerSecond = int(value(configsvc.KeyInboundPerSecond, DefaultInboundPerSecond))
	out.QueueMessages = int(value(configsvc.KeyQueueMessages, DefaultQueueMessages))
	out.QueueBytes = int(value(configsvc.KeyQueueBytes, DefaultQueueBytes))
	out.SnapshotChunkRecords = int(value(configsvc.KeySnapshotChunkRecords, DefaultSnapshotChunkRecords))
	if out.SnapshotChunkRecords > MaxChunkRecords {
		out.SnapshotChunkRecords = MaxChunkRecords
	}
	out.ResumeMaxOps = value(configsvc.KeyResumeMaxOps, DefaultResumeMaxOps)
	hours := value(configsvc.KeyRetentionHours, int64(DefaultRetention/time.Hour))
	out.Retention = time.Duration(hours) * time.Hour
	return out
}

// --- connection accounting ---

// Connections reports the live collaboration connections of one tenant. The
// configuration service uses it for the usage snapshot.
func (s *Service) Connections(tenantID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(s.byTenant[tenantID])
}

// reserve reserves one connection slot for a tenant, or reports false when the
// tenant is at its connection limit.
func (s *Service) reserve(tenantID string, limit int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && s.byTenant[tenantID] >= limit {
		return false
	}
	s.byTenant[tenantID]++
	return true
}

func (s *Service) release(tenantID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byTenant[tenantID] > 0 {
		s.byTenant[tenantID]--
	}
	if s.byTenant[tenantID] == 0 {
		delete(s.byTenant, tenantID)
	}
}

// addSession registers a live session.
func (s *Service) addSession(sess *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.sessions[sess.id] = sess
	return true
}

// removeSession unregisters a session from the registry and from its table.
func (s *Service) removeSession(sess *session) {
	s.mu.Lock()
	delete(s.sessions, sess.id)
	delete(s.stale, sess.id)
	s.mu.Unlock()
	s.unsubscribe(sess)
}

// hubFor returns the table hub of one table, creating it when needed.
func (s *Service) hubFor(tableID string) *tableHub {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hubs[tableID]
	if h == nil {
		h = &tableHub{subs: map[string]*session{}, pending: map[int64][]byte{}}
		s.hubs[tableID] = h
	}
	return h
}

// hubOf returns the hub of one table without creating it.
func (s *Service) hubOf(tableID string) *tableHub {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hubs[tableID]
}

// dropHub removes an empty table hub so a long-lived process does not
// accumulate state for tables nobody watches.
func (s *Service) dropHub(tableID string, h *tableHub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.hubs[tableID]; ok && cur == h {
		delete(s.hubs, tableID)
	}
}

// hubSnapshot lists the current table hubs.
func (s *Service) hubSnapshot() []*tableHub {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*tableHub, 0, len(s.hubs))
	for _, h := range s.hubs {
		out = append(out, h)
	}
	return out
}

// sessionsOf lists live sessions of one tenant, optionally restricted to a
// user set.
func (s *Service) sessionsOf(tenantID string, users map[string]struct{}) []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		if tenantID != "" && sess.tenantID != tenantID {
			continue
		}
		if len(users) > 0 {
			if _, ok := users[sess.userID]; !ok {
				continue
			}
		}
		out = append(out, sess)
	}
	return out
}

// --- subscriptions and ordered broadcast ---

// subscribe adds one session to its table hub. The sequencer is seeded from the
// hello sequence so events committed before the handshake are not replayed
// twice (a client that missed one resumes explicitly).
func (s *Service) subscribe(sess *session) {
	h := s.hubFor(sess.tableID)
	h.mu.Lock()
	h.subs[sess.id] = sess
	if h.next == 0 {
		h.next = sess.helloSeq + 1
	}
	h.mu.Unlock()
}

// unsubscribe removes a session and drops the hub when it becomes empty.
func (s *Service) unsubscribe(sess *session) {
	h := s.hubOf(sess.tableID)
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.subs, sess.id)
	empty := len(h.subs) == 0
	if empty {
		if h.timer != nil {
			h.timer.Stop()
			h.timer = nil
		}
		h.next = 0
		h.pending = map[int64][]byte{}
		h.lastSeen = nil
	}
	h.mu.Unlock()
	if empty {
		s.dropHub(sess.tableID, h)
	}
}

// submit delivers one committed operation to the subscribers of a table,
// keeping delivery in sequence order. It reports errBackpressure when a
// subscriber could not accept the frame.
func (s *Service) submit(tableID string, seq int64, data []byte) error {
	h := s.hubOf(tableID)
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		return nil
	}
	if h.next == 0 {
		h.next = seq
	}
	if seq < h.next {
		// Already delivered (or older than the subscribers' baseline).
		return nil
	}
	if seq > h.next {
		h.pending[seq] = data
		if h.timer == nil {
			h.timer = time.AfterFunc(s.gapFlush, func() { s.flushGap(tableID) })
		}
		return nil
	}
	err := s.deliverLocked(h, seq, data)
	h.next++
	for {
		next, ok := h.pending[h.next]
		if !ok {
			break
		}
		delete(h.pending, h.next)
		if e := s.deliverLocked(h, h.next, next); e != nil && err == nil {
			err = e
		}
		h.next++
	}
	s.stopTimerLocked(h)
	return err
}

// flushGap breaks a stalled sequence: when the publisher lost an operation,
// subscribers must not wait forever. The hole is logged and alerted; clients
// detect it and resume.
func (s *Service) flushGap(tableID string) {
	h := s.hubOf(tableID)
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 || len(h.subs) == 0 {
		h.timer = nil
		return
	}
	lowest := int64(0)
	for seq := range h.pending {
		if lowest == 0 || seq < lowest {
			lowest = seq
		}
	}
	gap := lowest - h.next
	h.next = lowest
	s.log.WarnContext(s.ctx, "collab broadcast gap: delivering from the lowest buffered sequence",
		"table_id", tableID, "missing", gap, "first_seq", lowest)
	s.alert.Emit(s.ctx, ports.AlertEvent{
		Level: "error", Source: "collab.broadcast_gap",
		Summary: "a committed operation was not delivered to subscribers in order",
		Context: map[string]any{"table_id": tableID, "missing": gap, "first_seq": lowest},
	})
	for {
		data, ok := h.pending[h.next]
		if !ok {
			break
		}
		delete(h.pending, h.next)
		_ = s.deliverLocked(h, h.next, data)
		h.next++
	}
	// The timer that called this function has fired and cannot fire again: it
	// has to be cleared here. If the sequence is still missing an operation, a
	// new timer keeps the buffered tail deliverable — without it the next submit
	// would find a non-nil (dead) timer and never arm another one, so one lost
	// broadcast would stall the table for the rest of the connection.
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	if len(h.pending) > 0 && len(h.subs) > 0 {
		h.timer = time.AfterFunc(s.gapFlush, func() { s.flushGap(tableID) })
	}
}

// sequencerOwns reports whether the table sequencer has taken responsibility
// for one sequence on the subscribers of that table: it already delivered the
// sequence (the sequencer moved past it) or it holds it in the ordered buffer
// behind a missing predecessor. Either way the connection receives a frame for
// that sequence in sequence order, so no other delivery path may carry it: a
// frame sent directly would arrive twice and, when the sequence is buffered,
// ahead of its predecessor.
func (s *Service) sequencerOwns(tableID string, seq int64) bool {
	h := s.hubOf(tableID)
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 || h.next == 0 {
		return false
	}
	if seq < h.next {
		return true
	}
	_, buffered := h.pending[seq]
	return buffered
}

// deliverLocked queues one encoded operation frame for every subscriber.
func (s *Service) deliverLocked(h *tableHub, seq int64, data []byte) error {
	overflow := false
	for _, sess := range h.subs {
		if seq > sess.lastSeq.Load() {
			sess.lastSeq.Store(seq)
		}
		if sess.pushFrame(data) == queueOverflow {
			overflow = true
			sess.onOverflow()
		}
	}
	if overflow {
		return errBackpressure
	}
	return nil
}

func (s *Service) stopTimerLocked(h *tableHub) {
	if len(h.pending) == 0 && h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
}

// broadcastPresence forwards one transient frame to every subscriber of a
// table.
func (s *Service) broadcastPresence(tableID string, data []byte) {
	h := s.hubOf(tableID)
	if h == nil {
		return
	}
	h.mu.Lock()
	subs := make([]*session, 0, len(h.subs))
	for _, sess := range h.subs {
		subs = append(subs, sess)
	}
	h.mu.Unlock()
	for _, sess := range subs {
		sess.pushTransient(data)
	}
}

// forwardCursor sends one cursor frame to the other subscribers of the table.
func (s *Service) forwardCursor(sender *session, data []byte) {
	h := s.hubOf(sender.tableID)
	if h == nil {
		return
	}
	h.mu.Lock()
	subs := make([]*session, 0, len(h.subs))
	for _, sess := range h.subs {
		if sess.id != sender.id {
			subs = append(subs, sess)
		}
	}
	h.mu.Unlock()
	for _, sess := range subs {
		sess.pushTransient(data)
	}
}

// --- presence aggregation ---

func (s *Service) presenceLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.aggregatePresence()
			s.sweepStale()
		}
	}
}

// aggregatePresence recomputes the online members of every table and
// broadcasts only when the aggregate changed.
func (s *Service) aggregatePresence() {
	for _, h := range s.hubSnapshot() {
		h.mu.Lock()
		current := map[string]string{}
		tableID := ""
		for _, sess := range h.subs {
			tableID = sess.tableID
			state := sess.presenceState()
			if existing, ok := current[sess.userID]; !ok || (existing == "away" && state == "active") {
				current[sess.userID] = state
			}
		}
		if tableID == "" || samePresence(current, h.lastSeen) {
			h.mu.Unlock()
			continue
		}
		h.lastSeen = current
		h.mu.Unlock()
		frame, err := encode(presenceOut{Type: FramePresence, Users: presenceUsers(current), At: s.now()})
		if err != nil {
			continue
		}
		s.broadcastPresence(tableID, frame)
	}
}

// presenceUsers renders the aggregate in stable user order.
func presenceUsers(users map[string]string) []presenceUser {
	out := make([]presenceUser, 0, len(users))
	for userID, state := range users {
		out = append(out, presenceUser{UserID: userID, State: state})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out
}

func samePresence(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// --- permission revocation ---

// OnEvent marks the sessions a revocation event invalidates and hands them to
// the revalidation pool. The event is a hint; the permission is re-decided
// against the database, never trusted from the payload alone.
//
// The handler runs on the event dispatch goroutine, so it only marks and
// enqueues: revalidating a session costs two queries, and doing that here for
// every connection of a tenant would hold the whole event stream (revocations,
// configuration hot reloads, link repairs) for O(connections) round trips.
// A session that does not fit in the queue stays marked and is retried by the
// presence sweep, so a revocation is delayed, never dropped.
func (s *Service) OnEvent(ctx context.Context, ev ports.Event) {
	switch ev.Kind {
	case "authz.changed", "auth.changed":
	default:
		return
	}
	users := map[string]struct{}{}
	for _, subject := range ev.Subjects {
		if subject.Type == "user" && subject.ID != "" {
			users[subject.ID] = struct{}{}
		}
	}
	sessions := s.sessionsOf(ev.TenantID, users)
	if len(sessions) == 0 {
		return
	}
	queued, dropped := s.markStale(sessions)
	if dropped > 0 {
		s.log.WarnContext(ctx, "collab revalidation queue is full; marked sessions are retried by the sweep",
			"kind", ev.Kind, "tenant_id", ev.TenantID, "queued", queued,
			"dropped", dropped, "affected", len(sessions), "depth", cap(s.revalidateCh))
	}
}

// markStale flags every affected session and queues it for a revalidation.
// The mark is what survives a full queue: the sweep of the presence ticker
// re-enqueues whatever is still marked, so no revocation is lost.
func (s *Service) markStale(sessions []*session) (queued, dropped int) {
	s.mu.Lock()
	for _, sess := range sessions {
		s.stale[sess.id] = struct{}{}
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		select {
		case s.revalidateCh <- sess:
			queued++
		default:
			dropped++
		}
	}
	return queued, dropped
}

// sweepStale retries the marked sessions that did not fit in the queue. It runs
// on the presence ticker and never blocks: a still-full queue is retried on the
// next tick.
func (s *Service) sweepStale() {
	s.mu.Lock()
	pending := make([]*session, 0, len(s.stale))
	for id := range s.stale {
		sess, ok := s.sessions[id]
		if !ok {
			delete(s.stale, id)
			continue
		}
		pending = append(pending, sess)
	}
	s.mu.Unlock()
	for _, sess := range pending {
		select {
		case s.revalidateCh <- sess:
		default:
			return
		}
	}
}

// revalidateLoop drains one revalidation worker.
func (s *Service) revalidateLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case sess := <-s.revalidateCh:
			s.revalidateSession(sess)
		}
	}
}

// revalidateSession re-decides one marked session outside the event goroutine.
// A session that another worker (or the sweep) already took is skipped, and a
// session that is already closing is not re-asked.
func (s *Service) revalidateSession(sess *session) {
	if sess == nil || sess.closing.Load() {
		return
	}
	if !s.takeStale(sess) {
		return
	}
	s.revalidate(context.Background(), sess)
}

// takeStale claims the pending revalidation of one session.
func (s *Service) takeStale(sess *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.stale[sess.id]; !ok {
		return false
	}
	delete(s.stale, sess.id)
	return true
}

// revalidate re-checks one session and closes it when its table read access or
// its tenant is gone.
func (s *Service) revalidate(_ context.Context, sess *session) {
	status, err := s.store.tenantStatus(sess.ctx, sess.tenantID)
	if err == nil && status != "" && status != "active" {
		sess.failAndClose(CloseForbidden, reasonTenant, CodeTenantSuspended, "the tenant is not active")
		return
	}
	checkCtx, cancel := context.WithTimeout(sess.ctx, 5*time.Second)
	defer cancel()
	if _, err := s.data.GetTable(checkCtx, sess.tableID); err != nil {
		code, reason, message := CodePermission, CodePermRevoked, "table read permission was revoked"
		if typed, ok := errs.As(err); ok && typed.Code == CodeNotFound {
			code, reason, message = CodeNotFound, CodeTableDeleted, "the table no longer exists"
		}
		sess.failAndClose(CloseForbidden, reason, code, message)
	}
}

// Close stops the presence loop and closes every live session with 1001.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	sessions := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()
	for _, sess := range sessions {
		sess.closeWith(CloseGoingAway, "server shutting down", "", "")
	}
	s.wg.Wait()
}
