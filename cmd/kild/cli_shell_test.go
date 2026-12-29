package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

const (
	testPub   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"
	testPubRS = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIB8eHRwbGhkYFxYVFBMSERAPDg0MCwoJCAcGBQQDAgEA"
)

func TestReadPublicKey(t *testing.T) {
	for _, c := range []struct {
		name       string
		files      map[string]string
		arg        string // a file in .ssh
		line, code string
		cmd        string // part of the command it tells to run
	}{
		{name: "none", code: "no_key", cmd: "ssh-keygen -t ed25519\nkild save-ssh-key"},
		{name: "found, tidied", files: map[string]string{"id_ed25519.pub": "# mine\r\n  " + testPub + "  me@laptop \r\n"}, line: testPub + " me@laptop"},
		{name: "the best first", files: map[string]string{"id_rsa.pub": testPubRS, "id_ed25519.pub": testPub}, line: testPub},
		{name: "only the private half", files: map[string]string{"id_ed25519": "-----BEGIN OPENSSH PRIVATE KEY-----"}, code: "no_public_key", cmd: "ssh-keygen -y -f"},
		{name: "a private key is never sent", files: map[string]string{"work": "-----BEGIN OPENSSH PRIVATE KEY-----"}, arg: "work", code: "private_key", cmd: ".pub"},
		{name: "not a key", files: map[string]string{"id_ed25519.pub": "hello"}, code: "invalid_key", cmd: "ssh-keygen -y -f"},
		{name: "no such file", arg: "work.pub", code: "not_found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			dir := filepath.Join(home, ".ssh")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for n, s := range c.files {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(s), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			arg := c.arg
			if arg != "" {
				arg = filepath.Join(dir, arg)
			}
			line, _, err := readPublicKey(arg)
			var ce *cliError
			if errors.As(err, &ce); line != c.line || (ce == nil) != (c.code == "") || ce != nil && (ce.Code != c.code || !strings.Contains(ce.Cmd, c.cmd)) {
				t.Errorf("got %q, %+v", line, ce)
			}
		})
	}
}

// The keys that are there stay, and the same key under another name is not added twice.
func TestSaveSSHKey(t *testing.T) {
	var sent []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Keys string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+in.Keys)
		_, _ = w.Write([]byte("[]"))
	})
	old, _, err := saveSSHKey(context.Background(), c, &apiSSH{}, testPub+" old-name")
	if err != nil {
		t.Fatal(err)
	}
	sent = nil
	info := &apiSSH{Keys: []apiSSHKey{old}}
	if k, added, err := saveSSHKey(context.Background(), c, info, testPub+" new-name"); err != nil || added || k.Comment != "old-name" || len(sent) != 0 {
		t.Errorf("the same key again: %+v, added %v, %v, sent %q", k, added, err, sent)
	}
	if _, added, err := saveSSHKey(context.Background(), c, info, testPubRS); err != nil || !added || len(sent) != 1 || sent[0] != "PUT /v1/me/ssh-keys "+testPub+" old-name\n"+testPubRS {
		t.Errorf("another key: added %v, %v, sent %q", added, err, sent)
	}
}

// Piped input never reaches a shell with a hole in it: when the connection drops on the way nothing more is
// sent. Once all of it has arrived a drop is what it is for a person who types: kild connects again.
func TestPipedInput(t *testing.T) {
	for name, all := range map[string]bool{"in the middle": false, "after all of it": true} {
		t.Run(name, func(t *testing.T) {
			var dials atomic.Int32
			dropped := make(chan struct{})
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				say := func(s string) { _ = conn.Write(r.Context(), websocket.MessageText, []byte(s)) }
				say(`{"type":"session","id":"sh_1"}`)
				if dials.Add(1) > 1 {
					say(`{"type":"exit","code":4}`)
					return
				}
				for {
					typ, _, err := conn.Read(r.Context())
					if err != nil {
						return
					}
					if all && typ == websocket.MessageText {
						say(`{"type":"pong"}`)
					}
					if all == (typ == websocket.MessageText) {
						_ = conn.CloseNow()
						close(dropped)
						return
					}
				}
			})
			in, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			was := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = was; _ = in.Close(); _ = w.Close() }()
			_, _ = w.WriteString("rm -rf /data/old\n")
			if all {
				_ = w.Close()
			} else {
				go func() { <-dropped; _, _ = w.WriteString("/cache\n") }()
			}
			code, err := runShell(t.Context(), &service{c: c, id: "res_api", name: "my api"}, -1, "", 3)
			ce := (*cliError)(nil)
			switch lost := errors.As(err, &ce) && ce.Code == "input_lost"; {
			case all && (err != nil || code != 4 || dials.Load() != 2):
				t.Errorf("code %d, %v, %d dials", code, err, dials.Load())
			case !all && (!lost || dials.Load() != 1 || ce.Cmd != "kild ssh 'my api' -- <command> < <file>"):
				t.Errorf("%+v, %d dials", ce, dials.Load())
			}
		})
	}
}
