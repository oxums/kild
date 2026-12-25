package docs

import (
	"testing"
	"testing/fstest"
)

func TestTroubleshooting(t *testing.T) {
	rows := Troubleshooting(fstest.MapFS{"g.mdx": {Data: []byte("## Sizes\n\n| **too early** | no |\n\n## Troubleshooting\n\n### Editor, ports and SSH\n\n" +
		"| You see | Why |\n|---|---|\n| **port … is not open** (in the log), **Failed** | x **not a match** |\n\n" +
		"### Setup `failed`\n\n| **the `port` … is not open yet** | y |\n\n## After\n\n| **too late** | no |\n")}}, "g.mdx")
	for text, want := range map[string]string{
		"Port 3000 is not open":                    "editor-ports-and-ssh",
		"It ended: the `port` 80\nis not open yet": "setup-failed", // the more exact words win
		"Failed":      "", // one word matches by chance
		"not a match": "",
		"too early":   "",
		"too late":    "",
		"":            "",
	} {
		if got := rows.Section(text); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
	if got := Troubleshooting(fstest.MapFS{}, "g.mdx").Section("Port 1 is not open"); got != "" {
		t.Errorf("a page that is not there: %q", got)
	}
}
