package main

import "testing"

// The words are core/deploy/listen.go's: a deployment is active while its app has yet to listen.
func TestShownState(t *testing.T) {
	for _, c := range []struct {
		state, message, want string
		g                    glyph
	}{
		{"active", "", "active", gOK},
		{"active", "Running", "active", gOK},
		{"active", "Starting: nothing listens on port 25565 yet.", "starting", gActive},
		{"active", "Not answering: nothing listens on port 25565, 5m after it started.", "not answering", gWarn},
		{"crashed", "Not answering: x", "crashed", gFail},
		{"sleeping", "Waking up: starting", "sleeping", gOK},
	} {
		if s, g := shownState(c.state, c.message); s != c.want || g != c.g {
			t.Errorf("shownState(%q, %q) = %q, %v; want %q, %v", c.state, c.message, s, g, c.want, c.g)
		}
	}
}
