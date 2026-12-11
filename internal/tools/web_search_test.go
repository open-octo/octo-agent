package tools

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// swapEndpoint replaces a backend endpoint var for the duration of the
// test, restoring it on cleanup. Saves a t.Cleanup boilerplate at every
// test site.
func swapEndpoint(t *testing.T, target *string, value string) {
	t.Helper()
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

// clearSearchEnv unsets every backend env var so a test starts from a
// known "zero-key" state, then restores them on cleanup.
func clearSearchEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"DEEPSEEK_API_KEY", "BRAVE_SEARCH_API_KEY", "TAVILY_API_KEY", "SERPER_API_KEY", "KEENABLE_API_KEY"} {
		t.Setenv(k, "")
	}
}

// resetDDGCooldown ensures the per-process DDG cooldown isn't tripped
// from an earlier test. Without this, the second test in a run can
// skip DDG and silently fail the assertion.
func resetDDGCooldown() {
	ddgCooldown.mu.Lock()
	ddgCooldown.until = time.Time{}
	ddgCooldown.mu.Unlock()
}

func TestWebSearch_BravePreferred(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("BRAVE_SEARCH_API_KEY", "test-key")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Subscription-Token") != "test-key" {
			t.Errorf("Brave header missing/wrong: %q", r.Header.Get("X-Subscription-Token"))
		}
		_, _ = w.Write([]byte(`{"web":{"results":[
			{"title":"R1","url":"https://r1","description":"desc1"},
			{"title":"R2","url":"https://r2","description":"desc2"}
		]}}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &braveEndpoint, srv.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{
		"query": "go generics",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp WebSearchResponse
	if err := json.Unmarshal([]byte(out.Text), &resp); err != nil {
		t.Fatalf("output isn't valid JSON: %v\n%s", err, out.Text)
	}
	if resp.Provider != "brave" {
		t.Errorf("Provider = %q, want 'brave'", resp.Provider)
	}
	if len(resp.Results) != 2 || resp.Results[0].URL != "https://r1" {
		t.Errorf("results = %+v", resp.Results)
	}
	ui, ok := out.UI.(map[string]any)
	if !ok {
		t.Fatalf("UI payload = %T, want map", out.UI)
	}
	if ui["type"] != "web_search" || ui["query"] != "go generics" || ui["total"] != 2 {
		t.Errorf("UI payload = %+v", ui)
	}
}

// TestWebSearch_BraveGzipResponse reproduces the real Brave API, which honours
// gzip. The transport must transparently decompress; manually setting
// Accept-Encoding (the prior bug) disables that and fails the decode.
func TestWebSearch_BraveGzipResponse(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("BRAVE_SEARCH_API_KEY", "test-key")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, _ = gz.Write([]byte(`{"web":{"results":[{"title":"G1","url":"https://g1","description":"d"}]}}`))
		_ = gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()
	swapEndpoint(t, &braveEndpoint, srv.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{
		"query": "gzip handling",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp WebSearchResponse
	if err := json.Unmarshal([]byte(out.Text), &resp); err != nil {
		t.Fatalf("output isn't valid JSON: %v\n%s", err, out.Text)
	}
	if resp.Provider != "brave" || len(resp.Results) != 1 || resp.Results[0].URL != "https://g1" {
		t.Errorf("gzip Brave response not decoded: provider=%q results=%+v", resp.Provider, resp.Results)
	}
}

func TestWebSearch_TavilyWhenBraveAbsent(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("TAVILY_API_KEY", "tk")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"api_key":"tk"`) {
			t.Errorf("Tavily key not in body: %s", body)
		}
		_, _ = w.Write([]byte(`{"results":[{"title":"T1","url":"https://t1","content":"hi"}]}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &tavilyEndpoint, srv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Provider != "tavily" || len(resp.Results) != 1 || resp.Results[0].URL != "https://t1" {
		t.Errorf("unexpected: %+v", resp)
	}
}

func TestWebSearch_SerperWhenOnlySerperSet(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("SERPER_API_KEY", "sk")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "sk" {
			t.Errorf("Serper key header wrong: %q", r.Header.Get("X-API-KEY"))
		}
		_, _ = w.Write([]byte(`{"organic":[{"title":"S1","link":"https://s1","snippet":"sn"}]}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &serperEndpoint, srv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Provider != "serper" || resp.Results[0].URL != "https://s1" {
		t.Errorf("unexpected: %+v", resp)
	}
}

func TestWebSearch_KeenableWhenOnlyKeenableSet(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("KEENABLE_API_KEY", "kk")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "kk" {
			t.Errorf("Keenable key header wrong: %q", r.Header.Get("X-API-Key"))
		}
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Query            string `json:"query"`
			MaxResults       int    `json:"max_results"`
			SnippetMaxLength int    `json:"snippet_max_length"`
			DisableCards     bool   `json:"disable_cards"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("Keenable body is not valid JSON: %v", err)
		}
		if req.Query != "x" || req.MaxResults != 5 || req.SnippetMaxLength != keenableSnippetMaxRunes || !req.DisableCards {
			t.Errorf("Keenable request wrong: %+v", req)
		}
		_, _ = w.Write([]byte(`{"query":"x","mode":"pro","results":[` +
			`{"title":"K1","url":"https://k1","description":"","snippet":"first page text"},` +
			`{"title":"K2","url":"https://k2","description":"","snippet":"second page text"},` +
			`{"title":"no url","url":""}]}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &keenableEndpoint, srv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Provider != "keenable" || len(resp.Results) != 2 {
		t.Fatalf("unexpected: %+v", resp)
	}
	if resp.Results[0].Snippet != "first page text" || resp.Results[1].Snippet != "second page text" {
		t.Errorf("snippet mapping wrong: %+v", resp.Results)
	}
}

func TestWebSearch_KeenableRanksAfterOtherKeys(t *testing.T) {
	clearSearchEnv(t)
	t.Setenv("KEENABLE_API_KEY", "kk")
	if got := WebSearchKeyedBackend(); got != "keenable" {
		t.Errorf("keenable only: got %q, want \"keenable\"", got)
	}
	t.Setenv("SERPER_API_KEY", "sk")
	if got := WebSearchKeyedBackend(); got != "serper" {
		t.Errorf("serper + keenable: got %q, want \"serper\"", got)
	}
	if got := WebSearchKeyEnvVar("keenable"); got != "KEENABLE_API_KEY" {
		t.Errorf("WebSearchKeyEnvVar(keenable) = %q", got)
	}
	if WebSearchIsScrapedBackend("keenable") {
		t.Error("keenable should not be a scrape backend")
	}
}

func TestWebSearch_FallsBackToDDG(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()

	// DDG HTML with one well-formed result block.
	ddgHTML := `
		<html><body>
			<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.com%2Fhit&amp;rut=abc">Example Site</a>
			<a class="result__snippet" href="//x">This is a sample snippet.</a>
		</body></html>
	`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(ddgHTML))
	}))
	defer srv.Close()
	swapEndpoint(t, &ddgEndpoint, srv.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "test"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp WebSearchResponse
	if err := json.Unmarshal([]byte(out.Text), &resp); err != nil {
		t.Fatalf("decode: %v\n%s", err, out.Text)
	}
	if resp.Provider != "duckduckgo" {
		t.Errorf("Provider = %q, want 'duckduckgo'", resp.Provider)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("results = %+v", resp.Results)
	}
	if resp.Results[0].URL != "https://example.com/hit" {
		t.Errorf("URL = %q", resp.Results[0].URL)
	}
	if !strings.Contains(resp.Results[0].Snippet, "sample snippet") {
		t.Errorf("snippet = %q", resp.Results[0].Snippet)
	}
}

