package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/update"
)

// TestOnlyTheOfferedVersion: another Kild installs the release its page showed, never one of its choosing.
func TestOnlyTheOfferedVersion(t *testing.T) {
	latest := &update.Release{Version: "0.5.0"}
	for v, want := range map[string]bool{"0.5.0": true, "v0.5.0": true, "0.4.1": false, "0.6.0": false, "": false} {
		if offered(v, latest) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
	if offered("0.5.0", nil) {
		t.Error("nothing is offered, and it is installed")
	}
}
