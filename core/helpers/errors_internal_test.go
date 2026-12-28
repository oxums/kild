package helpers

import (
	"strings"
	"testing"
)

// The hint is in logs and on pages: it names the proxy and never its password.
func TestProxyHint(t *testing.T) {
	for v, want := range map[string]string{
		"http://user:secret@proxy.example:3128": "HTTPS_PROXY=proxy.example:3128",
		"user:secret@proxy.example:3128":        "HTTPS_PROXY is set",
		"proxy.example:3128":                    "HTTPS_PROXY is set",
	} {
		t.Setenv("HTTPS_PROXY", v)
		if got := proxyHint(); !strings.Contains(got, want) || strings.Contains(got, "secret") {
			t.Errorf("%s: %q", v, got)
		}
	}
}