func TestWebSearch_FallsBackToBing_WhenDDGReturnsZero(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()

	ddgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>no results</html>"))
	}))
	defer ddgSrv.Close()
	swapEndpoint(t, &ddgEndpoint, ddgSrv.URL)

	bingHTML := `
		<html><body>
			<li class="b_algo">
				<h2><a href="https://bingresult.example.com/page">Bing Result Title</a></h2>
				<p class="b_lineclamp2">Bing snippet text.</p>
			</li>
		</body></html>
	`
	bingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(bingHTML))
	}))
	defer bingSrv.Close()
	swapEndpoint(t, &bingEndpoint, bingSrv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Provider != "bing" {
		t.Errorf("Provider = %q, want 'bing'", resp.Provider)
	}
	if len(resp.Results) != 1 || resp.Results[0].Title != "Bing Result Title" {
		t.Errorf("results = %+v", resp.Results)
	}
}

func TestWebSearch_AllBackendsFail(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	// Point DDG and Bing at sinks that return 500.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer fail.Close()
	swapEndpoint(t, &ddgEndpoint, fail.URL)
	swapEndpoint(t, &bingEndpoint, fail.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "anything"})
	if err != nil {
		t.Fatalf("tool should not return Go error: %v", err)
	}
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Error == "" {
		t.Errorf("expected Error field set, got: %s", out.Text)
	}
	if resp.Count != 0 {
		t.Errorf("expected zero results, got %d", resp.Count)
	}
	if out.UI != nil {
		t.Errorf("failed search should carry no UI payload, got %+v", out.UI)
	}
}

