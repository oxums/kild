package fneditor

import (
	"testing"
)

func TestSameOriginAllowed(t *testing.T) {
	for _, c := range []struct {
		setting, ext string
		want         bool
	}{
		{"all", "anyone.anything", true},
		{"all", "", true},
		{"", "kild.kild-functions", false},
		{"kild.kild-functions, vscode.markdown-language-features", "Kild.Kild-Functions", true},
		{"kild.kild-functions,vscode.markdown-language-features", "vscode.markdown-language-features", true},
		{"kild.kild-functions", "evil.kild-functions", false},
		{"kild.kild-functions", "", false},
		{"kild.kild-functions vscode", "", true},
	} {
		if got := SameOriginAllowed(c.setting, c.ext); got != c.want {
			t.Errorf("SameOriginAllowed(%q, %q) = %v", c.setting, c.ext, got)
		}
	}
}
