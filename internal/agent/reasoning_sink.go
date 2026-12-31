package agent

import "context"

// ReasoningEffortAdjustment describes a provider sending a different reasoning
// effort level than requested because the upstream rejected the requested one
// (or a ceiling already learned for this conversation applied). Used is the
// level actually accepted; "" means the effort field was omitted (reasoning
// off).
type ReasoningEffortAdjustment struct {
	Requested string
	Used      string
}

// ctxKeyReasoningEffortSink carries the per-turn callback that wants
// reasoning-effort adjustments. The agent stamps it on the ctx it hands to the
// sender; the app adapter reads it instead of taking another parameter on a
// widely-implemented interface.
type ctxKeyReasoningEffortSink struct{}

// WithReasoningEffortSink stamps the callback the sender adapter forwards to
// the provider's OnReasoningEffortAdjusted.
func WithReasoningEffortSink(ctx context.Context, fn func(ReasoningEffortAdjustment)) context.Context {
	return context.WithValue(ctx, ctxKeyReasoningEffortSink{}, fn)
}

// ReasoningEffortSinkFrom resolves the stamped callback, nil when none.
func ReasoningEffortSinkFrom(ctx context.Context) func(ReasoningEffortAdjustment) {
	fn, _ := ctx.Value(ctxKeyReasoningEffortSink{}).(func(ReasoningEffortAdjustment))
	return fn
}
