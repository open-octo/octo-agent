package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-octo/octo-agent/internal/agent"
	"github.com/open-octo/octo-agent/internal/config"
	"github.com/open-octo/octo-agent/internal/provider"
	"github.com/open-octo/octo-agent/internal/provider/anthropic"
	"github.com/open-octo/octo-agent/internal/provider/openai"
	"github.com/open-octo/octo-agent/internal/provider/responses"
)

func TestSender_PassesRequestThrough(t *testing.T) {
	fake := &mockProvider{reply: provider.Response{
		Content: "pong", Model: "m", StopReason: "end_turn",
	}}
	a := agent.New(sender{p: fake}, "claude-haiku-4-5-20251001")
	reply, err := a.Turn(context.Background(), "ping")
	if err != nil {
		t.Fatal(err)
	}
	if reply.Content != "pong" {
		t.Errorf("Content = %q, want pong", reply.Content)
	}
	if fake.gotReq.Model != "claude-haiku-4-5-20251001" {
		t.Errorf("model passed through = %q", fake.gotReq.Model)
	}
	if len(fake.gotReq.Messages) != 1 || fake.gotReq.Messages[0].Content != "ping" {
		t.Errorf("messages passed through = %+v", fake.gotReq.Messages)
	}
}

// NewSender must derive a thinking budget from ReasoningEffort when no explicit
// ThinkingBudget is given (the server path), so Anthropic-protocol legacy models
// (Kimi-for-coding, older Claude) actually enable thinking. An explicit budget
// wins.
func TestNewSender_DerivesThinkingBudgetFromEffort(t *testing.T) {
	cases := []struct {
		name          string
		effort        string
		explicitBudg  int
		wantThinkBudg int
	}{
		{"effort max, no explicit budget", "max", 0, 64000},
		{"effort high, no explicit budget", "high", 0, 32768},
		{"effort off → no thinking", "", 0, 0},
		{"explicit budget wins over effort", "low", 50000, 50000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := NewSender(SenderOptions{
				Provider:        "anthropic",
				APIKey:          "test-key",
				ReasoningEffort: c.effort,
				ThinkingBudget:  c.explicitBudg,
			})
			if err != nil {
				t.Fatalf("NewSender: %v", err)
			}
			got := s.(sender).thinkingBudget
			if got != c.wantThinkBudg {
				t.Errorf("thinkingBudget = %d, want %d", got, c.wantThinkBudg)
			}
		})
	}
}

// TestSender_LowEffort_CapsReasoningRegardlessOfOriginal guards the fix for a
// confirmed production failure: a session running reasoning_effort "max" paid
// the model's full reasoning budget for Suggest's throwaway call, reliably
// exceeding its timeout. sender.LowEffort() must always cap to "low" — never
// inherit whatever the session was actually configured with — and must leave
// the original sender (and its caller-visible reasoningEffort/thinkingBudget)
// untouched, since it's a value receiver returning a modified copy, not a
// mutation.
func TestSender_LowEffort_CapsReasoningRegardlessOfOriginal(t *testing.T) {
	for _, original := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		t.Run("from "+original, func(t *testing.T) {
			fake := &mockProvider{reply: provider.Response{Content: "ok"}}
			s := sender{p: fake, reasoningEffort: original, thinkingBudget: AnthropicThinkingBudget(original)}

			low := s.LowEffort()
			if _, err := low.SendMessages(context.Background(), "m", "", []agent.Message{agent.NewUserMessage("hi")}, 0); err != nil {
				t.Fatalf("SendMessages: %v", err)
			}
			if fake.gotReq.ReasoningEffort != "low" {
				t.Errorf("ReasoningEffort sent = %q, want %q", fake.gotReq.ReasoningEffort, "low")
			}
			if want := AnthropicThinkingBudget("low"); fake.gotReq.ThinkingBudget != want {
				t.Errorf("ThinkingBudget sent = %d, want %d", fake.gotReq.ThinkingBudget, want)
			}

			// The original sender must be unaffected (value receiver).
			if s.reasoningEffort != original {
				t.Errorf("original sender's reasoningEffort mutated: got %q, want %q", s.reasoningEffort, original)
			}
		})
	}
}

