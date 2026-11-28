package config

import (
	"net/url"
	"strings"
)

// serverWebSearchHost is the only host that documents the deepseek_web_search
// server tool. A relay or self-hosted gateway is refused: those routinely drop
// private extension fields, and a rejected request surfaces as a hard 400 in
// the middle of a conversation.
const serverWebSearchHost = "api.deepseek.com"

// serverWebSearchModel is the only model DeepSeek documents for the web tools.
const serverWebSearchModel = "deepseek-flash"

// ServerWebSearchEligible reports whether this endpoint/model pair can declare
// DeepSeek's server-side search tool at all.
//
// Four conditions must all hold: the vendor is deepseek, the wire protocol is
// openai chat-completions, the base URL host is api.deepseek.com (or empty, i.e.
// the vendor default), and the model is deepseek-flash.
//
// This is the single place the rule lives: the sender builder, the endpoint
// editor and `octo doctor` all call it, so a configuration that cannot work is
// visible before a turn hits it rather than during one.
func ServerWebSearchEligible(ep Endpoint, model string) bool {
	if ep.Provider != "deepseek" {
		return false
	}
	// A named vendor's protocol is pinned by the vendor registry, so an explicit
	// non-openai value here belongs to a hand-edited entry that would never
	// reach the chat-completions client. Refuse it rather than promise a tool
	// the request path cannot carry.
	if ep.Protocol != "" && ep.Protocol != "openai" {
		return false
	}
	if !isServerWebSearchHost(ep.BaseURL) {
		return false
	}
	return model == serverWebSearchModel
}

// isServerWebSearchHost reports whether baseURL points at the official
// DeepSeek host. Empty means "the vendor's own endpoint", which is the host
// above. A port is allowed (api.deepseek.com:443); a lookalike suffix is not,
// because the comparison is against the parsed hostname, not the raw string.
func isServerWebSearchHost(baseURL string) bool {
	if strings.TrimSpace(baseURL) == "" {
		return true
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	return strings.EqualFold(u.Hostname(), serverWebSearchHost)
}
