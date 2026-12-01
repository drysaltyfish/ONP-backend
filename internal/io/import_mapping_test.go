package io_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestMappingDefaultsToTheFieldNames proves the common case: a file whose header
// row carries the table column names needs no mapping at all.
func TestMappingDefaultsToTheFieldNames(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,数量,备注", "a,1,first", "b,2,second")

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if done.Result["created"] != float64(2) {
		t.Fatalf("created = %v, want 2 (result %v)", done.Result["created"], done.Result)
	}
	if got := h.countRecords(); got != 2 {
		t.Fatalf("records = %d, want 2", got)
	}
}

// TestMappingAcceptsAnExplicitHeaderToFieldID pins the explicit form of the
// contract: mapping is header -> field id.
func TestMappingAcceptsAnExplicitHeaderToFieldID(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("标题,件数", "a,1", "b,2")
	mapping := map[string]string{"标题": h.name.FieldID, "件数": h.qty.FieldID}

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, mapping: mapping}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if done.Result["created"] != float64(2) {
		t.Fatalf("created = %v, want 2 (result %v)", done.Result["created"], done.Result)
	}
}

// TestUnknownHeaderIsRejectedUnlessIgnored is the ignore_unknown_headers rule:
// the default refuses the file, the flag skips the column.
func TestUnknownHeaderIsRejectedUnlessIgnored(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,未知列", "a,x")

	res := h.post(tableID, h.tenant.UserID, uploadRequest{file: file})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "validation.mapping_invalid" {
		t.Fatalf("code = %q, want validation.mapping_invalid", got)
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("a rejected upload wrote %d records", got)
	}

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, ignoreUnknownHeaders: true}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if done.Result["created"] != float64(1) {
		t.Fatalf("created = %v, want 1 (result %v)", done.Result["created"], done.Result)
	}
}

// TestMappingRejections covers the three ways a mapping is invalid: a duplicate
// target field, a header the file does not have and a field that does not exist.
func TestMappingRejections(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("甲,乙", "a,b")
	cases := []struct {
		name    string
		mapping map[string]string
	}{
		{name: "duplicate field", mapping: map[string]string{"甲": h.name.FieldID, "乙": h.name.FieldID}},
		{name: "header not in the file", mapping: map[string]string{"丙": h.name.FieldID}},
		{name: "unknown field", mapping: map[string]string{"甲": "01JZZZZZZZZZZZZZZZZZZZZZZZ"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := h.post(tableID, h.tenant.UserID, uploadRequest{file: file, mapping: tc.mapping})
			if res.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
			}
			if got := decodeError(t, res).Error.Code; got != "validation.mapping_invalid" {
				t.Fatalf("code = %q, want validation.mapping_invalid", got)
			}
		})
	}
}

// TestRequiredFieldWithoutAColumnIsRefusedOnce keeps the failure at the request:
// a required field the file cannot fill is a mapping error, not one error per
// row.
func TestRequiredFieldWithoutAColumnIsRefusedOnce(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("备注", "only a note")

	res := h.post(tableID, h.tenant.UserID, uploadRequest{file: file})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "validation.mapping_invalid" {
		t.Fatalf("code = %q, want validation.mapping_invalid", got)
	}
}

// TestUnsupportedFormatIsRejected keeps the contract honest: the import reads
// the formats this milestone declares and refuses the rest.
func TestUnsupportedFormatIsRejected(t *testing.T) {
	h := newHarness(t)
	res := h.post(h.tableID(), h.tenant.UserID, uploadRequest{file: csvOf("名称", "a"), format: "json"})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid", got)
	}
}
