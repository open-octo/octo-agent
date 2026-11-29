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

// serverToolMaxFieldRunes caps every free-text field on a step (queries, URL,
// pattern, title, site_name, page fields). A hostile or buggy upstream can put
// arbitrary text here; without a cap a single oversized query would still
// bloat the event stream and the replay buffer.
const serverToolMaxFieldRunes = 500

// capServerToolStep truncates a step's payload before it becomes an event.
// ID/action/status are preserved; sources beyond the cap are dropped, long
// snippets are cut, and every free-text field is bounded. Returns the same
// pointer when nothing needs to change.
func capServerToolStep(step *ServerToolStep) *ServerToolStep {
	if step == nil {
		return nil
	}
	step.URL = truncateRunes(step.URL, serverToolMaxFieldRunes)
	step.Pattern = truncateRunes(step.Pattern, serverToolMaxFieldRunes)
	for i, q := range step.Queries {
		step.Queries[i] = truncateRunes(q, serverToolMaxFieldRunes)
	}
	if step.Page != nil {
		step.Page.URL = truncateRunes(step.Page.URL, serverToolMaxFieldRunes)
		step.Page.Title = truncateRunes(step.Page.Title, serverToolMaxFieldRunes)
		step.Page.Published = truncateRunes(step.Page.Published, serverToolMaxFieldRunes)
	}
	if len(step.Sources) > serverToolMaxSources {
		step.Sources = step.Sources[:serverToolMaxSources]
	}
	for i := range step.Sources {
		step.Sources[i].Title = truncateRunes(step.Sources[i].Title, serverToolMaxFieldRunes)
		step.Sources[i].URL = truncateRunes(step.Sources[i].URL, serverToolMaxFieldRunes)
		step.Sources[i].SiteName = truncateRunes(step.Sources[i].SiteName, serverToolMaxFieldRunes)
		step.Sources[i].Published = truncateRunes(step.Sources[i].Published, serverToolMaxFieldRunes)
		step.Sources[i].Snippet = truncateRunes(step.Sources[i].Snippet, serverToolMaxSnippetRunes)
	}
	return step
}

// truncateRunes caps s at n runes, appending an ellipsis when it cut.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
