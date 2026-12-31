package openai

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestDialectForModel(t *testing.T) {
	cases := map[string]string{
		"deepseek-v4-pro":              DialectDeepSeek,
		"deepseek/deepseek-v4-flash":   DialectDeepSeek,
		"DeepSeek-Chat":                DialectDeepSeek,
		"deepseek-r1:32b":              "",
		"deepseek-r1-distill-qwen-32b": "",
		"qwen3.7-plus":                 DialectBailian,
		"dashscope/qwen3.7-plus":       DialectBailian,
		"qwq-plus":                     "",
		"kimi-k2.5":                    DialectKimi,
		"kimi-k3.2-flash":              DialectKimi,
		"k3.1-pro":                     DialectKimi,
		"glm-5.4":                      DialectGLM,
		"zai/glm-5.2":                  DialectGLM,
		"gpt-5.4":                      "",
		"glm-5.4-abliterated":          DialectGLM,
		"my-fast-model":                "",
		"":                             "",
	}
	for model, want := range cases {
		if got := DialectForModel(model); got != want {
			t.Errorf("DialectForModel(%q) = %q, want %q", model, got, want)
		}
	}
}

// DialectAuto is no longer the Custom-endpoint default, but remains an opt-in:
// it still infers known families, while an unknown model falls through to the
// generic shape and keeps the requested effort verbatim.
func TestAutoDialectOptIn(t *testing.T) {
	for _, stream := range []bool{false, true} {
		gen := captureRequestModel(t, DialectAuto, "gpt-6.1-sol", "max", stream)
		if gen.ReasoningEffort != "max" || gen.Thinking != nil {
			t.Errorf("stream=%v auto generic: effort=%q thinking=%+v, want max + no thinking",
				stream, gen.ReasoningEffort, gen.Thinking)
		}
		glm := captureRequestModel(t, DialectAuto, "glm-5.4", "max", stream)
		if glm.ReasoningEffort != "max" || glm.Thinking == nil || glm.Thinking.Type != "enabled" {
			t.Errorf("stream=%v auto glm: effort=%q thinking=%+v, want max + enabled",
				stream, glm.ReasoningEffort, glm.Thinking)
		}
	}
}

// DialectAuto's step-down re-applies the inferred dialect on every rung; a
// rung that folds to the same wire value as the rejected one is skipped
// instead of being retried. GLM-5.4 folds xhigh to max, so max → xhigh only
// costs one request, then high succeeds.
func TestAutoDialect_StepDownSkipsFoldedDuplicate(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		if got.ReasoningEffort == "max" {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported value","type":"invalid_request_error","param":"reasoning_effort"}}`
		}
		return 0, ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, DialectAuto)

	if err := runEffortRequest(sessionCtx("s-auto-glm"), t, c, "glm-5.4", "max", false); err != nil {
		t.Fatalf("request: %v", err)
	}
	_, efforts := rec.snapshot()
	want := []string{"max", "high"}
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts = %v, want %v", efforts, want)
	}
}

// An OpenAI-shaped error can name the rejected field in `param` without using
// the word "effort" in its human message; that must still trigger the step-down.
func TestGenericEndpoint_EffortRejectionByParam(t *testing.T) {
	resetEffortCaps()
	t.Cleanup(resetEffortCaps)
	rec := &effortRecorder{reject: func(got apiRequest) (int, string) {
		if got.ReasoningEffort == "max" {
			return http.StatusBadRequest, `{"error":{"message":"Unsupported value","type":"invalid_request_error","param":"reasoning_effort"}}`
		}
		return 0, ""
	}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	c := newEffortClient(t, srv, "")

	if err := runEffortRequest(sessionCtx("s-param"), t, c, "my-model", "max", false); err != nil {
		t.Fatalf("request: %v", err)
	}
	_, efforts := rec.snapshot()
	want := []string{"max", "xhigh"}
	if !reflect.DeepEqual(efforts, want) {
		t.Errorf("efforts = %v, want %v", efforts, want)
	}
}
