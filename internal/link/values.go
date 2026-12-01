package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// ValueValidator is the write-time target check of the link type. A link value
// may only name a record that exists, is not deleted and is inside the caller's
// read scope of the target table; every other outcome answers the same 422 so a
// caller cannot probe which records or tables exist.
//
// Prepare resolves the read scopes before the write transaction opens (the
// record service documents why a write transaction must not query the pool);
// Validate then reads the target rows through the transaction handle.
type ValueValidator struct {
	registry *fieldtype.Registry
	targets  TargetResolver
}

// NewValueValidator builds the write-time validator.
func NewValueValidator(d Deps) *ValueValidator {
	return &ValueValidator{registry: d.registryOf(), targets: d.Targets}
}

// Prepare resolves everything the check needs outside the transaction. A table
// without link fields needs no check at all, so unrelated writes pay nothing.
func (v *ValueValidator) Prepare(ctx context.Context, table data.Table, fields []data.Field) (records.FieldValueCheck, error) {
	links := linkFields(fields)
	if len(links) == 0 {
		return nil, nil
	}
	check := &valueCheck{
		validator: v,
		tenantID:  table.TenantID,
		appID:     table.AppID,
		links:     make(map[string]linkField, len(links)),
		scopes:    make(map[string]*records.ReadScope, len(links)),
		active:    make(map[string]bool, len(links)),
		resolved:  make(map[string]struct{}, len(links)),
	}
	for _, item := range links {
		check.links[item.field.ID] = item
	}
	for _, item := range links {
		if _, done := check.resolved[item.target]; done {
			continue
		}
		check.resolved[item.target] = struct{}{}
		if v.targets == nil {
			continue
		}
		scope, err := v.targets.ReadScope(ctx, item.target)
		if err != nil {
			// A denied or missing target table only means "not visible": the
			// value is then rejected like an invisible record. Any other error is
			// a real failure and must not be turned into a validation verdict.
			if typed, ok := errs.As(err); ok && (typed.Status == http.StatusForbidden || typed.Status == http.StatusNotFound) {
				continue
			}
			return nil, err
		}
		check.scopes[item.target] = &scope
	}
	return check, nil
}

// valueCheck is the prepared target check of one write transaction.
type valueCheck struct {
	validator *ValueValidator
	tenantID  string
	appID     string
	links     map[string]linkField
	// scopes holds the resolved read scope of each target table the caller may
	// read; a missing entry means the caller cannot read that table at all.
	scopes   map[string]*records.ReadScope
	resolved map[string]struct{}
	// active caches the "target table is alive" answer of this transaction.
	active map[string]bool
}

// targetGroup collects the ids one write submits for one target table.
type targetGroup struct {
	ids []string
	// fieldOf maps an id to the first link field that submitted it, so a
	// rejection names a field the client can act on.
	fieldOf map[string]string
}

