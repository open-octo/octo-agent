package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
	"github.com/open-octo/octo-agent/internal/provider/retry"
	"github.com/open-octo/octo-agent/internal/version"
)

// toolCallState accumulates streaming fragments for one tool call.
type toolCallState struct {
	id   string
	name string
	args strings.Builder
}

// SendStream implements provider.StreamingProvider against OpenAI's
// Chat Completions API with `stream: true`.
//
// Each non-empty content delta is forwarded to onChunk synchronously. The
// aggregated Content, Blocks, Model, FinishReason, and token usage are returned
// in the final Response. We send `stream_options.include_usage=true` so the
// server emits a terminal usage chunk: DashScope (and real OpenAI) report no
// usage at all on a stream without it. Servers that omit the usage chunk anyway
// just leave the token counts at zero — no error.
func (c *Client) SendStream(ctx context.Context, req provider.Request, cb provider.StreamCallbacks) (provider.Response, error) {
	onChunk := cb.OnText
	onToolDelta := cb.OnToolDelta
	onThinking := cb.OnThinking
	onServerTool := cb.OnServerTool
	// completedCalls tracks server-side tool calls whose final status was already
	// reported. The final delta.server_tool_calls block repeats every call, so
	// without this the UI would see each completed step twice.
	completedCalls := map[string]bool{}
	// startedCalls keeps each call's call_started payload. DeepSeek's
	// call_completed carries only the id, status and results — action, kind and
	// the queries/URL arrive on call_started alone — so the completion has to be
	// merged onto it or the finished step loses its label.
	startedCalls := map[string]serverToolCall{}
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
		Stream:         true,
		StreamOptions:  &apiStreamOptions{IncludeUsage: true},
		Tools:          toAPITools(req.Tools, c.ServerWebSearch),
		PromptCacheKey: c.promptCacheKey(req.CacheKey),
	}
	if body.MaxTokens <= 0 {
		body.MaxTokens = DefaultMaxTokens
	}

	// The rate-limit slot covers the whole stream — request establishment and
	// the body read — so a concurrency cap of 1 really does mean one live
	// call at a time.
	release, err := c.Limiter.Acquire(ctx)
	if err != nil {
		return provider.Response{}, err
	}
	defer release()

	// streamCtx lets the idle watchdog (retry.IdleTimeoutReader, below) abort a
	// stalled stream by cancelling the request: the HTTP request is built with
	// streamCtx inside the attempt, so cancelling it tears the connection down
	// and unblocks the blocked body read.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	// Retry only request establishment (build → send → status check). Once the
	// body below starts streaming we can't retry without duplicating emitted
	// tokens. On success the attempt returns the open response for scanning.
	// negotiateReasoning re-runs this block one effort rung lower when a
	// generic endpoint rejects the reasoning_effort value — safe here because
	// that rejection is a non-2xx response before any token has streamed.
	resp, err := negotiateReasoning(ctx, c, &body, req.ReasoningEffort, req.OnReasoningEffortAdjusted, func(effort string) (*http.Response, error) {
		c.applyReasoning(&body, effort)
		payload, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("openai: marshal stream request: %w", err)
		}
		return retry.Do(streamCtx, c.policy(), func(ctx context.Context) (*http.Response, retry.Decision, error) {
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL(), bytes.NewReader(payload))
			if err != nil {
				return nil, retry.Decision{}, fmt.Errorf("openai: build stream request: %w", err)
			}
			httpReq.Header.Set("Content-Type", "application/json")
			httpReq.Header.Set("User-Agent", version.UserAgent())
			httpReq.Header.Set("Accept", "text/event-stream")
			if c.APIKey != "" {
				httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
			}
			provider.SetSessionHeader(ctx, httpReq.Header, c.endpointURL())
			for k, v := range c.Headers {
				httpReq.Header.Set(k, v)
			}

			resp, err := c.streamingHTTPClient().Do(httpReq)
			if err != nil {
				return nil, retry.Decision{Retry: retry.RetryableErr(ctx, err)}, fmt.Errorf("openai: send stream: %w", err)
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
				resp.Body.Close()
				dec := retry.Decision{Retry: retry.RetryableStatus(resp.StatusCode), RetryAfter: retry.RetryAfterHeader(resp.Header)}
				return nil, dec, newHTTPError(resp.StatusCode, respBody)
			}
			return resp, retry.Decision{}, nil
		})
	})
	if err != nil {
		return provider.Response{}, err
	}
	defer resp.Body.Close()

	var (
		contentB    strings.Builder
		reasoningB  strings.Builder
		result      provider.Response
		toolStates  = map[int]*toolCallState{} // keyed by tool call index
		toolOrder   []int                      // preserve order
		sawEvent    bool                       // at least one chunk was parsed (stream reached the server)
		sawTerminal bool                       // [DONE] or a finish_reason chunk was observed
	)

	// Guard the body read against a mid-stream stall: if the server stops
	// sending for longer than the idle window, cancelStream tears down the
	// request and the scanner surfaces retry.ErrStreamIdle instead of blocking
	// forever. The window resets on every received chunk.
	streamBody := retry.IdleTimeoutReader(resp.Body, c.streamIdleTimeout(), cancelStream)
	scanner := bufio.NewScanner(streamBody)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	for scanner.Scan() {
		line := scanner.Text()
		// Per the SSE spec the single space after "data:" is optional. OpenAI
		// and DeepSeek send "data: {...}" but some compatible backends omit
		// the space; strip the prefix and at most one leading space.
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			// Terminal sentinel. Some compatible servers omit it; we treat
			// EOF as equivalent as long as a finish_reason chunk landed first
			// (see sawTerminal check after the loop).
			sawTerminal = true
			break
		}

		var ch streamChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			// A chunk that fails to parse is, in a streaming SSE context, a
			// truncated final line from a cut stream (a healthy server sends
			// complete JSON per data: line). Mark it transient so the agent loop
			// re-issues the round, same as a boundary-aligned reset caught below.
			return result, retry.AsTransientStream(fmt.Errorf("openai: parse stream chunk: %w", err))
		}
		sawEvent = true

		// An OpenAI-compatible server can report a failure AFTER the 200 status
		// as a `data: {"error": {...}}` line, then close the stream (often with
		// no [DONE]). Surface it instead of treating the empty result as success,
		// mirroring the anthropic adapter's `case "error"`.
		if ch.Error != nil && ch.Error.Message != "" {
			return result, fmt.Errorf("openai: stream error (%s): %s", ch.Error.Type, ch.Error.Message)
		}
		if result.Model == "" && ch.Model != "" {
			result.Model = ch.Model
		}
		if ch.Usage != nil {
			result.InputTokens = ch.Usage.nonCachedInput()
			result.OutputTokens = ch.Usage.CompletionTokens
			result.CacheReadTokens = ch.Usage.cachedTokens()
		}
		if len(ch.Choices) == 0 {
			continue
		}
		choice := ch.Choices[0]
		// DeepSeek's server-side search progress arrives as an extension field
		// on the choice object. call_started and call_completed each carry the
		// action (queries / url / pattern) and, on completion, the results.
		if choice.ServerToolEvent != nil && onServerTool != nil {
			ev := choice.ServerToolEvent
			switch ev.Type {
			case "call_started":
				if ev.Call.ID != "" {
					startedCalls[ev.Call.ID] = ev.Call
				}
				onServerTool(toProviderStep(ev.Call, "started"))
			case "call_completed":
				status := ev.Call.Status
				if status == "" {
					status = "completed"
				}
				// call_completed is a delta, not a full call: overlay it onto the
				// call_started payload so the finished step keeps its action and
				// queries/URL.
				call := mergeServerToolCall(startedCalls[ev.Call.ID], ev.Call)
				onServerTool(toProviderStep(call, status))
				completedCalls[ev.Call.ID] = true
				// Server-side search bypasses octo's permission gate, so every
				// completed call gets an audit line: model, action, kind, queries
				// or URL, result count, and status. Page content and the key are
				// never logged.
				slog.Info("server tool step",
					"model", req.Model,
					"action", call.Action.Type,
					"kind", call.Kind,
					"queries", call.Action.Queries,
					"url", call.Action.URL,
					"results", len(call.Sources),
					"status", status,
					"error", call.Error,
				)
			}
		}
		// Some compatible backends (Kimi) embed usage inside the choice object
		// rather than at the chunk level. Prefer chunk-level but fall back.
		if choice.Usage != nil {
			result.InputTokens = choice.Usage.nonCachedInput()
			result.OutputTokens = choice.Usage.CompletionTokens
			result.CacheReadTokens = choice.Usage.cachedTokens()
		}
		if choice.Delta.Content != "" {
			contentB.WriteString(choice.Delta.Content)
			if onChunk != nil {
				onChunk(choice.Delta.Content)
			}
		}
		// The final chunk carries the complete server_tool_calls array. Some
		// steps may have completed without a call_completed event (e.g. the
		// stream was cut short); fill them in from the final block so the UI
		// still shows a result count instead of a dangling "running" row.
		if len(choice.Delta.ServerToolCalls) > 0 && onServerTool != nil {
			for _, step := range choice.Delta.ServerToolCalls {
				for _, call := range step.Calls {
					if call.Status != "" && !completedCalls[call.ID] {
						onServerTool(toProviderStep(call, call.Status))
					}
				}
			}
		}
		// Reasoning trace from thinking models streams in its own delta field.
		// Always accumulate it (attachReasoning pins it to the tool_use block so
		// it round-trips in history); surface it to onThinking too when the
		// caller wants the trace displayed.
		if choice.Delta.ReasoningContent != "" {
			reasoningB.WriteString(choice.Delta.ReasoningContent)
			if onThinking != nil {
				onThinking(choice.Delta.ReasoningContent)
			}
		}
		// Accumulate tool call fragments.
		for _, tc := range choice.Delta.ToolCalls {
			st, exists := toolStates[tc.Index]
			if !exists {
				st = &toolCallState{}
				toolStates[tc.Index] = st
				toolOrder = append(toolOrder, tc.Index)
			}
			if tc.ID != "" {
				st.id = tc.ID
			}
			if tc.Function.Name != "" {
				st.name = tc.Function.Name
			}
			st.args.WriteString(tc.Function.Arguments)
			// Surface argument fragments to the caller as they arrive.
			// st.id/name may not be set yet on the very first chunk (some
			// providers send them in a later chunk) — skip those until the
			// identifiers land. The aggregate is still complete by EOF.
			if onToolDelta != nil && tc.Function.Arguments != "" && st.id != "" {
				onToolDelta(st.id, st.name, tc.Function.Arguments)
			}
		}
		if choice.FinishReason != "" {
			stopReason := choice.FinishReason
			switch stopReason {
			case "tool_calls":
				stopReason = "tool_use"
			case "length":
				// Normalise the output-cap truncation signal to the canonical
				// sentinel the agent loop checks (matches Anthropic's
				// "max_tokens"), so truncation recovery is provider-agnostic.
				stopReason = "max_tokens"
			}
			result.StopReason = stopReason
			sawTerminal = true
		}
	}
	if err := scanner.Err(); err != nil {
		// A mid-stream transport failure (HTTP/2 reset, connection drop) is
		// recoverable: mark it transient so the agent loop re-issues the round
		// instead of failing the turn. A caller cancellation passes through
		// untouched (see retry.AsTransientStream).
		return result, retry.AsTransientStream(fmt.Errorf("openai: stream read: %w", err))
	}
	// The scanner hit a clean EOF (no read error) without ever seeing a
	// finish_reason chunk or [DONE]. Each individual `data:` line was valid,
	// self-contained JSON, so this isn't caught by the parse-error or
	// scanner.Err() checks above — it's a connection that dropped exactly on
	// an SSE line boundary mid-generation (idle LB/proxy reset). Treating it
	// as success would silently hand back garbled tool-call arguments or a
	// truncated reply with no error and no retry.
	// Gated on sawEvent (not accumulated content/tool length): a real
	// response is never legitimately empty, so a drop right after a
	// role-only first chunk — before any content or tool-call text ever
	// arrives — is truncation too, one chunk earlier than the
	// content-accumulation case.
	if !sawTerminal && sawEvent {
		return result, retry.AsTransientStream(errors.New("openai: stream ended without a terminal event (truncated mid-generation)"))
	}

	result.Content = contentB.String()

	// Build final block list: text first (if any), then tool_use blocks.
	var blocks []agent.ContentBlock
	if result.Content != "" {
		blocks = append(blocks, agent.NewTextBlock(result.Content))
	}
	for _, idx := range toolOrder {
		st := toolStates[idx]
		blocks = append(blocks, agent.NewToolUseBlockFromJSON(st.id, st.name, st.args.String()))
	}
	// Accumulated tool calls make this a tool-use turn — dispatch them
	// regardless of finish_reason. Some OpenAI-compatible backends (e.g. a
	// gateway proxying Gemini) stream the calls but report finish_reason "stop"
	// instead of "tool_calls"; trusting finish_reason alone would silently drop
	// the call. A genuine truncation ("max_tokens") is left intact, since a
	// partial tool call is unsafe to dispatch.
	if len(toolOrder) > 0 && result.StopReason != "max_tokens" {
		result.StopReason = "tool_use"
	}
	attachReasoning(blocks, reasoningB.String())
	if len(blocks) > 0 {
		result.Blocks = blocks
	}

	return result, nil
}

// streamingHTTPClient returns an http.Client suitable for long-lived SSE
// reads. An injected c.HTTPClient (production New() sets one with a 60s
// Timeout; tests inject httptest clients) is reused for its Transport / jar /
// redirect config, but its end-to-end Timeout is dropped: a Client.Timeout
// applies to the whole request including the streaming body read, so a
// legitimate multi-minute generation would be killed mid-stream with
// "context deadline exceeded". Streaming cancellation instead comes from the
// request context plus the per-read idle timeout in SendStream
// (retry.IdleTimeoutReader). With no injected client we synthesise a fresh
// one, which already has no Timeout.
func (c *Client) streamingHTTPClient() *http.Client {
	if c.HTTPClient != nil {
		clone := *c.HTTPClient
		clone.Timeout = 0
		return &clone
	}
	return &http.Client{}
}

// Compile-time assertion: *Client also satisfies provider.StreamingProvider.
var _ provider.StreamingProvider = (*Client)(nil)
