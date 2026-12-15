package container

import (
	"strings"
	"testing"
	"time"
)

func TestCopyNote(t *testing.T) {
	for _, c := range []struct {
		got, want string
	}{
		{copyNote(95*time.Second, 300<<20, 1<<30), "(1m35s, about 300 MiB of 1.0 GiB, 29%)"},
		{copyNote(10*time.Second, 2<<30, 1<<30), "(10s, 2.0 GiB so far)"}, // past the estimate: no share
		{copyNote(10*time.Second, -1, 1<<30), "(10s, image is 1.0 GiB)"},
		{copyNote(10*time.Second, -1, 0), "(10s)"},
	} {
		if !strings.HasSuffix(c.got, c.want) {
			t.Errorf("%q does not end with %q", c.got, c.want)
		}
	}
}
