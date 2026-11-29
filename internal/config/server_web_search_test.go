package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The flag has to survive a config round-trip: users hand-edit it, and the
// endpoint editor writes it back.
func TestEndpoint_ServerWebSearchRoundTrips(t *testing.T) {
	home := setHome(t)
	writeOcto(t, home, "config.yml",
		"endpoints:\n"+
			"  - id: ds\n"+
			"    provider: deepseek\n"+
			"    server_web_search: true\n"+
			"    models:\n"+
			"      - model: deepseek-flash\n"+
			"default_model: ds::deepseek-flash\n")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.Endpoints) != 1 || !c.Endpoints[0].ServerWebSearch {
		t.Fatalf("endpoints = %+v, want one with server_web_search", c.Endpoints)
	}

	if err := c.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	again, err := Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !again.Endpoints[0].ServerWebSearch {
		t.Errorf("server_web_search lost on save/reload: %+v", again.Endpoints[0])
	}
}

// Absent means false, and the field must stay out of the file when false so an
// untouched config keeps reading the way it did before this option existed.
func TestEndpoint_ServerWebSearchOmittedWhenFalse(t *testing.T) {
	c := Config{Endpoints: []Endpoint{{
		ID: "ds", Provider: "deepseek", Models: []EndpointModel{{Model: "deepseek-flash"}},
	}}}
	out, err := yaml.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "server_web_search") {
		t.Errorf("false flag should be omitted; got:\n%s", out)
	}
}

// DeepSeek's server-side search tool. Four conditions, all required; each case
// below flips exactly one of them.
func TestServerWebSearchEligible(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		baseURL  string
		protocol string
		model    string
		want     bool
	}{
		{
			name:     "vendor default base url, flash model",
			provider: "deepseek",
			model:    "deepseek-flash",
			want:     true,
		},
		{
			name:     "explicit official host",
			provider: "deepseek",
			baseURL:  "https://api.deepseek.com",
			model:    "deepseek-flash",
			want:     true,
		},
		{
			name:     "official host with trailing slash and path",
			provider: "deepseek",
			baseURL:  "https://api.deepseek.com/v1/",
			model:    "deepseek-flash",
			want:     true,
		},
		{
			name:     "explicit openai protocol is fine",
			provider: "deepseek",
			protocol: "openai",
			model:    "deepseek-flash",
			want:     true,
		},
		{
			name:     "relay host is refused",
			provider: "deepseek",
			baseURL:  "https://relay.example.com/v1",
			model:    "deepseek-flash",
			want:     false,
		},
		{
			name:     "lookalike host is refused",
			provider: "deepseek",
			baseURL:  "https://api.deepseek.com.evil.test",
			model:    "deepseek-flash",
			want:     false,
		},
		{
			name:     "other vendor is refused",
			provider: "openai",
			baseURL:  "https://api.deepseek.com",
			model:    "deepseek-flash",
			want:     false,
		},
		{
			name:     "anthropic protocol on a deepseek entry is refused",
			provider: "deepseek",
			protocol: "anthropic",
			model:    "deepseek-flash",
			want:     false,
		},
		{
			name:     "other model is refused",
			provider: "deepseek",
			model:    "deepseek-v4-pro",
			want:     false,
		},
		{
			name:     "empty model is refused",
			provider: "deepseek",
			model:    "",
			want:     false,
		},
		{
			name:     "unparseable base url is refused",
			provider: "deepseek",
			baseURL:  "://nope",
			model:    "deepseek-flash",
			want:     false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ServerWebSearchEligible(c.provider, c.baseURL, c.protocol, c.model); got != c.want {
				t.Errorf("ServerWebSearchEligible(%q, %q, %q, %q) = %v, want %v",
					c.provider, c.baseURL, c.protocol, c.model, got, c.want)
			}
		})
	}
}
