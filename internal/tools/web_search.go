package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/open-octo/octo-agent/internal/agent"
)

// WebSearchDefaultMax is the default number of results returned per
// search. Most tasks need ≤10; capped at 20 to keep responses small.
const WebSearchDefaultMax = 5

// WebSearchHardMax is the upper bound for max_results regardless of what
// the caller asks for.
const WebSearchHardMax = 20

// Backend endpoints. These are vars (not consts) so tests can redirect
// each backend at an httptest server. Production keeps the defaults.
var (
	deepseekEndpoint      = "https://api.deepseek.com/v1/tools/search"
	deepseekFetchEndpoint = "https://api.deepseek.com/v1/tools/fetch"
	braveEndpoint         = "https://api.search.brave.com/res/v1/web/search"
	tavilyEndpoint        = "https://api.tavily.com/search"
	serperEndpoint        = "https://google.serper.dev/search"
	keenableEndpoint      = "https://api.keenable.ai/v1/search"
	ddgEndpoint           = "https://html.duckduckgo.com/html/"
	bingEndpoint          = "https://cn.bing.com/search"
)

// WebSearchResult is a single normalised search hit. All seven backends
// flatten their wire-format response into this shape so the LLM sees the
// same contract regardless of which backend produced the result.
type WebSearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// WebSearchResponse is what gets serialised back to the LLM. Provider
// records which backend actually produced the results, so the LLM knows
// whether to trust the corpus (Brave/Google index vs. DDG/Bing HTML scrape).
//
// Field order matters: Provider precedes Results because the marshalled body
// reaches event consumers through AgentEvent.Output, which the agent loop
// truncates at EventToolOutputCap (8 KiB) — a size 20 results with long
// snippets can exceed. Behind the results array, Provider would be the first
// field cut, and the TUI card (which parses this body for the backend name)
// would silently lose its label exactly for the biggest searches.
type WebSearchResponse struct {
	Query    string            `json:"query"`
	Provider string            `json:"provider"`
	Count    int               `json:"count"`
	Results  []WebSearchResult `json:"results"`
	Error    string            `json:"error,omitempty"`
}

// keyedSearchBackends lists the key-gated backends in priority order, each
// paired with the env var that enables it. Single-sourced so `octo doctor` can
// report which one is live without duplicating the env-var names.
var keyedSearchBackends = []struct {
	name string
	env  string
	run  func(context.Context, string, int) ([]WebSearchResult, error)
}{
	{"deepseek", "DEEPSEEK_API_KEY", searchDeepSeek},
	{"brave", "BRAVE_SEARCH_API_KEY", searchBrave},
	{"tavily", "TAVILY_API_KEY", searchTavily},
	{"serper", "SERPER_API_KEY", searchSerper},
	{"keenable", "KEENABLE_API_KEY", searchKeenable},
}

// scrapedSearchBackends lists the zero-key HTML-scrape fallbacks in priority
// order. Always available, and always a quality downgrade from a real search
// index. Single-sourced so a renderer asking "were these results scraped?"
// can't fall out of step with the cascade — adding a fourth fallback here
// updates every surface at once.
var scrapedSearchBackends = []struct {
	name string
	run  func(context.Context, string, int) ([]WebSearchResult, error)
}{
	{"duckduckgo", searchDuckDuckGo},
	{"bing", searchBing},
}

// WebSearchKeyedBackend returns the name of the highest-priority key-gated
// backend that has its env var set, or "" when none is — i.e. searches start
// from the DuckDuckGo/Bing HTML scraping path, whose result quality is
// substantially worse. `octo doctor` uses the empty case to point the user at
// the free tiers.
//
// A non-empty result does NOT mean a search actually used that backend: the
// cascade in Execute falls through on an HTTP error, an exhausted quota, or a
// zero-result response, so a configured key can still end in a scrape. Callers
// reporting on a finished search must read the response's Provider instead.
func WebSearchKeyedBackend() string {
	for _, b := range keyedSearchBackends {
		if os.Getenv(b.env) != "" {
			return b.name
		}
	}
	return ""
}

