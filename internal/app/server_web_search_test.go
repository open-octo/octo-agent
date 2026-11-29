package app

import (
	"testing"

	"github.com/open-octo/octo-agent/internal/provider/openai"
)

// The flag is decided by config.ServerWebSearchEligible at the call sites and
// only forwarded here; this pins that the forwarding actually happens, since a
// silently dropped option would make the toggle look broken with no error.
func TestNewSender_ForwardsServerWebSearch(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		s, err := NewSender(SenderOptions{
			Provider:        "deepseek",
			APIKey:          "k",
			ServerWebSearch: enabled,
		})
		if err != nil {
			t.Fatalf("NewSender: %v", err)
		}
		c, ok := s.(sender).p.(*openai.Client)
		if !ok {
			t.Fatalf("client type = %T, want *openai.Client", s.(sender).p)
		}
		if c.ServerWebSearch != enabled {
			t.Errorf("ServerWebSearch = %v, want %v", c.ServerWebSearch, enabled)
		}
	}
}
