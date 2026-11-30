package records

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func predicateFields() map[string]data.Field {
	return map[string]data.Field{
		"title": {ID: "title", Type: fieldtype.Text},
		"score": {ID: "score", Type: fieldtype.Number, Property: map[string]any{"precision": int64(2)}},
		"state": {ID: "state", Type: fieldtype.SingleSelect,
			Options: []fieldtype.Option{{ID: "o1", Name: "A"}, {ID: "o2", Name: "B"}}},
		"tags":   {ID: "tags", Type: fieldtype.MultiSelect, Options: []fieldtype.Option{{ID: "t1", Name: "T1"}, {ID: "t2", Name: "T2"}}},
		"owner":  {ID: "owner", Type: fieldtype.User},
		"due":    {ID: "due", Type: fieldtype.Date},
		"done":   {ID: "done", Type: fieldtype.Checkbox},
		"number": {ID: "number", Type: fieldtype.AutoNumber},
	}
}

func predicateData() map[string]any {
	return map[string]any{
		"title": "hello world",
		"score": "12.50",
		"state": "o1",
		"tags":  []any{"t1", "t2"},
		"owner": "u1",
		"due":   "2025-05-01",
		"done":  true,
	}
}

func TestMatchesPredicate(t *testing.T) {
	fields := predicateFields()
	cellData := predicateData()
	cases := []struct {
		name      string
		predicate map[string]any
		want      bool
	}{
		{"empty", nil, true},
		{"eq text", map[string]any{"field": "title", "op": "eq", "value": "hello world"}, true},
		{"neq text", map[string]any{"field": "title", "op": "neq", "value": "other"}, true},
		{"contains", map[string]any{"field": "title", "op": "contains", "value": "world"}, true},
		{"starts with", map[string]any{"field": "title", "op": "starts_with", "value": "hell"}, true},
		{"ends with miss", map[string]any{"field": "title", "op": "ends_with", "value": "nope"}, false},
		{"number eq normalized", map[string]any{"field": "score", "op": "eq", "value": 12.5}, true},
		{"number gt", map[string]any{"field": "score", "op": "gt", "value": "10"}, true},
		{"number between", map[string]any{"field": "score", "op": "between", "value": []any{"1", "100"}}, true},
		{"single select", map[string]any{"field": "state", "op": "eq", "value": "o1"}, true},
		{"single select miss", map[string]any{"field": "state", "op": "eq", "value": "o2"}, false},
		{"has member", map[string]any{"field": "tags", "op": "has_member", "value": "t2"}, true},
		{"has any", map[string]any{"field": "tags", "op": "has_any", "value": []any{"t9", "t2"}}, true},
		{"has all", map[string]any{"field": "tags", "op": "has_all", "value": []any{"t1", "t2"}}, true},
		{"has all miss", map[string]any{"field": "tags", "op": "has_all", "value": []any{"t1", "t9"}}, false},
		{"date gt", map[string]any{"field": "due", "op": "gte", "value": "2025-05-01"}, true},
		{"checkbox eq", map[string]any{"field": "done", "op": "eq", "value": true}, true},
		{"is not empty", map[string]any{"field": "title", "op": "is_not_empty"}, true},
		{"empty field is empty", map[string]any{"field": "number", "op": "is_empty"}, true},
		{"missing field comparison", map[string]any{"field": "number", "op": "eq", "value": 1}, false},
		{"and", map[string]any{"and": []any{
			map[string]any{"field": "state", "op": "eq", "value": "o1"},
			map[string]any{"field": "score", "op": "gte", "value": "10"},
		}}, true},
		{"and miss", map[string]any{"and": []any{
			map[string]any{"field": "state", "op": "eq", "value": "o2"},
			map[string]any{"field": "score", "op": "gte", "value": "10"},
		}}, false},
		{"or", map[string]any{"or": []any{
			map[string]any{"field": "state", "op": "eq", "value": "o2"},
			map[string]any{"field": "score", "op": "gte", "value": "10"},
		}}, true},
		{"not", map[string]any{"not": map[string]any{"field": "state", "op": "eq", "value": "o1"}}, false},
		{"unknown field denies", map[string]any{"field": "nope", "op": "eq", "value": "x"}, false},
		{"unknown operator denies", map[string]any{"field": "title", "op": "matches", "value": "x"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesPredicate(fieldtype.Default(), fields, cellData, tc.predicate); got != tc.want {
				t.Fatalf("matchesPredicate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDedupeIDs(t *testing.T) {
	got := dedupeIDs([]string{"a", "", "b", "a", "c", "b"})
	if len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("dedupeIDs = %v", got)
	}
}

func TestCheckRequired(t *testing.T) {
	set := newFieldSet([]data.Field{
		{ID: "required", Type: fieldtype.Text, Required: true},
		{ID: "optional", Type: fieldtype.Text},
		{ID: "created", Type: fieldtype.CreatedTime, Required: true, System: true},
	})
	if diags := checkRequired(set, map[string]any{"required": "x"}, true); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if diags := checkRequired(set, map[string]any{}, true); len(diags) != 1 {
		t.Fatalf("diagnostics = %v, want one missing required field", diags)
	}
	if diags := checkRequired(set, map[string]any{}, false); len(diags) != 0 {
		t.Fatalf("an update that does not touch the field must not fail: %v", diags)
	}
	if diags := checkRequired(set, map[string]any{"required": ""}, false); len(diags) != 1 {
		t.Fatalf("clearing a required field must fail: %v", diags)
	}
}

func TestValuesEqualNormalizesShapes(t *testing.T) {
	registry := fieldtype.Default()
	multi := data.Field{ID: "multi", Type: fieldtype.MultiSelect,
		Options: []fieldtype.Option{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}}
	if !valuesEqual(registry, multi, []any{"a", "b"}, []string{"a", "b"}) {
		t.Fatalf("decoded and normalized multi-select must compare equal")
	}
	number := data.Field{ID: "n", Type: fieldtype.Number, Property: map[string]any{"precision": int64(2)}}
	if !valuesEqual(registry, number, "1.50", "1.5") {
		t.Fatalf("numbers must compare after normalization")
	}
	if valuesEqual(registry, number, "1.5", "2.5") {
		t.Fatalf("different numbers compared equal")
	}
}

func TestEventOfCarriesOverwrittenFlag(t *testing.T) {
	op := Operation{
		TableID: "t1", Seq: 7, Kind: OpCellWrite, RecordID: "r1", FieldID: "f1",
		ActorID: "u1", BaseVersion: 2, ResultVersion: 3, Before: "old", After: "new",
		Overwritten: true,
	}
	event := eventOf(op)
	if event.Seq != 7 || event.FieldID != "f1" || event.Value != "new" || event.Before != "old" {
		t.Fatalf("event = %+v", event)
	}
	if !event.Overwritten {
		t.Fatalf("overwritten flag lost")
	}
}

func TestOptionalJSONKeepsNullForCellWrites(t *testing.T) {
	value, err := optionalJSON(OpCellWrite, nil)
	if err != nil {
		t.Fatalf("optionalJSON: %v", err)
	}
	if value != "null" {
		t.Fatalf("cleared value = %v, want the JSON null document", value)
	}
	if value, err := optionalJSON(OpRecordDeleted, "x"); err != nil || value != nil {
		t.Fatalf("record-level event must store SQL NULL: %v %v", value, err)
	}
}
