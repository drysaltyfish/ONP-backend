package query

import (
	"context"
	"errors"
	"sort"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
)

const (
	protocolMax  = pagination.ProtocolMax
	defaultLimit = pagination.DefaultSize
)

// pageScope reads one page inside one resolved read scope. q is the pool for a
// regular request and the caller's transaction for the snapshot entry.
func (s *Service) pageScope(ctx context.Context, q db.Querier, scope records.ReadScope, req Request) (Page, error) {
	cat := s.catalog(scope)
	if err := s.resolveLookups(ctx, cat, req.Filter, scope.Desc.RowPredicate); err != nil {
		return Page{}, err
	}
	selection, err := s.selection(cat, req.Fields)
	if err != nil {
		return Page{}, err
	}
	mask := maskSet(cat, req.Mask)
	limit, offset, err := s.pageParams(scope.Sub.TenantID, req)
	if err != nil {
		return Page{}, err
	}
	built, err := cat.build(s.secret, scope.Table.ID, scope.Table.TenantID, req, scope.Desc.RowPredicate, limit, offset)
	if errors.Is(err, errPredicateUnevaluable) {
		// A predicate this compiler cannot evaluate is treated as "no row is in
		// scope", never as "every row is": the same position the write path
		// takes (ticket 07). The request still answers 200 with an empty page.
		s.log.WarnContext(ctx, "row predicate could not be compiled; no rows are returned",
			"table_id", scope.Table.ID, "error", err)
		return emptyPage(req.Cursor == ""), nil
	}
	if err != nil {
		return Page{}, err
	}
	if len(built.degraded) > 0 {
		s.log.WarnContext(ctx, "record query sorts an unindexed field",
			"table_id", scope.Table.ID, "fields", built.degraded)
	}
	page, err := s.run(ctx, q, built, cat, selection, mask,
		records.NewWritability(s.registry, scope.Fields, scope.Desc))
	if err != nil {
		return Page{}, err
	}
	if err := s.decorate(ctx, scope.Table, scope.Fields, page.Items); err != nil {
		return Page{}, err
	}
	return page, nil
}

// GetRecord reads one record with an optional explicit field selection. A field
// ID that is malformed is a 422; a field that does not exist or that the caller
// may not read is the same 403, so the error cannot probe for existence.
func (s *Service) GetRecord(ctx context.Context, tableID, recordID string, fields []string) (records.Record, error) {
	scope, err := s.records.ReadScope(ctx, tableID)
	if err != nil {
		return records.Record{}, err
	}
	cat := s.catalog(scope)
	selection, err := s.selection(cat, fields)
	if err != nil {
		return records.Record{}, err
	}
	record, err := s.records.GetRecordInScope(ctx, scope, recordID)
	if err != nil {
		return records.Record{}, err
	}
	items := []records.Record{narrow(cat, record, selection, nil)}
	if err := s.decorate(ctx, scope.Table, scope.Fields, items); err != nil {
		return records.Record{}, err
	}
	return items[0], nil
}

// selection validates the strict field selection of a request. nil means "every
// readable field".
func (s *Service) selection(cat *catalog, fields []string) (map[string]struct{}, error) {
	if fields == nil {
		return nil, nil
	}
	selected := make(map[string]struct{}, len(fields))
	forbidden := make([]string, 0, 1)
	for _, fieldID := range fields {
		if !validFieldID(fieldID) {
			return nil, errInvalidFieldID(fieldID)
		}
		if _, known := cat.byID[fieldID]; !known || !cat.isReadable(fieldID) {
			forbidden = append(forbidden, fieldID)
			continue
		}
		selected[fieldID] = struct{}{}
	}
	if len(forbidden) > 0 {
		// No partial result: the whole request is refused.
		sort.Strings(forbidden)
		return nil, policy.FieldForbidden(forbidden)
	}
	if len(selected) == 0 {
		return nil, nil
	}
	return selected, nil
}

// maskSet intersects a caller supplied view mask with the table fields. It never
// widens the readable set and never fails: a view pointing at a deleted field
// simply keeps nothing for it (ticket 09 reports the degradation).
func maskSet(cat *catalog, mask []string) map[string]struct{} {
	if mask == nil {
		return nil
	}
	out := make(map[string]struct{}, len(mask))
	for _, fieldID := range mask {
		if _, known := cat.byID[fieldID]; known {
			out[fieldID] = struct{}{}
		}
	}
	return out
}

