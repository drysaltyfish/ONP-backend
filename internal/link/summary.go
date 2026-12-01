package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Summary is the read shape of one link cell: the stored target id, the target
// record's primary value trimmed to the caller's permissions, and whether the
// target is gone (deleted record, deleted record table or deleted table).
type Summary struct {
	ID       string  `json:"id"`
	Label    *string `json:"label"`
	Dangling bool    `json:"dangling"`
}

// StoredForm returns the stored form of one read-derived cell, or the value
// itself when it is not one.
//
// Decorate derives the read shape of a relation or lookup cell in one direction
// only: stored ids become summaries with a label and a dangling flag, so the API
// can show a reference instead of an id. A consumer that needs the stored form
// again - the file writers do, because a file states data and not the caller's
// view of it - asks this function instead of knowing the read shapes. It is the
// declared inverse of the projection, which is what keeps the two from drifting
// apart: a summary carries its target id, a lookup value the target field value.
func StoredForm(value any) any {
	switch typed := value.(type) {
	case Summary:
		return typed.ID
	case []Summary:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = item.ID
		}
		return out
	case LookupValue:
		return typed.Value
	case []LookupValue:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = item.Value
		}
		return out
	default:
		return value
	}
}

// Decorator expands stored link ids into summaries after a page or a single
// record was projected. It reads the target tables in groups, so one page of
// many references costs a constant number of statements per target table
// instead of one per record.
//
// Only fields present in a record's data are expanded, which is what makes a
// hidden relation field free: field permissions and the view mask have already
// removed it by the time the decorator runs.
type Decorator struct {
	registry *fieldtype.Registry
	targets  TargetResolver
	q        db.Querier
}

// NewDecorator builds the read summary decorator.
func NewDecorator(d Deps) *Decorator {
	return &Decorator{registry: d.registryOf(), targets: d.Targets, q: d.Querier}
}

// targetState is what one target table contributes to one page: the per-id
// summary the link cells expand into, the raw rows a lookup cell reads, and the
// read scope both are trimmed by. The link and the lookup expansion share one
// load, which is what keeps a page of lookups at the same statement count as a
// page of links.
type targetState struct {
	summaries map[string]Summary
	rows      map[string]map[string]any
	scope     *records.ReadScope
	alive     bool
}

// Decorate rewrites every present link cell of items in place and fills the
// lookup cells the projection emitted. fields are the active fields of the
// table the records belong to.
func (d *Decorator) Decorate(ctx context.Context, table data.Table, fields []data.Field, items []records.Record) error {
	if d.q == nil || len(items) == 0 {
		return nil
	}
	links := linkFields(fields)
	if len(links) == 0 {
		// Without a relation field there is nothing to resolve, and a lookup
		// that lost its relation field keeps the null the projection emitted.
		return nil
	}
	lookupsByLink := lookupFieldsByLink(fields)
	// ids is grouped by target table so every target is read once. present
	// records which (record index, field) pairs carry the id.
	ids := map[string]map[string]struct{}{}
	for _, item := range items {
		for _, field := range links {
			for _, id := range storedIDs(item.Data[field.field.ID]) {
				byTarget := ids[field.target]
				if byTarget == nil {
					byTarget = map[string]struct{}{}
					ids[field.target] = byTarget
				}
				byTarget[id] = struct{}{}
			}
		}
	}
	targets := make([]string, 0, len(ids))
	for target := range ids {
		targets = append(targets, target)
	}
	sort.Strings(targets)

	states := make(map[string]*targetState, len(targets))
	for _, target := range targets {
		state, err := d.state(ctx, table, target, ids[target])
		if err != nil {
			return err
		}
		states[target] = state
	}

	for index := range items {
		for _, field := range links {
			value, present := items[index].Data[field.field.ID]
			if !present {
				continue
			}
			ids := storedIDs(value)
			// A lookup cell is filled from the same ids, before the relation
			// cell is replaced by its summary.
			for _, lookup := range lookupsByLink[field.field.ID] {
				if _, visible := items[index].Data[lookup.ID]; !visible {
					continue
				}
				_, targetFieldID, ok := LookupSource(lookup)
				if !ok {
					continue
				}
				items[index].Data[lookup.ID] = d.expandLookup(field, targetFieldID, ids, states[field.target])
			}
			if len(ids) == 0 {
				continue
			}
			if field.field.Type == fieldtype.DuplexLink {
				// A duplex cell is a set: every member is summarised on its own,
				// in the stored order.
				expanded := make([]Summary, 0, len(ids))
				for _, id := range ids {
					expanded = append(expanded, summaryOf(states[field.target], id))
				}
				items[index].Data[field.field.ID] = expanded
				continue
			}
			items[index].Data[field.field.ID] = summaryOf(states[field.target], ids[0])
		}
	}
	return nil
}

