package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/open-octo/octo-agent/internal/agent"
)

// effortLadder lists octo's reasoning-effort levels from strongest to weakest.
// The empty string is the last rung — omit the field entirely — for backends
// that accept none of the values.
var effortLadder = []string{"max", "xhigh", "high", "medium", "low", ""}

// effortRank returns the index of effort on effortLadder (0 = strongest), or
// -1 when effort is not a ladder level.
func effortRank(effort string) int {
	for i, e := range effortLadder {
		if e == effort {
			return i
		}
	}
	return -1
}

// nextLowerEffort returns the rung below effort, or false when effort is
// already the weakest level (or not a ladder level).
func nextLowerEffort(effort string) (string, bool) {
	i := effortRank(effort)
	if i < 0 || i+1 >= len(effortLadder) {
		return "", false
	}
	return effortLadder[i+1], true
}

// weakerEffort returns whichever of a and b sits lower on effortLadder. When
// either value is not a ladder level it returns a unchanged.
func weakerEffort(a, b string) string {
	ai, bi := effortRank(a), effortRank(b)
	if ai < 0 || bi < 0 || ai >= bi {
		return a
	}
	return b
}

// effortCapKey identifies one conversation's learned effort ceiling for one
// model on one endpoint. It is scoped by conversation (the upstream session id
// in ctx) rather than by model alone: behind a gateway that fronts several
// upstreams under one model name, one upstream may lack the top tier while the
// others accept it, and a cap learned by one conversation must not downgrade
// every other conversation. It also keeps the effort the conversation actually
// sends equal to the level its UI shows.
type effortCapKey struct {
	session  string
	endpoint string
	model    string
}

// effortCaps remembers the strongest reasoning effort a conversation has
// accepted for a model after a rejection-driven step-down. An empty value
// means every level was rejected and the field must be omitted. Process-wide
// because clients are rebuilt per session/turn.
var effortCaps sync.Map // map[effortCapKey]string

// ForgetReasoningEffortCaps drops the remembered caps for sessionID, or every
// session's when sessionID is "". Call it when the user changes the reasoning
// effort level so the next request probes the newly requested level from
// scratch instead of being capped by an earlier step-down.
func ForgetReasoningEffortCaps(sessionID string) {
	effortCaps.Range(func(k, _ any) bool {
		key, ok := k.(effortCapKey)
		if ok && (sessionID == "" || key.session == sessionID) {
			effortCaps.Delete(k)
		}
		return true
	})
}

func learnedEffortCap(session, endpointURL, model string) (string, bool) {
	if session == "" {
		return "", false
	}
	v, ok := effortCaps.Load(effortCapKey{session: session, endpoint: endpointURL, model: model})
	if !ok {
		return "", false
	}
	return v.(string), true
}

func rememberEffortCap(session, endpointURL, model, effort string) {
	if session == "" {
		return
	}
	effortCaps.Store(effortCapKey{session: session, endpoint: endpointURL, model: model}, effort)
}

// httpError is a non-2xx upstream response. The typed fields let callers
// classify recoverable request errors — notably a 400 rejecting the
// reasoning_effort value — without matching the formatted error string.
type httpError struct {
	status  int
	errType string
	param   string // upstream apiError param; the field the request was rejected on
	message string // upstream apiError message; empty when the body is not a JSON apiError
	raw     string // raw body, used when message is empty
}

// Error renders the same text the package produced before httpError existed.
func (e *httpError) Error() string {
	if e.message != "" {
		return fmt.Sprintf("openai: HTTP %d (%s): %s", e.status, e.errType, e.message)
	}
	return fmt.Sprintf("openai: HTTP %d: %s", e.status, e.raw)
}

// newHTTPError converts a non-2xx response body into an *httpError.
func newHTTPError(status int, body []byte) *httpError {
	e := &httpError{status: status, raw: string(body)}
	var apiErr apiError
	if jerr := json.Unmarshal(body, &apiErr); jerr == nil && apiErr.Error.Message != "" {
		e.errType = apiErr.Error.Type
		e.param = apiErr.Error.Param
		e.message = apiErr.Error.Message
	}
	return e
}