func TestWebSearch_DeepSeekPreferred(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("DEEPSEEK_API_KEY", "dk")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer dk" {
			t.Errorf("DeepSeek auth header = %q, want 'Bearer dk'", got)
		}
		var req struct {
			Query string `json:"query"`
			Count int    `json:"count"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("request body isn't JSON: %s", body)
		}
		if req.Query != "go generics" || req.Count != 2 {
			t.Errorf("request = %+v, want query 'go generics' count 2", req)
		}
		// Full documented response shape, unused fields included — proves the
		// decoder tolerates rerank_score/site_name/date/authority rather than
		// only the four fields the struct carries.
		_, _ = w.Write([]byte(`{"results":[
			{"rerank_score":2.4,"title":"D1","url":"https://d1","snippet":"short one","summary":"the long model-facing abstract","content":"","site_name":"Example","site_icon":"https://d1/favicon.ico","date":"2026-06-01T00:00:00+00:00","authority":3},
			{"rerank_score":1.8,"title":"D2","url":"https://d2","snippet":"short two","summary":"","content":"","site_name":null,"site_icon":null,"date":null,"authority":-1}
		]}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &deepseekEndpoint, srv.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{
		"query":       "go generics",
		"max_results": 2,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp WebSearchResponse
	if err := json.Unmarshal([]byte(out.Text), &resp); err != nil {
		t.Fatalf("output isn't valid JSON: %v\n%s", err, out.Text)
	}
	if resp.Provider != "deepseek" {
		t.Errorf("Provider = %q, want 'deepseek'", resp.Provider)
	}
	if len(resp.Results) != 2 || resp.Results[0].URL != "https://d1" {
		t.Fatalf("results = %+v", resp.Results)
	}
	// summary is the model-facing field; snippet is only the fallback.
	if resp.Results[0].Snippet != "the long model-facing abstract" {
		t.Errorf("first snippet = %q, want the summary text", resp.Results[0].Snippet)
	}
	if resp.Results[1].Snippet != "short two" {
		t.Errorf("empty summary should fall back to the snippet; got %q", resp.Results[1].Snippet)
	}
}

// TestWebSearch_DeepSeekTruncatesLongQuery locks in the 128-rune query cap:
// the API 400s past it, and an LLM-generated query can easily be longer.
func TestWebSearch_DeepSeekTruncatesLongQuery(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("DEEPSEEK_API_KEY", "dk")

	long := strings.Repeat("搜", 200) // 3-byte runes: byte truncation would corrupt
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		gotQuery = req.Query
		_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://t","summary":"s"}]}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &deepseekEndpoint, srv.URL)

	if _, err := (WebSearchTool{}).Execute(context.Background(), "web_search", map[string]any{"query": long}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if n := len([]rune(gotQuery)); n != deepSeekQueryMaxRunes {
		t.Errorf("forwarded query is %d runes, want %d", n, deepSeekQueryMaxRunes)
	}
	if !strings.HasPrefix(gotQuery, "搜") || strings.ContainsRune(gotQuery, '\uFFFD') {
		t.Errorf("truncation split a multi-byte rune: %q", gotQuery)
	}
}

// TestWebSearch_DeepSeekSummariesTruncated keeps 20 full-length summaries
// from bursting the tool-output cap: only the head of each survives.
func TestWebSearch_DeepSeekSummariesTruncated(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("DEEPSEEK_API_KEY", "dk")

	full := strings.Repeat("长", 800)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString(`{"results":[`)
		for i := 0; i < 20; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"title":"T%d","url":"https://e/%d","summary":%q}`, i, i, full)
		}
		b.WriteString(`]}`)
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()
	swapEndpoint(t, &deepseekEndpoint, srv.URL)

	out, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{
		"query": "x", "max_results": 20,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var resp WebSearchResponse
	if err := json.Unmarshal([]byte(out.Text), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Results) != 20 {
		t.Fatalf("want 20 results, got %d", len(resp.Results))
	}
	for i, r := range resp.Results {
		if n := len([]rune(r.Snippet)); n > deepSeekSummaryMaxRunes+1 { // +1 for the ellipsis
			t.Errorf("result %d snippet is %d runes, want ≤ %d", i, n, deepSeekSummaryMaxRunes)
		}
	}
}

// TestWebSearch_DeepSeekFailureFallsThrough proves a bad DeepSeek key or
// quota error degrades to the next backend instead of failing the search.
func TestWebSearch_DeepSeekFailureFallsThrough(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("DEEPSEEK_API_KEY", "bad")
	t.Setenv("BRAVE_SEARCH_API_KEY", "bk")

	dsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"insufficient balance"}}`, http.StatusPaymentRequired)
	}))
	defer dsSrv.Close()
	swapEndpoint(t, &deepseekEndpoint, dsSrv.URL)

	braveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"B1","url":"https://b1","description":"d"}]}}`))
	}))
	defer braveSrv.Close()
	swapEndpoint(t, &braveEndpoint, braveSrv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if resp.Provider != "brave" {
		t.Errorf("Provider = %q, want 'brave' after DeepSeek 402", resp.Provider)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://b1" {
		t.Errorf("results = %+v", resp.Results)
	}
}

func TestTruncateRunes(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abc", "abc"},
		{"", ""},
		{"abcd", "abc…"},
		{"简体中文", "简体中…"},
	}
	for _, c := range cases {
		n := 3
		if got := truncateRunes(c.in, n); got != c.want {
			t.Errorf("truncateRunes(%q, %d) = %q, want %q", c.in, n, got, c.want)
		}
	}
}

func TestWebSearch_RequiresQuery(t *testing.T) {
	_, err := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{})
	if err == nil {
		t.Fatal("missing query should error")
	}
}

func TestWebSearch_RespectsMaxResults(t *testing.T) {
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Setenv("BRAVE_SEARCH_API_KEY", "k")
	// Brave returns 5; ask for 2.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"web":{"results":[
			{"title":"a","url":"https://a","description":""},
			{"title":"b","url":"https://b","description":""},
			{"title":"c","url":"https://c","description":""},
			{"title":"d","url":"https://d","description":""},
			{"title":"e","url":"https://e","description":""}
		]}}`))
	}))
	defer srv.Close()
	swapEndpoint(t, &braveEndpoint, srv.URL)

	out, _ := WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{
		"query":       "x",
		"max_results": 2,
	})
	var resp WebSearchResponse
	_ = json.Unmarshal([]byte(out.Text), &resp)
	if len(resp.Results) != 2 {
		t.Errorf("want 2 results, got %d", len(resp.Results))
	}
}

