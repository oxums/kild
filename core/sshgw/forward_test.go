package sshgw

import "testing"

func TestForwardAllowed(t *testing.T) {
	for host, want := range map[string]bool{
		"": true, "localhost": true, "db": true, "db.internal": true, "10.0.0.5": true, "127.0.0.1": true, "::1": true, "[fd12::1]": true,
		"example.com": false, "8.8.8.8": false, "2001:4860:4860::8888": false,
		"169.254.169.254": false, "::ffff:169.254.169.254": false, "metadata.google.internal": false, "metadata": false, "fd00:ec2::254": false,
	} {
		if got := forwardAllowed(host, false) == nil; got != want {
			t.Errorf("forwardAllowed(%q) = %v, want %v", host, got, want)
		}
	}
	for _, h := range []string{"example.com", "8.8.8.8"} {
		if forwardAllowed(h, true) != nil {
			t.Errorf("%s refused with sshgw.forward.public on", h)
		}
	}
	if forwardAllowed("169.254.169.254", true) == nil || forwardAllowed("168.63.129.16", true) == nil || forwardAllowed("metadata.google.internal", true) == nil {
		t.Error("metadata allowed with sshgw.forward.public on")
	}
}
