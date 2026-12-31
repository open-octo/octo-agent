package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
	"github.com/open-octo/octo-agent/internal/provider/ratelimit"
	"github.com/open-octo/octo-agent/internal/provider/retry"
	"github.com/open-octo/octo-agent/internal/version"
)

// DefaultBaseURL is OpenAI's API host. The actual Chat Completions endpoint
// is BaseURL + ChatCompletionsPath. Override Client.BaseURL when pointing at
// an OpenAI-compatible third party — e.g. DeepSeek at https://api.deepseek.com,
// Kimi at https://api.moonshot.cn, vLLM, OpenRouter, Together, etc.
const DefaultBaseURL = "https://api.openai.com"

// ChatCompletionsPath is the path appended to BaseURL for every send.
const ChatCompletionsPath = "/v1/chat/completions"

// DefaultMaxTokens caps response length when a caller doesn't specify one.
// 32768 mirrors the Anthropic provider's default so behaviour stays consistent
// across backends. OpenAI itself treats max_tokens as optional (model
// maximum if omitted); we send 32768 anyway for predictability.
const DefaultMaxTokens = 32768

// DialectDeepSeek selects DeepSeek's reasoning quirks (the thinking on/off
// toggle) on a Client. Assign it to Client.Dialect for the "deepseek" vendor;
// any other value leaves the request shaped as generic OpenAI.
const DialectDeepSeek = "deepseek"

// DialectOpenAI selects OpenAI's effort value set ("max" → "xhigh", since
// gpt-5.x reasoning_effort tops out at "xhigh", not "max"). Assign it to
// Client.Dialect for the "openai" vendor.
const DialectOpenAI = "openai"

// DialectOpenRouter selects OpenRouter's reasoning shape: a nested
// `reasoning: {effort: ...}` object rather than the flat reasoning_effort
// field every other OpenAI-compatible backend here uses. OpenRouter's schema
// has no reasoning_effort field, so sending it there — as the generic
// fallback below does — is silently ignored and the effort setting has no
// effect. Assign it to Client.Dialect for the "openrouter" vendor. See
// https://openrouter.ai/docs/use-cases/reasoning-tokens.
const DialectOpenRouter = "openrouter"

// DialectBailian selects DashScope's (Alibaba Bailian) reasoning shape: a
// plain top-level enable_thinking boolean plus a thinking_budget token cap.
// DashScope validates reasoning_effort (none..xhigh, "max" is a 400) but it
// showed no consistent effect on depth for qwen3.7-plus, so the generic
// fallback's reasoning_effort does not tune it. Assign it to Client.Dialect for the
// "bailian" vendor. See
// https://www.alibabacloud.com/help/en/model-studio/deep-thinking.
const DialectBailian = "bailian"

// DialectKimi selects Moonshot Kimi's reasoning shape, which is split by
// model generation rather than uniform across the vendor:
//   - k3 and k3.1: top-level reasoning_effort accepts low/high/max. Thinking
//     is always on, so medium rounds to high, xhigh to max, and "off" to low.
//   - k3.2: top-level reasoning_effort accepts low/medium/high/xhigh/max and
//     forwards our levels unchanged. Thinking is always on, so "off" is low.
//   - any other kimi model: the same nested {type: "enabled"|"disabled"}
//     toggle as DeepSeek — no reasoning_effort field.
//
// Assign it to Client.Dialect for the "kimi" vendor (kimi-coding-plan speaks
// the Anthropic protocol and never reaches this client). See
// https://platform.kimi.ai/docs/api/chat.
const DialectKimi = "kimi"

// DialectGLM selects Zhipu GLM's reasoning shape (BigModel / Z.ai docs): the
// same nested thinking {type} toggle as DeepSeek, plus a top-level
// reasoning_effort on GLM-5.2 and later. What each generation accepts differs:
//   - GLM-5.3 and later: thinking is forced on and cannot be disabled, and
//     reasoning_effort takes only "low" | "high" | "max" — so our levels fold
//     onto those three, and "off" sends nothing.
//   - GLM-5.2: reasoning_effort takes our full set (it maps low/medium up to
//     high and xhigh up to max itself) and thinking can be toggled.
//   - earlier GLM: no documented reasoning_effort, so only the toggle.
//
// Assign it to Client.Dialect for the "glm" vendor. See
// https://docs.z.ai/guides/capabilities/thinking-mode.
const DialectGLM = "glm"

