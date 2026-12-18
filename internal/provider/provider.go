// Package provider defines the contract every LLM backend implements.
//
// Two interfaces live here:
//   - Provider — non-streaming Send. Required.
//   - StreamingProvider — adds SendStream, which delivers the assistant
//     reply chunk-by-chunk via a callback. Optional; callers type-assert
//     to detect support and fall back to Provider.Send if absent.
//
// Tool-call dispatch lands in a later milestone alongside the per-provider
// content-block aggregators.
package provider

import (
	"context"

	"github.com/open-octo/octo-agent/internal/agent"
)

// Request bundles everything a provider needs to produce one assistant turn.
// SystemPrompt is carried out of band rather than as a Message because
// Anthropic's API treats it as a top-level field; OpenAI providers convert
// it back into a leading role:"system" message in their adapter.
//
// Tools, when non-empty, declares the tools the model may invoke. Providers
// that don't support tool calling should ignore this field (the model will
// simply never emit tool_use blocks).
type Request struct {
	Model        string
	SystemPrompt string
	Messages     []agent.Message
	MaxTokens    int
	Tools        []agent.ToolDefinition

	// CacheKey is an optional, stable-per-conversation prompt-cache hint.
	// Providers with an explicit cache key (OpenAI's prompt_cache_key)
	// forward it; others (Anthropic, which uses inline cache_control
	// breakpoints) ignore it. Empty means "no hint".
	CacheKey string

	// ThinkingBudget, when > 0, is the reasoning token budget. Only the
	// Anthropic provider honors it: as thinking.budget_tokens on older Claude /
	// Kimi-for-coding, and as a max_tokens floor on modern Claude (which use
	// adaptive thinking + ReasoningEffort instead). Other providers ignore it.
	ThinkingBudget int

	// ReasoningEffort, when non-empty ("low" | "medium" | "high" | "xhigh" |
	// "max"), is the unified reasoning-intensity level. The OpenAI provider
	// sends it as reasoning_effort (normalising per dialect — see
	// openai.Client.applyReasoning). The Anthropic provider uses it for
	// output_config.effort on modern Claude models (adaptive thinking) and
	// falls back to ThinkingBudget on older Claude / Kimi-for-coding.
	ReasoningEffort string

	// OnServerTool, when non-nil, receives each server-side tool step the
	// provider reports. It is set for both Send and SendStream so non-streaming
	// callers still get the events. Nil-safe.
	OnServerTool func(step ServerToolStep)

	// OnReasoningEffortAdjusted, when non-nil, is called by providers that
	// negotiate reasoning effort at request time (the OpenAI-compatible
	// client) whenever the effort that was actually accepted differs from
	// ReasoningEffort — because the upstream rejected the requested level and
	// a lower rung succeeded, or a remembered cap applied. requested is
	// ReasoningEffort; used is the accepted level ("" means the field was
	// omitted, i.e. reasoning off). Nil-safe.
	OnReasoningEffortAdjusted func(requested, used string)
}

// Response is the assistant reply produced by Send.
//
// Content is the concatenated text from all text blocks — a convenience join
// for callers that only care about the prose portion of the reply.
//
// Blocks holds the full list of content blocks in the order the model emitted
// them. This includes both text and tool_use blocks; callers that drive an
// agentic loop should inspect Blocks to find tool_use blocks and dispatch them.
type Response struct {
	Content      string
	Blocks       []agent.ContentBlock // full content-block list (text + tool_use)
	Model        string               // echoed by the API; useful when "claude-3-5-sonnet-latest" resolves to a dated name
	StopReason   string               // "end_turn" | "tool_use" | "max_tokens" | "stop_sequence"
	InputTokens  int
	OutputTokens int

	// Cache accounting, when the backend reports it. CacheReadTokens is input
	// served from a prompt cache (cheap); CacheWriteTokens is input written
	// into the cache this turn (Anthropic only — OpenAI/DeepSeek don't report
	// a write count). Both zero when the backend reports no cache info.
	CacheReadTokens  int
	CacheWriteTokens int
}