// TestSender_NoReasoning_DisablesReasoningRegardlessOfOriginal guards
// GenerateTitle's separate requirement: title generation needs no reasoning at
// all, so NoReasoning() must always disable it outright regardless of the
// session's configured effort, without mutating the original sender.
func TestSender_NoReasoning_DisablesReasoningRegardlessOfOriginal(t *testing.T) {
	for _, original := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		t.Run("from "+original, func(t *testing.T) {
			fake := &mockProvider{reply: provider.Response{Content: "ok"}}
			s := sender{p: fake, reasoningEffort: original, thinkingBudget: AnthropicThinkingBudget(original)}

			no := s.NoReasoning()
			if _, err := no.SendMessages(context.Background(), "m", "", []agent.Message{agent.NewUserMessage("hi")}, 0); err != nil {
				t.Fatalf("SendMessages: %v", err)
			}
			if fake.gotReq.ReasoningEffort != "" {
				t.Errorf("ReasoningEffort sent = %q, want %q (off)", fake.gotReq.ReasoningEffort, "")
			}
			if fake.gotReq.ThinkingBudget != 0 {
				t.Errorf("ThinkingBudget sent = %d, want %d", fake.gotReq.ThinkingBudget, 0)
			}

			// The original sender must be unaffected (value receiver).
			if s.reasoningEffort != original {
				t.Errorf("original sender's reasoningEffort mutated: got %q, want %q", s.reasoningEffort, original)
			}
		})
	}
}

// TestSender_ImplementsLowEffortSender is a compile-time-adjacent guard: if
// sender's method set ever drifts (e.g. LowEffort renamed or given a pointer
// receiver that breaks the value-type assertion agent.go relies on),
// GenerateTitle/Suggest would silently stop capping effort with no test
// failure elsewhere to catch it.
func TestSender_ImplementsLowEffortSender(t *testing.T) {
	var _ agent.LowEffortSender = sender{}
}

func TestSender_NilProvider(t *testing.T) {
	s := sender{p: nil}
	if _, err := s.SendMessages(context.Background(), "m", "", nil, 0); err == nil {
		t.Error("expected error for nil provider")
	}
}

func TestSender_ProviderError_Surfaces(t *testing.T) {
	fake := &mockProvider{err: errors.New("upstream boom")}
	s := sender{p: fake}
	_, err := s.SendMessages(context.Background(), "m", "", []agent.Message{agent.NewUserMessage("hi")}, 0)
	if err == nil || !strings.Contains(err.Error(), "upstream boom") {
		t.Errorf("expected upstream error, got: %v", err)
	}
}

// mockProvider implements provider.Provider for tests.
type mockProvider struct {
	reply  provider.Response
	err    error
	gotReq provider.Request
}

func (m *mockProvider) Name() string { return "mock" }

func (m *mockProvider) Send(_ context.Context, req provider.Request) (provider.Response, error) {
	m.gotReq = req
	return m.reply, m.err
}

// streamingMockProvider also implements provider.StreamingProvider so we can
// verify sender.StreamMessages picks the streaming path when the underlying
// provider supports it.
type streamingMockProvider struct {
	mockProvider
	deltas       []string
	thinkDeltas  []string
	streamReply  provider.Response
	streamCalled bool
	// onThinkingSet records whether the caller wired an OnThinking callback —
	// sender drops it when reasoning display is off.
	onThinkingSet bool
}

func (m *streamingMockProvider) SendStream(_ context.Context, req provider.Request, cb provider.StreamCallbacks) (provider.Response, error) {
	m.streamCalled = true
	m.gotReq = req
	m.onThinkingSet = cb.OnThinking != nil
	for _, d := range m.thinkDeltas {
		if cb.OnThinking != nil {
			cb.OnThinking(d)
		}
	}
	for _, d := range m.deltas {
		if cb.OnText != nil {
			cb.OnText(d)
		}
	}
	if m.err != nil {
		return provider.Response{}, m.err
	}
	return m.streamReply, nil
}

func TestSender_ReasoningSink_Gating(t *testing.T) {
	cases := []struct {
		name          string
		showReasoning bool
		onThinking    func(string)
		wantForwarded bool // whether the provider received a non-nil OnThinking
	}{
		{"on + handler → forwarded", true, func(string) {}, true},
		{"off → dropped", false, func(string) {}, false},
		{"on but nil handler → nil", true, nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &streamingMockProvider{
				thinkDeltas: []string{"reasoning"},
				streamReply: provider.Response{Content: "ok", StopReason: "end_turn"},
			}
			s := sender{p: fake, showReasoning: c.showReasoning}
			_, err := s.StreamMessages(
				context.Background(), "m", "",
				[]agent.Message{agent.NewUserMessage("hi")}, 0,
				func(string) {},
				c.onThinking,
			)
			if err != nil {
				t.Fatal(err)
			}
			if fake.onThinkingSet != c.wantForwarded {
				t.Errorf("provider OnThinking set = %v, want %v", fake.onThinkingSet, c.wantForwarded)
			}
		})
	}
}

