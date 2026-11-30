package records_test

import (
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
)

func TestConcurrentCreatesHaveNoSequenceGaps(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	const writers = 50
	var wg sync.WaitGroup
	statuses := make([]int, writers)
	failures := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			res, err := h.send(request{
				method: http.MethodPost,
				path:   "/v1/tables/" + tableID + "/records",
				body:   map[string]any{"data": map[string]any{title.ID: fmt.Sprintf("row-%d", index)}},
				tenant: tenant, user: user,
			})
			if err != nil {
				failures[index] = err
				return
			}
			statuses[index] = res.status
		}(i)
	}
	wg.Wait()
	for index, err := range failures {
		if err != nil {
			t.Fatalf("writer %d: %v", index, err)
		}
	}
	for index, status := range statuses {
		if status != http.StatusCreated {
			t.Fatalf("writer %d status = %d", index, status)
		}
	}
	seqs := h.operationSeqs(tableID)
	if len(seqs) != writers {
		t.Fatalf("operations = %d, want %d", len(seqs), writers)
	}
	for index, seq := range seqs {
		if seq != int64(index+1) {
			t.Fatalf("sequence gap at %d: %d", index, seq)
		}
	}
	table := h.tableRow(tableID)
	if table.RecordCount != writers || table.Seq != writers {
		t.Fatalf("record_count=%d seq=%d, want %d", table.RecordCount, table.Seq, writers)
	}
}

func TestConcurrentUniqueValueOnlyOneWins(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	unique := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "唯一", Type: fieldtype.Text, Unique: true,
	})
	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			res, err := h.send(request{
				method: http.MethodPost,
				path:   "/v1/tables/" + tableID + "/records",
				body:   map[string]any{"data": map[string]any{unique.ID: "same"}},
				tenant: tenant, user: user,
			})
			if err != nil {
				t.Errorf("writer %d: %v", index, err)
				return
			}
			statuses[index] = res.status
		}(i)
	}
	wg.Wait()
	created, conflicts := 0, 0
	for _, status := range statuses {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("statuses = %v, want one 201 and one 409", statuses)
	}
	if got := h.countRows("SELECT count(*) FROM record_unique_values WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("unique rows = %d, want 1", got)
	}
}

func TestConcurrentUpdatesOnlyOneWins(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "base"}, tenant, user)
	id := record.str("id")

	const writers = 50
	var wg sync.WaitGroup
	statuses := make([]int, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			res, err := h.send(request{
				method: http.MethodPatch,
				path:   "/v1/tables/" + tableID + "/records/" + id,
				body:   map[string]any{"data": map[string]any{title.ID: fmt.Sprintf("w-%d", index)}, "version": 1},
				tenant: tenant, user: user,
			})
			if err != nil {
				t.Errorf("writer %d: %v", index, err)
				return
			}
			statuses[index] = res.status
		}(i)
	}
	wg.Wait()
	ok, conflicts := 0, 0
	for _, status := range statuses {
		switch status {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("unexpected status %d", status)
		}
	}
	if ok != 1 || conflicts != writers-1 {
		t.Fatalf("ok=%d conflicts=%d, want 1 and %d", ok, conflicts, writers-1)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='cell_write'", tableID); got != 2 {
		t.Fatalf("cell operations = %d, want 2 (create plus one update)", got)
	}
}

func TestConcurrentApplyCellLWWKeepsSequenceContiguous(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "base"}, tenant, user)

	const writers = 20
	var wg sync.WaitGroup
	errsCh := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			_, err := h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
				TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
				BaseVersion: 1, Value: fmt.Sprintf("w-%d", index),
				ClientOpID: fmt.Sprintf("op-%d", index), Mode: records.CellLWW,
			})
			errsCh[index] = err
		}(i)
	}
	wg.Wait()
	for index, err := range errsCh {
		if err != nil {
			t.Fatalf("writer %d: %v", index, err)
		}
	}
	seqs := h.operationSeqs(tableID)
	if len(seqs) != writers+1 {
		t.Fatalf("operations = %d, want %d", len(seqs), writers+1)
	}
	for index, seq := range seqs {
		if seq != int64(index+1) {
			t.Fatalf("sequence gap at %d: %d", index, seq)
		}
	}
	var version int64
	if err := h.pool.QueryRow(t.Context(), "SELECT version FROM records WHERE id=$1", record.str("id")).Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	if version != writers+1 {
		t.Fatalf("version = %d, want %d", version, writers+1)
	}
}

func TestConcurrentAutoNumbersAreUnique(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	autoNumber := h.addField(tenant, user, tableID, data.FieldInput{Name: "编号", Type: fieldtype.AutoNumber})

	const writers = 50
	var wg sync.WaitGroup
	numbers := make([]float64, writers)
	failures := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			res, err := h.send(request{
				method: http.MethodPost,
				path:   "/v1/tables/" + tableID + "/records",
				body:   map[string]any{"data": map[string]any{}},
				tenant: tenant, user: user,
			})
			if err != nil {
				failures[index] = err
				return
			}
			if res.status != http.StatusCreated {
				failures[index] = fmt.Errorf("status %d: %s", res.status, res.raw)
				return
			}
			value, _ := res.obj("data")[autoNumber.ID].(float64)
			numbers[index] = value
		}(i)
	}
	wg.Wait()
	for index, err := range failures {
		if err != nil {
			t.Fatalf("writer %d: %v", index, err)
		}
	}
	seen := make(map[float64]struct{}, writers)
	for index, number := range numbers {
		if number < 1 || number > writers {
			t.Fatalf("writer %d auto number = %v", index, number)
		}
		if _, duplicate := seen[number]; duplicate {
			t.Fatalf("auto number %v assigned twice", number)
		}
		seen[number] = struct{}{}
	}
}
