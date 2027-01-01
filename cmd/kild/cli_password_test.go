package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

// typed is what comes in over stdin.
func typed(t *testing.T, s string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, s)
	_ = w.Close()
	was := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = was; _ = r.Close() })
}

func codeOf(err error) string {
	if ce, ok := errors.AsType[*cliError](err); ok {
		return ce.Code
	}
	return ""
}

// TestCLIPassword: both passwords go to the server and to no line of output, and what ended is said.
func TestCLIPassword(t *testing.T) {
	const me = `{"user":{"email":"bo@example.com"},"hasPassword":true}`
	f := newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/session": rawReply(me), "POST /v1/me/password": rawReply(`{"ended":2}`)})
	typed(t, "the old one\nthe new one\n")
	out, err := runCmd(t, passwordCmd(), f, false, "--password-stdin")
	if err != nil || !strings.Contains(out, "Browsers signed out: 2. Access tokens, SSH keys, terminal links and connected accounts keep working.") || strings.Contains(out, "the old one") || strings.Contains(out, "the new one") {
		t.Errorf("%v\n%s", err, out)
	}
	if b := f.body(t, "POST /v1/me/password"); b["current"] != "the old one" || b["password"] != "the new one" || b["keepSessions"] != false {
		t.Errorf("%v", b)
	}
	typed(t, "the old one\nthe new one") // without the last line end
	if out, err := runCmd(t, passwordCmd(), f, false, "--password-stdin", "--keep-sessions"); err != nil || !strings.Contains(out, "Your browsers stay signed in.") || f.body(t, "POST /v1/me/password")["keepSessions"] != true {
		t.Errorf("%v\n%s", err, out)
	}
	typed(t, "only one\n")
	if _, err := runCmd(t, passwordCmd(), f, false, "--password-stdin"); codeOf(err) != "input_required" {
		t.Errorf("one line: %v", err)
	}
	if _, err := runCmd(t, passwordCmd(), f, false); codeOf(err) != "input_required" {
		t.Errorf("no terminal to ask in: %v", err)
	}

	f = newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/session": rawReply(`{"user":{"email":"cal@example.com"},"hasPassword":false}`)})
	if _, err := runCmd(t, passwordCmd(), f, false); codeOf(err) != "browser_only" || !strings.Contains(err.Error(), "cal@example.com has no password yet") {
		t.Errorf("without a password: %v", err)
	}
}
