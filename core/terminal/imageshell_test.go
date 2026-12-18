package terminal

import (
	"slices"
	"testing"
)

func TestImageShell(t *testing.T) {
	for _, c := range []struct {
		cmd, want []string
	}{
		{[]string{"zsh"}, []string{"zsh"}},
		{[]string{"/bin/bash", "-l"}, []string{"/bin/bash", "-l"}},
		{[]string{"/bin/sh", "-c", "sleep 1"}, nil},
		{[]string{"node", "server.js"}, nil},
		{nil, nil},
	} {
		if got := ImageShell(c.cmd); !slices.Equal(got, c.want) {
			t.Errorf("ImageShell(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}
