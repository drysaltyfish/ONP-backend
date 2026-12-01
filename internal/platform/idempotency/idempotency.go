package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Outcome int

const (
	Proceed Outcome = iota
	Replay
	Reused
	InProgress
)

type Record struct {
	TenantID    string
	Key         string
	Fingerprint string
	Status      int
	Body        []byte
}

type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, now: func() time.Time { return time.Now().UTC() }}
}

const lease = 30 * time.Second
const ttl = 24 * time.Hour

func (s *Store) Begin(ctx context.Context, tenantID, key, method, path, fingerprint string) (*Record, Outcome, error) {
	now := s.now()
	var (
		rec     *Record
		outcome Outcome
	)
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		for {
			tag, err := tx.Exec(ctx, `INSERT INTO idempotency_keys
				(tenant_id, key, method, path, request_hash, state, lease_until, expires_at)
				VALUES ($1,$2,$3,$4,$5,'pending',$6,$7)
				ON CONFLICT (tenant_id, key) DO NOTHING`,
				tenantID, key, method, path, fingerprint, now.Add(lease), now.Add(ttl))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 {
				rec, outcome = &Record{TenantID: tenantID, Key: key, Fingerprint: fingerprint}, Proceed
				return nil
			}
			var (
				state      string
				storedHash string
				status     int
				body       []byte
				leaseUntil *time.Time
				expiresAt  time.Time
			)
			err = tx.QueryRow(ctx, `SELECT state, request_hash, status_code, response_body, lease_until, expires_at
				FROM idempotency_keys WHERE tenant_id=$1 AND key=$2 FOR UPDATE`, tenantID, key).
				Scan(&state, &storedHash, &status, &body, &leaseUntil, &expiresAt)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errs.New("internal.error", http.StatusInternalServerError, "idempotency reservation lost")
				}
				return err
			}
			if now.After(expiresAt) {
				// The reservation expired: reclaim it and reserve the key again in
				// the same transaction. Deleting and reserving atomically cannot
				// leave the key absent between the two statements.
				if _, err := tx.Exec(ctx, "DELETE FROM idempotency_keys WHERE tenant_id=$1 AND key=$2", tenantID, key); err != nil {
					return err
				}
				continue
			}
			if storedHash != fingerprint {
				outcome = Reused
				return nil
			}
			if state == "completed" {
				rec, outcome = &Record{TenantID: tenantID, Key: key, Fingerprint: fingerprint, Status: status, Body: body}, Replay
				return nil
			}
			if leaseUntil != nil && now.Before(*leaseUntil) {
				outcome = InProgress
				return nil
			}
			if _, err := tx.Exec(ctx, "UPDATE idempotency_keys SET lease_until=$1, updated_at=now() WHERE tenant_id=$2 AND key=$3", now.Add(lease), tenantID, key); err != nil {
				return err
			}
			rec, outcome = &Record{TenantID: tenantID, Key: key, Fingerprint: fingerprint}, Proceed
			return nil
		}
	})
	if txErr != nil {
		return nil, 0, txErr
	}
	return rec, outcome, nil
}

