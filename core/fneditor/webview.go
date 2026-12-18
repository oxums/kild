package fneditor

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Same-origin webviews (D144). VS Code frames each webview from an origin of
// its own, <hash>.<host>, and its host page (pre/index.html) refuses to run
// anywhere else, without crypto.subtle, or without service workers. On plain
// HTTP none of that can work (W3C Secure Contexts), so Kild serves a patched
// host page from its own address: it skips the hostname check when the parent
// is the same origin (as code-server's patches/webview.diff does) and runs
// without its service worker where the browser has none.

const (
	scriptOpen = `<script async type="module">`
	swAnchor   = `const disableServiceWorker = searchParams.has('disableServiceWorker');`
	swPatched  = `const disableServiceWorker = searchParams.has('disableServiceWorker') || !areServiceWorkersEnabled();`
	hashAnchor = `if (!crypto.subtle) {`
	hashPatch  = "if (parentOrigin === location.origin) { return start(parentOrigin); }\n\t\t\t\t"
)

var pinnedHash = regexp.MustCompile(`'sha256-([A-Za-z0-9+/=]+)'`)

// PatchWebviewHost patches a build's pre/index.html (or index-no-csp.html)
// for same-origin webviews and rewrites the script hash its CSP pins. It
// refuses a page it does not recognise rather than guess.
func PatchWebviewHost(page []byte) ([]byte, error) {
	s := string(page)
	if strings.Count(s, scriptOpen) != 1 {
		return nil, errors.New("the webview host page has no single module script")
	}
	start := strings.Index(s, scriptOpen) + len(scriptOpen)
	end := strings.Index(s[start:], "</script>")
	if end < 0 {
		return nil, errors.New("the webview host page's module script is not closed")
	}
	end += start
	head, script, tail := s[:start], s[start:end], s[end:]
	pins := pinnedHash.FindAllStringSubmatch(head, -1)
	if len(pins) > 1 {
		return nil, errors.New("the webview host page pins more than one script hash")
	}
	if len(pins) == 1 && pins[0][1] != scriptHash(script) {
		return nil, errors.New("the webview host page's pinned script hash does not match its script (a modified build)")
	}
	for _, a := range []string{swAnchor, hashAnchor} {
		if n := strings.Count(script, a); n != 1 {
			return nil, fmt.Errorf("the webview host page has %d copies of %q, expected 1", n, a)
		}
	}
	script = strings.Replace(script, swAnchor, swPatched, 1)
	script = strings.Replace(script, hashAnchor, hashPatch+hashAnchor, 1)
	if len(pins) == 1 {
		head = strings.Replace(head, pins[0][0], "'sha256-"+scriptHash(script)+"'", 1)
	}
	var b bytes.Buffer
	b.WriteString(head)
	b.WriteString(script)
	b.WriteString(tail)
	return b.Bytes(), nil
}

func scriptHash(script string) string {
	h := sha256.Sum256([]byte(script))
	return base64.StdEncoding.EncodeToString(h[:])
}

// WebviewFiles are the files the same-origin webview host serves (never the
// rest of the build).
var WebviewFiles = map[string]bool{"index.html": true, "index-no-csp.html": true, "fake.html": true, "service-worker.js": true}

// SameOriginAllowed reports whether functions.editor.webview_same_origin lets
// an extension's webviews run on Kild's own address: "all", or a comma- or
// space-separated list of extension ids (publisher.name) and "vscode" for VS
// Code's own views (extension pages, release notes), which carry no id.
func SameOriginAllowed(setting, extensionID string) bool {
	id := strings.ToLower(strings.TrimSpace(extensionID))
	if id == "" {
		id = "vscode"
	}
	for _, f := range strings.FieldsFunc(strings.ToLower(setting), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if f == "all" || f == id {
			return true
		}
	}
	return false
}
