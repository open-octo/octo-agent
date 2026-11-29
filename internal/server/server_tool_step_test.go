package server

import (
	"testing"

	"github.com/open-octo/octo-agent/internal/agent"
)

// A server-side tool step must reach the WS stream and the live replay buffer:
// a tab that refreshes mid-turn should still see the searches this turn ran.
func TestServerToolStep_BroadcastAndReplay(t *testing.T) {
	srv := mustServer(t, Config{Addr: "127.0.0.1:0"})
	srv.initWS()
	const sid = "server-tool-session"
	seedLiveTurn(srv, sid)
	sw := srv.newWSStreamWriter(sid)

	step := &agent.ServerToolStep{
		ID: "srv1", Kind: "search", Action: "search",
		Queries: []string{"DeepSeek V4.1"},
		Status:  "completed",
		Sources: []agent.ServerToolSource{{
			Title: "Example", URL: "https://example.com/news",
			Snippet: "news", SiteName: "Example News",
			Published: "2026-01-02T03:04:05+00:00",
		}},
	}
	sw.handleEvent(agent.AgentEvent{
		Kind:       agent.EventServerTool,
		ServerTool: step,
	})

	// Replay buffer should have it.
	if len(srv.liveStates[sid].serverToolSteps) != 1 {
		t.Fatalf("replay buffer = %d steps, want 1", len(srv.liveStates[sid].serverToolSteps))
	}

	// Late subscriber replays it.
	conn := &wsConn{hub: srv.wsHub, send: make(chan []byte, 256), subscribed: map[string]struct{}{}}
	srv.replayLiveState(sid, conn)

	found := false
	for _, ev := range drainConn(t, conn) {
		if ev["type"] == "server_tool_step" {
			found = true
			if ev["session_id"] != sid {
				t.Errorf("session_id = %v, want %q", ev["session_id"], sid)
			}
			st := ev["step"].(map[string]any)
			if st["id"] != "srv1" || st["status"] != "completed" {
				t.Errorf("step = %v", st)
			}
			if ev["replay"] != true {
				t.Errorf("replayed step lacks replay=true: %v", ev)
			}
		}
	}
	if !found {
		t.Error("replayLiveState did not include the server_tool_step")
	}
}
