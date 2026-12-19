package deploy

import (
	"strings"
	"testing"
)

func TestWildcardCover(t *testing.T) {
	pubs := []Publisher{
		{Via: PublishRouter, Kind: PublishRouter, Enabled: true, Base: "apps.example.com"},
		{Via: "cf1", Kind: "cf", Enabled: true, Base: "tunnel.example.com"},
		{Via: "cf2", Kind: "cf", Enabled: false, Base: "off.example.com"},
		{Via: "cf3", Kind: "cf", Enabled: true, Base: "apps.example.com"}, // same base as the router: the exposure wins
		{Via: "ts1", Kind: "ts", Enabled: true, Base: ""},
	}
	for _, c := range []struct {
		host, via string
	}{
		{"web.apps.example.com", "cf3"},
		{"WEB.Apps.Example.com.", "cf3"},
		{"api.tunnel.example.com", "cf1"},
		{"a.b.apps.example.com", ""}, // two levels: not covered
		{"apps.example.com", ""},     // the apex
		{"*.apps.example.com", ""},   // a wildcard is no label
		{"-x.apps.example.com", ""},  // invalid label
		{"x.off.example.com", ""},    // disabled exposure
		{"x.example.org", ""},
		{"", ""},
	} {
		p, ok := WildcardCover(pubs, c.host)
		if got := map[bool]string{true: p.Via}[ok]; got != c.via {
			t.Errorf("WildcardCover(%q) = %q, want %q", c.host, got, c.via)
		}
	}
	if p, ok := WildcardCover(pubs[:1], "web.apps.example.com"); !ok || p.Via != PublishRouter {
		t.Errorf("router alone: got %v %v", p, ok)
	}
	if p, ok := WildcardCover(pubs[:2], "x.off.example.com"); ok {
		t.Errorf("no base: got %v", p)
	}
}

func TestCoverNote(t *testing.T) {
	pubs := []Publisher{{Via: PublishRouter, Kind: PublishRouter, Base: "apps.example.com"}}
	if n := CoverNote(pubs, "a.b.apps.example.com"); !strings.Contains(n, "a-b.apps.example.com") {
		t.Errorf("deep: %q", n)
	}
	if n := CoverNote(pubs, "apps.example.com"); !strings.Contains(n, "apex") {
		t.Errorf("apex: %q", n)
	}
	if n := CoverNote(pubs, "web.apps.example.com"); n != "" {
		t.Errorf("covered: %q", n)
	}
	if n := CoverNote(pubs, "api.example.org"); n != "" {
		t.Errorf("elsewhere: %q", n)
	}
}

func TestValidLabel(t *testing.T) {
	for l, want := range map[string]bool{"web": true, "a-1": true, "": false, "-a": false, "a-": false, "A": false, "a_b": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false} {
		if ValidLabel(l) != want {
			t.Errorf("ValidLabel(%q) != %v", l, want)
		}
	}
}