// DialectGeneric selects the generic OpenAI-compatible shape: no vendor
// fields, reasoning_effort forwarded verbatim, and Send/SendStream step the
// effort down if the upstream rejects it (see negotiateReasoning). Custom
// endpoints default to this; callers that still want model-id inference can
// opt into DialectAuto explicitly.
const DialectGeneric = "generic"

// DialectAuto picks the dialect per request from the model id (see
// DialectForModel). It used to be the default for Custom endpoints; it stays
// available as an explicit opt-in, but is no longer selected automatically:
// on a gateway a model id is a weak signal (abliterated or renamed models are
// common) and a wrong guess sends the wrong wire shape.
const DialectAuto = "auto"

// DialectForModel infers a reasoning dialect from a model id, or "" when the
// id names no known family. A routing prefix ("deepseek/", "dashscope/") is
// ignored. Only used under DialectAuto: a vendor's own endpoint decides the
// request shape, not the model (DashScope serves deepseek-r1 with its
// enable_thinking shape).
//
// Deliberately narrow, since a wrong guess sends fields the upstream may
// reject where the generic shape would have worked:
//   - deepseek: open-weight R1 / distill builds are excluded — they are
//     usually self-hosted (vLLM, Ollama), whose reasoning_effort does not
//     take "max" and which know no thinking toggle.
//   - qwen: maps to the DashScope shape; qwq is excluded because it is
//     thinking-only and DashScope rejects enable_thinking:false for it.
//   - glm: inferred despite GLM also shipping open weights, because GLM's
//     API takes the nested thinking toggle and GLM-5.3+ only accepts
//     low/high/max, which the dialect folds our levels onto. A self-hosted GLM
//     behind a Custom endpoint may reject "max".
//   - gpt-*: not inferred — the generic shape forwards the effort verbatim
//     and negotiates on rejection, which handles version-dependent gpt
//     acceptance without a table; a fixed dialect here would send "xhigh"
//     that older gpt-5 releases reject.
func DialectForModel(model string) string {
	m := strings.ToLower(model)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	switch {
	case strings.Contains(m, "deepseek"):
		if strings.Contains(m, "r1") || strings.Contains(m, "distill") {
			return ""
		}
		return DialectDeepSeek
	case strings.HasPrefix(m, "qwen"):
		return DialectBailian
	case strings.HasPrefix(m, "kimi"), strings.HasPrefix(m, "k3"):
		return DialectKimi
	case strings.HasPrefix(m, "glm-"):
		return DialectGLM
	}
	return ""
}

// DefaultStreamIdleTimeout bounds how long a streaming response may go silent
// (no bytes received) before SendStream aborts it as a stall. Chat Completions
// backends stream chunks continuously while generating, so a healthy stream
// never idles this long. 5 minutes is generous enough to ride out a slow first
// token at a large context or a briefly congested endpoint while still catching
// a server that stops sending without closing. A stall that does trip it is
// recovered by the agent loop (see isTransientStreamErr), not surfaced as a
// turn error.
const DefaultStreamIdleTimeout = 5 * time.Minute

// maxErrorBodyBytes caps how much of a non-2xx response body we read for an
// error message. Provider error bodies are usually small JSON objects; this
// avoids memory pressure if a misbehaving endpoint streams a huge HTML page.
const maxErrorBodyBytes = 4096

// Client talks to an OpenAI-compatible Chat Completions API. Construct via
// New(); zero values are not valid because APIKey is required.
//
// BaseURL is the host + protocol-prefix only (no /v1/chat/completions
// suffix); the client appends ChatCompletionsPath itself, so pointing at
// compatible endpoints stays painless — `BaseURL = "https://api.deepseek.com"`
// and the rest works unchanged.
type Client struct {
	APIKey     string
	BaseURL    string       // optional override; defaults to DefaultBaseURL
	HTTPClient *http.Client // optional; defaults to http.Client with a 60s timeout
	Retry      retry.Policy // optional; zero value falls back to retry.Default()

	// Limiter throttles calls to this endpoint (requests per minute, calls in
	// flight). Nil — the default — means no throttling. Endpoints are shared
	// between clients, so the limiter comes from a process-wide registry
	// rather than being owned here; see internal/app.
	Limiter *ratelimit.Limiter

	// StreamIdleTimeout overrides DefaultStreamIdleTimeout for SendStream. Zero
	// uses the default; a negative value disables the idle guard entirely.
	StreamIdleTimeout time.Duration

	// Dialect selects vendor-specific request quirks within the OpenAI protocol.
	// Empty (the default) is generic OpenAI-compatible. See applyReasoning for
	// what each DialectXxx constant changes. Set at construction (see
	// internal/app).
	Dialect string

	// ServerWebSearch declares DeepSeek's deepseek_web_search server tool on
	// every request this client makes, and stops offering the local web_search
	// tool alongside it. Set only after config.ServerWebSearchEligible said yes
	// for the endpoint/model pair; the client does not re-check.
	ServerWebSearch bool

	// Headers are extra HTTP headers sent with every request. Applied after
	// the built-in headers (Content-Type/User-Agent/Authorization), so a key
	// here overrides the built-in value.
	Headers map[string]string
}

