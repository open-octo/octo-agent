package agent

import (
	"context"
	"testing"
)

// adjustingSender reports a reasoning-effort adjustment through the ctx sink
// the agent stamps, standing in for the provider adapter.
type adjustingSender struct{}

func (adjustingSender) SendMessages(ctx context.Context, _, _ string, _ []Message, _ int) (Reply, error) {
	if fn := ReasoningEffortSinkFrom(ctx); fn != nil {
		fn(ReasoningEffortAdjustment{Requested: "max", Used: "high"})
	}
	return Reply{Content: "ok", StopReason: "end_turn"}, nil
}

// RunStream must stamp the reasoning-effort sink into the sender's context and
// translate the reported adjustment into an EventReasoningEffortAdjusted.
func TestRunStream_EmitsReasoningEffortAdjustedEvent(t *testing.T) {
	a := New(adjustingSender{}, "m")
	var adjusted []AgentEvent
	_, err := a.RunStream(context.Background(), "hi", nil, nil, func(ev AgentEvent) {
		if ev.Kind == EventReasoningEffortAdjusted {
			adjusted = append(adjusted, ev)
		}
	})
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	if len(adjusted) != 1 {
		t.Fatalf("reasoning-adjusted events = %d, want 1", len(adjusted))
	}
	if adjusted[0].ReasoningRequested != "max" || adjusted[0].ReasoningUsed != "high" {
		t.Errorf("event = %+v, want requested=max used=high", adjusted[0])
	}
}
