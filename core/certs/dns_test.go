package certs

import (
	"context"
	"net"
	"strings"
	"testing"
)

type fakeDNS struct {
	cname map[string]string
	hosts map[string][]string
}

func (f fakeDNS) LookupCNAME(_ context.Context, h string) (string, error) {
	h = canon(h)
	for f.cname[h] != "" {
		h = f.cname[h]
	}
	if _, ok := f.hosts[h]; !ok {
		return "", &net.DNSError{Err: "no such host", Name: h, IsNotFound: true}
	}
	return h + ".", nil
}

func (f fakeDNS) LookupHost(ctx context.Context, h string) ([]string, error) {
	c, err := f.LookupCNAME(ctx, h)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), f.hosts[canon(c)]...), nil
}

func TestCheckDNS(t *testing.T) {
	r := fakeDNS{
		cname: map[string]string{"api.example.com": "web-x7k2.kild.app", "chain.example.com": "api.example.com", "wrong.example.com": "elsewhere.net",
			"web-x7k2.kild.app": "edge.kild.app"},
		hosts: map[string][]string{"edge.kild.app": {"203.0.113.7"}, "example.com": {"203.0.113.7"}, "elsewhere.net": {"198.51.100.1"},
			"stale.example.com": {"203.0.113.7", "198.51.100.9"}},
	}
	target := "web-x7k2.kild.app"
	for _, c := range []struct {
		host  string
		ready bool
		msg   string
	}{
		{"api.example.com", true, ""},
		{"chain.example.com", true, ""},  // CNAME chain to the same canonical name
		{"example.com", true, ""},        // apex: ALIAS or A record with the target's address
		{"web-x7k2.kild.app.", true, ""}, // the target itself
		{"wrong.example.com", false, "not to web-x7k2.kild.app"},
		{"stale.example.com", false, "change it to a CNAME"}, // one address too many
		{"missing.example.com", false, "no DNS record yet: add a CNAME record missing.example.com → web-x7k2.kild.app"},
	} {
		got := CheckDNS(context.Background(), r, c.host, target)
		if got.Ready != c.ready || !strings.Contains(got.Message, c.msg) {
			t.Errorf("%s: %+v", c.host, got)
		}
	}
}
