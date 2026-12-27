package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseInvite(t *testing.T) {
	const tok = "kild_tsh_abc"
	for in, want := range map[string][2]string{
		"https://k.example.com/join#" + tok:            {"https://k.example.com", tok},
		" 'https://k.example.com/join#" + tok + "' \n": {"https://k.example.com", tok},
		"kild join https://k.example.com/join#" + tok:  {"https://k.example.com", tok},
		"http://localhost:7680/join#" + tok:            {"http://localhost:7680", tok},
		"https://k.example.com/base/join/#" + tok:      {"https://k.example.com/base", tok},
		tok: {"", tok},
	} {
		if s, k, err := parseInvite(in); err != nil || s != want[0] || k != want[1] {
			t.Errorf("parseInvite(%q) = %q %q %v", in, s, k, err)
		}
	}
	for _, in := range []string{"", "https://k.example.com/join", "https://k.example.com/join#", "https://k.example.com/join?t=" + tok, "ftp://x/join#" + tok, "hello"} {
		if _, _, err := parseInvite(in); err == nil {
			t.Errorf("parseInvite(%q) accepted", in)
		}
	}
}

// A link can point to anybody's server: it gets no token of another one.
func TestJoinSendsNoForeignToken(t *testing.T) {
	old, saved := cf, loadedConfig
	loadedConfig = &cliConfig{} // not this machine's
	defer func() { cf, loadedConfig = old, saved }()
	cf.server, cf.token = "https://mine.example.com", "kild_pat_secret"
	c, err := joinClient("https://evil.example.com")
	if err != nil || c.token != "" {
		t.Fatalf("token %q, %v", c.token, err)
	}
	if c, err = joinClient("https://mine.example.com"); err != nil || c.token != "kild_pat_secret" {
		t.Fatalf("%v", err)
	}
}

// A guest's terminal: the token goes in the first message, a drop reconnects with the offset, and the end is told in words.
func TestJoinTerminal(t *testing.T) {
	old, saved := cf, loadedConfig
	loadedConfig = &cliConfig{} // not this machine's
	defer func() { cf, loadedConfig = old, saved }()
	cf.server, cf.token, cf.timeout = "", "", 5e9
	t.Setenv("KILD_CLI_TERMINAL_PING_INTERVAL", "20ms")
	var dials atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/terminal-guest/look", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"state":"ready","service":"api","maker":"Ada","sessionSeconds":3600}`))
	})
	mux.HandleFunc("POST /v1/terminal-guest/join", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"sessionToken":"kild_tgs_x"}`))
	})
	mux.HandleFunc("GET /v1/terminal-guest/socket", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("the address says %q", r.URL.RawQuery)
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, b, _ := conn.Read(r.Context())
		var m struct {
			Type, Token string
			Offset      int64
		}
		_ = json.Unmarshal(b, &m)
		n := dials.Add(1)
		if m.Type != "auth" || m.Token != "kild_tgs_x" || m.Offset != int64(n-1)*5 {
			t.Errorf("dial %d said %s", n, b)
		}
		say := func(s string) { _ = conn.Write(context.Background(), websocket.MessageText, []byte(s)) }
		if n == 1 {
			say(`{"type":"session","offset":0}`)
			_ = conn.Write(r.Context(), websocket.MessageBinary, []byte("hello"))
			_ = conn.Close(websocket.StatusGoingAway, "")
			return
		}
		if _, b, err := conn.Read(r.Context()); err != nil || string(b) != `{"type":"ping"}` {
			t.Errorf("a quiet connection says %s, %v", b, err)
		}
		say(fmt.Sprintf(`{"type":"session","offset":5,"resumed":true,"endsMs":%d,"warnMs":300000}`, time.Now().Add(2*time.Minute+30*time.Second).UnixMilli()))
		time.Sleep(100 * time.Millisecond)
		say(`{"type":"exit","code":3,"reason":"exited","title":"Ada\u001b]0;x\u0007 ended this session","detail":"Bye."}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	in, _, _ := os.Pipe()
	told, errOut, _ := os.Pipe()
	stdin, stderr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = in, errOut
	defer func() { os.Stdin, os.Stderr = stdin, stderr; _ = in.Close() }()
	code, err := joinTerminal(context.Background(), srv.URL+"/join#kild_tsh_abc", 3)
	if err != nil || code != 3 || dials.Load() != 2 {
		t.Fatalf("code %d, %v, %d dials", code, err, dials.Load())
	}
	_ = errOut.Close()
	b, _ := io.ReadAll(told)
	if s := string(b); !strings.Contains(s, "this session ends in 2 min") || !strings.Contains(s, "[kild] Ada ended this session. Bye.") {
		t.Fatalf("%q", s)
	}
}

func TestPingEvery(t *testing.T) {
	for v, want := range map[string]time.Duration{"10s": 10 * time.Second, "25": 25 * time.Second, "0": math.MaxInt64} {
		t.Setenv("KILD_CLI_TERMINAL_PING_INTERVAL", v)
		if d := pingEvery(); d != want {
			t.Errorf("%q: %s, want %s", v, d, want)
		}
	}
}

// Whoever is cut off inside htop gets their own screen, cursor and mouse back.
func TestScreenRestored(t *testing.T) {
	var out bytes.Buffer
	s := &modeKeeper{w: &out, tty: true}
	for _, b := range []string{"$ htop\r\n\x1b[?1049h\x1b[?2", "5l\x1b[?1000;1006h", "\x1b[?2004h\x1b[?2004l"} {
		_, _ = s.Write([]byte(b))
	}
	out.Reset()
	s.restore()
	s.restore()
	if want := "\x1b[?1000l\x1b[0m\x1b[?1006l\x1b[0m\x1b[?1049l\x1b[0m\x1b[?25h\x1b[0m"; out.String() != want {
		t.Fatalf("%q, want %q", out.String(), want)
	}
	out.Reset()
	plain := &modeKeeper{w: &out}
	_, _ = plain.Write([]byte("\x1b[?1049h"))
	if plain.restore(); out.String() != "\x1b[?1049h" {
		t.Fatalf("a pipe got %q", out.String())
	}
}

// A guest picks their own name: it must not steer the terminal of who lists the guests.
func TestGuestLine(t *testing.T) {
	now := time.Now()
	g := cliTermGuest{ID: "tgs_1", Name: "Eve\x1b]52;c;eA==\x07\u202e", Address: "192.0.2.1", Client: "web", Connected: true, EndsAt: now.Add(90 * time.Minute)}
	if s, want := termGuestLine(g, now), "Eve (192.0.2.1, browser)"+stdout.dot()+"active"+stdout.dot()+"1 h 30 min left"+stdout.dot()+"tgs_1"; s != want {
		t.Fatalf("%q, want %q", s, want)
	}
}
