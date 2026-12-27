package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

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
		say(`{"type":"session","offset":5,"resumed":true}`)
		say(`{"type":"exit","code":3,"reason":"exited","title":"The shell has ended","detail":"Bye."}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	in, _, _ := os.Pipe()
	stdin := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = stdin; _ = in.Close() }()
	code, err := joinTerminal(context.Background(), srv.URL+"/join#kild_tsh_abc", 3)
	if err != nil || code != 3 || dials.Load() != 2 {
		t.Fatalf("code %d, %v, %d dials", code, err, dials.Load())
	}
}