// pageParams validates the page size and the pagination mode.
func (s *Service) pageParams(tenantID string, req Request) (int, *int, error) {
	if req.Offset != nil && req.Cursor != "" {
		return 0, nil, errs.Invalid("offset and cursor are mutually exclusive")
	}
	effective := s.pageLimit(tenantID)
	limit := req.Limit
	if limit == 0 {
		// The request carried no limit, so this is the server default rather
		// than a requested value: it converges to the tenant cap instead of
		// being judged against it (ticket 12). Only an explicit limit can
		// exceed the cap.
		limit = defaultLimit
		if limit > effective {
			limit = effective
		}
	}
	if limit < 1 {
		return 0, nil, errs.Fields("limit must be a positive integer",
			[]map[string]any{errs.FieldError("limit", "must be a positive integer")})
	}
	if limit > effective {
		return 0, nil, pagination.PageSizeExceeded(limit, effective)
	}
	if req.Offset != nil && *req.Offset < 0 {
		return 0, nil, errs.Fields("offset must be a non-negative integer",
			[]map[string]any{errs.FieldError("offset", "must be a non-negative integer")})
	}
	return limit, req.Offset, nil
}

// emptyPage is the answer of an unevaluable row predicate: an empty page that
// still reports mode-consistent metadata.
func emptyPage(offsetMode bool) Page {
	page := Page{Items: []records.Record{}}
	if offsetMode {
		zero := 0
		page.Total = &zero
	}
	return page
}

// narrow applies an explicit field selection and a view mask to a record that
// is already permission trimmed, and adds the key of every field computed on
// read (a lookup) so the result decorator can fill it.
func narrow(cat *catalog, record records.Record, selection, mask map[string]struct{}) records.Record {
	out := record
	out.Data = make(map[string]any, len(record.Data)+len(cat.list))
	for fieldID, value := range record.Data {
		if selection != nil {
			if _, ok := selection[fieldID]; !ok {
				continue
			}
		}
		if mask != nil {
			if _, ok := mask[fieldID]; !ok {
				continue
			}
		}
		out.Data[fieldID] = value
	}
	for _, field := range cat.list {
		if !computedOnRead(field) || !cat.isReadable(field.ID) {
			continue
		}
		if _, present := out.Data[field.ID]; present {
			continue
		}
		if selection != nil {
			if _, ok := selection[field.ID]; !ok {
				continue
			}
		}
		if mask != nil {
			if _, ok := mask[field.ID]; !ok {
				continue
			}
		}
		out.Data[field.ID] = nil
	}
	return out
}

// computedOnRead reports whether a field type is derived at read time instead of
// being stored in the row. The projection still emits its key so the result
// decorator keeps one rule: it only rewrites values already present.
func computedOnRead(field data.Field) bool {
	return field.Type == fieldtype.Lookup
}

// project trims one raw record to the readable fields (and the optional view
// mask) and lists the fields it withheld, in field ID order.
func project(cat *catalog, record records.Record, selection, mask map[string]struct{}) records.Record {
	out := record
	out.Data = make(map[string]any, len(record.Data))
	omitted := make([]string, 0, 2)
	for _, field := range cat.list {
		value, present := record.Data[field.ID]
		if !cat.isReadable(field.ID) {
			if present {
				omitted = append(omitted, field.ID)
			}
			continue
		}
		if !present && !computedOnRead(field) {
			continue
		}
		if selection != nil {
			if _, ok := selection[field.ID]; !ok {
				continue
			}
		}
		if mask != nil {
			if _, ok := mask[field.ID]; !ok {
				continue
			}
		}
		// A field computed on read has no stored cell: the key is emitted as
		// null so the result decorator can fill it, exactly like a stored null.
		out.Data[field.ID] = value
	}
	sort.Strings(omitted)
	out.FieldsOmitted = omitted
	return out
}

func errInvalidFieldID(fieldID string) *errs.Error {
	e := errs.Invalid("field must be a field id")
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("fields", "invalid field id: "+fieldID)}}
	return e
}
