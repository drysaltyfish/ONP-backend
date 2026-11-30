package reqctx

import "context"

type key int

const (
	requestIDKey key = iota
	tenantIDKey
	userIDKey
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
