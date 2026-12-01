package link_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// linkFieldInput is the create body of a link field pointing at one table.
func linkFieldInput(name, targetTableID string) map[string]any {
	return map[string]any{
		"name": name, "type": string(fieldtype.Link),
		"property": map[string]any{link.PropertyTargetTableID: targetTableID},
	}
}

// attributeOf returns details.fields[0].field of a validation error.
func attributeOf(t *testing.T, res apiResponse) string {
	t.Helper()
	fields := res.fields()
	if len(fields) == 0 {
		t.Fatalf("no details.fields in %s", res.raw)
	}
	entry, _ := fields[0].(map[string]any)
	name, _ := entry["field"].(string)
	return name
}

func TestCreateLinkFieldRequiresAValidTargetTable(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, tableID := h.newApp(tenant, admin, "sales")
	otherAppID, otherTableID := h.newApp(tenant, admin, "hr")
	otherTnt := h.tenant()
	otherTenant, otherAdmin := otherTnt.TenantID, otherTnt.UserID
	_, otherTenantTableID := h.newApp(otherTenant, otherAdmin, "sales")

	deletedTableID := h.createTable(tenant, admin, appID, "archive")
	if res := h.delete("/v1/tables/"+deletedTableID, tenant, admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}
	deletedAppTableID := h.createTable(tenant, admin, otherAppID, "temp")
	if res := h.delete("/v1/apps/"+otherAppID, tenant, admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target app: %d %s", res.status, res.raw)
	}
	// A table of the same application is the accepted target.
	sameAppTargetID := h.createTable(tenant, admin, appID, "customers")

	cases := map[string]map[string]any{
		"missing property": {"name": "ref", "type": string(fieldtype.Link)},
		"cross app":        linkFieldInput("ref", otherTableID),
		"cross tenant":     linkFieldInput("ref", otherTenantTableID),
		"deleted table":    linkFieldInput("ref", deletedTableID),
		"deleted app":      linkFieldInput("ref", deletedAppTableID),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			res := h.post("/v1/tables/"+tableID+"/fields", body, tenant, admin)
			if res.status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", res.status, res.raw)
			}
			if got := attributeOf(t, res); got != "property."+link.PropertyTargetTableID {
				t.Fatalf("attribute = %q, want property.target_table_id: %s", got, res.raw)
			}
		})
	}

	res := h.post("/v1/tables/"+tableID+"/fields", linkFieldInput("owner", sameAppTargetID), tenant, admin)
	if res.status != http.StatusCreated {
		t.Fatalf("same app target: %d %s", res.status, res.raw)
	}
}

func TestCreateLinkFieldAcceptsASameAppTarget(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, tableID := h.newApp(tenant, admin, "sales")
	targetTableID := h.createTable(tenant, admin, appID, "customers")

	res := h.post("/v1/tables/"+tableID+"/fields", linkFieldInput("customer", targetTableID), tenant, admin)
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d: %s", res.status, res.raw)
	}
	if got := res.body["type"]; got != string(fieldtype.Link) {
		t.Fatalf("type = %v, want link", got)
	}
	property, _ := res.body["property"].(map[string]any)
	if property[link.PropertyTargetTableID] != targetTableID {
		t.Fatalf("property = %v, want target_table_id %q", property, targetTableID)
	}

	// The declaration must not allow the primary or unique flags.
	fieldID, _ := res.body["id"].(string)
	for _, patch := range []map[string]any{{"unique": true}} {
		res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, patch, tenant, admin)
		if res.status != http.StatusUnprocessableEntity {
			t.Fatalf("unique patch status = %d, want 422: %s", res.status, res.raw)
		}
	}
}

func TestLinkFieldIsOutsideTheTypeConversionWhitelist(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, tableID := h.newApp(tenant, admin, "sales")
	targetTableID := h.createTable(tenant, admin, appID, "customers")

	text := h.addField(tenant, admin, tableID, data.FieldInput{Name: "note", Type: fieldtype.Text})
	res := h.patch("/v1/tables/"+tableID+"/fields/"+text.ID, map[string]any{
		"type":     string(fieldtype.Link),
		"property": map[string]any{link.PropertyTargetTableID: targetTableID},
	}, tenant, admin)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("text to link = %d %s, want 409 field.type_mismatch", res.status, res.raw)
	}

	ref := h.addLinkField(tenant, admin, tableID, "customer", targetTableID)
	res = h.patch("/v1/tables/"+tableID+"/fields/"+ref.ID, map[string]any{"type": string(fieldtype.Text)}, tenant, admin)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("link to text = %d %s, want 409 field.type_mismatch", res.status, res.raw)
	}
}

func TestLinkFieldSurvivesItsTargetTableDeletion(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, tableID := h.newApp(tenant, admin, "sales")
	targetTableID := h.createTable(tenant, admin, appID, "customers")
	ref := h.addLinkField(tenant, admin, tableID, "customer", targetTableID)

	if res := h.delete("/v1/tables/"+targetTableID, tenant, admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}
	// Renaming the dangling field must still work: only a definition change is
	// validated against the target table.
	res := h.patch("/v1/tables/"+tableID+"/fields/"+ref.ID, map[string]any{"name": "customer_ref"}, tenant, admin)
	if res.status != http.StatusOK {
		t.Fatalf("rename a dangling link field: %d %s", res.status, res.raw)
	}
	property, _ := res.body["property"].(map[string]any)
	if property[link.PropertyTargetTableID] != targetTableID {
		t.Fatalf("property lost the target: %v", property)
	}

	// Pointing the field at a table that does not exist is refused.
	res = h.patch("/v1/tables/"+tableID+"/fields/"+ref.ID, map[string]any{
		"property": map[string]any{link.PropertyTargetTableID: testIDs.New()},
	}, tenant, admin)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("retarget to a missing table = %d %s, want 422", res.status, res.raw)
	}
	if got := attributeOf(t, res); got != "property."+link.PropertyTargetTableID {
		t.Fatalf("attribute = %q", got)
	}
}
