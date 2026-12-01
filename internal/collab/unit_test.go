package collab

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

// --- three-way paragraph merge ---

func TestMerge3Paragraphs(t *testing.T) {
	cases := []struct {
		name      string
		base      string
		server    string
		client    string
		want      string
		conflicts int
	}{
		{
			name: "different paragraphs are both applied",
			base: "one\ntwo\nthree", server: "one\nTWO\nthree", client: "one\ntwo\nTHREE",
			want: "one\nTWO\nTHREE", conflicts: 0,
		},
		{
			name: "same paragraph keeps the server value",
			base: "one\ntwo", server: "ALICE\ntwo", client: "BOB\ntwo",
			want: "ALICE\ntwo", conflicts: 1,
		},
		{
			name: "only the client changed",
			base: "one", server: "one", client: "two",
			want: "two", conflicts: 0,
		},
		{
			name: "only the server changed",
			base: "one", server: "two", client: "one",
			want: "two", conflicts: 0,
		},
		{
			name: "both sides agree",
			base: "one", server: "two", client: "two",
			want: "two", conflicts: 0,
		},
		{
			name: "empty base conflicts on the first paragraph",
			base: "", server: "server", client: "client",
			want: "server", conflicts: 1,
		},
		{
			name: "client appends a paragraph",
			base: "one", server: "one", client: "one\ntwo",
			want: "one\ntwo", conflicts: 0,
		},
		{
			name: "server appends and client edits the first paragraph",
			base: "one", server: "one\ntwo", client: "ONE",
			want: "ONE\ntwo", conflicts: 0,
		},
		{
			name: "adjacent paragraphs are not a conflict",
			base: "a\nb\nc", server: "a\nb\nC", client: "a\nB\nc",
			want: "a\nB\nC", conflicts: 0,
		},
		{
			name: "insertions at the same point conflict",
			base: "a\nb", server: "a\ns\nb", client: "a\nc\nb",
			want: "a\ns\nb", conflicts: 1,
		},
		{
			name: "crlf normalizes instead of rewriting every paragraph",
			base: "a\nb", server: "a\nb", client: "a\r\nb",
			want: "a\nb", conflicts: 0,
		},
		{
			name: "unicode paragraphs",
			base: "第一段\n第二段", server: "第一段\n第二段改", client: "第一段改\n第二段",
			want: "第一段改\n第二段改", conflicts: 0,
		},
		{
			name: "deleting a client paragraph keeps a server paragraph",
			base: "a\nb\nc", server: "a\nB\nc", client: "a\nc",
			want: "a\nB\nc", conflicts: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, conflicts := merge3(tc.base, tc.server, tc.client)
			if got != tc.want {
				t.Fatalf("merge3 = %q, want %q", got, tc.want)
			}
			if len(conflicts) != tc.conflicts {
				t.Fatalf("conflicts = %+v, want %d", conflicts, tc.conflicts)
			}
		})
	}
}

func TestMerge3ConflictDetails(t *testing.T) {
	_, conflicts := merge3("one\ntwo", "ALICE\ntwo", "BOB\ntwo")
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	conflict := conflicts[0]
	if conflict.Paragraph != 0 || conflict.Base != "one" || conflict.Client != "BOB" || conflict.Server != "ALICE" {
		t.Fatalf("conflict = %+v", conflict)
	}
}

func TestMerge3LargeTextFallsBackToOneHunk(t *testing.T) {
	// The quadratic diff table is bounded; beyond the budget the differing
	// middle is one replacement instead of a wrong fine-grained edit.
	base := strings.Repeat("line\n", 3000)
	server := base + "server\n"
	client := base + "client\n"
	got, conflicts := merge3(base, server, client)
	if !strings.Contains(got, "server") {
		t.Fatalf("merge did not keep the server tail: %q", got[len(got)-40:])
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %d, want 1", len(conflicts))
	}
}

// --- inbound rate limiter ---

func TestTokenBucketBurstIsTwiceTheRate(t *testing.T) {
	now := time.Unix(0, 0)
	bucket := newTokenBucket(2, func() time.Time { return now })
	for i := 0; i < 4; i++ {
		if !bucket.allow() {
			t.Fatalf("token %d denied inside the burst", i)
		}
	}
	if bucket.allow() {
		t.Fatalf("burst is larger than twice the rate")
	}
	now = now.Add(time.Second)
	first, second := bucket.allow(), bucket.allow()
	if !first || !second {
		t.Fatalf("bucket did not refill")
	}
	if bucket.allow() {
		t.Fatalf("bucket refilled more than its rate")
	}
}

func TestCursorThrottlePerCell(t *testing.T) {
	now := time.Unix(0, 0)
	throttle := newCursorThrottle(10, 100*time.Millisecond, func() time.Time { return now })
	if !throttle.allow("cell-a") {
		t.Fatalf("first cursor denied")
	}
	now = now.Add(20 * time.Millisecond)
	if throttle.allow("cell-a") {
		t.Fatalf("same cell forwarded inside the interval")
	}
	if !throttle.allow("cell-b") {
		t.Fatalf("a different cell was throttled")
	}
	now = now.Add(200 * time.Millisecond)
	if !throttle.allow("cell-a") {
		t.Fatalf("cell was not released after the interval")
	}
}

