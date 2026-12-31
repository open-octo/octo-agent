package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/provider"
)

// resetEffortCaps clears the package-level remembered caps so test cases stay
// independent.
func resetEffortCaps() {
	effortCaps.Range(func(k, _ any) bool {
		effortCaps.Delete(k)
		return true
	})
}

// effortRecorder is an httptest handler that records the reasoning_effort each
// request carried and optionally rejects a request with a non-2xx response.
type effortRecorder struct {
	mu       sync.Mutex
	efforts  []string
	requests int
	stream   bool
	reject   func(got apiRequest) (status int, body string)
}

func (r *effortRecorder) handler(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	var got apiRequest
	if err := json.Unmarshal(body, &got); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.requests++
	r.efforts = append(r.efforts, got.ReasoningEffort)
	reject, stream := r.reject, r.stream
	r.mu.Unlock()
	if reject != nil {
		if status, respBody := reject(got); status != 0 {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, respBody)
			return
		}
	}
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}]}`+"\n\n")
		return
	}
	_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","model":"` + got.Model +
		`","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
}

func (r *effortRecorder) snapshot() (int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests, append([]string(nil), r.efforts...)
}

func sessionCtx(session string) context.Context {
	return agent.WithUpstreamSessionID(context.Background(), session)
}

func effortRequest(model, effort string) provider.Request {
	return provider.Request{
		Model:           model,
		Messages:        []agent.Message{agent.NewUserMessage("hi")},
		ReasoningEffort: effort,
	}
}

func runEffortRequestWith(ctx context.Context, t *testing.T, c *Client, req provider.Request, stream bool) error {
	t.Helper()
	if stream {
		_, err := c.SendStream(ctx, req, provider.StreamCallbacks{})
		return err
	}
	_, err := c.Send(ctx, req)
	return err
}

func runEffortRequest(ctx context.Context, t *testing.T, c *Client, model, effort string, stream bool) error {
	t.Helper()
	return runEffortRequestWith(ctx, t, c, effortRequest(model, effort), stream)
}

func newEffortClient(t *testing.T, srv *httptest.Server, dialect string) *Client {
	t.Helper()
	c, err := New("k")
	if err != nil {
		t.Fatal(err)
	}
	c.BaseURL = srv.URL
	c.Dialect = dialect
	return c
}

// A Custom endpoint (generic shape, Dialect == "") must send the user's chosen
// effort — "max" — verbatim instead of clamping it to "high". Regression test
// for the agent2api/gpt-6.1-sol report.
func TestGenericEndpoint_SendsMaxVerbatim(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	for _, stream := range []bool{false, true} {
		rec := &effortRecorder{stream: stream}
		srv := httptest.NewServer(http.HandlerFunc(rec.handler))
		c := newEffortClient(t, srv, "")

		if err := runEffortRequest(sessionCtx("s-max"), t, c, "gpt-6.1-sol", "max", stream); err != nil {
			t.Fatalf("stream=%v: request: %v", stream, err)
		}
		n, efforts := rec.snapshot()
		if n != 1 || len(efforts) != 1 || efforts[0] != "max" {
			t.Errorf("stream=%v: requests=%d efforts=%v, want a single request with max", stream, n, efforts)
		}
		srv.Close()
	}
}

// Custom endpoints never infer a vendor dialect from the model id: even ids
// that match a built-in family (deepseek, glm, qwen, kimi) get the generic
// flat reasoning_effort shape, with no thinking toggle / enable_thinking /
// nested reasoning object.
func TestCustomEndpoint_DoesNotInferVendorDialect(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	for _, model := range []string{"deepseek-v4-pro", "deepseek-v4.1-flash-abliterated", "glm-5.4", "glm-5.4-abliterated", "qwen3.7-plus", "qwen4-35b-abliterated", "k3", "kimi-k3.1-pro-abliterated", "zai/glm-5.2"} {
		rec := &effortRecorder{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var got apiRequest
			if err := json.Unmarshal(body, &got); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if got.ReasoningEffort != "max" || got.Thinking != nil || got.EnableThinking != nil || got.Reasoning != nil {
				t.Errorf("%s: got effort=%q thinking=%+v enable_thinking=%v reasoning=%+v, want generic max only",
					model, got.ReasoningEffort, got.Thinking, got.EnableThinking, got.Reasoning)
			}
			rec.mu.Lock()
			rec.efforts = append(rec.efforts, got.ReasoningEffort)
			rec.mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","model":"` + got.Model +
				`","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
		}))
		c := newEffortClient(t, srv, "")
		if err := runEffortRequest(sessionCtx("s-generic"), t, c, model, "max", false); err != nil {
			t.Fatalf("%s: request: %v", model, err)
		}
		if _, efforts := rec.snapshot(); len(efforts) != 1 || efforts[0] != "max" {
			t.Errorf("%s: efforts=%v, want [max]", model, efforts)
		}
		srv.Close()
	}
}

// A generic endpoint that rejects the requested effort (400 naming the field)
// must be retried one rung lower until one is accepted. The accepted level is
// remembered for that conversation only — a second conversation sharing the
// model still probes max — and reported to OnReasoningEffortAdjusted (also on
// later calls served from the remembered cap).
func TestGenericEndpoint_DowngradesOnEffortRejection(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	for _, stream := range []bool{false, true} {
		resetEffortCaps()
		rec := &effortRecorder{stream: stream, reject: func(got apiRequest) (int, string) {
			if got.ReasoningEffort == "max" || got.ReasoningEffort == "xhigh" {
				return http.StatusBadRequest, `{"error":{"message":"Invalid value for 'reasoning_effort': '` + got.ReasoningEffort +
					`' is not supported with this model. Supported values are: 'low', 'medium', 'high'.","type":"invalid_request_error"}}`
			}
			return 0, ""
		}}
		srv := httptest.NewServer(http.HandlerFunc(rec.handler))
		c := newEffortClient(t, srv, "")

		var adjustments []string
		onAdj := func(requested, used string) { adjustments = append(adjustments, requested+">"+used) }

		s1 := sessionCtx("s-1")
		req := effortRequest("gpt-5.4", "max")
		req.OnReasoningEffortAdjusted = onAdj
		if err := runEffortRequestWith(s1, t, c, req, stream); err != nil {
			t.Fatalf("stream=%v: first request: %v", stream, err)
		}
		_, efforts := rec.snapshot()
		want := []string{"max", "xhigh", "high"}
		if !reflect.DeepEqual(efforts, want) {
			t.Errorf("stream=%v: efforts = %v, want %v", stream, efforts, want)
		}
		if !reflect.DeepEqual(adjustments, []string{"max>high"}) {
			t.Errorf("stream=%v: adjustments = %v, want [max>high]", stream, adjustments)
		}

		// Second call in the same conversation goes straight to the remembered
		// cap and still reports the adjustment.
		req2 := effortRequest("gpt-5.4", "max")
		req2.OnReasoningEffortAdjusted = onAdj
		if err := runEffortRequestWith(s1, t, c, req2, stream); err != nil {
			t.Fatalf("stream=%v: second request: %v", stream, err)
		}
		_, efforts = rec.snapshot()
		want = append(want, "high")
		if !reflect.DeepEqual(efforts, want) {
			t.Errorf("stream=%v: efforts after cached call = %v, want %v", stream, efforts, want)
		}
		if !reflect.DeepEqual(adjustments, []string{"max>high", "max>high"}) {
			t.Errorf("stream=%v: adjustments = %v, want the adjustment reported on the cached call too", stream, adjustments)
		}

		// A weaker level than the cap passes through unchanged.
		reqLow := effortRequest("gpt-5.4", "low")
		reqLow.OnReasoningEffortAdjusted = onAdj
		if err := runEffortRequestWith(s1, t, c, reqLow, stream); err != nil {
			t.Fatalf("stream=%v: low request: %v", stream, err)
		}
		_, efforts = rec.snapshot()
		want = append(want, "low")
		if !reflect.DeepEqual(efforts, want) {
			t.Errorf("stream=%v: efforts after low request = %v, want %v", stream, efforts, want)
		}
		if len(adjustments) != 2 {
			t.Errorf("stream=%v: a level below the cap must not report an adjustment: %v", stream, adjustments)
		}

		// Another conversation sharing the endpoint+model is not capped by s-1.
		reqOther := effortRequest("gpt-5.4", "max")
		if err := runEffortRequestWith(sessionCtx("s-2"), t, c, reqOther, stream); err != nil {
			t.Fatalf("stream=%v: other session request: %v", stream, err)
		}
		_, efforts = rec.snapshot()
		want = append(want, "max", "xhigh", "high")
		if !reflect.DeepEqual(efforts, want) {
			t.Errorf("stream=%v: efforts after other session = %v, want %v", stream, efforts, want)
		}

		// Forgetting s-1's caps makes it probe max again.
		ForgetReasoningEffortCaps("s-1")
		if err := runEffortRequest(s1, t, c, "gpt-5.4", "max", stream); err != nil {
			t.Fatalf("stream=%v: forgotten-cap request: %v", stream, err)
		}
		_, efforts = rec.snapshot()
		want = append(want, "max", "xhigh", "high")
		if !reflect.DeepEqual(efforts, want) {
			t.Errorf("stream=%v: efforts after forget = %v, want %v", stream, efforts, want)
		}
		srv.Close()
	}
}

