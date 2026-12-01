package httpwire

import "context"

type requestBodyLimitKey struct{}

// WithRequestBodyLimit carries the deployment cap to consumers of the HTTP request.
func WithRequestBodyLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, requestBodyLimitKey{}, limit)
}

// RequestBodyLimit returns zero when no deployment cap is configured.
func RequestBodyLimit(ctx context.Context) int64 {
	limit, _ := ctx.Value(requestBodyLimitKey{}).(int64)
	return limit
}
