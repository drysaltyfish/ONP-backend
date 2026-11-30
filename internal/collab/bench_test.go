package collab

import (
	"strings"
	"testing"
	"time"
)

// BenchmarkMergeParagraph measures the paragraph merge of a realistic cell: 100
// paragraphs where each side rewrote a different one.
func BenchmarkMergeParagraph(b *testing.B) {
	lines := make([]string, 100)
	for i := range lines {
		lines[i] = "paragraph-" + strings.Repeat("x", 40)
	}
	base := strings.Join(lines, "\n")
	server := strings.Replace(base, "paragraph-"+strings.Repeat("x", 40)+"\n", "SERVER\n", 1)
	clientLines := append([]string(nil), lines...)
	clientLines[99] = "CLIENT"
	client := strings.Join(clientLines, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, conflicts := merge3(base, server, client); len(conflicts) != 0 {
			b.Fatalf("unexpected conflict: %+v", conflicts)
		}
	}
}

// BenchmarkCollabBroadcast measures the in-process fan-out of one committed
// operation to 50 subscribers, which is the cost the write path pays after
// commit.
func BenchmarkCollabBroadcast(b *testing.B) {
	svc := newTestService(b)
	svc.heartbeat = time.Hour
	sessions := make([]*session, 0, 50)
	for i := 0; i < 50; i++ {
		sess := newTestSession(svc, "s"+string(rune('a'+i%26))+string(rune('0'+i/26)), "t1", "u1", 0)
		svc.subscribe(sess)
		sessions = append(sessions, sess)
	}
	defer func() {
		for _, sess := range sessions {
			svc.unsubscribe(sess)
		}
	}()
	payload := []byte(strings.Repeat("x", 512))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq := int64(i + 1)
		if err := svc.submit("t1", seq, payload); err != nil {
			b.Fatalf("submit: %v", err)
		}
		// Drain so the queues do not grow without bound.
		for _, sess := range sessions {
			for {
				if _, ok := sess.out.pop(); !ok {
					break
				}
			}
		}
	}
}