// When every effort value is rejected, the last rung omits reasoning_effort
// entirely, that omission is remembered for the conversation, and the callback
// reports the empty used level.
func TestGenericEndpoint_DowngradesToOmittedEffort(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		if got.ReasoningEffort != "" {
			return http.StatusBadRequest, `{"error":{"message":"reasoning_effort is not supported for this model","type":"invalid_request_error"}}`
		}
		return 0, ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, "")
	ctx := sessionCtx("s-omit")

	var used []string
	req := effortRequest("plain-chat", "max")
	req.OnReasoningEffortAdjusted = func(requested, got string) { used = append(used, requested+">"+got) }
	if err := runEffortRequestWith(ctx, t, c, req, false); err != nil {
		t.Fatalf("request: %v", err)
	}
	_, efforts := rec.snapshot()
	want := []string{"max", "xhigh", "high", "medium", "low", ""}
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts = %v, want %v", efforts, want)
	}
	if !reflect.DeepEqual(used, []string{"max>"}) {
		t.Errorf("adjustments = %q, want [max>] (empty used = omitted)", used)
	}

	if err := runEffortRequest(ctx, t, c, "plain-chat", "max", false); err != nil {
		t.Fatalf("second request: %v", err)
	}
	_, efforts = rec.snapshot()
	want = append(want, "")
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts after cached call = %v, want %v", efforts, want)
	}
}