func TestDecodeBingURL(t *testing.T) {
	// Construct a synthetic Bing wrapper URL with a real encoded payload.
	// Real URL: https://example.com/page
	// Base64-URL of that (no padding): aHR0cHM6Ly9leGFtcGxlLmNvbS9wYWdl
	// Bing prefixes with "a1": a1aHR0cHM6Ly9leGFtcGxlLmNvbS9wYWdl
	wrapper := "https://www.bing.com/ck/a?u=a1aHR0cHM6Ly9leGFtcGxlLmNvbS9wYWdl&ntb=1"
	got := decodeBingURL(wrapper)
	if got != "https://example.com/page" {
		t.Errorf("decode = %q, want %q", got, "https://example.com/page")
	}
}

func TestDecodeBingURL_PassesThroughOnFailure(t *testing.T) {
	// Not a Bing wrapper — should pass through unchanged.
	plain := "https://example.com/normal-link"
	if got := decodeBingURL(plain); got != plain {
		t.Errorf("passthrough failed: %q", got)
	}
	// Malformed Bing wrapper — should fall back to wrapper rather than panic.
	bad := "https://www.bing.com/ck/a?u=garbage&ntb=1"
	if got := decodeBingURL(bad); got != bad {
		t.Errorf("malformed should pass through: %q", got)
	}
}

func TestStripHTML(t *testing.T) {
	got := stripHTML(`<b>Hello</b> &amp; world &#39;quoted&#39;`)
	want := "Hello & world 'quoted'"
	if got != want {
		t.Errorf("stripHTML = %q, want %q", got, want)
	}
}