// reasoningDialect resolves the client's Dialect for this model: DialectAuto
// infers it from the model id per request; every other value is returned as is.
func (c *Client) reasoningDialect(model string) string {
	if c.Dialect == DialectAuto {
		return DialectForModel(model)
	}
	return c.Dialect
}

// shapesReasoning reports whether the resolved dialect shapes the request
// itself (see applyReasoning). Anything else — DialectGeneric, "" or an
// unrecognised vendor id — takes the generic shape, which forwards the effort
// verbatim and negotiates at request time.
func (c *Client) shapesReasoning(model string) bool {
	switch c.reasoningDialect(model) {
	case DialectDeepSeek, DialectOpenAI, DialectOpenRouter, DialectBailian, DialectGLM, DialectKimi:
		return true
	}
	return false
}

// applyReasoning populates the reasoning fields of body for the given effort
// ("" | "low" | "medium" | "high" | "xhigh" | "max"). The accepted value set
// differs by backend, so each dialect normalises before sending:
//
//   - DeepSeek: forwards verbatim — DeepSeek accepts "high"/"max", maps
//     "low"/"medium" up to "high" and "xhigh" up to "max" — and additionally
//     sets the thinking on/off toggle (enabling thinking and tuning effort are
//     separate switches, and thinking stays on by default, so "off" must be
//     sent explicitly or it would still think).
//   - OpenAI: gpt-5.x reasoning_effort accepts "low".."high" and "xhigh" but
//     not "max", so "max" maps to "xhigh" (the real top tier).
//   - OpenRouter: forwards verbatim into the nested reasoning object — its
//     effort enum ("none".."max") is a superset of ours, so no clamping is
//     needed. Omitted (nil) entirely when effort is "".
//   - Bailian (DashScope): a plain enable_thinking boolean, sent explicitly
//     either way (true/false) since per-model defaults vary, plus a
//     thinking_budget token cap for the effort level (see
//     bailianThinkingBudget). Its reasoning_effort is not used: it rejects
//     "max", and on qwen3.7-plus it showed no consistent effect on depth.
//   - Kimi: model-dependent (see DialectKimi) — k3/k3.1 use low/high/max and
//     k3.2 adds medium/xhigh; all K3 models always reason, so "off" maps to
//     low and no thinking toggle is sent. Every other kimi model gets the
//     same nested toggle as DeepSeek with no reasoning_effort.
//   - GLM: model-dependent (see DialectGLM) — the thinking toggle, plus
//     reasoning_effort on GLM-5.2 (verbatim) and GLM-5.3+ (folded to
//     low/high/max; thinking cannot be turned off there).
//   - Generic OpenAI-compatible (DialectGeneric, an empty Dialect, or an
//     unrecognised vendor id, including all Custom endpoints): forwards the
//     effort verbatim (including "xhigh" and "max"); Send/SendStream step down
//     the effort ladder if the upstream rejects the value (see
//     negotiateReasoning). "thinking" is never sent.
func (c *Client) applyReasoning(body *apiRequest, effort string) {
	switch c.reasoningDialect(body.Model) {
	case DialectDeepSeek:
		// fall through to the toggle logic below.
	case DialectOpenAI:
		if effort == "max" {
			effort = "xhigh"
		}
		body.ReasoningEffort = effort
		return
	case DialectOpenRouter:
		if effort != "" {
			body.Reasoning = &apiReasoning{Effort: effort}
		}
		return
	case DialectBailian:
		// Sent explicitly both ways since per-model defaults vary. Note: a
		// handful of DashScope models (e.g. qwq-plus, deepseek-r1) are
		// thinking-only and reject enable_thinking:false outright — none of
		// the vendor's catalogued models are (see internal/app/provider.go's
		// "bailian" entry), so this only bites a hand-typed custom model id.
		enabled := effort != ""
		body.EnableThinking = &enabled
		body.ThinkingBudget = bailianThinkingBudget(effort)
		return
	case DialectGLM:
		applyGLMReasoning(body, effort)
		return
	case DialectKimi:
		m := strings.ToLower(body.Model)
		switch {
		case strings.Contains(m, "k3"):
			body.ReasoningEffort = kimiReasoningEffort(m, effort)
		default: // any non-k3 kimi model
			if effort == "" {
				body.Thinking = &apiThinking{Type: "disabled"}
			} else {
				body.Thinking = &apiThinking{Type: "enabled"}
			}
		}
		return
	case DialectGeneric:
		body.ReasoningEffort = effort
		return
	default:
		body.ReasoningEffort = effort
		return
	}
	body.ReasoningEffort = effort
	if effort == "" {
		body.Thinking = &apiThinking{Type: "disabled"}
	} else {
		body.Thinking = &apiThinking{Type: "enabled"}
	}
}

