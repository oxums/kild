package caddy

import (
	"strings"
	"testing"

	"github.com/lu2000luk/kild/plugins/ingress/internal/tmpl"
)

// TestSplitRendering (D196): a route with a release split picks the group in
// kild_split, then one upstream per live group behind a vars matcher.
func TestSplitRendering(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", DialTimeoutMillis: 1000, LogLevel: "INFO"}
	out, err := c.caddyJSON(tmpl.SplitTable(250), "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{`"handler":"kild_split"`, `"cookie":"kild_release"`, `"header":"X-Kild-Preview"`,
		`"vars":{"kild_split":["dep_new"]}`, `"vars":{"kild_split":["dep_old"]}`, `"dial":"10.0.3.9:8080"`} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s:\n%s", want, s)
		}
	}
	// An invalid split serves as without one (Validate reports it).
	bad := tmpl.SplitTable(250)
	bad.HttpRoutes[0].Split.Groups[0].Permille = 1
	out, err = c.caddyJSON(bad, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "kild_split") {
		t.Error("an invalid split was rendered")
	}
}