func TestSender_StreamingPathPreferred(t *testing.T) {
	fake := &streamingMockProvider{
		deltas:      []string{"hi ", "there"},
		streamReply: provider.Response{Content: "hi there", Model: "m", StopReason: "end_turn"},
	}
	s := sender{p: fake}

	var got []string
	reply, err := s.StreamMessages(
		context.Background(), "m", "",
		[]agent.Message{agent.NewUserMessage("hi")}, 0,
		func(d string) { got = append(got, d) },
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !fake.streamCalled {
		t.Error("expected SendStream to be called when provider supports it")
	}
	if reply.Content != "hi there" {
		t.Errorf("Content = %q", reply.Content)
	}
	if len(got) != 2 || got[0] != "hi " || got[1] != "there" {
		t.Errorf("chunks = %v", got)
	}
}

func TestSender_StreamingFallback_NonStreamingProvider(t *testing.T) {
	// mockProvider only implements provider.Provider — not StreamingProvider.
	// sender.StreamMessages must fall back to Send and synthesise a single
	// onChunk call with the full content.
	fake := &mockProvider{reply: provider.Response{Content: "buffered"}}
	s := sender{p: fake}

	var got []string
	reply, err := s.StreamMessages(
		context.Background(), "m", "",
		[]agent.Message{agent.NewUserMessage("hi")}, 0,
		func(d string) { got = append(got, d) },
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Content != "buffered" {
		t.Errorf("Content = %q", reply.Content)
	}
	if len(got) != 1 || got[0] != "buffered" {
		t.Errorf("fallback should emit one chunk with full content; got %v", got)
	}
}

// TestBuildClient_PassesHeadersThrough verifies that the headers argument
// reaches the constructed provider client for both the anthropic and openai
// protocol branches.
func TestBuildClient_PassesHeadersThrough(t *testing.T) {
	headers := map[string]string{"X-Tenant-Id": "tenant-42"}

	p, err := buildClient(ProviderAnthropic, "test-key", "", "", headers, nil)
	if err != nil {
		t.Fatalf("buildClient(anthropic): %v", err)
	}
	ac, ok := p.(*anthropic.Client)
	if !ok {
		t.Fatalf("buildClient(anthropic) returned %T, want *anthropic.Client", p)
	}
	if ac.Headers["X-Tenant-Id"] != "tenant-42" {
		t.Errorf("anthropic client Headers = %+v, want X-Tenant-Id=tenant-42", ac.Headers)
	}

	p, err = buildClient("deepseek", "test-key", "", "", headers, nil)
	if err != nil {
		t.Fatalf("buildClient(deepseek): %v", err)
	}
	oc, ok := p.(*openai.Client)
	if !ok {
		t.Fatalf("buildClient(deepseek) returned %T, want *openai.Client", p)
	}
	if oc.Headers["X-Tenant-Id"] != "tenant-42" {
		t.Errorf("openai client Headers = %+v, want X-Tenant-Id=tenant-42", oc.Headers)
	}

	p, err = buildClient(ProviderOpenAI, "test-key", "", "", headers, nil)
	if err != nil {
		t.Fatalf("buildClient(openai): %v", err)
	}
	rc, ok := p.(*responses.Client)
	if !ok {
		t.Fatalf("buildClient(openai) returned %T, want *responses.Client", p)
	}
	if rc.Headers["X-Tenant-Id"] != "tenant-42" {
		t.Errorf("responses client Headers = %+v, want X-Tenant-Id=tenant-42", rc.Headers)
	}
}

// The OpenAI vendor speaks the Responses API only to api.openai.com itself; a
// redirected base URL keeps Chat Completions for compatible servers.
func TestBuildClient_OpenAIVendorProtocolByBaseURL(t *testing.T) {
	for _, base := range []string{"", "https://api.openai.com", "https://api.openai.com/", "https://api.openai.com/v1", "https://api.openai.com/v1/"} {
		p, err := buildClient(ProviderOpenAI, "test-key", base, "", nil, nil)
		if err != nil {
			t.Fatalf("buildClient(openai, %q): %v", base, err)
		}
		rc, ok := p.(*responses.Client)
		if !ok {
			t.Errorf("buildClient(openai, %q) returned %T, want *responses.Client", base, p)
			continue
		}
		if !rc.ClampMaxEffort {
			t.Errorf("buildClient(openai, %q): ClampMaxEffort = false, want true", base)
		}
	}

	p, err := buildClient(ProviderOpenAI, "test-key", "https://proxy.example/v1", "", nil, nil)
	if err != nil {
		t.Fatalf("buildClient(openai, proxy): %v", err)
	}
	oc, ok := p.(*openai.Client)
	if !ok {
		t.Fatalf("buildClient(openai, proxy) returned %T, want *openai.Client", p)
	}
	if oc.BaseURL != "https://proxy.example/v1" || oc.Dialect != openai.DialectOpenAI {
		t.Errorf("proxy client BaseURL = %q Dialect = %q", oc.BaseURL, oc.Dialect)
	}

	// A Custom endpoint pointed at api.openai.com keeps the protocol it chose.
	p, err = buildClient(ProviderCustom, "test-key", "https://api.openai.com", "openai", nil, nil)
	if err != nil {
		t.Fatalf("buildClient(custom): %v", err)
	}
	if _, ok := p.(*openai.Client); !ok {
		t.Errorf("buildClient(custom, openai) returned %T, want *openai.Client", p)
	}
	p, err = buildClient(ProviderCustom, "test-key", "https://opencode.ai/zen/go/v1", "openai-responses", nil, nil)
	if err != nil {
		t.Fatalf("buildClient(custom, openai-responses): %v", err)
	}
	if rc, ok := p.(*responses.Client); !ok || rc.ClampMaxEffort {
		t.Errorf("buildClient(custom, openai-responses) = %T (ClampMaxEffort must stay false)", p)
	}
}

// TestEntryConnectionOverrides_MatchingProviderAppliesBoth verifies that when
// the resolved provider matches the config entry's own provider, every
// connection setting is carried through.
func TestEntryConnectionOverrides_MatchingProviderAppliesBoth(t *testing.T) {
	entry := config.ModelEntry{
		Provider:       "custom",
		Protocol:       "anthropic",
		Headers:        map[string]string{"X-Tenant-Id": "abc"},
		RPM:            8,
		MaxConcurrency: 2,
	}
	conn := EntryConnectionOverrides("custom", entry)
	if conn.Protocol != "anthropic" {
		t.Errorf("protocol = %q, want anthropic", conn.Protocol)
	}
	if conn.Headers["X-Tenant-Id"] != "abc" {
		t.Errorf("headers = %+v, want X-Tenant-Id=abc", conn.Headers)
	}
	if conn.RPM != 8 || conn.MaxConcurrency != 2 {
		t.Errorf("rpm/max_concurrency = %d/%d, want 8/2", conn.RPM, conn.MaxConcurrency)
	}
}

// TestEntryConnectionOverrides_MismatchedProviderClearsBoth is the regression
// test for the bug caught in review: a resolved provider that differs from
// the config entry's own provider (e.g. a --provider flag or OCTO_PROVIDER
// env var picked a different vendor than the config's default entry, while
// still reusing that entry's API key) must NOT carry the entry's Protocol or
// Headers through — those belong to a different endpoint, and Headers in
// particular may override Authorization/x-api-key, so leaking it would send
// that value to the wrong provider's API. The rate limits go the same way:
// they bound a quota the mismatched vendor doesn't share.
func TestEntryConnectionOverrides_MismatchedProviderClearsBoth(t *testing.T) {
	entry := config.ModelEntry{
		Provider:       "custom",
		Protocol:       "anthropic",
		Headers:        map[string]string{"Authorization": "should-not-leak"},
		RPM:            8,
		MaxConcurrency: 2,
	}
	conn := EntryConnectionOverrides("openai", entry)
	if conn.Protocol != "" {
		t.Errorf("protocol = %q, want empty (provider mismatch)", conn.Protocol)
	}
	if conn.Headers != nil {
		t.Errorf("headers = %+v, want nil (provider mismatch must not leak entry's headers)", conn.Headers)
	}
	if conn.RPM != 0 || conn.MaxConcurrency != 0 {
		t.Errorf("rpm/max_concurrency = %d/%d, want 0/0 (provider mismatch)", conn.RPM, conn.MaxConcurrency)
	}
}

func TestNewSender_UnknownProvider(t *testing.T) {
	if _, err := NewSender(SenderOptions{Provider: "nope", APIKey: "k"}); err == nil {
		t.Error("expected error for unknown provider")
	}
}

func TestTestConnection_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", auth)
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		if req.Model != "gpt-4o-mini" {
			t.Errorf("model = %q, want gpt-4o-mini", req.Model)
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != "user" || req.Messages[0].Content != "hi" {
			t.Errorf("messages = %+v, want single user 'hi'", req.Messages)
		}
		if req.MaxTokens != 1 {
			t.Errorf("max_tokens = %d, want 1", req.MaxTokens)
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := TestConnection(ctx, ProviderOpenAI, "test-key", srv.URL, "gpt-4o-mini", "", nil); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
}

func TestTestConnection_AuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := TestConnection(ctx, ProviderOpenAI, "bad-key", srv.URL, "gpt-4o-mini", "", nil)
	if err == nil {
		t.Fatal("expected error for bad key")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error should mention 401: %v", err)
	}
}

func TestTestConnection_InvalidModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"model not found","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := TestConnection(ctx, ProviderOpenAI, "test-key", srv.URL, "unknown-model", "", nil)
	if err == nil {
		t.Fatal("expected error for unknown model")
	}
}

func TestTestConnection_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Slow response to trigger timeout
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := TestConnection(ctx, ProviderOpenAI, "test-key", srv.URL, "gpt-4o-mini", "", nil)
	if err == nil {
		t.Fatal("expected error for timeout")
	}
}

