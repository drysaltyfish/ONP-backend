package views

import (
	"context"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
)

// Hooks returns the data-model seams this slice fills. The composition root
// installs them with data.Service.SetHooks, so the default view and the field
// order rewrite run inside the transaction of the schema change: a view that
// cannot be created rolls the table creation back.
func (s *Service) Hooks() data.Hooks {
	return data.Hooks{
		TableCreated:    s.onTableCreated,
		FieldsReordered: s.onFieldsReordered,
	}
}

// onTableCreated creates the default grid view of a new table. It covers the
// tables created explicitly and the default table every application is created
// with, because both go through the same transaction entry point. The implicit
// view is part of the table creation and is therefore covered by the
// table.create audit row instead of a view.create row of its own.
func (s *Service) onTableCreated(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
	now := s.now()
	view := View{
		ID: s.ids.New(), TenantID: table.TenantID, TableID: table.ID,
		Name: DefaultViewName, Type: TypeGrid, Visibility: VisibilityPublic,
		CreatedBy: actorID(ctx), Config: defaultConfig(fields, s.registry),
		Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	if _, err := db.One("view", view, insertView(ctx, tx, view)); err != nil {
		return err
	}
	return nil
}

// onFieldsReordered rewrites the field list of every view of the table to the
// new table order. The visibility and the column width of each field are kept;
// a field the view never listed is appended as visible and an entry of a
// deleted field is dropped. The stored version is not bumped: the rewrite is a
// consequence of the schema change, not a user edit, so an in-flight client
// keeps its optimistic lock.
func (s *Service) onFieldsReordered(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
	tenantID := table.TenantID
	if tenantID == "" {
		tenantID = reqctx.TenantID(ctx)
	}
	listed, listErr := viewsByTable(ctx, tx, tenantID, table.ID)
	views, err := db.One("view", listed, listErr)
	if err != nil {
		return err
	}
	now := s.now()
	for _, view := range views {
		view.Config = rewriteFieldOrder(fields, view.Config, s.registry)
		view.UpdatedAt = now
		if _, err := db.One("view", view, updateViewRow(ctx, tx, view)); err != nil {
			return err
		}
	}
	return nil
}
