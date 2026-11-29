package agent

import "context"

// ServerToolStep is one server-side tool call reported by the provider (e.g.
// DeepSeek's deepseek_web_search). Mirrors provider.ServerToolStep field-for-
// field; the app adapter converts between them so the agent package never
// imports provider.
type ServerToolStep struct {
	ID      string             `json:"id"`
	Kind    string             `json:"kind"`
	Action  string             `json:"action"`
	Queries []string           `json:"queries,omitempty"`
	URL     string             `json:"url,omitempty"`
	Pattern string             `json:"pattern,omitempty"`
	Status  string             `json:"status"`
	Error   string             `json:"error,omitempty"`
	Sources []ServerToolSource `json:"sources,omitempty"`
	Page    *ServerToolPage    `json:"page,omitempty"`
}

type ServerToolSource struct {
	Title     string `json:"title"`
	URL       string `json:"url"`
	Snippet   string `json:"snippet,omitempty"`
	SiteName  string `json:"site_name,omitempty"`
	Published string `json:"published_at,omitempty"`
}

type ServerToolPage struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Published string `json:"published_at,omitempty"`
}

// ctxKeyServerToolSink carries the per-turn callback that wants server-side
// tool steps. The agent stamps it on the ctx it hands to the sender; the app
// adapter reads it instead of taking another parameter on a widely-implemented
// interface.
type ctxKeyServerToolSink struct{}

// WithServerToolSink stamps the callback the sender adapter forwards to the
// provider's OnServerTool.
func WithServerToolSink(ctx context.Context, fn func(ServerToolStep)) context.Context {
	return context.WithValue(ctx, ctxKeyServerToolSink{}, fn)
}

// ServerToolSinkFrom resolves the stamped callback, nil when none.
func ServerToolSinkFrom(ctx context.Context) func(ServerToolStep) {
	fn, _ := ctx.Value(ctxKeyServerToolSink{}).(func(ServerToolStep))
	return fn
}

// serverToolMaxSources caps how many search results one event carries. The
// replay buffer and the WS stream both hold these, so an upstream that returns
// hundreds of hits would otherwise bloat both.
const serverToolMaxSources = 10

// serverToolMaxSnippetRunes caps each snippet's length. Same reason.
const serverToolMaxSnippetRunes = 300

// capServerToolStep truncates a step's payload before it becomes an event.
// ID/action/status are preserved; sources beyond the cap are dropped and long
// snippets are cut. Returns the same pointer when nothing needs to change.
func capServerToolStep(step *ServerToolStep) *ServerToolStep {
	if step == nil {
		return nil
	}
	if len(step.Sources) > serverToolMaxSources {
		step.Sources = step.Sources[:serverToolMaxSources]
	}
	for i := range step.Sources {
		if r := []rune(step.Sources[i].Snippet); len(r) > serverToolMaxSnippetRunes {
			step.Sources[i].Snippet = string(r[:serverToolMaxSnippetRunes]) + "…"
		}
	}
	return step
}
