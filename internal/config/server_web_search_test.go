package config

import "testing"

// ServerWebSearchEligible decides whether an endpoint/model pair may declare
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
