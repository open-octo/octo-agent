package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
)

// TestSendStream_ServerToolSteps parses DeepSeek's stream extension
// `server_tool_event` and the final `delta.server_tool_calls` block.
//
// The stream contains one search step (started + completed) and one open_page
// step (started only, completed in the final block). The test asserts the
// callback fires for both and that the final block does not duplicate steps
// already emitted.
func TestSendStream_ServerToolSteps(t *testing.T) {
	const stream = `data: {"choices":[{"delta":{"content":"thinking..."},"index":0}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_started","step":0,"call":{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"search","action":{"type":"search","queries":["DeepSeek V4.1 new features"]}}}}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_completed","step":0,"call":{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"search","action":{"type":"search","queries":["DeepSeek V4.1 new features"]},"status":"completed","sources":[{"type":"url","url":"https://example.com/news","title":"Example","snippet":"news","site_name":"Example News","published_at":"2026-01-02T03:04:05+00:00"}]}}}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_started","step":1,"call":{"index":0,"id":"srv2","type":"deepseek_web_search","kind":"deep_search","action":{"type":"open_page","url":"https://example.com/news"}}}}]}

data: {"choices":[{"index":0,"finish_reason":"stop","delta":{"content":"answer","server_tool_calls":[{"index":0,"reasoning_content":"","calls":[{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"search","action":{"type":"search","queries":["DeepSeek V4.1 new features"]},"status":"completed","sources":[{"type":"url","url":"https://example.com/news","title":"Example","snippet":"news","site_name":"Example News","published_at":"2026-01-02T03:04:05+00:00"}]}]},{"index":1,"reasoning_content":"","calls":[{"index":0,"id":"srv2","type":"deepseek_web_search","kind":"deep_search","action":{"type":"open_page","url":"https://example.com/news"},"status":"completed","page":{"url":"https://example.com/news","title":"Example","published_at":"2026-01-02T03:04:05+00:00"}}]}]}}]}

data: [DONE]

`

	var steps []provider.ServerToolStep
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer srv.Close()

	c, _ := New("k")
	c.BaseURL = srv.URL
	c.ServerWebSearch = true

	_, err := c.SendStream(context.Background(), provider.Request{
		Model: "deepseek-flash",
		Messages: []agent.Message{
			agent.NewUserMessage("what is new?"),
		},
	}, provider.StreamCallbacks{
		OnServerTool: func(step provider.ServerToolStep) {
			steps = append(steps, step)
		},
	})
	if err != nil {
		t.Fatalf("SendStream: %v", err)
	}

	if len(steps) != 4 {
		t.Fatalf("got %d steps, want 4: %+v", len(steps), steps)
	}
	if steps[0].ID != "srv1" || steps[0].Status != "started" || len(steps[0].Queries) != 1 {
		t.Errorf("step 0 = %+v, want started search with one query", steps[0])
	}
	if steps[1].ID != "srv1" || steps[1].Status != "completed" || len(steps[1].Sources) != 1 || steps[1].Sources[0].URL != "https://example.com/news" {
		t.Errorf("step 1 = %+v, want completed search with one source", steps[1])
	}
	if steps[2].ID != "srv2" || steps[2].Status != "started" || steps[2].Action != "open_page" {
		t.Errorf("step 2 = %+v, want started open_page", steps[2])
	}
	if steps[3].ID != "srv2" || steps[3].Status != "completed" || steps[3].Page == nil || steps[3].Page.URL != "https://example.com/news" {
		t.Errorf("step 3 = %+v, want completed open_page from final block", steps[3])
	}
}

// TestSendStream_ServerToolCompletedKeepsStartedFields pins the wire shape
// DeepSeek actually sends: call_completed is a DELTA carrying only id, status
// and the results — no kind, no action, no queries/URL. Those live on
// call_started, so the completed step must inherit them or the UI row loses
// its label and the audit log loses what ran.
func TestSendStream_ServerToolCompletedKeepsStartedFields(t *testing.T) {
	const stream = `data: {"choices":[{"index":0,"server_tool_event":{"type":"call_started","step":0,"call":{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"deep_search","action":{"type":"search","queries":["Anthropic valuation","Anthropic IPO"]}}}}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_completed","step":0,"call":{"index":0,"id":"srv1","status":"completed","sources":[{"type":"url","url":"https://example.com/a","title":"A"}]}}}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_started","step":1,"call":{"index":0,"id":"srv2","type":"deepseek_web_search","kind":"deep_search","action":{"type":"open_page","url":"https://example.com/a"}}}}]}

data: {"choices":[{"index":0,"server_tool_event":{"type":"call_completed","step":1,"call":{"index":0,"id":"srv2","status":"completed","page":{"url":"https://example.com/a","title":"A"}}}}]}

data: {"choices":[{"index":0,"finish_reason":"stop","delta":{"content":"answer","server_tool_calls":[{"index":0,"reasoning_content":"","calls":[{"index":0,"id":"srv1","type":"deepseek_web_search","kind":"deep_search","action":{"type":"search","queries":["Anthropic valuation","Anthropic IPO"]},"status":"completed","sources":[{"type":"url","url":"https://example.com/a","title":"A"}]}]},{"index":1,"reasoning_content":"","calls":[{"index":0,"id":"srv2","type":"deepseek_web_search","kind":"deep_search","action":{"type":"open_page","url":"https://example.com/a"},"status":"completed","page":{"url":"https://example.com/a","title":"A"}}]}]}}]}

data: [DONE]

`

	var steps []provider.ServerToolStep
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer srv.Close()

	c, _ := New("k")
	c.BaseURL = srv.URL
	c.ServerWebSearch = true

	_, err := c.SendStream(context.Background(), provider.Request{
		Model:    "deepseek-flash",
		Messages: []agent.Message{agent.NewUserMessage("what is new?")},
	}, provider.StreamCallbacks{
		OnServerTool: func(step provider.ServerToolStep) { steps = append(steps, step) },
	})
	if err != nil {
		t.Fatalf("SendStream: %v", err)
	}

	if len(steps) != 4 {
		t.Fatalf("got %d steps, want 4: %+v", len(steps), steps)
	}
	search := steps[1]
	if search.Status != "completed" {
		t.Fatalf("step 1 status = %q, want completed", search.Status)
	}
	if search.Action != "search" || search.Kind != "deep_search" || len(search.Queries) != 2 {
		t.Errorf("completed search = %+v, want action=search kind=deep_search with the started queries", search)
	}
	if len(search.Sources) != 1 {
		t.Errorf("completed search sources = %d, want 1", len(search.Sources))
	}

	open := steps[3]
	if open.Status != "completed" {
		t.Fatalf("step 3 status = %q, want completed", open.Status)
	}
	if open.Action != "open_page" || open.URL != "https://example.com/a" {
		t.Errorf("completed open_page = %+v, want action=open_page with the started URL", open)
	}
}
