package fneditor

import (
	"strings"
	"testing"
)

// hostPage is a stand-in for VS Code's pre/index.html: the anchors the patch
// needs and, with csp, a CSP that pins the script's hash.
func hostPage(script string, csp bool) string {
	head := "<!DOCTYPE html>\n<html><head>\n"
	if csp {
		head += `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; script-src 'sha256-` + scriptHash(script) + `' 'self'; frame-src 'self';">` + "\n"
	} else {
		head += "<script></script>\n" // index-no-csp.html's empty script
	}
	return head + scriptOpen + script + "</script>\n</head></html>\n"
}

const hostScript = "\n\t\tconst searchParams = new URL(location.toString()).searchParams;\n\t\t" + swAnchor +
	"\n\t\tasync function signalReady() {\n\t\t\t\tconst parentOrigin = searchParams.get('parentOrigin');\n\t\t\t\t" + hashAnchor + "\n\t\t\t\t\tthrow new Error('no');\n\t\t\t\t}\n\t\t}\n\t\tfunction areServiceWorkersEnabled() { return !!navigator.serviceWorker; }\n\t"

func TestPatchWebviewHost(t *testing.T) {
	out, err := PatchWebviewHost([]byte(hostPage(hostScript, true)))
	if err != nil {
		t.Fatal(err)
	}
	page := string(out)
	start := strings.Index(page, scriptOpen) + len(scriptOpen)
	script := page[start : start+strings.Index(page[start:], "</script>")]
	if !strings.Contains(script, swPatched) || strings.Contains(script, swAnchor) || !strings.Contains(script, hashPatch+hashAnchor) {
		t.Fatalf("not patched:\n%s", script)
	}
	if !strings.Contains(page, "'sha256-"+scriptHash(script)+"'") || strings.Contains(page, scriptHash(hostScript)) {
		t.Fatalf("the pinned hash was not rewritten:\n%s", page)
	}

	noCSP, err := PatchWebviewHost([]byte(hostPage(hostScript, false)))
	if err != nil || strings.Contains(string(noCSP), "sha256-") || !strings.Contains(string(noCSP), swPatched) {
		t.Fatalf("index-no-csp.html: %v\n%s", err, noCSP)
	}

	wrong := strings.Replace(hostPage(hostScript, true), scriptHash(hostScript), scriptHash("other"), 1)
	if _, err := PatchWebviewHost([]byte(wrong)); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a page whose pinned hash differs was patched: %v", err)
	}
	for name, script := range map[string]string{
		"no service worker line": strings.Replace(hostScript, swAnchor, "const disableServiceWorker = false;", 1),
		"no subtle check":        strings.Replace(hostScript, hashAnchor, "if (!globalThis.crypto) {", 1),
		"two subtle checks":      hostScript + hashAnchor + "}",
	} {
		if _, err := PatchWebviewHost([]byte(hostPage(script, true))); err == nil {
			t.Errorf("%s: patched", name)
		}
	}
	if _, err := PatchWebviewHost([]byte("<html></html>")); err == nil {
		t.Error("a page without a module script was patched")
	}
}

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
