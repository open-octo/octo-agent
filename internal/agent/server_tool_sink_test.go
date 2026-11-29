package agent

import (
	"strings"
	"testing"
)

// Every free-text field on a step is bounded: a hostile or buggy upstream can
// put arbitrary text in queries, URLs, titles, etc., and without a cap those
// would flow into the WS stream and the replay buffer.
func TestCapServerToolStep_BoundsAllFields(t *testing.T) {
	long := strings.Repeat("x", 10000)
	step := &ServerToolStep{
		ID:      "srv1",
		Action:  "search",
		Queries: []string{long},
		URL:     long,
		Pattern: long,
		Sources: []ServerToolSource{{
			Title: long, URL: long, Snippet: long, SiteName: long, Published: long,
		}},
		Page: &ServerToolPage{URL: long, Title: long, Published: long},
	}
	capServerToolStep(step)

	for _, q := range step.Queries {
		if len([]rune(q)) > serverToolMaxFieldRunes+1 {
			t.Errorf("query not capped: %d runes", len([]rune(q)))
		}
	}
	if len([]rune(step.URL)) > serverToolMaxFieldRunes+1 {
		t.Errorf("URL not capped: %d runes", len([]rune(step.URL)))
	}
	if len([]rune(step.Pattern)) > serverToolMaxFieldRunes+1 {
		t.Errorf("pattern not capped: %d runes", len([]rune(step.Pattern)))
	}
	if len([]rune(step.Page.URL)) > serverToolMaxFieldRunes+1 {
		t.Errorf("page URL not capped: %d runes", len([]rune(step.Page.URL)))
	}
	if len([]rune(step.Sources[0].Title)) > serverToolMaxFieldRunes+1 {
		t.Errorf("source title not capped: %d runes", len([]rune(step.Sources[0].Title)))
	}
	if len([]rune(step.Sources[0].Snippet)) > serverToolMaxSnippetRunes+1 {
		t.Errorf("snippet not capped: %d runes", len([]rune(step.Sources[0].Snippet)))
	}
}

// Sources beyond the cap are dropped.
func TestCapServerToolStep_DropsExcessSources(t *testing.T) {
	step := &ServerToolStep{
		ID:      "srv1",
		Action:  "search",
		Sources: make([]ServerToolSource, 50),
	}
	for i := range step.Sources {
		step.Sources[i] = ServerToolSource{Title: "t", URL: "u"}
	}
	capServerToolStep(step)
	if len(step.Sources) != serverToolMaxSources {
		t.Errorf("sources = %d, want %d", len(step.Sources), serverToolMaxSources)
	}
}