// isEffortRejection reports whether err is an upstream 400/422 rejecting the
// reasoning-effort value. A structured error names the field in `param`; older
// or unstructured backends only name it (or the word "effort") in the message.
// Unrelated request errors are left alone.
func isEffortRejection(err error) bool {
	var he *httpError
	if !errors.As(err, &he) {
		return false
	}
	if he.status != http.StatusBadRequest && he.status != http.StatusUnprocessableEntity {
		return false
	}
	if he.param != "" {
		return strings.Contains(strings.ToLower(he.param), "effort")
	}
	return strings.Contains(strings.ToLower(he.message+" "+he.raw), "effort")
}

// negotiatesReasoning reports whether the request should use the step-down
// cascade. The generic shape always does; DialectAuto does too even when it
// resolves a known family, so per-dialect folding (GLM/Kimi) happens on every
// rung. Built-in vendors with an explicit dialect keep their existing single
// shot.
func (c *Client) negotiatesReasoning(model string) bool {
	if c.Dialect == DialectAuto {
		return true
	}
	return !c.shapesReasoning(model)
}

// reasoningSignature describes the reasoning fields applyReasoning would send
// for effort, without mutating body. The negotiator uses it to skip a rung
// whose fold produces the same wire value as the previous one (e.g. GLM xhigh
// and max both map to max).
func (c *Client) reasoningSignature(body *apiRequest, effort string) string {
	probe := *body
	probe.ReasoningEffort = ""
	probe.Reasoning = nil
	probe.Thinking = nil
	probe.EnableThinking = nil
	probe.ThinkingBudget = 0
	c.applyReasoning(&probe, effort)
	thinking := ""
	if probe.Thinking != nil {
		thinking = probe.Thinking.Type
	}
	enabled := -1
	if probe.EnableThinking != nil {
		if *probe.EnableThinking {
			enabled = 1
		} else {
			enabled = 0
		}
	}
	reasoning := ""
	if probe.Reasoning != nil {
		reasoning = probe.Reasoning.Effort
	}
	return fmt.Sprintf("%s|%s|%s|%d|%d", probe.ReasoningEffort, thinking, reasoning, probe.ThinkingBudget, enabled)
}

// negotiateReasoning applies effort to body and invokes attempt, which builds
// the payload and performs one request attempt for that effort.
//
// The generic OpenAI-compatible shape and DialectAuto forward the requested
// effort verbatim (Auto still lets its inferred dialect fold it); if the
// upstream answers 400/422 rejecting the value, the request is retried one
// rung lower (max → xhigh → high → medium → low → omitted) until one is
// accepted. Rungs that a dialect folds to the same wire value are skipped.
// Built-in vendors with an explicit dialect keep their single attempt. The
// accepted rung is remembered for this conversation and model so later calls
// skip the rejected rungs; other conversations sharing the model are
// unaffected.
//
// Whenever the effort actually sent differs from requested — a remembered cap
// or a fresh step-down — onAdjusted (if non-nil) is called once with both
// levels so callers can keep the displayed level honest. Any other error is
// returned unchanged.
func negotiateReasoning[T any](
	ctx context.Context,
	c *Client,
	body *apiRequest,
	requested string,
	onAdjusted func(requested, used string),
	attempt func(effort string) (T, error),
) (T, error) {
	if requested == "" || !c.negotiatesReasoning(body.Model) {
		return attempt(requested)
	}
	session := agent.UpstreamSessionIDFrom(ctx)
	effort := requested
	if cap, ok := learnedEffortCap(session, c.endpointURL(), body.Model); ok {
		effort = weakerEffort(effort, cap)
	}
	downgraded := false
	seen := map[string]bool{}
	var lastResult T
	var lastErr error
	for {
		sig := c.reasoningSignature(body, effort)
		if seen[sig] {
			next, ok := nextLowerEffort(effort)
			if !ok {
				return lastResult, lastErr
			}
			effort = next
			downgraded = true
			continue
		}
		seen[sig] = true
		result, err := attempt(effort)
		lastResult, lastErr = result, err
		if err == nil {
			if effort != requested {
				if downgraded {
					rememberEffortCap(session, c.endpointURL(), body.Model, effort)
				}
				if onAdjusted != nil {
					onAdjusted(requested, effort)
				}
			}
			return result, nil
		}
		if !isEffortRejection(err) {
			return result, err
		}
		next, ok := nextLowerEffort(effort)
		if !ok {
			return result, err
		}
		slog.Info("openai: reasoning effort rejected; trying a lower level",
			"model", body.Model, "effort", effort, "next", next)
		effort = next
		downgraded = true
	}
}
