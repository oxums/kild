package outbound

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/lu2000luk/kild/core/config"
)

func TestBlocked(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "168.63.129.16", "::1", "fd00::1", "fe80::1", "0.0.0.0", "::ffff:127.0.0.1", "224.0.0.1",
		"64:ff9b::a00:5", "64:ff9b::a00:5%eth0", "fe80::1%eth0"} {
		if !Blocked(netip.MustParseAddr(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if Blocked(netip.MustParseAddr(s)) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestClientRefusesLoopbackUnlessAllowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	_, err := Client(nil).Get(srv.URL)
	var be *BlockedError
	if !errors.As(err, &be) || !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("want a BlockedError, got %v", err)
	}
	cfg := config.NewResolver(nil, map[string]any{"outbound.allowed_hosts": "127.0.0.0/8"})
	resp, err := Client(cfg).Get(srv.URL + "/redirect")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirects must not be followed: %d", resp.StatusCode)
	}
}

func TestCheckURL(t *testing.T) {
	if _, err := CheckURL("https://hooks.example.com/x", false); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"ftp://x", "http://x", "https://u:p@x/", "https:///nohost", "::"} {
		if _, err := CheckURL(bad, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
