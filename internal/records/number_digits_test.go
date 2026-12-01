package records_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestCreateRecordRejectsExcessNumberDigits is the end-to-end half of
// TestNormalizeNumberBoundsDigits: the digit cap is a 422 validation.invalid
// with a field diagnostic, and a rejected write leaves no row behind. Without
// the cap the value reaches records.data and only the numeric cast of the
// index rejects it, which is a 500 internal.error from the database.
func TestCreateRecordRejectsExcessNumberDigits(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	number := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "数字", Type: fieldtype.Number,
	})

	// The declared limit is 38 digits and the record is still storable at it.
	height := h.createRecord(tableID, map[string]any{number.ID: strings.Repeat("9", 38)}, tenant, user)
	if height.status != http.StatusCreated {
		t.Fatalf("38 digits: status %d body %s", height.status, height.raw)
	}

	tooLong := h.createRecord(tableID, map[string]any{number.ID: strings.Repeat("9", 39)}, tenant, user)
	if tooLong.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body %s", tooLong.status, tooLong.raw)
	}
	if code := tooLong.code(); code != "validation.invalid" {
		t.Fatalf("code = %q body %s", code, tooLong.raw)
	}
	if fields := diagFields(tooLong.details()); len(fields) != 1 || fields[0] != number.ID {
		t.Fatalf("details.fields = %v, want [%s]", fields, number.ID)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("rejected writes left %d records in table", got)
	}
}