// Provider is the per-backend abstraction. Implementations are kept under
// internal/provider/<name>/ (e.g. anthropic, openai).
type Provider interface {
	// Name returns a stable identifier for the provider, used in logs and
	// telemetry — e.g. "anthropic-messages", "openai-completions".
	Name() string

	// Send sends one Request and returns one Response. It must respect
	// ctx cancellation and surface HTTP / decode errors as a wrapped
	// error.
	Send(ctx context.Context, req Request) (Response, error)
}

// StreamCallbacks bundles every per-event callback a streaming provider may
// fire. Adding a new event class (citations, thinking blocks, image deltas)
// in the future means adding another field here — no interface bump.
//
// All fields are nil-safe; implementations should skip the call when the
// corresponding callback is nil.
type StreamCallbacks struct {
	// OnText is invoked for each text fragment of the assistant's reply.
	OnText func(textDelta string)

	// OnToolDelta is invoked while a tool_use block's input arguments are
	// streaming in. partialJSON is the raw fragment (NOT a running total);
	// fragments concatenate to form the final JSON object. toolID and
	// toolName identify the tool call (both known once the block starts).
	OnToolDelta func(toolID, toolName, partialJSON string)

	// OnThinking is invoked for each fragment of a reasoning model's
	// extended-thinking trace (Anthropic thinking_delta). Fragments concatenate
	// to form the full trace. Fires before any OnText/OnToolDelta for the turn,
	// since the thinking block streams first. Nil-safe.
	OnThinking func(thinkingDelta string)

	// OnServerTool fires for each server-side tool step the provider reports
	// (e.g. DeepSeek's deepseek_web_search). The service executes these, so
	// this is observability only — no ToolExecutor is involved. Nil-safe.
	OnServerTool func(step ServerToolStep)
}

// ServerToolStep is one server-side tool call reported by the provider. Search
// results ride Sources; page actions ride Page. DeepSeek nests these under
// message.server_tool_calls (non-streaming) and server_tool_event (streaming).
type ServerToolStep struct {
	ID      string             `json:"id"`
	Kind    string             `json:"kind"`   // search | deep_search | image_search | deep_image_search
	Action  string             `json:"action"` // search | open_page | find_in_page
	Queries []string           `json:"queries,omitempty"`
	URL     string             `json:"url,omitempty"`     // open_page / find_in_page
	Pattern string             `json:"pattern,omitempty"` // find_in_page
	Status  string             `json:"status"`            // started | completed | failed
	Error   string             `json:"error,omitempty"`   // failed 时的 error_code
	Sources []ServerToolSource `json:"sources,omitempty"`
	Page    *ServerToolPage    `json:"page,omitempty"`
}

// ServerToolSource is one search result from the service.
type ServerToolSource struct {
	Title     string `json:"title"`
	URL       string `json:"url"`
	Snippet   string `json:"snippet,omitempty"`
	SiteName  string `json:"site_name,omitempty"`
	Published string `json:"published_at,omitempty"` // 原文 page_age / published_at，原样透传
}

// ServerToolPage describes an opened page (open_page / find_in_page).
type ServerToolPage struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Published string `json:"published_at,omitempty"`
}

// StreamingProvider extends Provider with the ability to stream the
// assistant reply chunk-by-chunk via callbacks.
//
// Implementations must invoke the callbacks synchronously as each event
// arrives off the wire. After the stream closes they return the
// aggregated Response — Content is the full joined text, plus whatever
// usage / model / stop-reason / Blocks metadata the protocol surfaces.
//
// Callers detect streaming support via a type assertion:
//
//	if sp, ok := p.(provider.StreamingProvider); ok {
//	    return sp.SendStream(ctx, req, provider.StreamCallbacks{OnText: f})
//	}
//	return p.Send(ctx, req)  // fall back to batch
type StreamingProvider interface {
	Provider
	SendStream(ctx context.Context, req Request, cb StreamCallbacks) (Response, error)
}
