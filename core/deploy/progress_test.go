package deploy

import (
	"strings"
	"testing"
	"time"
)

func TestWaitNote(t *testing.T) {
	for _, c := range []struct {
		got  string
		want []string
	}{
		{waitNote(0, 0, 2, 75*time.Second, 28*time.Minute, 0, "/health", 8080), []string{"Still preparing", "0 of 2", "1m15s", "28m0s"}},
		{waitNote(2, 1, 2, 30*time.Second, 0, 4*time.Minute, "/health", 8080), []string{"health check", "1 of 2", "/health port 8080", "4m0s"}},
		{waitNote(1, 0, 1, 5*time.Second, 0, -time.Second, "", 0), []string{"1 of 1 replica(s) to report healthy", "gives up in 0s"}},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.got, w) {
				t.Errorf("%q lacks %q", c.got, w)
			}
		}
	}
}
