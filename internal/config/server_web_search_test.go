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
		name  string
		ep    Endpoint
		model string
		want  bool
	}{
		{
			name:  "vendor default base url, flash model",
			ep:    Endpoint{Provider: "deepseek"},
			model: "deepseek-flash",
			want:  true,
		},
		{
			name:  "explicit official host",
			ep:    Endpoint{Provider: "deepseek", BaseURL: "https://api.deepseek.com"},
			model: "deepseek-flash",
			want:  true,
		},
		{
			name:  "official host with trailing slash and path",
			ep:    Endpoint{Provider: "deepseek", BaseURL: "https://api.deepseek.com/v1/"},
			model: "deepseek-flash",
			want:  true,
		},
		{
			name:  "relay host is refused",
			ep:    Endpoint{Provider: "deepseek", BaseURL: "https://relay.example.com/v1"},
			model: "deepseek-flash",
			want:  false,
		},
		{
			name:  "lookalike host is refused",
			ep:    Endpoint{Provider: "deepseek", BaseURL: "https://api.deepseek.com.evil.test"},
			model: "deepseek-flash",
			want:  false,
		},
		{
			name:  "other vendor is refused",
			ep:    Endpoint{Provider: "openai", BaseURL: "https://api.deepseek.com"},
			model: "deepseek-flash",
			want:  false,
		},
		{
			name:  "anthropic protocol on a deepseek entry is refused",
			ep:    Endpoint{Provider: "deepseek", Protocol: "anthropic"},
			model: "deepseek-flash",
			want:  false,
		},
		{
			name:  "other model is refused",
			ep:    Endpoint{Provider: "deepseek"},
			model: "deepseek-v4-pro",
			want:  false,
		},
		{
			name:  "empty model is refused",
			ep:    Endpoint{Provider: "deepseek"},
			model: "",
			want:  false,
		},
		{
			name:  "unparseable base url is refused",
			ep:    Endpoint{Provider: "deepseek", BaseURL: "://nope"},
			model: "deepseek-flash",
			want:  false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ServerWebSearchEligible(c.ep, c.model); got != c.want {
				t.Errorf("ServerWebSearchEligible(%+v, %q) = %v, want %v", c.ep, c.model, got, c.want)
			}
		})
	}
}
