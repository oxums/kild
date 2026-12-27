//go:build !usercli

package main

import (
	"testing"

	"github.com/lu2000luk/kild/core/datalock"
)

// A server in a container is process 1 there. On the machine that number is the
// system itself, so the advice must never be to end it by number.
func TestHeldFolderAdvice(t *testing.T) {
	for _, x := range []struct {
		held datalock.Owner
		cmd  string
	}{
		{datalock.Owner{PID: 4711, Host: "box", OS: "linux"}, "kill 4711"},
		{datalock.Owner{PID: 4711, Host: "box", OS: "windows"}, "taskkill /PID 4711"},
		{datalock.Owner{PID: 1, Host: "3f2a9c1b2d3e", OS: "linux"}, "docker stop 3f2a9c1b2d3e"},
		{datalock.Owner{}, ""},
	} {
		if e := heldProblem(&datalock.HeldError{Dir: "/data", Owner: x.held}); e.Cmd != x.cmd || e.Fix == "" {
			t.Errorf("%+v: %q, want %q (%s)", x.held, e.Cmd, x.cmd, e.Fix)
		}
	}
}
