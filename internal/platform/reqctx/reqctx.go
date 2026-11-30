package reqctx

import "context"

type key int

const (
	requestIDKey key = iota
	tenantIDKey
	userIDKey
	scopesKey
	authEpochKey
	idempotencyKey
)

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

func RequestID(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey).(string)
	return v
}

func WithTenantID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tenantIDKey, id)
}

func TenantID(ctx context.Context) string {
	v, _ := ctx.Value(tenantIDKey).(string)
	return v
}

func WithUserID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, userIDKey, id)
}

func UserID(ctx context.Context) string {
	v, _ := ctx.Value(userIDKey).(string)
	return v
}

func WithScopes(ctx context.Context, scopes []string) context.Context {
	return context.WithValue(ctx, scopesKey, scopes)
}

func Scopes(ctx context.Context) []string {
	v, _ := ctx.Value(scopesKey).([]string)
	return v
}

func HasScope(ctx context.Context, scope string) bool {
	for _, s := range Scopes(ctx) {
		if s == scope {
			return true
		}
	}
	return false
}

func WithAuthEpoch(ctx context.Context, epoch int64) context.Context {
	return context.WithValue(ctx, authEpochKey, epoch)
}

func AuthEpoch(ctx context.Context) int64 {
	v, _ := ctx.Value(authEpochKey).(int64)
	return v
}

type IdempotencyState struct {
	TenantID    string
	Key         string
	Fingerprint string
	Completed   bool
}

func WithIdempotencyState(ctx context.Context, s *IdempotencyState) context.Context {
	return context.WithValue(ctx, idempotencyKey, s)
}

func Idem(ctx context.Context) *IdempotencyState {
	v, _ := ctx.Value(idempotencyKey).(*IdempotencyState)
	return v
}
