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
