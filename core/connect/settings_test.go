package connect

import "testing"

// connect.environment.modes: values written before http mode (D312) keep
// their meaning, and every value of the enum parses.
func TestAllows(t *testing.T) {
	for _, c := range []struct {
		modes                string
		ports, tunnel, httpm bool
	}{
		{"both", true, true, false}, // ports+tunnel, as before
		{"ports", true, false, false},
		{"tunnel", false, true, false},
		{"http", false, false, true},
		{"ports+http", true, false, true},
		{"tunnel+http", false, true, true},
		{"all", true, true, true},
		{"", false, false, false},
	} {
		if got := [3]bool{Allows(c.modes, ModePorts), Allows(c.modes, ModeTunnel), Allows(c.modes, ModeHTTP)}; got != [3]bool{c.ports, c.tunnel, c.httpm} {
			t.Errorf("%q: %v", c.modes, got)
		}
	}
	if SetModes.Default != "all" { // every mode: an install that never set it keeps tunnel mode after the upgrade
		t.Errorf("default %v", SetModes.Default)
	}
}