func TestDDGCooldown_ConcurrentSafeUnderRace(t *testing.T) {
	// Reproducer for the data race on ddgCooldown that earlier lived as
	// an unsynced package-level time.Time. Run under `go test -race ./...`;
	// without the mutex, this fails because of concurrent read+write.
	clearSearchEnv(t)
	resetDDGCooldown()
	t.Cleanup(resetDDGCooldown)

	// Pin DDG and Bing at a server that always 500s so both backends fail
	// and the loop hits the cooldown write path.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer fail.Close()
	swapEndpoint(t, &ddgEndpoint, fail.URL)
	swapEndpoint(t, &bingEndpoint, fail.URL)

	const goroutines = 16
	done := make(chan struct{}, goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = WebSearchTool{}.Execute(context.Background(), "web_search", map[string]any{"query": "x"})
		}()
	}
	for i := 0; i < goroutines; i++ {
		<-done
	}
}

func TestParseBingHTML_NestedLi_KnownLimitation(t *testing.T) {
	// Locks in the documented LIMITATION on bingBlockRE: a nested `<li>`
	// inside a b_algo block truncates the captured block. The expected
	// behavior today is that the truncated block is silently dropped
	// (title regex misses), so the test asserts an EMPTY result set.
	// When this regex is rewritten with a real HTML tokenizer, this test
	// should flip — leave a clear breadcrumb here so the next maintainer
	// knows what changed.
	html := `
		<html><body>
			<li class="b_algo">
				<ul><li>nested sitelink</li></ul>
				<h2><a href="https://example.com/page">Real Title</a></h2>
				<p class="b_lineclamp2">Real snippet.</p>
			</li>
		</body></html>
	`
	got := parseBingHTML(html, 5)
	if len(got) != 0 {
		t.Errorf("nested-<li> currently truncates parsing; expected 0 results, got %d: %+v", len(got), got)
		t.Logf("If this test starts failing because the parser now returns 1, the limitation has been fixed — update the test and remove the LIMITATION comment in web_search.go.")
	}
}

func TestWebSearchKeyedBackend_ReportsPriority(t *testing.T) {
	clearSearchEnv(t)
	if got := WebSearchKeyedBackend(); got != "" {
		t.Errorf("zero-key: got %q, want \"\"", got)
	}
	t.Setenv("SERPER_API_KEY", "sk")
	if got := WebSearchKeyedBackend(); got != "serper" {
		t.Errorf("serper only: got %q, want \"serper\"", got)
	}
	// Brave outranks Tavily and Serper — same order Execute walks the backends in.
	t.Setenv("TAVILY_API_KEY", "tk")
	t.Setenv("BRAVE_SEARCH_API_KEY", "bk")
	if got := WebSearchKeyedBackend(); got != "brave" {
		t.Errorf("three set: got %q, want \"brave\"", got)
	}
	// DeepSeek sits at the head of the cascade: cheapest per search and the
	// only backend reliably reachable from mainland China.
	t.Setenv("DEEPSEEK_API_KEY", "dk")
	if got := WebSearchKeyedBackend(); got != "deepseek" {
		t.Errorf("all four set: got %q, want \"deepseek\"", got)
	}
}

func TestWebSearchBackendMetadata(t *testing.T) {
	// The scrape set and the env-var mapping are read by `octo doctor` and the
	// TUI card; both must stay in step with the cascade Execute actually builds.
	for _, name := range []string{"duckduckgo", "bing"} {
		if !WebSearchIsScrapedBackend(name) {
			t.Errorf("%s should be a scrape backend", name)
		}
	}
	for _, name := range []string{"deepseek", "brave", "tavily", "serper", "", "startpage"} {
		if WebSearchIsScrapedBackend(name) {
			t.Errorf("%s should not be a scrape backend", name)
		}
	}
	if got := WebSearchKeyEnvVar("tavily"); got != "TAVILY_API_KEY" {
		t.Errorf("WebSearchKeyEnvVar(tavily) = %q", got)
	}
	if got := WebSearchKeyEnvVar("deepseek"); got != "DEEPSEEK_API_KEY" {
		t.Errorf("WebSearchKeyEnvVar(deepseek) = %q", got)
	}
	// A scrape backend has no key to name — callers must not print an empty var.
	if got := WebSearchKeyEnvVar("duckduckgo"); got != "" {
		t.Errorf("WebSearchKeyEnvVar(duckduckgo) = %q, want \"\"", got)
	}
}