// WebSearchIsScrapedBackend reports whether name is one of the zero-key HTML
// scrapers, i.e. whether a search that reported this provider returned
// scrape-quality results.
func WebSearchIsScrapedBackend(name string) bool {
	for _, b := range scrapedSearchBackends {
		if b.name == name {
			return true
		}
	}
	return false
}

// WebSearchKeyEnvVar returns the env var that enables the named key-gated
// backend, or "" for an unknown or zero-key one. Lets `octo doctor` name the
// variable it actually read instead of restating the mapping.
func WebSearchKeyEnvVar(backend string) string {
	for _, b := range keyedSearchBackends {
		if b.name == backend {
			return b.env
		}
	}
	return ""
}

// WebSearchTool searches the web. Backend priority (descending):
//  1. DeepSeek Search API (env DEEPSEEK_API_KEY)
//  2. Brave Search API    (env BRAVE_SEARCH_API_KEY)
//  3. Tavily API          (env TAVILY_API_KEY)
//  4. Serper.dev          (env SERPER_API_KEY)
//  5. Keenable API        (env KEENABLE_API_KEY)
//  6. DuckDuckGo HTML     (zero key, default)
//  7. Bing HTML           (zero key, fallback when DDG returns nothing)
//
// The tool never panics — every backend failure becomes an Error field in
// the returned response, and the next backend is tried.
type WebSearchTool struct{}

func (WebSearchTool) Definition() agent.ToolDefinition {
	return agent.ToolDefinition{
		Name: "web_search",
		Description: "Search the web. Returns title/url/snippet for each hit. Works " +
			"with no API key (uses DuckDuckGo + Bing HTML scraping); set " +
			"DEEPSEEK_API_KEY / BRAVE_SEARCH_API_KEY / TAVILY_API_KEY / SERPER_API_KEY / " +
			"KEENABLE_API_KEY " +
			"to opt into a paid backend with higher quality and stricter ToS. The " +
			"Provider field in the response tells you which backend actually " +
			"produced the results.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "The search query.",
				},
				"max_results": map[string]any{
					"type":        "integer",
					"description": "Number of results to return. Defaults to 5, capped at 20.",
				},
			},
			"required": []string{"query"},
		},
	}
}

func (WebSearchTool) Execute(ctx context.Context, _ string, input map[string]any) (agent.ToolResult, error) {
	if !NetworkAllowed() {
		return agent.ToolResult{Text: ""}, fmt.Errorf("web_search: network access is disabled by sandbox")
	}

	query, _ := input["query"].(string)
	if strings.TrimSpace(query) == "" {
		return agent.ToolResult{}, fmt.Errorf("web_search: query is required")
	}
	max := intArg(input, "max_results", WebSearchDefaultMax)
	if max < 1 {
		max = WebSearchDefaultMax
	}
	if max > WebSearchHardMax {
		max = WebSearchHardMax
	}

	release, err := acquireWebSlot(ctx)
	if err != nil {
		return agent.ToolResult{}, fmt.Errorf("web_search: %w", err)
	}
	defer release()

	// Run backends in priority order, accumulating the last error so we
	// can surface SOMETHING if every backend fails.
	var (
		lastErr   error
		response  WebSearchResponse
		succeeded bool
	)
	response.Query = query

	type backend struct {
		name string
		run  func(context.Context, string, int) ([]WebSearchResult, error)
	}
	backends := []backend{}
	for _, b := range keyedSearchBackends {
		if os.Getenv(b.env) != "" {
			backends = append(backends, backend{b.name, b.run})
		}
	}
	// Zero-key fallbacks are always available.
	for _, b := range scrapedSearchBackends {
		backends = append(backends, backend{b.name, b.run})
	}

	for _, b := range backends {
		results, err := b.run(ctx, query, max)
		if err != nil {
			lastErr = err
			continue
		}
		if len(results) == 0 {
			lastErr = fmt.Errorf("%s: zero results", b.name)
			continue
		}
		// Belt-and-suspenders: every backend already self-limits to `max`
		// (API `count` param or parser cap), but if a future backend ever
		// drifts, this stops oversize responses from leaking through.
		if len(results) > max {
			results = results[:max]
		}
		response.Results = results
		response.Count = len(results)
		response.Provider = b.name
		succeeded = true
		break
	}

	if !succeeded {
		if lastErr != nil {
			response.Error = fmt.Sprintf("all backends failed (last error: %v)", lastErr)
		} else {
			// No backend ran at all — only reachable if both fallbacks are
			// somehow stripped from the chain in the future.
			response.Error = "no search backend available"
		}
	}

	body, err := json.MarshalIndent(response, "", "  ")
	if err != nil {
		return agent.ToolResult{}, fmt.Errorf("web_search: marshal: %w", err)
	}
	res := agent.ToolResult{Text: string(body)}
	if succeeded {
		// Structured payload for the web frontend's rich result card
		// (ToolGroup.svelte reads query/provider/results/total). provider rides
		// along so the card can name the backend without re-parsing the
		// (truncatable) result body — UI is never truncated.
		res.UI = map[string]any{
			"type":     "web_search",
			"query":    response.Query,
			"provider": response.Provider,
			"results":  response.Results,
			"total":    response.Count,
		}
	}
	return res, nil
}

