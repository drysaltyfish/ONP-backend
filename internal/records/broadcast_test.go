package records_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/records"
)

func TestBroadcastMarksOperationsBroadcast(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	events := h.publisher.list()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0].Kind != records.OpCellWrite || events[0].RecordID != record.str("id") || events[0].Seq != 1 {
		t.Fatalf("event = %+v", events[0])
	}
	if got := h.operationStatus(tableID); len(got) != 1 || got[0] != records.BroadcastBroadcast {
		t.Fatalf("status = %v", got)
	}
}

func TestBroadcastFailureKeepsTheWriteAndAlerts(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	h.publisher.setFail(true)

	res := h.createRecord(tableID, map[string]any{title.ID: "a"}, tenant, user)
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d body %s (a broadcast failure must not fail the write)", res.status, res.raw)
	}
	if got := h.operationStatus(tableID); len(got) != 1 || got[0] != records.BroadcastFailed {
		t.Fatalf("status = %v, want [failed]", got)
	}
	// The stack wires the real audit sink as the alert sink; flush its queue and
	// read the alert row it persisted.
	h.audit.FlushAlerts(context.Background())
	if got := h.countRows("SELECT count(*) FROM alerts WHERE source='records.broadcast'"); got != 1 {
		t.Fatalf("broadcast alerts = %d, want 1", got)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", tableID); got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}
}

func TestDefaultPublisherIsNoop(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	// A service with an explicit no-op publisher discards the events but still
	// marks the operations broadcast, so the pending backlog stays meaningful.
	// seam: records 变体实例：Nop publisher 验证事件丢弃但操作仍标记广播
	nop, err := newRecordsService(records.Deps{
		Pool: h.pool, Audit: h.audit, Alert: h.audit,
		Policy: h.policy, Config: h.config, Tables: h.data,
		Registry:  h.data.Registry(),
		Relations: wiringRelations{}, Jobs: wiringJobs{}, Search: wiringSearch{},
	})
	if err != nil {
		t.Fatalf("records.New: %v", err)
	}
	// The two cycle-bound seams are installed explicitly: a service that never
	// binds them fails the start-up gate instead of degrading a write.
	nop.BindPublisher(records.NopPublisher{})
	nop.BindFieldValidator(wiringValidator{})
	if _, err := nop.CreateRecord(h.ctx(tenant, user), tableID, records.RecordWrite{
		Data: map[string]any{title.ID: "a"},
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := h.operationStatus(tableID); len(got) != 1 || got[0] != records.BroadcastBroadcast {
		t.Fatalf("status = %v", got)
	}
}

func TestBroadcastCarriesDeleteAndRestoreEvents(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	h.publisher.reset()

	if res := h.delete("/v1/tables/"+tableID+"/records/"+record.str("id"), tenant, user); res.status != http.StatusNoContent {
		t.Fatalf("delete status = %d body %s", res.status, res.raw)
	}
	if res := h.post("/v1/tables/"+tableID+"/records/"+record.str("id")+"/restore", nil, tenant, user); res.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", res.status, res.raw)
	}
	events := h.publisher.list()
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].Kind != records.OpRecordDeleted || events[0].FieldID != "" {
		t.Fatalf("delete event = %+v", events[0])
	}
	if events[1].Kind != records.OpRecordRestored {
		t.Fatalf("restore event = %+v", events[1])
	}
	if events[1].Seq != events[0].Seq+1 {
		t.Fatalf("sequence not contiguous: %d then %d", events[0].Seq, events[1].Seq)
	}
}