// kimiReasoningEffort maps our effort vocabulary onto the model's supported
// levels. K3 models always reason, so "off" becomes low instead of a disabled
// toggle; omitting effort would select the server's much heavier max default.
func kimiReasoningEffort(model, effort string) string {
	if strings.Contains(model, "k3.2") {
		if effort == "" {
			return "low"
		}
		return effort
	}
	switch effort {
	case "", "low":
		return "low"
	case "medium", "high":
		return "high"
	default: // "xhigh", "max"
		return "max"
	}
}

// applyGLMReasoning shapes the request for a GLM model per DialectGLM.
func applyGLMReasoning(body *apiRequest, effort string) {
	major, minor := glmVersion(body.Model)
	switch {
	case major > 5 || (major == 5 && minor >= 3):
		// Thinking is forced on: nothing can switch it off, and an explicit
		// "disabled" is not something these models document accepting.
		// Generations after 5.x are assumed to keep this shape.
		switch effort {
		case "":
			return
		case "minimal", "low":
			body.ReasoningEffort = "low"
		case "medium", "high":
			body.ReasoningEffort = "high"
		default: // "xhigh", "max"
			body.ReasoningEffort = "max"
		}
		body.Thinking = &apiThinking{Type: "enabled"}
	case major == 5 && minor == 2:
		if effort == "" {
			body.Thinking = &apiThinking{Type: "disabled"}
			return
		}
		body.ReasoningEffort = effort
		body.Thinking = &apiThinking{Type: "enabled"}
	default:
		if effort == "" {
			body.Thinking = &apiThinking{Type: "disabled"}
		} else {
			body.Thinking = &apiThinking{Type: "enabled"}
		}
	}
}

// glmVersion extracts the generation from a GLM model id ("glm-5.4" → 5, 4;
// "glm-5-turbo" → 5, 0; "zai/glm-4.7-flash" → 4, 7). An id it can't parse
// yields 0, 0, which falls back to the earliest-generation shape.
func glmVersion(model string) (major, minor int) {
	m := strings.ToLower(model)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	m, ok := strings.CutPrefix(m, "glm-")
	if !ok {
		return 0, 0
	}
	n, rest := leadingInt(m)
	if n < 0 {
		return 0, 0
	}
	major = n
	if r, ok := strings.CutPrefix(rest, "."); ok {
		if n, _ := leadingInt(r); n > 0 {
			minor = n
		}
	}
	return major, minor
}

// leadingInt parses the decimal digits at the start of s, returning -1 when
// there are none, and the remainder of s.
func leadingInt(s string) (int, string) {
	i, n := 0, 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int(s[i]-'0')
		i++
	}
	if i == 0 {
		return -1, s
	}
	return n, s[i:]
}

// bailianThinkingBudget maps an effort level to a DashScope thinking_budget,
// on the same scale as the Anthropic thinking budgets (app's
// AnthropicThinkingBudget), all well under DashScope's 262144 ceiling. "" (off)
// and unknown levels yield 0, which omits the field.
func bailianThinkingBudget(effort string) int {
	switch effort {
	case "low":
		return 4096
	case "medium":
		return 16384
	case "high":
		return 32768
	case "xhigh":
		return 48000
	case "max":
		return 64000
	}
	return 0
}

