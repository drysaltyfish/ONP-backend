package data_test

import (
	"net/http"
	"sync"
	"testing"
)

func TestRestoreChecksTheAppQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	h.createApp(tenantID, alice, "Alpha")
	second := h.createApp(tenantID, alice, "Beta")
	h.delete("/v1/apps/"+second, tenantID, alice)

	h.setTenantLimits(t, tenantID, map[string]int{"limit.app_count": 1})
	res := h.post("/v1/apps/"+second+"/restore", nil, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "limit.app_count_exceeded" {
		t.Fatalf("restore over the app quota = %d %s", res.status, res.raw)
	}
	if got := h.get("/v1/apps/"+second, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("refused restore must leave the app deleted: %d", got.status)
	}
}

func TestRestoreChecksTheTableQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	if res := h.createTable(appID, tenantID, alice, "Second", nil); res.status != http.StatusCreated {
		t.Fatalf("second table: %d %s", res.status, res.raw)
	}
	second := h.get("/v1/apps/"+appID+"/tables", tenantID, alice).items()[1]["id"].(string)
	h.delete("/v1/tables/"+second, tenantID, alice)

	h.setTenantLimits(t, tenantID, map[string]int{"limit.table_count": 1})
	res := h.post("/v1/tables/"+second+"/restore", nil, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "limit.table_count_exceeded" {
		t.Fatalf("restore over the table quota = %d %s", res.status, res.raw)
	}
	if got := h.get("/v1/tables/"+tableID, tenantID, alice); got.status != http.StatusOK {
		t.Fatalf("existing table must stay usable: %d", got.status)
	}
}

func TestRestoreChecksTheFieldQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	h.delete("/v1/tables/"+tableID+"/fields/"+created.str("id"), tenantID, alice)

	h.setTenantLimits(t, tenantID, map[string]int{"limit.field_count": 1})
	res := h.post("/v1/tables/"+tableID+"/fields/"+created.str("id")+"/restore", nil, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "limit.field_count_exceeded" {
		t.Fatalf("restore over the field quota = %d %s", res.status, res.raw)
	}
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("field_count after refused restore = %d, want 1", got)
	}
}

func TestConcurrentSameNameCreation(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")

	const workers = 4
	statuses := make(chan int, workers)
	var wg sync.WaitGroup
	for index := 0; index < workers; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := h.createTable(appID, tenantID, alice, "Racing", nil)
			statuses <- res.status
		}()
	}
	wg.Wait()
	close(statuses)
	created, conflicts := 0, 0
	for status := range statuses {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("unexpected status %d", status)
		}
	}
	if created != 1 || conflicts != workers-1 {
		t.Fatalf("created = %d, conflicts = %d", created, conflicts)
	}
	if got := h.countRows(t, "SELECT count(*) FROM tables WHERE app_id=$1 AND name='Racing'", appID); got != 1 {
		t.Fatalf("racing tables = %d, want 1", got)
	}

	// The same applies to application names.
	appStatuses := make(chan int, workers)
	for index := 0; index < workers; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			appStatuses <- h.post("/v1/apps", map[string]any{"name": "Racing App"}, tenantID, alice).status
		}()
	}
	wg.Wait()
	close(appStatuses)
	created = 0
	for status := range appStatuses {
		if status == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("racing app creations = %d, want 1", created)
	}
}