// summaryOf resolves one target id, reporting an unknown target table as
// dangling instead of as a resolved value.
func summaryOf(state *targetState, id string) Summary {
	if state == nil {
		return Summary{ID: id, Dangling: true}
	}
	summary, ok := state.summaries[id]
	if !ok {
		return Summary{ID: id, Dangling: true}
	}
	return summary
}

// state resolves one target table for a whole page. It issues one query for the
// target table and (only when the caller may read it) one for the rows.
func (d *Decorator) state(ctx context.Context, source data.Table, target string, ids map[string]struct{}) (*targetState, error) {
	out := &targetState{summaries: make(map[string]Summary, len(ids))}
	alive, err := d.alive(ctx, source, target)
	if err != nil {
		return nil, err
	}
	out.alive = alive
	if !alive {
		for id := range ids {
			out.summaries[id] = Summary{ID: id, Dangling: true}
		}
		return out, nil
	}
	// A target table the caller cannot read yields no label and is not probed
	// for existence: the summary only reports what the caller may observe.
	scope, err := d.targetScope(ctx, target)
	if err != nil {
		return nil, err
	}
	if scope == nil {
		for id := range ids {
			out.summaries[id] = Summary{ID: id}
		}
		return out, nil
	}
	out.scope = scope
	primary, primaryReadable := primaryField(scope.Fields, scope.Desc.ReadableFields)
	rows, err := d.rows(ctx, source.TenantID, target, sortedIDs(ids))
	if err != nil {
		return nil, err
	}
	out.rows = rows
	for id := range ids {
		cellData, found := rows[id]
		if !found {
			// The record is deleted or was hard-cleaned: the reference stays and
			// is marked dangling instead of being rewritten.
			out.summaries[id] = Summary{ID: id, Dangling: true}
			continue
		}
		summary := Summary{ID: id}
		if primaryReadable && records.MatchesPredicate(d.registry, scope.Fields, cellData, scope.Desc.RowPredicate) {
			if label, ok := labelText(cellData[primary.ID]); ok {
				summary.Label = &label
			}
		}
		out.summaries[id] = summary
	}
	return out, nil
}

// targetScope resolves the caller's read scope of a target table. A nil scope
// means "no read access": the label stays null and the target rows are not read.
func (d *Decorator) targetScope(ctx context.Context, target string) (*records.ReadScope, error) {
	if d.targets == nil {
		return nil, nil
	}
	scope, err := d.targets.ReadScope(ctx, target)
	if err != nil {
		if typed, ok := errs.As(err); ok && (typed.Status == http.StatusForbidden || typed.Status == http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &scope, nil
}

// alive reports whether the target table and its application are active. A
// deleted table (or a deleted application) makes every reference dangling.
func (d *Decorator) alive(ctx context.Context, source data.Table, target string) (bool, error) {
	var tableDeleted, appDeleted *time.Time
	err := d.q.QueryRow(ctx,
		"SELECT t.deleted_at, a.deleted_at FROM tables t JOIN apps a ON a.id = t.app_id "+
			"WHERE t.id=$1 AND t.tenant_id=$2",
		target, source.TenantID).Scan(&tableDeleted, &appDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if _, err := db.One("table", tableDeleted, err); err != nil {
		return false, err
	}
	return tableDeleted == nil && appDeleted == nil, nil
}

// rows loads the live target records of one table in one statement.
func (d *Decorator) rows(ctx context.Context, tenantID, target string, ids []string) (map[string]map[string]any, error) {
	rows, err := d.q.Query(ctx,
		"SELECT id, data FROM records WHERE table_id=$1 AND tenant_id=$2 AND deleted_at IS NULL AND id = ANY($3)",
		target, tenantID, ids)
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

// primaryField returns the index column of the target table and whether the
// caller may read it. An unreadable primary field hides the label, not the
// reference.
func primaryField(fields []data.Field, readable []string) (data.Field, bool) {
	allowed := make(map[string]struct{}, len(readable))
	for _, fieldID := range readable {
		allowed[fieldID] = struct{}{}
	}
	for _, field := range fields {
		if !field.IsPrimary {
			continue
		}
		_, ok := allowed[field.ID]
		return field, ok
	}
	return data.Field{}, false
}

// labelText renders the stored primary value as the summary label. Numbers are
// stored as JSON strings, so the common case is a plain string.
func labelText(value any) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", false
	case string:
		return typed, true
	case bool:
		return fmt.Sprint(typed), true
	case json.Number:
		return typed.String(), true
	case float64:
		return fmt.Sprint(typed), true
	default:
		return fmt.Sprint(typed), true
	}
}

// sortedIDs lists the ids of a group in a stable order.
func sortedIDs(ids map[string]struct{}) []string {
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