// policy returns the configured retry policy, or the package default when the
// caller left Client.Retry zero.
func (c *Client) policy() retry.Policy {
	if c.Retry.MaxAttempts > 0 {
		return c.Retry
	}
	return retry.Default()
}

// streamIdleTimeout returns the configured streaming idle timeout, or the
// package default when the caller left Client.StreamIdleTimeout zero. A
// negative value is passed through to disable the guard.
func (c *Client) streamIdleTimeout() time.Duration {
	if c.StreamIdleTimeout != 0 {
		return c.StreamIdleTimeout
	}
	return DefaultStreamIdleTimeout
}

// New constructs a Client with the given API key and the standard defaults.
// An empty key is accepted: OpenAI-compatible local servers (Ollama, vLLM)
// take none, and requests then carry no Authorization header. Whether a key
// is mandatory for a given endpoint is the caller's policy (app.buildClient).
func New(apiKey string) (*Client, error) {
	return &Client{
		APIKey:     strings.TrimSpace(apiKey),
		BaseURL:    DefaultBaseURL,
		HTTPClient: &http.Client{Timeout: 60 * time.Second},
	}, nil
}

// Name implements provider.Provider.
func (c *Client) Name() string { return "openai-completions" }

// Send implements provider.Provider against OpenAI's Chat Completions API.
//
// Non-2xx responses are decoded as apiError and wrapped into a descriptive
// error containing the HTTP status and the upstream error message.
func (c *Client) Send(ctx context.Context, req provider.Request) (provider.Response, error) {
	if req.Model == "" {
		return provider.Response{}, errors.New("openai: req.Model is required")
	}
	if len(req.Messages) == 0 {
		return provider.Response{}, errors.New("openai: at least one message is required")
	}

	msgs, err := toAPIMessages(req.SystemPrompt, req.Messages)
	if err != nil {
		return provider.Response{}, fmt.Errorf("openai: serialize messages: %w", err)
	}

	body := apiRequest{
		Model:          req.Model,
		MaxTokens:      req.MaxTokens,
		Messages:       msgs,
		Tools:          toAPITools(req.Tools, c.ServerWebSearch),
		PromptCacheKey: c.promptCacheKey(req.CacheKey),
	}
	if body.MaxTokens <= 0 {
		body.MaxTokens = DefaultMaxTokens
	}

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}

	// Hold the endpoint's rate-limit slot for the whole call, retries
	// included. A cancelled wait surfaces ctx.Err() unwrapped, so an
	// interrupt stays recognisable as context.Canceled upstream.
	release, err := c.Limiter.Acquire(ctx)
	if err != nil {
		return provider.Response{}, err
	}
	defer release()

	// Retry request establishment + body read on transient failures; parse the
	// (fixed) response body below. Each attempt gets a fresh body reader.
	// negotiateReasoning re-runs this block one effort rung lower when a
	// generic endpoint rejects the reasoning_effort value.
	respBody, err := negotiateReasoning(ctx, c, &body, req.ReasoningEffort, req.OnReasoningEffortAdjusted, func(effort string) ([]byte, error) {
		c.applyReasoning(&body, effort)
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("openai: marshal request: %w", err)
		}
		return retry.Do(ctx, c.policy(), func(ctx context.Context) ([]byte, retry.Decision, error) {
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL(), bytes.NewReader(payload))
			if err != nil {
				return nil, retry.Decision{}, fmt.Errorf("openai: build request: %w", err)
			}
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set("User-Agent", version.UserAgent())
			if c.APIKey != "" {
				httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
			}
			provider.SetSessionHeader(ctx, httpReq.Header, c.endpointURL())
			for k, v := range c.Headers {
				httpReq.Header.Set(k, v)
			}

			resp, err := httpClient.Do(httpReq)
			if err != nil {
				return nil, retry.Decision{Retry: retry.RetryableErr(ctx, err)}, fmt.Errorf("openai: send: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
				if err != nil {
					return nil, retry.Decision{Retry: retry.RetryableErr(ctx, err)}, fmt.Errorf("openai: read error response: %w", err)
				}

				dec := retry.Decision{Retry: retry.RetryableStatus(resp.StatusCode), RetryAfter: retry.RetryAfterHeader(resp.Header)}
				return nil, dec, newHTTPError(resp.StatusCode, respBody)
			}

			respBody, err := io.ReadAll(resp.Body)
			if err != nil {
				return nil, retry.Decision{Retry: retry.RetryableErr(ctx, err)}, fmt.Errorf("openai: read response: %w", err)
			}
			return respBody, retry.Decision{}, nil
		})
	})
	if err != nil {
		return provider.Response{}, err
	}

	var apiResp apiResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return provider.Response{}, fmt.Errorf("openai: decode response: %w", err)
	}

	if len(apiResp.Choices) == 0 {
		return provider.Response{}, errors.New("openai: response has no choices")
	}
	first := apiResp.Choices[0]

	// DeepSeek reports server-side search steps on the assistant message. Emit
	// them as observability events so the UI can show what the service did.
	if req.OnServerTool != nil {
		for _, step := range first.Message.ServerToolCalls {
			for _, call := range step.Calls {
				if call.Status != "" {
					req.OnServerTool(toProviderStep(call, call.Status))
					// Same audit contract as the streaming path: server-side
					// search bypasses octo's permission gate, so every call gets
					// an audit line. No page content or key is logged.
					slog.Info("server tool step",
						"model", req.Model,
						"action", call.Action.Type,
						"kind", call.Kind,
						"queries", call.Action.Queries,
						"url", call.Action.URL,
						"results", len(call.Sources),
						"status", call.Status,
						"error", call.Error,
					)
				}
			}
		}
	}

	// Convert tool calls to agent.ContentBlock.
	var blocks []agent.ContentBlock
	var stopReason = first.FinishReason
	// Normalise the output-cap truncation signal to the canonical sentinel the
	// agent loop checks (matches Anthropic's "max_tokens"), so truncation
	// recovery is provider-agnostic. Independent of whether a tool call is present.
	if stopReason == "length" {
		stopReason = "max_tokens"
	}
	if len(first.Message.ToolCalls) > 0 {
		for _, tc := range first.Message.ToolCalls {
			blocks = append(blocks, agent.NewToolUseBlockFromJSON(tc.ID, tc.Function.Name, tc.Function.Arguments))
		}
		// A response carrying tool calls is a tool-use turn — dispatch them
		// regardless of finish_reason. The expected signal is "tool_calls", but
		// some OpenAI-compatible backends (e.g. a gateway proxying Gemini) emit
		// the calls while reporting "stop"; trusting finish_reason alone would
		// silently drop the call. Leave a genuine truncation ("max_tokens")
		// intact, since a partial tool call is unsafe to dispatch.
		if stopReason != "max_tokens" {
			stopReason = "tool_use"
		}
	}
	if first.Message.Content != "" {
		blocks = append([]agent.ContentBlock{agent.NewTextBlock(first.Message.Content)}, blocks...)
	}
	// Stash the reasoning trace on the tool_use block so it round-trips back to
	// the API on the follow-up request (required by thinking models).
	if first.Message.ReasoningContent != nil {
		attachReasoning(blocks, *first.Message.ReasoningContent)
	}

	return provider.Response{
		Content:      first.Message.Content,
		Blocks:       blocks,
		Model:        apiResp.Model,
		StopReason:   stopReason,
		InputTokens:  apiResp.Usage.nonCachedInput(),
		OutputTokens: apiResp.Usage.CompletionTokens,
		// OpenAI/DeepSeek report only cached (read) input; no write count.
		CacheReadTokens: apiResp.Usage.cachedTokens(),
	}, nil
}

