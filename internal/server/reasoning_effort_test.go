package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/config"
)

func TestReasoningEffortAdjustmentStore(t *testing.T) {
	srv := &Server{}
	if _, ok := srv.effectiveReasoningEffort("s1"); ok {
		t.Fatal("empty server must have no adjustment")
	}
	if !srv.setReasoningEffortAdjusted("s1", "max", "high") {
		t.Fatal("first pair must report a change")
	}
	// The provider reports the same remembered cap on every later request;
	// that must not report a change (and so must not rebroadcast/renotify).
	if srv.setReasoningEffortAdjusted("s1", "max", "high") {
		t.Fatal("same pair must not report a change")
	}
	if used, ok := srv.effectiveReasoningEffort("s1"); !ok || used != "high" {
		t.Fatalf("effective = %q, %v; want high, true", used, ok)
	}
	if !srv.setReasoningEffortAdjusted("s1", "max", "medium") {
		t.Fatal("a new pair must report a change")
	}
	if !srv.setReasoningEffortAdjusted("s2", "max", "high") {
		t.Fatal("a different session must be tracked independently")
	}
	srv.clearReasoningEffortAdjusted("s1")
	if _, ok := srv.effectiveReasoningEffort("s1"); ok {
		t.Fatal("s1 adjustment should be cleared")
	}
	if _, ok := srv.effectiveReasoningEffort("s2"); !ok {
		t.Fatal("clearing s1 must leave s2 alone")
	}
	srv.clearReasoningEffortAdjusted("")
	if _, ok := srv.effectiveReasoningEffort("s2"); ok {
		t.Fatal("clearing all should drop s2")
	}
}

// sessionStatusFieldsWith must report the level actually in use for a session
// that was downgraded, and fall back to the configured request once cleared.
func TestSessionStatusFields_PrefersAdjustedEffort(t *testing.T) {
	srv := &Server{}
	cfg := config.Config{ReasoningEffort: "max"}
	sess := &agent.Session{ID: "s1", Model: "gpt-6.1-sol"}

	_, _, re, _, _ := srv.sessionStatusFieldsWith(cfg, nil, sess)
	if re != "max" {
		t.Fatalf("before adjustment reasoning_effort = %q, want max", re)
	}

	srv.setReasoningEffortAdjusted("s1", "max", "high")
	_, _, re, _, _ = srv.sessionStatusFieldsWith(cfg, nil, sess)
	if re != "high" {
		t.Fatalf("after adjustment reasoning_effort = %q, want high", re)
	}

	srv.clearReasoningEffortAdjusted("s1")
	_, _, re, _, _ = srv.sessionStatusFieldsWith(cfg, nil, sess)
	if re != "max" {
		t.Fatalf("after clear reasoning_effort = %q, want the requested max", re)
	}
}

// The WS stream writer must broadcast one reasoning_effort_adjusted event for
// a changed requested→used pair, normalize an omitted effort to the UI's "off"
// sentinel, and stay silent when a later request reports the same pair.
func TestWSStreamWriter_ReasoningEffortAdjusted(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	srv := mustServer(t, Config{Addr: "127.0.0.1:0"})
	srv.initWS()

	const sid = "sess-effort"
	conn := &wsConn{
		hub:        srv.wsHub,
		send:       make(chan []byte, 32),
		subscribed: map[string]struct{}{},
	}
	srv.wsHub.register <- conn
	srv.wsHub.subscribe(conn, sid)

	sw := srv.newWSStreamWriter(sid)
	next := func() map[string]any {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case b := <-conn.send:
				var ev map[string]any
				if err := json.Unmarshal(b, &ev); err == nil && ev["type"] == "reasoning_effort_adjusted" {
					return ev
				}
			case <-deadline:
				t.Fatal("no reasoning_effort_adjusted event broadcast")
			}
		}
	}

	sw.handleEvent(agent.AgentEvent{
		Kind:               agent.EventReasoningEffortAdjusted,
		ReasoningRequested: "max",
		ReasoningUsed:      "high",
	})
	ev := next()
	if ev["session_id"] != sid || ev["requested"] != "max" || ev["used"] != "high" {
		t.Errorf("event = %v, want session=%s requested=max used=high", ev, sid)
	}

	// The same pair on the next request must not broadcast again.
	sw.handleEvent(agent.AgentEvent{
		Kind:               agent.EventReasoningEffortAdjusted,
		ReasoningRequested: "max",
		ReasoningUsed:      "high",
	})
	select {
	case b := <-conn.send:
		t.Fatalf("unexpected duplicate broadcast: %s", b)
	case <-time.After(150 * time.Millisecond):
	}

	// An omitted effort ("" from the provider) is shown as "off" in the UI.
	sw.handleEvent(agent.AgentEvent{
		Kind:               agent.EventReasoningEffortAdjusted,
		ReasoningRequested: "max",
		ReasoningUsed:      "",
	})
	ev = next()
	if ev["used"] != "off" {
		t.Errorf("used = %v, want off for an omitted effort", ev["used"])
	}
	if used, ok := srv.effectiveReasoningEffort(sid); !ok || used != "off" {
		t.Errorf("effectiveReasoningEffort = %q, %v; want off, true", used, ok)
	}
}
