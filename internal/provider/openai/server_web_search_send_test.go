package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
)

// TestSend_ServerToolSteps parses DeepSeek's non-streaming extension
// message.server_tool_calls. All steps arrive at once; each completed call
// produces one event.
func TestSend_ServerToolSteps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok","server_tool_calls":[{"index":0,"reasoning_content":"","calls":[{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"search","action":{"type":"search","queries":["DeepSeek V4.1 new features"]},"status":"completed","sources":[{"type":"url","url":"https://example.com/news","title":"Example","snippet":"news","site_name":"Example News","published_at":"2026-01-02T03:04:05+00:00"}]}]},{"index":1,"reasoning_content":"","calls":[{"index":0,"id":"srv2","type":"deepseek_web_search","kind":"deep_search","action":{"type":"find_in_page","url":"https://example.com/news","pattern":"V4.1"},"status":"completed","page":{"url":"https://example.com/news","title":"Example"}}]}]},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	c, _ := New("k")
	c.BaseURL = srv.URL

	var steps []provider.ServerToolStep
	resp, err := c.Send(context.Background(), provider.Request{
		Model: "deepseek-flash",
		Messages: []agent.Message{
			agent.NewUserMessage("what is new?"),
		},
		OnServerTool: func(step provider.ServerToolStep) {
			steps = append(steps, step)
		},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("got %d steps, want 2: %+v", len(steps), steps)
	}
	if steps[0].ID != "srv1" || steps[0].Status != "completed" || len(steps[0].Sources) != 1 {
		t.Errorf("step 0 = %+v, want completed search with one source", steps[0])
	}
	if steps[1].ID != "srv2" || steps[1].Status != "completed" || steps[1].Action != "find_in_page" || steps[1].Pattern != "V4.1" {
		t.Errorf("step 1 = %+v, want completed find_in_page with pattern", steps[1])
	}
	if resp.Content != "ok" {
		t.Errorf("Content = %q, want ok", resp.Content)
	}
}