func TestTestConnection_EmptyKey(t *testing.T) {
	ctx := context.Background()
	if err := TestConnection(ctx, ProviderOpenAI, "", "http://localhost", "x", "", nil); err == nil {
		t.Error("expected error for empty key")
	}
}

func TestTestConnection_UnknownProvider(t *testing.T) {
	ctx := context.Background()
	if err := TestConnection(ctx, "nope", "k", "http://localhost", "x", "", nil); err == nil {
		t.Error("expected error for unknown provider")
	}
}

// A Custom OpenAI-protocol endpoint takes the dialect of the vendor whose
// endpoint its base URL is (trailing "/" or "/v1" ignored), and DialectAuto
// for any other URL, so effort isn't clamped to the generic shape.
func TestBuildClient_CustomEndpointDialect(t *testing.T) {
	cases := map[string]string{
		"https://api.deepseek.com":                          openai.DialectDeepSeek,
		"https://api.deepseek.com/v1":                       openai.DialectDeepSeek,
		"https://api.deepseek.com/v1/":                      openai.DialectDeepSeek,
		"https://dashscope.aliyuncs.com/compatible-mode/v1": openai.DialectBailian,
		"https://openrouter.ai/api/v1":                      openai.DialectOpenRouter,
		"https://llm-gateway.example.com":                   openai.DialectAuto,
		"http://localhost:4000/v1":                          openai.DialectAuto,
		"https://api.minimax.io":                            "minimax",
		"https://open.bigmodel.cn/api/paas/v4":              openai.DialectGLM,
	}
	for base, want := range cases {
		p, err := buildClient(ProviderCustom, "test-key", base, "openai", nil, nil)
		if err != nil {
			t.Fatalf("buildClient(custom, %q): %v", base, err)
		}
		oc, ok := p.(*openai.Client)
		if !ok {
			t.Fatalf("buildClient(custom, %q) returned %T, want *openai.Client", base, p)
		}
		if oc.Dialect != want {
			t.Errorf("buildClient(custom, %q).Dialect = %q, want %q", base, oc.Dialect, want)
		}
	}
}

// The built-in glm vendor gets the GLM dialect through its vendor id.
func TestBuildClient_GLMVendorDialect(t *testing.T) {
	p, err := buildClient("glm", "test-key", "", "", nil, nil)
	if err != nil {
		t.Fatalf("buildClient(glm): %v", err)
	}
	oc, ok := p.(*openai.Client)
	if !ok {
		t.Fatalf("buildClient(glm) returned %T, want *openai.Client", p)
	}
	if oc.Dialect != openai.DialectGLM {
		t.Errorf("buildClient(glm).Dialect = %q, want %q", oc.Dialect, openai.DialectGLM)
	}
}
