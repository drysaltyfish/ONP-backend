package records_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
)

// BenchmarkRecordCreate measures the full write path (validation, unique,
// version, seq, operation, audit) over HTTP.
func BenchmarkRecordCreate(b *testing.B) {
	h := newHarness(b)
	tenant := h.tenant("bench")
	user := h.user(tenant, "bench-user")
	_, tableID := h.newApp(tenant, user, "bench-app")
	f := h.addField(tenant, user, tableID, data.FieldInput{Name: "title", Type: "text"})
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := h.createRecord(tableID, map[string]any{f.ID: "value"}, tenant, user)
		if res.status != http.StatusCreated {
			b.Fatalf("create: %d %s", res.status, res.raw)
		}
	}
}

// BenchmarkRecordUpdateWithBroadcast measures one update including the
// publisher hop.
func BenchmarkRecordUpdateWithBroadcast(b *testing.B) {
	h := newHarness(b)
	tenant := h.tenant("bench-upd")
	user := h.user(tenant, "bench-upd-user")
	_, tableID := h.newApp(tenant, user, "bench-upd-app")
	f := h.addField(tenant, user, tableID, data.FieldInput{Name: "title", Type: "text"})
	created := h.mustCreate(tableID, map[string]any{f.ID: "base"}, tenant, user)
	var rec struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if err := jsonUnmarshal(created.raw, &rec); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := h.patch("/v1/tables/"+tableID+"/records/"+rec.ID, map[string]any{
			"data": map[string]any{f.ID: "v"}, "version": rec.Version,
		}, tenant, user)
		if res.status != http.StatusOK {
			b.Fatalf("update: %d %s", res.status, res.raw)
		}
		var updated struct {
			Version int `json:"version"`
		}
		if err := jsonUnmarshal(res.raw, &updated); err != nil {
			b.Fatal(err)
		}
		rec.Version = updated.Version
	}
}

func jsonUnmarshal(raw []byte, v any) error {
	return json.Unmarshal(raw, v)
}