// CompleteInTx writes the completed state in the caller's transaction.
func CompleteInTx(ctx context.Context, tx pgx.Tx, status int, body []byte) error {
	st := reqctx.Idem(ctx)
	if st == nil {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE idempotency_keys SET state='completed', status_code=$1,
		response_body=$2, lease_until=NULL, updated_at=now()
		WHERE tenant_id=$3 AND key=$4 AND state='pending'`, status, body, st.TenantID, st.Key)
	if err != nil {
		return err
	}
	// Only the request that still owns the pending row may claim its response
	// was remembered: a lease taken over by a concurrent request leaves zero
	// rows, and claiming completion there would replay that request's body.
	if tag.RowsAffected() == 1 {
		st.Completed = true
	}
	return nil
}

// CompleteJSONInTx stores the JSON snapshot of a creation response in the
// caller's transaction. It is the single implementation behind the services'
// idempotent creates: without idempotency state it is a no-op, and a payload
// that cannot be encoded is an internal error rather than a client mistake.
func CompleteJSONInTx(ctx context.Context, tx pgx.Tx, status int, payload any) error {
	if reqctx.Idem(ctx) == nil {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errs.Internal(err)
	}
	return CompleteInTx(ctx, tx, status, body)
}

// Complete writes the completed state outside a handler transaction.
func (s *Store) Complete(ctx context.Context, st *reqctx.IdempotencyState, status int, body []byte) error {
	tag, err := s.pool.Exec(ctx, `UPDATE idempotency_keys SET state='completed', status_code=$1,
		response_body=$2, lease_until=NULL, updated_at=now()
		WHERE tenant_id=$3 AND key=$4 AND state='pending'`, status, body, st.TenantID, st.Key)
	if err != nil {
		return err
	}
	// Same rule as CompleteInTx: no updated row, no completion claim.
	if tag.RowsAffected() == 1 {
		st.Completed = true
	}
	return nil
}

func (s *Store) Release(ctx context.Context, st *reqctx.IdempotencyState) {
	_, _ = s.pool.Exec(ctx, "DELETE FROM idempotency_keys WHERE tenant_id=$1 AND key=$2 AND state='pending'", st.TenantID, st.Key)
}

// requestFingerprint identifies the request an Idempotency-Key was first used
// for. A buffered body is hashed byte for byte, exactly as before; a body the
// policy does not buffer (a multipart upload) is identified by its declared
// length instead, so this layer never pulls an upload into memory.
func requestFingerprint(r *http.Request, policy httpx.BodyPolicy, body []byte) string {
	h := sha256.New()
	_, _ = io.WriteString(h, r.Method+"\n"+r.URL.Path+"\n")
	if policy.Bufferable() {
		_, _ = h.Write(body)
	} else {
		_, _ = io.WriteString(h, "unbuffered:"+strconv.FormatInt(r.ContentLength, 10))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type recorder struct {
	header http.Header
	status int
	buf    bytes.Buffer
	max    int
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}
func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.buf.Len() < r.max {
		remaining := r.max - r.buf.Len()
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = r.buf.Write(p)
	}
	return len(p), nil
}

// Middleware reserves an idempotency key, replays completed responses and
// completes successful writes. Handlers with their own transaction must call
// CompleteInTx before commit.
func Middleware(store *Store) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("Idempotency-Key")
			if key == "" || r.Method == http.MethodGet || r.Method == http.MethodHead || r.URL.Path == "/v1/collab" {
				next.ServeHTTP(w, r)
				return
			}
			if len(key) > 64 {
				errs.Write(w, r, errs.Invalid("Idempotency-Key must be at most 64 characters"))
				return
			}
			// The body is read through the route's own policy: this middleware
			// runs before the route chain, so reading r.Body directly would put
			// the bytes in memory before the cap applies, and a chunked body
			// would never meet one at all. An upload is not buffered: its
			// identity is its declared length.
			policy := httpx.PolicyFor(r)
			var body []byte
			if policy.Bufferable() && r.Body != nil {
				var readErr error
				body, readErr = httpx.ReadBody(r)
				if readErr != nil {
					errs.Write(w, r, readErr)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			fingerprint := requestFingerprint(r, policy, body)
			tenant := reqctx.TenantID(r.Context())
			rec, outcome, err := store.Begin(r.Context(), tenant, key, r.Method, r.URL.Path, fingerprint)
			if err != nil {
				errs.Write(w, r, err)
				return
			}
			switch outcome {
			case Reused:
				errs.Write(w, r, errs.Conflict("idempotency.key_reused", "Idempotency-Key was used with a different request"))
				return
			case InProgress:
				errs.Write(w, r, errs.Conflict("idempotency.in_progress", "request with this Idempotency-Key is in progress"))
				return
			case Replay:
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Idempotent-Replayed", "true")
				w.WriteHeader(rec.Status)
				_, _ = w.Write(rec.Body)
				return
			}
			st := &reqctx.IdempotencyState{TenantID: tenant, Key: key, Fingerprint: fingerprint}
			r = r.WithContext(reqctx.WithIdempotencyState(r.Context(), st))
			cw := &recorder{header: w.Header().Clone(), max: 1 << 20}
			next.ServeHTTP(cw, r)
			if st.Completed {
				copyHeader(w.Header(), cw.header)
				w.WriteHeader(cw.status)
				_, _ = w.Write(cw.buf.Bytes())
				return
			}
			if cw.status >= 400 || cw.status == 0 {
				store.Release(r.Context(), st)
				copyHeader(w.Header(), cw.header)
				w.WriteHeader(cw.status)
				_, _ = w.Write(cw.buf.Bytes())
				return
			}
			if err := store.Complete(r.Context(), st, cw.status, cw.buf.Bytes()); err != nil {
				errs.Write(w, r, err)
				return
			}
			copyHeader(w.Header(), cw.header)
			w.WriteHeader(cw.status)
			_, _ = w.Write(cw.buf.Bytes())
		})
	}
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Set(k, v)
		}
	}
}
