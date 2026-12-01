package common

import "context"

type devinResponsesReasoningKey struct{}

// DevinResponsesReasoning is supplied by the selected native executor, never by the wire model name.
type DevinResponsesReasoning struct {
	ReplayType func(raw string) string
	Validate   func(raw, kind string) string
	Remember   func(raw string)
}

func WithDevinResponsesReasoning(ctx context.Context, policy DevinResponsesReasoning) context.Context {
	return context.WithValue(ctx, devinResponsesReasoningKey{}, policy)
}

func DevinResponsesReasoningFromContext(ctx context.Context) DevinResponsesReasoning {
	if ctx == nil {
		return DevinResponsesReasoning{}
	}
	policy, _ := ctx.Value(devinResponsesReasoningKey{}).(DevinResponsesReasoning)
	return policy
}