// Validate checks every submitted link value of one record write. The source
// tenant and table are already captured by Prepare: a link value only depends on
// its target table.
func (c *valueCheck) Validate(ctx context.Context, q db.Querier, _, _ string, values map[string]any) error {
	if len(c.links) == 0 || len(values) == 0 {
		return nil
	}
	fieldIDs := make([]string, 0, len(values))
	for fieldID := range values {
		if _, ok := c.links[fieldID]; ok {
			fieldIDs = append(fieldIDs, fieldID)
		}
	}
	sort.Strings(fieldIDs)
	groups := make(map[string]*targetGroup, len(fieldIDs))
	for _, fieldID := range fieldIDs {
		// An absent key or an explicit null clears the cell, so there is nothing
		// to validate. A duplex cell contributes every id of its set.
		ids := storedIDs(values[fieldID])
		if len(ids) == 0 {
			continue
		}
		target := c.links[fieldID].target
		group := groups[target]
		if group == nil {
			group = &targetGroup{fieldOf: map[string]string{}}
			groups[target] = group
		}
		for _, id := range ids {
			if _, seen := group.fieldOf[id]; !seen {
				group.fieldOf[id] = fieldID
			}
			group.ids = append(group.ids, id)
		}
	}
	targets := make([]string, 0, len(groups))
	for target := range groups {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	for _, target := range targets {
		if err := c.checkTarget(ctx, q, target, groups[target]); err != nil {
			return err
		}
	}
	return nil
}

// checkTarget verifies one target table: the table must be alive in this
// tenant and application, the caller must be able to read it, and every id must
// name a live record inside the caller's row scope.
func (c *valueCheck) checkTarget(ctx context.Context, q db.Querier, target string, group *targetGroup) error {
	if len(group.ids) == 0 {
		return nil
	}
	first := group.fieldOf[group.ids[0]]
	alive, err := c.alive(ctx, q, target)
	if err != nil {
		return err
	}
	if !alive {
		return errTargetInvalid(first)
	}
	scope := c.scopes[target]
	if scope == nil {
		return errTargetInvalid(first)
	}
	found, err := c.targetRows(ctx, q, target, group.ids)
	if err != nil {
		return err
	}
	for _, id := range group.ids {
		cellData, ok := found[id]
		if !ok {
			return errTargetInvalid(group.fieldOf[id])
		}
		if !records.MatchesPredicate(c.validator.registry, scope.Fields, cellData, scope.Desc.RowPredicate) {
			return errTargetInvalid(group.fieldOf[id])
		}
	}
	return nil
}

// storedCell is one target record as stored: its id and the raw JSON data.
type storedCell struct {
	id  string
	raw []byte
}

// scanStoredCell scans one row of the target-record query above.
func scanStoredCell(row pgx.Rows) (storedCell, error) {
	var cell storedCell
	err := row.Scan(&cell.id, &cell.raw)
	return cell, err
}

// alive reports whether the target table and its application are both active in
// the source tenant and application. The answer is cached per transaction.
func (c *valueCheck) alive(ctx context.Context, q db.Querier, target string) (bool, error) {
	if value, ok := c.active[target]; ok {
		return value, nil
	}
	var tableDeleted, appDeleted *time.Time
	err := q.QueryRow(ctx,
		"SELECT t.deleted_at, a.deleted_at FROM tables t JOIN apps a ON a.id = t.app_id "+
			"WHERE t.id=$1 AND t.tenant_id=$2 AND t.app_id=$3",
		target, c.tenantID, c.appID).Scan(&tableDeleted, &appDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		c.active[target] = false
		return false, nil
	}
	if _, err := db.One("table", tableDeleted, err); err != nil {
		return false, err
	}
	alive := tableDeleted == nil && appDeleted == nil
	c.active[target] = alive
	return alive, nil
}

// targetRows loads the live target records of one table in one query for the
// whole write. Rows are scoped by tenant, so a cross-tenant id never reaches
// another tenant's data.
func (c *valueCheck) targetRows(ctx context.Context, q db.Querier, target string, ids []string) (map[string]map[string]any, error) {
	rows, err := q.Query(ctx,
		"SELECT id, data FROM records WHERE table_id=$1 AND tenant_id=$2 AND deleted_at IS NULL AND id = ANY($3)",
		target, c.tenantID, ids)
	if _, err := db.One("record", storedCell{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	cells, err := db.Collect(rows, scanStoredCell)
	if _, err := db.One("record", cells, err); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]any, len(ids))
	for _, cell := range cells {
		var cellData map[string]any
		if err := json.Unmarshal(cell.raw, &cellData); err != nil {
			return nil, errs.Internal(err)
		}
		out[cell.id] = cellData
	}
	return out, nil
}

// errTargetInvalid is the single rejection of a link write. It never says
// whether the target is missing, deleted or merely invisible: the three are
// indistinguishable by design, so the error cannot be used to enumerate rows.
func errTargetInvalid(fieldID string) *errs.Error {
	e := errs.New("validation.link_target_invalid", http.StatusUnprocessableEntity,
		"the link target does not exist or is not accessible")
	e.Details = map[string]any{"field": fieldID}
	return e
}