// MistralBaseURL is Mistral's official API host. It speaks the OpenAI protocol
// and, unlike the auto-caching backends (DeepSeek, GLM, Qwen-implicit, …),
// caches a prompt prefix ONLY when the request carries a stable prompt_cache_key
// — so the key must be forwarded there too, not just to OpenAI.
//
// The Mistral *vendor* was removed from the registry, but this wire-level entry
// stays: a `custom`/openai config entry can still point at this host, and it
// must keep forwarding the cache key. Not dead code.
const MistralBaseURL = "https://api.mistral.ai"

// promptCacheKeyEndpoints is the set of base URLs known to accept the
// prompt_cache_key field. prompt_cache_key originated as an OpenAI field; most
// OpenAI-compatible gateways either ignore it or cache automatically without it,
// and some that proxy other backends (e.g. AWS Bedrock for Anthropic models)
// reject unknown body fields with a 400 ("Extra inputs are not permitted") — so
// the key is sent only to endpoints that are known to honour it. Mistral is
// included because it does not cache at all without the key.
var promptCacheKeyEndpoints = map[string]bool{
	DefaultBaseURL: true, // official OpenAI: prompt-cache routing
	MistralBaseURL: true, // Mistral: prefix caching requires the key
}

// promptCacheKey returns the prompt-cache routing key only when the client
// targets an endpoint known to accept the prompt_cache_key field (see
// promptCacheKeyEndpoints); it is omitted everywhere else to avoid a 400 from
// strict gateways.
func (c *Client) promptCacheKey(key string) string {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL // zero value defaults to official OpenAI
	}
	if promptCacheKeyEndpoints[base] {
		return key
	}
	return ""
}

