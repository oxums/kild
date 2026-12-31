package nodes

import "testing"

// A node in the server's own network must not get into public DNS records by
// the address it connects from (Places).
func TestPublic(t *testing.T) {
	for address, want := range map[string]bool{
		"203.0.113.7": true, "2001:db8::7": true, "172.32.0.1": true, "::ffff:203.0.113.7": true,
		"": false, "192.168.178.20": false, "10.0.0.4": false, "172.16.0.9": false, "100.101.102.103": false,
		"127.0.0.1": false, "::1": false, "fe80::1": false, "fd12::7": false, "fd7a:115c:a1e0::7": false /* Tailscale */, "::ffff:10.0.0.4": false, "berlin.example": false,
	} {
		if got := Public(address); got != want {
			t.Errorf("Public(%q) = %v", address, got)
		}
	}
}