// ───────────────────── paid API backends ─────────────────────

// deepSeekQueryMaxRunes is the API's hard limit on query length (128 Unicode
// characters — over it the request is a 400). LLM-generated queries can
// drift longer, so the backend truncates by rune instead of failing the
// search. Note the response still echoes the caller's full query, so an
// overlong one searches on its head only.
const deepSeekQueryMaxRunes = 128

// deepSeekSummaryMaxRunes caps the per-result summary handed to the LLM.
// The API's `summary` field is the model-oriented abstract (600–800 chars);
// at the 20-result maximum that is ~16 KB of prompt context per search, all
// of it appended to the conversation for the rest of the session, so we keep
// the head of each and cut. (EventToolOutputCap bounds only the observer
// events the UI renders, not what the model reads — the context budget is
// the real constraint here.)
const deepSeekSummaryMaxRunes = 300

// searchDeepSeek: https://api.deepseek.com/v1/tools/search
// DeepSeek's in-house search index, billed per successful request
// ($0.75/1000; empty results and errors are free). It returns two abstracts
// per hit: `snippet` (100–200 chars, meant for UI display) and `summary`
// (600–800 chars, meant for model consumption) — we hand the LLM the
// truncated summary, falling back to the snippet when a hit has none.
func searchDeepSeek(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	if q := []rune(query); len(q) > deepSeekQueryMaxRunes {
		query = string(q[:deepSeekQueryMaxRunes])
	}
	body, _ := json.Marshal(map[string]any{
		"query": query,
		"count": max,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, deepseekEndpoint, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+os.Getenv("DEEPSEEK_API_KEY"))
	req.Header.Set("Content-Type", "application/json")

	resp, err := webHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepseek: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("deepseek: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
			Summary string `json:"summary"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("deepseek: decode: %w", err)
	}
	out := make([]WebSearchResult, 0, len(data.Results))
	for _, r := range data.Results {
		abstract := r.Summary
		if abstract == "" {
			abstract = r.Snippet
		}
		out = append(out, WebSearchResult{
			Title:   r.Title,
			URL:     r.URL,
			Snippet: truncateRunes(abstract, deepSeekSummaryMaxRunes),
		})
	}
	return out, nil
}

// searchBrave: https://api.search.brave.com/res/v1/web/search
func searchBrave(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	u := braveEndpoint + "?q=" + url.QueryEscape(query) +
		"&count=" + strconv.Itoa(max)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("X-Subscription-Token", os.Getenv("BRAVE_SEARCH_API_KEY"))
	req.Header.Set("Accept", "application/json")
	// Do NOT set Accept-Encoding manually: Go's transport only performs
	// transparent gunzip when it added the header itself. Setting it here would
	// hand back raw gzip bytes that the JSON decoder below can't read, failing
	// every real Brave call. Let the transport negotiate and decompress.

	resp, err := webHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("brave: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("brave: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var data struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("brave: decode: %w", err)
	}
	out := make([]WebSearchResult, 0, len(data.Web.Results))
	for _, r := range data.Web.Results {
		out = append(out, WebSearchResult{Title: stripHTML(r.Title), URL: r.URL, Snippet: stripHTML(r.Description)})
	}
	return out, nil
}

// searchTavily: https://api.tavily.com/search
func searchTavily(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	body, _ := json.Marshal(map[string]any{
		"api_key":     os.Getenv("TAVILY_API_KEY"),
		"query":       query,
		"max_results": max,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, tavilyEndpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	resp, err := webHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("tavily: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("tavily: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("tavily: decode: %w", err)
	}
	out := make([]WebSearchResult, 0, len(data.Results))
	for _, r := range data.Results {
		out = append(out, WebSearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content})
	}
	return out, nil
}

// searchSerper: https://google.serper.dev/search
func searchSerper(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	body, _ := json.Marshal(map[string]any{"q": query, "num": max})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, serperEndpoint, bytes.NewReader(body))
	req.Header.Set("X-API-KEY", os.Getenv("SERPER_API_KEY"))
	req.Header.Set("Content-Type", "application/json")

	resp, err := webHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("serper: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("serper: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var data struct {
		Organic []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
		} `json:"organic"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("serper: decode: %w", err)
	}
	out := make([]WebSearchResult, 0, len(data.Organic))
	for _, r := range data.Organic {
		out = append(out, WebSearchResult{Title: r.Title, URL: r.Link, Snippet: r.Snippet})
	}
	return out, nil
}

// searchKeenable: https://api.keenable.ai/v1/search
// Keyed only (X-API-Key). It sits last among the keyed backends, so it is
// used only when KEENABLE_API_KEY is the sole search key set, or when the
// backends ahead of it fail or return nothing. Generated cards are disabled
// because their URLs expire after one day, while search results can be retained
// as citations.
func searchKeenable(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	body, _ := json.Marshal(map[string]any{
		"query":              query,
		"max_results":        max,
		"snippet_max_length": keenableSnippetMaxRunes,
		"disable_cards":      true,
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, keenableEndpoint, bytes.NewReader(body))
	req.Header.Set("X-API-Key", os.Getenv("KEENABLE_API_KEY"))
	req.Header.Set("Content-Type", "application/json")

	resp, err := webHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("keenable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("keenable: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var data struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("keenable: decode: %w", err)
	}
	out := make([]WebSearchResult, 0, len(data.Results))
	for _, r := range data.Results {
		if r.URL == "" {
			continue
		}
		out = append(out, WebSearchResult{Title: r.Title, URL: r.URL, Snippet: truncateRunes(r.Snippet, keenableSnippetMaxRunes)})
	}
	return out, nil
}

// keenableSnippetMaxRunes caps each Keenable snippet both in the API request
// and locally before handing it to the LLM. Without the upstream cap, snippets
// can run to several thousand characters each and inflate the response even
// though the local guard keeps them from flooding the conversation.
const keenableSnippetMaxRunes = 300

// ───────────────────── zero-key HTML backends ─────────────────────

// userAgents rotates across five realistic Chrome strings to reduce the
// chance a single UA gets banned. Picked at random per request.
var userAgents = []string{
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36",
	"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36",
}

// browserGet performs a GET request with a complete browser-like header
// set — the bare minimum needed for Bing/DDG to serve the real HTML page
// instead of a bot-detection skeleton.
//
// CRITICAL: we deliberately DO NOT send an Accept-Encoding header. If we
// announce gzip support to Bing, Bing returns a ~39 KB JavaScript skeleton
// page instead of the ~120 KB real results page. Took us a while to
// discover; leave it off.
func browserGet(ctx context.Context, target string, followRedirects int) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgents[rand.Intn(len(userAgents))])
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	// NOTE: NO Accept-Encoding. See doc comment.

	client := &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// Manual redirect following (so we can cap and not auto-follow on POST,
	// though all our requests here are GET).
	for hops := 0; resp.StatusCode >= 300 && resp.StatusCode < 400 && hops < followRedirects; hops++ {
		loc := resp.Header.Get("Location")
		if loc == "" {
			break
		}
		_ = resp.Body.Close()
		next := loc
		if strings.HasPrefix(loc, "/") {
			u, _ := url.Parse(target)
			next = u.Scheme + "://" + u.Host + loc
		}
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
		for k, vs := range map[string][]string{
			"User-Agent":                {userAgents[rand.Intn(len(userAgents))]},
			"Accept":                    {"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"},
			"Accept-Language":           {"zh-CN,zh;q=0.9,en;q=0.8"},
			"Sec-Fetch-Dest":            {"document"},
			"Sec-Fetch-Mode":            {"navigate"},
			"Sec-Fetch-Site":            {"none"},
			"Upgrade-Insecure-Requests": {"1"},
		} {
			req.Header[k] = vs
		}
		resp, err = client.Do(req)
		if err != nil {
			return nil, err
		}
		target = next
	}
	return resp, nil
}