// endpointURL returns BaseURL + ChatCompletionsPath, applying defaults and
// trimming any trailing slash on BaseURL so the join is exactly one slash.
//
// OpenAI-compatible gateway conventions split on where the "/v1" goes: OpenAI
// itself and Alibaba Bailian bake "/v1" into the documented base (e.g.
// "https://dashscope.aliyuncs.com/compatible-mode/v1"), then the client only
// appends "/chat/completions". Other gateways (api.deepseek.com, api.moonshot.cn,
// …) ship a bare host and expect the client to append the full
// "/v1/chat/completions". To accept both without making the user trim, detect
// a trailing "/v1" on the base and drop the redundant segment.
func (c *Client) endpointURL() string {
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	suffix := ChatCompletionsPath // "/v1/chat/completions"
	if strings.HasSuffix(base, "/v1") {
		suffix = "/chat/completions"
	}
	return base + suffix
}

// toAPITools converts []agent.ToolDefinition to the wire tools array. With
// serverWebSearch set it also declares DeepSeek's deepseek_web_search server
// tool and drops the local web_search definition, so the model has one search
// path instead of two to choose between.
func toAPITools(defs []agent.ToolDefinition, serverWebSearch bool) []apiTool {
	out := make([]apiTool, 0, len(defs)+1)
	for _, d := range defs {
		if serverWebSearch && d.Name == "web_search" {
			continue
		}
		out = append(out, apiTool{
			Type: "function",
			Function: &apiFunction{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  d.Parameters,
			},
		})
	}
	if serverWebSearch {
		out = append(out, apiTool{Type: "deepseek_web_search", Name: "deepseek_web_search"})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// toAPIMessages converts agent.Message slice into the OpenAI wire format.
//
// OpenAI carries the system prompt as the FIRST element of the messages
// array with role:"system". Tool result messages in agent History have
// role=user + Blocks containing tool_result blocks — these are exploded into
// individual role="tool" messages (one per result) because that's what the
// OpenAI protocol expects.
func toAPIMessages(systemPrompt string, in []agent.Message) ([]apiMessage, error) {
	out := make([]apiMessage, 0, len(in)+1)
	if strings.TrimSpace(systemPrompt) != "" {
		out = append(out, apiMessage{Role: "system", Content: systemPrompt})
	}
	// DeepSeek V4 thinking mode: once a tool call carried a reasoning trace,
	// every LATER assistant message must include reasoning_content — an empty
	// string when that turn has none (a tool round where the model skipped
	// thinking, a plain text answer) — or strict backends reject the request
	// with HTTP 400. Gating on an actually-seen trace keeps the field
	// completely off sessions with non-thinking models and R1 (which rejects
	// it on plain text turns); before the first trace nothing changes either.
	// Known gap, accepted deliberately: a session whose every tool round
	// skipped thinking never flips the gate, so a backend that demands the
	// field even then still 400s. Closing it would need tracking field
	// PRESENCE (not content) from responses through history — an agent-layer
	// marker the streaming deltas can't reliably supply — for a case no
	// real-world report has exhibited yet.
	thinkingSeen := false
	emptyReasoning := ""
	for _, m := range in {
		if m.Role == agent.RoleSystem {
			continue
		}

		// Assistant message with tool calls.
		if m.Role == agent.RoleAssistant && len(m.Blocks) > 0 {
			msg := apiMessage{Role: "assistant"}
			for _, b := range m.Blocks {
				switch b.Type {
				case "text":
					msg.Content = b.Text
				case "tool_use":
					if b.Reasoning != "" {
						r := b.Reasoning
						msg.ReasoningContent = &r
					}
					msg.ToolCalls = append(msg.ToolCalls, apiToolCall{
						ID:   b.ID,
						Type: "function",
						Function: apiToolCallFunction{
							Name:      b.Name,
							Arguments: marshalInput(b.Input),
						},
					})
				}
			}
			if thinkingSeen && msg.ReasoningContent == nil {
				msg.ReasoningContent = &emptyReasoning
			}
			if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
				thinkingSeen = true
			}
			out = append(out, msg)
			continue
		}

		// User message with tool results — explode into individual role="tool"
		// messages. A trailing text block (a mid-turn "steer" the agent folded
		// into the tool_result message — see dev-docs/tui-input-modes-design.md
		// §5) can't ride on a role="tool" message, so it's emitted as a separate
		// role="user" message AFTER the tool outputs, which is the OpenAI-shaped
		// equivalent of Anthropic's [tool_result…, text] user message.
		//
		// Image blocks (following a tool_result or standalone) become image_url
		// parts on a single trailing role="user" message — a role="tool" message
		// can't carry image content in the OpenAI protocol (DashScope rejects it
		// with "Unexpected item type in content", and real OpenAI ignores it).
		// Deferring images past all tool outputs keeps the tool_call→tool_result
		// messages contiguous, which the API requires.
		if m.Role == agent.RoleUser && len(m.Blocks) > 0 {
			var steerText strings.Builder
			var userImageParts []apiContentPart
			i := 0
			for i < len(m.Blocks) {
				b := m.Blocks[i]
				switch b.Type {
				case "tool_result":
					// Tool messages carry STRING content only. Any image blocks the
					// tool produced fall through to the "image" case below and are
					// emitted as a trailing role="user" message — nesting an image
					// part into a role="tool" message is rejected by the protocol.
					out = append(out, apiMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: b.Result})
					i++
				case "text":
					if steerText.Len() > 0 {
						steerText.WriteString("\n\n")
					}
					steerText.WriteString(b.Text)
					i++
				case "image":
					// Standalone image (not nested into a preceding tool_result) —
					// e.g. an image pasted into the TUI input. Carry it as an
					// image_url part so vision models actually receive it instead
					// of a "[image]" placeholder.
					if b.Image != nil {
						dataURL := fmt.Sprintf("data:%s;base64,%s", b.Image.MIMEType, base64.StdEncoding.EncodeToString(b.Image.Data))
						userImageParts = append(userImageParts, apiContentPart{
							Type: "image_url",
							ImageURL: &struct {
								URL string `json:"url"`
							}{URL: dataURL},
						})
					}
					i++
				default:
					i++
				}
			}
			// Emit the user turn. With images, use the content-parts array
			// (text first, then images); otherwise a plain text message.
			switch {
			case len(userImageParts) > 0:
				parts := make([]apiContentPart, 0, 1+len(userImageParts))
				if steerText.Len() > 0 {
					parts = append(parts, apiContentPart{Type: "text", Text: steerText.String()})
				}
				parts = append(parts, userImageParts...)
				out = append(out, apiMessage{Role: "user", ContentParts: parts})
			case steerText.Len() > 0:
				out = append(out, apiMessage{Role: "user", Content: steerText.String()})
			}
			continue
		}

		// Plain text message.
		msg := apiMessage{Role: string(m.Role), Content: m.Content}
		if m.Role == agent.RoleAssistant && thinkingSeen {
			msg.ReasoningContent = &emptyReasoning
		}
		out = append(out, msg)
	}
	return out, nil
}

// attachReasoning records a thinking model's reasoning trace on the first
// tool_use block so it survives in history and is re-sent on the follow-up
// request. No-op when reasoning is empty or there is no tool_use block — which
// keeps stored reasoning off plain text turns (some reasoning models reject a
// non-empty echo there). toAPIMessages may still emit an EMPTY
// reasoning_content on later assistant turns once a trace has been seen; see
// the thinkingSeen note there.
func attachReasoning(blocks []agent.ContentBlock, reasoning string) {
	if reasoning == "" {
		return
	}
	for i := range blocks {
		if blocks[i].Type == "tool_use" {
			blocks[i].Reasoning = reasoning
			return
		}
	}
}

// marshalInput encodes a tool input map back to a compact JSON string.
// Returns "{}" on nil/empty input so the wire value is always valid JSON.
func marshalInput(input map[string]any) string {
	if len(input) == 0 {
		return "{}"
	}
	b, err := json.Marshal(input)
	if err != nil {
		return "{}"
	}
	return string(b)
}
