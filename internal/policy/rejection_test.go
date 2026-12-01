package policy_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/policy"
)

// The two field/row rejection codes have one origin. Every slice asks policy
// for the envelope and passes only data, so a specification change touches one
// file instead of five slices spelling the literal.
func TestFieldForbiddenEnvelope(t *testing.T) {
	e := policy.FieldForbidden([]string{"f2", "f1"})
	if e.Code != policy.CodeFieldForbidden || e.Status != http.StatusForbidden {
		t.Fatalf("envelope = %q/%d, want %q/403", e.Code, e.Status, policy.CodeFieldForbidden)
	}
	fields, _ := e.Details["fields"].([]string)
	if !equalFieldSets(fields, []string{"f1", "f2"}) {
		t.Fatalf("details.fields = %v, want the sorted field list", fields)
	}
}

func TestRowForbiddenEnvelope(t *testing.T) {
	e := policy.RowForbidden()
	if e.Code != policy.CodeRowForbidden || e.Status != http.StatusForbidden {
		t.Fatalf("envelope = %q/%d, want %q/403", e.Code, e.Status, policy.CodeRowForbidden)
	}
	if len(e.Details) != 0 {
		t.Fatalf("details = %v, want none for a row rejection", e.Details)
	}
}