// ddgCooldown coordinates the DuckDuckGo cooldown across concurrent
// callers. Without the mutex, two goroutines racing the package-level
// time.Time would tear (it's a multi-word struct in Go's runtime). M8's
// web server is the first place where concurrent searches become
// routine; fix here so the bug doesn't ship there.
var ddgCooldown struct {
	mu    sync.RWMutex
	until time.Time
}

// markDDGUnavailable parks DDG attempts for the given duration. Safe to
// call concurrently.
func markDDGUnavailable(d time.Duration) {
	ddgCooldown.mu.Lock()
	ddgCooldown.until = time.Now().Add(d)
	ddgCooldown.mu.Unlock()
}

// ddgCoolingDownUntil returns the cooldown deadline (zero if not cooling).
// Safe to call concurrently.
func ddgCoolingDownUntil() time.Time {
	ddgCooldown.mu.RLock()
	defer ddgCooldown.mu.RUnlock()
	return ddgCooldown.until
}

func searchDuckDuckGo(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	if until := ddgCoolingDownUntil(); time.Now().Before(until) {
		return nil, fmt.Errorf("duckduckgo: skipped (cooling down until %s)", until.Format(time.Kitchen))
	}
	endpoint := ddgEndpoint + "?q=" + url.QueryEscape(query)
	resp, err := browserGet(ctx, endpoint, 1)
	if err != nil {
		markDDGUnavailable(10 * time.Minute)
		return nil, fmt.Errorf("duckduckgo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		markDDGUnavailable(10 * time.Minute)
		return nil, fmt.Errorf("duckduckgo: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("duckduckgo: read: %w", err)
	}
	return parseDuckDuckGoHTML(string(body), max), nil
}

// DDG result anchors look like:
//
//	<a class="result__a" href="//duckduckgo.com/l/?uddg=<urlencoded URL>&…">Title</a>
//	…
//	<a class="result__snippet" …>Snippet text…</a>
var ddgLinkRE = regexp.MustCompile(`(?s)<a[^>]*class="result__a"[^>]*href="//duckduckgo\.com/l/\?uddg=([^"&]+)[^"]*"[^>]*>(.*?)</a>`)
var ddgSnippetRE = regexp.MustCompile(`(?s)<a[^>]*class="result__snippet"[^>]*>(.*?)</a>`)

func parseDuckDuckGoHTML(body string, max int) []WebSearchResult {
	links := ddgLinkRE.FindAllStringSubmatch(body, -1)
	snippets := ddgSnippetRE.FindAllStringSubmatch(body, -1)
	out := make([]WebSearchResult, 0, len(links))
	for i, m := range links {
		if len(out) >= max {
			break
		}
		decoded, err := url.QueryUnescape(m[1])
		if err != nil || decoded == "" {
			continue
		}
		title := stripHTML(m[2])
		snippet := ""
		if i < len(snippets) {
			snippet = stripHTML(snippets[i][1])
		}
		out = append(out, WebSearchResult{Title: title, URL: decoded, Snippet: snippet})
	}
	return out
}

func searchBing(ctx context.Context, query string, max int) ([]WebSearchResult, error) {
	endpoint := bingEndpoint + "?q=" + url.QueryEscape(query) +
		"&count=" + strconv.Itoa(max)
	resp, err := browserGet(ctx, endpoint, 2)
	if err != nil {
		return nil, fmt.Errorf("bing: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bing: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return nil, fmt.Errorf("bing: read: %w", err)
	}
	return parseBingHTML(string(body), max), nil
}

// Bing result blocks: <li class="b_algo"> … </li>
//
// LIMITATION: the non-greedy `</li>` stops at the FIRST closing tag, so if
// Bing ever nests a `<li>` inside a `b_algo` (e.g. site-link clusters,
// FAQ accordions) the captured block will be truncated and parsing of
// that block silently drops it (no title match → skip at the caller).
// Today's Bing HTML doesn't trip this; if results start unexpectedly
// vanishing, this is the first place to look. A net/html tokenizer
// rewrite is the proper fix and is out of scope here.
var bingBlockRE = regexp.MustCompile(`(?s)<li[^>]*class="b_algo"[^>]*>(.*?)</li>`)
var bingTitleRE = regexp.MustCompile(`(?s)<h2[^>]*>.*?<a[^>]*href="(https?://[^"]+)"[^>]*>(.*?)</a>`)
var bingLineclampRE = regexp.MustCompile(`(?s)<p[^>]*class="b_lineclamp[^"]*"[^>]*>(.*?)</p>`)
var bingCaptionRE = regexp.MustCompile(`(?s)<div[^>]*class="b_caption"[^>]*>.*?<p[^>]*>(.*?)</p>`)

func parseBingHTML(body string, max int) []WebSearchResult {
	blocks := bingBlockRE.FindAllStringSubmatch(body, -1)
	out := make([]WebSearchResult, 0, len(blocks))
	for _, b := range blocks {
		if len(out) >= max {
			break
		}
		titleMatch := bingTitleRE.FindStringSubmatch(b[1])
		if titleMatch == nil {
			continue
		}
		realURL := decodeBingURL(titleMatch[1])
		title := stripHTML(titleMatch[2])
		snippet := ""
		if m := bingLineclampRE.FindStringSubmatch(b[1]); m != nil {
			snippet = stripHTML(m[1])
		} else if m := bingCaptionRE.FindStringSubmatch(b[1]); m != nil {
			snippet = stripHTML(m[1])
		}
		out = append(out, WebSearchResult{Title: title, URL: realURL, Snippet: snippet})
	}
	return out
}

// Bing's outbound links are wrapped: bing.com/ck/a?...&u=a1<URL-safe base64>&ntb=1
// The "u" param is "a1" prefix + URL-safe base64 (without padding) of the
// real URL. Decode failures fall back to the wrapper URL — never let a
// single broken link kill the whole result set.
//
// Parsing uses net/url so a `#` fragment or any future query-string oddity
// doesn't trip us up (previous hand-rolled split would mistakenly bake
// `#frag` into the encoded payload and base64-fail).
func decodeBingURL(wrapped string) string {
	if !strings.Contains(wrapped, "bing.com/ck/") {
		return wrapped
	}
	u, err := url.Parse(wrapped)
	if err != nil {
		return wrapped
	}
	uVal := u.Query().Get("u")
	if uVal == "" || !strings.HasPrefix(uVal, "a1") {
		return wrapped
	}
	payload := uVal[2:]
	// URL-safe base64 without padding — restore padding before decoding.
	if pad := len(payload) % 4; pad != 0 {
		payload += strings.Repeat("=", 4-pad)
	}
	dec, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		return wrapped
	}
	return string(dec)
}

// ───────────────────── helpers ─────────────────────

// truncateRunes caps s at n runes, marking the cut with an ellipsis.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

var tagRE = regexp.MustCompile(`<[^>]+>`)

// stripHTML removes inline tags and decodes HTML entities. Search-result
// snippets are short, well-formed fragments, so a regex handles the tags —
// standing up a parser per snippet would cost more than it buys. Entities are
// another matter: html.UnescapeString knows the full set, where the hand-rolled
// replacer this used to carry knew six and passed the rest through verbatim.
func stripHTML(s string) string {
	s = tagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.TrimSpace(s)
}
