package main

import "testing"

func TestBoxSlug(t *testing.T) {
	for in, want := range map[string]string{"AI · Debian": "ai-debian", "Ubuntu": "ubuntu", "Build · Debian": "build-debian", "ai-debian": "ai-debian"} {
		if got := boxSlug(in); got != want {
			t.Errorf("boxSlug(%q) = %q, want %q", in, got, want)
		}
	}
}
