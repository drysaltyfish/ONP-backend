package views

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// This file owns the SQL of the sharing surface: the subject whitelist of a
// restricted view and the hashed share tokens. The service logic lives in
// sharing.go so the view configuration file stays untouched by ticket 10.

// viewSubject is one stored whitelist entry with the view it belongs to.
type viewSubject struct {
	ViewID string
	Type   SubjectType
	ID     string
}

func scanViewSubject(row rowScanner) (viewSubject, error) {
	var subject viewSubject
	if err := row.Scan(&subject.ViewID, &subject.Type, &subject.ID); err != nil {
		return viewSubject{}, err
	}
	return subject, nil
}

// subjectsByView lists the whitelist of one view inside a tenant.
func subjectsByView(ctx context.Context, q db.Querier, tenantID, viewID string) ([]Subject, error) {
	rows, err := q.Query(ctx, "SELECT vs.view_id, vs.subject_type, vs.subject_id FROM view_subjects vs "+
		"JOIN views v ON v.id = vs.view_id AND v.tenant_id = $1 "+
		"WHERE vs.view_id = $2 ORDER BY vs.subject_type, vs.subject_id", tenantID, viewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored, err := db.Collect(rows, func(row pgx.Rows) (viewSubject, error) {
		return scanViewSubject(row)
	})
	if err != nil {
		return nil, err
	}
	out := make([]Subject, 0, len(stored))
	for _, entry := range stored {
		out = append(out, Subject{Type: entry.Type, ID: entry.ID})
	}
	return out, nil
}

// subjectsByViews lists the whitelist of several views in one round trip, so
// a view list does not issue one query per restricted view.
func subjectsByViews(ctx context.Context, q db.Querier, tenantID string, viewIDs []string) (map[string][]Subject, error) {
	out := make(map[string][]Subject, len(viewIDs))
	if len(viewIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, "SELECT vs.view_id, vs.subject_type, vs.subject_id FROM view_subjects vs "+
		"JOIN views v ON v.id = vs.view_id AND v.tenant_id = $1 "+
		"WHERE vs.view_id = ANY($2::text[]) ORDER BY vs.view_id, vs.subject_type, vs.subject_id",
		tenantID, viewIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored, err := db.Collect(rows, func(row pgx.Rows) (viewSubject, error) {
		return scanViewSubject(row)
	})
	if err != nil {
		return nil, err
	}
	for _, entry := range stored {
		out[entry.ViewID] = append(out[entry.ViewID], Subject{Type: entry.Type, ID: entry.ID})
	}
	return out, nil
}

// replaceViewSubjects swaps the whole whitelist of one view.
func replaceViewSubjects(ctx context.Context, q db.Querier, viewID string, subjects []Subject, now time.Time) error {
	if _, err := q.Exec(ctx, "DELETE FROM view_subjects WHERE view_id=$1", viewID); err != nil {
		return err
	}
	for _, subject := range subjects {
		if _, err := q.Exec(ctx, "INSERT INTO view_subjects (view_id, subject_type, subject_id, created_at) "+
			"VALUES ($1,$2,$3,$4)", viewID, string(subject.Type), subject.ID, now); err != nil {
			return err
		}
	}
	return nil
}

// updateViewVisibility stores the visibility of one view. The configuration
// version is not bumped: sharing is not a configuration edit, so an in-flight
// configuration patch keeps its optimistic lock.
func updateViewVisibility(ctx context.Context, q db.Querier, tenantID, viewID string, visibility Visibility, now time.Time) error {
	_, err := q.Exec(ctx, "UPDATE views SET visibility=$1, updated_at=$2 "+
		"WHERE id=$3 AND tenant_id=$4 AND deleted_at IS NULL", string(visibility), now, viewID, tenantID)
	return err
}

// subjectExists reports whether a whitelist principal belongs to the tenant.
func subjectExists(ctx context.Context, q db.Querier, tenantID string, subjectType SubjectType, id string) (bool, error) {
	var exists bool
	var err error
	switch subjectType {
	case SubjectUser:
		err = q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND tenant_id=$2)", id, tenantID).Scan(&exists)
	case SubjectGroup:
		err = q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM groups WHERE id=$1 AND tenant_id=$2)", id, tenantID).Scan(&exists)
	default:
		return false, nil
	}
	return exists, err
}

// shareTokenRow is one stored share token. The plaintext secret is never part
// of the row: only its SHA-256 hash is stored.
type shareTokenRow struct {
	ID        string
	TenantID  string
	ViewID    string
	CreatedBy *string
	ExpiresAt *time.Time
	RevokedAt *time.Time
	CreatedAt time.Time
}

const shareTokenColumns = "id, tenant_id, view_id, created_by, expires_at, revoked_at, created_at"

func scanShareToken(row rowScanner) (shareTokenRow, error) {
	var token shareTokenRow
	if err := row.Scan(&token.ID, &token.TenantID, &token.ViewID, &token.CreatedBy,
		&token.ExpiresAt, &token.RevokedAt, &token.CreatedAt); err != nil {
		return shareTokenRow{}, err
	}
	return token, nil
}

func insertShareToken(ctx context.Context, q db.Querier, token shareTokenRow, hash string) error {
	_, err := q.Exec(ctx, "INSERT INTO view_share_tokens ("+shareTokenColumns+", token_hash) "+
		"VALUES ($1,$2,$3,$4,$5,$6,$7,$8)",
		token.ID, token.TenantID, token.ViewID, token.CreatedBy, token.ExpiresAt,
		token.RevokedAt, token.CreatedAt, hash)
	return err
}

// shareTokenByHash loads one token by the hash of its secret. Revoked and
// expired rows are returned as they are: the caller decides the answer and
// must not distinguish them from an unknown secret.
func shareTokenByHash(ctx context.Context, q db.Querier, hash string) (shareTokenRow, error) {
	return scanShareToken(q.QueryRow(ctx, "SELECT "+shareTokenColumns+
		" FROM view_share_tokens WHERE token_hash=$1", hash))
}

// shareTokenByID loads one token of a view inside a tenant.
func shareTokenByID(ctx context.Context, q db.Querier, tenantID, viewID, tokenID string) (shareTokenRow, error) {
	return scanShareToken(q.QueryRow(ctx, "SELECT "+shareTokenColumns+
		" FROM view_share_tokens WHERE id=$1 AND view_id=$2 AND tenant_id=$3", tokenID, viewID, tenantID))
}

// revokeShareToken stamps revoked_at on an active token and reports whether a
// row changed.
func revokeShareToken(ctx context.Context, q db.Querier, tenantID, viewID, tokenID string, now time.Time) (bool, error) {
	tag, err := q.Exec(ctx, "UPDATE view_share_tokens SET revoked_at=$4 "+
		"WHERE id=$1 AND view_id=$2 AND tenant_id=$3 AND revoked_at IS NULL",
		tokenID, viewID, tenantID, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
