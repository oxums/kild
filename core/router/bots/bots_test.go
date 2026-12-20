package bots

import (
	"testing"

	"github.com/lu2000luk/kild/core/router"
)

// Every list's rule is a valid ordinary rule within the default limits, and
// matches what it should.
func TestListRules(t *testing.T) {
	for _, l := range Lists {
		r := l.Rule()
		if err := router.Validate([]router.Rule{r}, router.Limits{MaxPattern: 512, MaxConditions: 20}, router.Caps{}, nil); err != nil {
			t.Errorf("%s: %v", l.ID, err)
		}
		for _, ua := range l.UserAgents {
			if !l.Matches("Mozilla/5.0 (compatible; " + ua + "/1.0)") {
				t.Errorf("%s does not match %q", l.ID, ua)
			}
		}
	}
	ai, _ := Get("ai-crawlers")
	if ai.Matches("Mozilla/5.0 (Windows NT 10.0) Chrome/130.0 Safari/537.36") {
		t.Fatal("a browser is no crawler")
	}
	if !ai.Matches("mozilla/5.0 gptbot/1.2") {
		t.Fatal("matching ignores case")
	}
}
