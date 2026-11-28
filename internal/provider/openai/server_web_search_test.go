package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
)

// capturedTools is the only slice of the request body these tests care about:
// each entry is either a function tool or the DeepSeek server tool.
type capturedTools struct {
	Tools []struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

// captureTools sends one request (streaming or not) with the given tool
// definitions and returns the tools array the wire carried.
func captureTools(t *testing.T, serverWebSearch, stream bool) capturedTools {
	t.Helper()

	var got capturedTools
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("request body isn't JSON: %s", body)
		}
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	c, err := New("k")
	if err != nil {
		t.Fatal(err)
	}
	c.BaseURL = srv.URL
	c.Dialect = DialectDeepSeek
	c.ServerWebSearch = serverWebSearch

	req := provider.Request{
		Model: "deepseek-flash",
		Messages: []agent.Message{
			agent.NewUserMessage("what is new?"),
		},
		Tools: []agent.ToolDefinition{
			{Name: "read_file"}, {Name: "web_search"}, {Name: "web_fetch"},
		},
	}
	if stream {
		if _, err := c.SendStream(context.Background(), req, provider.StreamCallbacks{}); err != nil {
			t.Fatalf("SendStream: %v", err)
		}
	} else {
		if _, err := c.Send(context.Background(), req); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
	return got
}

// functionNames returns the names of the function tools in the array, in order.
func (c capturedTools) functionNames() []string {
	var out []string
	for _, tl := range c.Tools {
		if tl.Type == "function" && tl.Function != nil {
			out = append(out, tl.Function.Name)
		}
	}
	return out
}

func (c capturedTools) hasType(want string) bool {
	for _, tl := range c.Tools {
		if tl.Type == want {
			return true
		}
	}
	return false
}

// With the flag on, the request declares the server tool and stops offering the
// local web_search, so the model has exactly one search path to pick from.
func TestServerWebSearch_DeclaredAndLocalSearchRemoved(t *testing.T) {
	for _, stream := range []bool{false, true} {
		got := captureTools(t, true, stream)

		if !got.hasType("deepseek_web_search") {
			t.Errorf("stream=%v: tools missing the server tool: %+v", stream, got.Tools)
		}
		for _, tl := range got.Tools {
			if tl.Type == "deepseek_web_search" && tl.Name != "deepseek_web_search" {
				t.Errorf("stream=%v: server tool entry needs name=deepseek_web_search, got %q", stream, tl.Name)
			}
			// The entry must not carry a function object: DeepSeek selects the
			// server tool by type, and a stray function field is a shape the
			// vendor does not document.
			if tl.Type == "deepseek_web_search" && tl.Function != nil {
				t.Errorf("stream=%v: server tool entry carried a function object: %+v", stream, tl.Function)
			}
		}
		for _, name := range got.functionNames() {
			if name == "web_search" {
				t.Errorf("stream=%v: local web_search must be dropped when server search is on; tools=%v", stream, got.functionNames())
			}
		}
		// Everything else still rides along.
		names := got.functionNames()
		if len(names) != 2 || names[0] != "read_file" || names[1] != "web_fetch" {
			t.Errorf("stream=%v: other function tools changed: %v", stream, names)
		}
	}
}

// With the flag off nothing changes: no server tool, local web_search intact.
func TestServerWebSearch_OffLeavesToolsUntouched(t *testing.T) {
	for _, stream := range []bool{false, true} {
		got := captureTools(t, false, stream)

		if got.hasType("deepseek_web_search") {
			t.Errorf("stream=%v: server tool declared while disabled", stream)
		}
		names := got.functionNames()
		if len(names) != 3 || names[1] != "web_search" {
			t.Errorf("stream=%v: tools = %v, want read_file, web_search, web_fetch", stream, names)
		}
	}
}
