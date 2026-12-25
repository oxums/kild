package discord

import (
	"encoding/json"
	"strings"
	"testing"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// A link shows where it leads: no text stands in for its address.
func TestLinksShowTheirAddress(t *testing.T) {
	const masked = "[Sign in](https://elsewhere.example)"
	p := &platform{}
	m := p.render(&chatv1.Message{Title: masked, Text: "Deployed " + masked, Fields: []*chatv1.Field{{Name: masked, Value: masked}}})
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "[Sign in](") || strings.Count(string(raw), "https://elsewhere.example") != 4 {
		t.Errorf("%s", raw)
	}
	if m = p.render(&chatv1.Message{Code: true, Text: "a[0](x)"}); !strings.Contains(m.Embeds[0].Description, "a[0](x)") { // no links in code
		t.Errorf("%q", m.Embeds[0].Description)
	}
}