// A 400 that does not mention the effort field is not an effort rejection: the
// error surfaces unchanged after a single attempt.
func TestGenericEndpoint_UnrelatedBadRequestIsNotRetried(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(apiRequest) (int, string) {
		return http.StatusBadRequest, `{"error":{"message":"This model's maximum context length is 128000 tokens.","type":"invalid_request_error"}}`
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, "")

	err := runEffortRequest(sessionCtx("s-unrelated"), t, c, "my-model", "max", false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "maximum context length") {
		t.Fatalf("err = %v, want the upstream 400 passed through", err)
	}
	n, efforts := rec.snapshot()
	if n != 1 || len(efforts) != 1 || efforts[0] != "max" {
		t.Errorf("requests=%d efforts=%v, want one attempt with max", n, efforts)
	}
}

// FastAPI-style backends answer an invalid enum with 422 and a non-apiError
// body; that is still an effort rejection and negotiates.
func TestGenericEndpoint_422EffortRejectionIsNegotiated(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		if got.ReasoningEffort == "max" {
			return http.StatusUnprocessableEntity, `{"detail":[{"msg":"reasoning_effort must be one of low, medium, high"}]}`
		}
		return 0, ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, "")

	if err := runEffortRequest(sessionCtx("s-422"), t, c, "my-model", "max", false); err != nil {
		t.Fatalf("request: %v", err)
	}
	_, efforts := rec.snapshot()
	want := []string{"max", "xhigh"}
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts = %v, want %v", efforts, want)
	}
}

// A named vendor without a dialect of its own (Dialect holds its id, e.g.
// "xai") still takes the generic shape, so it negotiates too.
func TestUnknownNamedVendorDialect_Negotiates(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		if got.ReasoningEffort == "max" {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported value: 'reasoning_effort' cannot be 'max'","type":"invalid_request_error"}}`
		}
		return 0, ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, "xai")

	if err := runEffortRequest(sessionCtx("s-xai"), t, c, "grok-4.5", "max", false); err != nil {
		t.Fatalf("request: %v", err)
	}
	_, efforts := rec.snapshot()
	want := []string{"max", "xhigh"}
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts = %v, want %v", efforts, want)
	}
}

// Known dialects shape the effort themselves and never negotiate: the vendor
// mapping is applied once and a rejection comes back as an error.
func TestKnownDialect_RejectedEffortIsNotNegotiated(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		return http.StatusBadRequest, `{"error":{"message":"Invalid value for 'reasoning_effort': '` + got.ReasoningEffort + `'","type":"invalid_request_error"}}`
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, DialectOpenAI)

	var adjustments []string
	req := effortRequest("gpt-5.4", "max")
	req.OnReasoningEffortAdjusted = func(requested, used string) {
		adjustments = append(adjustments, requested+">"+used)
	}
	if err := runEffortRequestWith(sessionCtx("s-known"), t, c, req, false); err == nil {
		t.Fatal("want an error: known dialects do not negotiate")
	}
	_, efforts := rec.snapshot()
	if len(efforts) != 1 || efforts[0] != "xhigh" {
		t.Errorf("efforts = %v, want one attempt with xhigh (DialectOpenAI mapping)", efforts)
	}
	if len(adjustments) != 0 {
		t.Errorf("adjustments = %v, want none for a known dialect", adjustments)
	}
}

func TestEffortLadder(t *testing.T) {
	steps := []string{"max", "xhigh", "high", "medium", "low", ""}
	for i := 0; i+1 < len(steps); i++ {
		got, ok := nextLowerEffort(steps[i])
		if !ok || got != steps[i+1] {
			t.Errorf("nextLowerEffort(%q) = %q, %v; want %q, true", steps[i], got, ok, steps[i+1])
		}
	}
	if _, ok := nextLowerEffort(""); ok {
		t.Error("nextLowerEffort(\"\") should have no lower rung")
	}
	if _, ok := nextLowerEffort("bogus"); ok {
		t.Error("nextLowerEffort(bogus) should have no lower rung")
	}
	for _, tc := range []struct{ a, b, want string }{
		{"max", "high", "high"},
		{"low", "high", "low"},
		{"medium", "", ""},
		{"", "max", ""},
		{"bogus", "high", "bogus"},
	} {
		if got := weakerEffort(tc.a, tc.b); got != tc.want {
			t.Errorf("weakerEffort(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