// --- outbound queue ---

func TestSendQueueDropsTransientsBeforeBusinessFrames(t *testing.T) {
	queue := newSendQueue(2, 1024)
	business := outFrame{data: []byte("x")}
	if got := queue.push(business); got != queueOK {
		t.Fatalf("push = %v", got)
	}
	if got := queue.push(business); got != queueOK {
		t.Fatalf("push = %v", got)
	}
	if got := queue.push(outFrame{data: []byte("p"), transient: true}); got != queueDropped {
		t.Fatalf("transient push = %v, want dropped", got)
	}
	if got := queue.push(business); got != queueOverflow {
		t.Fatalf("business push = %v, want overflow", got)
	}
	dropped, overflows := queue.stats()
	if dropped != 1 || overflows != 1 {
		t.Fatalf("stats = %d/%d", dropped, overflows)
	}
	if _, ok := queue.pop(); !ok {
		t.Fatalf("queue lost a business frame")
	}
}

func TestSendQueueHonoursTheByteLimit(t *testing.T) {
	queue := newSendQueue(10, 8)
	if got := queue.push(outFrame{data: []byte("12345")}); got != queueOK {
		t.Fatalf("push = %v", got)
	}
	if got := queue.push(outFrame{data: []byte("12345")}); got != queueOverflow {
		t.Fatalf("push = %v, want overflow on bytes", got)
	}
	if got := queue.push(outFrame{data: []byte("12345"), transient: true}); got != queueDropped {
		t.Fatalf("transient push = %v", got)
	}
}

// --- per-table sequencer ---

func newTestService(t testing.TB) *Service {
	t.Helper()
	svc := New(Deps{
		Log:       slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Clock:     &clock.Fixed{T: time.Unix(0, 0).UTC()},
		IDs:       idgen.Or(nil),
		GapFlush:  50 * time.Millisecond,
		Heartbeat: time.Hour,
	})
	t.Cleanup(svc.Close)
	return svc
}

func newTestSession(svc *Service, id, tableID, userID string, helloSeq int64) *session {
	sess := &session{
		svc: svc, id: id, tableID: tableID, userID: userID, helloSeq: helloSeq,
		out:     newSendQueue(64, 1<<20),
		done:    make(chan struct{}),
		closeCh: make(chan closeReason, 1),
	}
	sess.setPresence("active")
	return sess
}

func TestSequencerDeliversInSequenceOrder(t *testing.T) {
	svc := newTestService(t)
	sess := newTestSession(svc, "s1", "t1", "u1", 0)
	svc.subscribe(sess)
	defer svc.unsubscribe(sess)

	if err := svc.submit("t1", 1, []byte("1")); err != nil {
		t.Fatalf("submit 1: %v", err)
	}
	if err := svc.submit("t1", 3, []byte("3")); err != nil {
		t.Fatalf("submit 3: %v", err)
	}
	if got := sess.out.len(); got != 1 {
		t.Fatalf("out of order frame delivered: queue = %d", got)
	}
	if err := svc.submit("t1", 2, []byte("2")); err != nil {
		t.Fatalf("submit 2: %v", err)
	}
	var frames []string
	for {
		f, ok := sess.out.pop()
		if !ok {
			break
		}
		frames = append(frames, string(f.data))
	}
	if strings.Join(frames, ",") != "1,2,3" {
		t.Fatalf("frames = %v", frames)
	}
}

func TestSequencerBreaksAStalledGap(t *testing.T) {
	svc := newTestService(t)
	collector := &recordingAlertSink{}
	svc.alert = collector
	sess := newTestSession(svc, "s1", "t1", "u1", 0)
	svc.subscribe(sess)
	defer svc.unsubscribe(sess)

	if err := svc.submit("t1", 1, []byte("1")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if err := svc.submit("t1", 3, []byte("3")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sess.out.len() == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := sess.out.len(); got != 2 {
		t.Fatalf("gap was never broken: queue = %d", got)
	}
	if collector.count("collab.broadcast_gap") == 0 {
		t.Fatalf("a stalled gap must alert")
	}
	if err := svc.submit("t1", 2, []byte("2")); err != nil {
		t.Fatalf("submit stale: %v", err)
	}
}

func TestSequencerIgnoresDuplicateSequences(t *testing.T) {
	svc := newTestService(t)
	sess := newTestSession(svc, "s1", "t1", "u1", 0)
	svc.subscribe(sess)
	defer svc.unsubscribe(sess)
	_ = svc.submit("t1", 1, []byte("1"))
	_ = svc.submit("t1", 1, []byte("again"))
	if got := sess.out.len(); got != 1 {
		t.Fatalf("duplicate sequence delivered: queue = %d", got)
	}
}

// recordingAlertSink counts alerts by source.
type recordingAlertSink struct {
	mu       sync.Mutex
	bySource map[string]int
}

func (r *recordingAlertSink) Emit(_ context.Context, ev ports.AlertEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bySource == nil {
		r.bySource = map[string]int{}
	}
	r.bySource[ev.Source]++
}

func (r *recordingAlertSink) count(source string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bySource[source]
}
