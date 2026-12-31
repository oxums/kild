package allow

import (
	"net/netip"
	"slices"
	"testing"
)

func TestSplitAndMatch(t *testing.T) {
	cidrs, domains, err := Split([]string{" API.Stripe.com ", "203.0.113.9/24", "198.51.100.7", "*.github.com", ""})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cidrs, []string{"203.0.113.0/24", "198.51.100.7/32"}) || !slices.Equal(domains, []string{"api.stripe.com", "*.github.com"}) {
		t.Fatalf("split: %v %v", cidrs, domains)
	}
	for _, bad := range []string{"localhost", "exa mple.com", "-a.com", "*.", "http://x.com"} {
		if _, _, err := Split([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for name, want := range map[string]bool{"api.stripe.com.": true, "API.STRIPE.COM": true, "x.api.stripe.com": false, "raw.github.com": true, "a.b.github.com": true, "github.com": false, "evilgithub.com": false} {
		if got := Match(domains, name); got != want {
			t.Errorf("Match(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestWithin(t *testing.T) {
	ceiling := []string{"*.github.com", "api.stripe.com", "203.0.113.0/24"}
	for entry, want := range map[string]bool{
		"api.github.com":     true,
		"*.api.github.com":   true,
		"*.github.com":       true,
		"github.com":         false, // the wildcard is below github.com only
		"api.stripe.com":     true,
		"*.api.stripe.com":   false, // a plain name covers only itself
		"evil.com":           false,
		"203.0.113.7":        true,
		"203.0.113.128/25":   true,
		"203.0.0.0/16":       false,
		"198.51.100.1":       false,
		"not a valid entry!": false,
	} {
		if got := Within(ceiling, entry); got != want {
			t.Errorf("Within(%q) = %v, want %v", entry, got, want)
		}
	}
}

func TestValidHost(t *testing.T) {
	for host, want := range map[string]bool{"repo.example.com": true, "1.repo.example.com": true, "xn--bcher-kva.example": true, "*.example.com": false, "10.0.0.1": false, "127.1": false, "0x7f.1": false, "x.0x7f000001": false, "example.com/x": false, "localhost": false, "": false} {
		if ValidHost(host) != want {
			t.Errorf("%q: %v", host, !want)
		}
	}
	for host, want := range map[string]bool{"2130706433": true, "::1": true, "fe80::1": true, "0x7f000001": true, "a1.example.com": false} {
		if IsAddress(host) != want {
			t.Errorf("%q is an address: %v", host, !want)
		}
	}
}

func TestEmbedded(t *testing.T) {
	for in, want := range map[string]string{"64:ff9b::a00:1": "10.0.0.1", "::ffff:10.0.0.1": "10.0.0.1", "10.0.0.1": "10.0.0.1", "2606:2800::1": "2606:2800::1", "64:ff9b:1::a00:1": "64:ff9b:1::a00:1"} {
		if got := Embedded(netip.MustParseAddr(in)).String(); got != want {
			t.Errorf("%s stands for %s, want %s", in, got, want)
		}
	}
}
