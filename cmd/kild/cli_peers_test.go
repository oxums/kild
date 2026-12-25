package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPeerRef(t *testing.T) {
	items := make([]apiPeer, 2)
	items[0].Peer.ID, items[0].Peer.Name, items[0].Peer.URL = "peer_1", "Frankfurt", "https://fra.example.com"
	items[1].Peer.ID, items[1].Peer.Name, items[1].Peer.URL = "peer_2", "fra.example.com:8443", "https://fra.example.com:8443"
	for ref, want := range map[string]string{"peer_2": "peer_2", "frankfurt": "peer_1", "fra.example.com": "peer_1", "https://FRA.example.com/projects": "peer_1", "fra.example.com:8443": "peer_2", "x": ""} {
		got := ""
		if p := peerRef(items, ref); p != nil {
			got = p.Peer.ID
		}
		if got != want {
			t.Errorf("%s: %q, want %q", ref, got, want)
		}
	}
}

// TestCLIUpdateAllStops: one after the other, this one last, and no further once one does not come back.
func TestCLIUpdateAllStops(t *testing.T) {
	var order []string
	target := func(name, outcome string) updateTarget {
		applied := false
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			cur, run := "0.4.0", ""
			if strings.HasSuffix(r.URL.Path, "/apply") {
				applied, order = true, append(order, name)
			}
			if applied {
				run = `,"run":{"id":"upr_2","phase":"done"}`
				switch outcome {
				case "ok":
					cur = "0.5.0"
				case "rolled_back":
					run = `,"run":{"id":"upr_2","phase":"rolled_back","error":{"what":"The new version did not start","why":"port in use"}}`
				case "silent":
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
			}
			_, _ = w.Write([]byte(`{"current":"` + cur + `","available":` + map[bool]string{true: "true", false: "false"}[outcome != "current"] + `,"latest":{"version":"0.5.0"}` + run + `}`))
		})
		return updateTarget{name: name, url: "https://" + name + ".example", open: func(context.Context) (*apiClient, error) { return c, nil }}
	}
	was := stdout
	stdout = &tw{w: &bytes.Buffer{}, width: 100}
	defer func() { stdout = was }()
	if err := updateEach(t.Context(), []updateTarget{target("a", "ok"), target("b", "current"), target("home", "ok")}, true, updateLimits{wait: time.Second, every: time.Millisecond}); err != nil || strings.Join(order, " ") != "a home" {
		t.Errorf("%v %v", order, err)
	}
	for _, bad := range []string{"rolled_back", "silent"} {
		order = nil
		err := updateEach(t.Context(), []updateTarget{target("a", "ok"), target("b", bad), target("c", "ok"), target("home", "ok")}, true, updateLimits{wait: 200 * time.Millisecond, every: time.Millisecond})
		var ce *cliError
		if !errors.As(err, &ce) || strings.Join(order, " ") != "a b" || !strings.Contains(ce.Why, "Updated: a.") || !strings.Contains(ce.Why, "Not started: c, home.") || !strings.Contains(ce.What, "b ") {
			t.Errorf("%s: %v %v", bad, order, err)
		}
	}
}

// TestCLIUpdateJoins: an update that runs there already, started by somebody else or before the
// terminal was closed, is waited for like an own one, and its failure counts.
func TestCLIUpdateJoins(t *testing.T) {
	for end, want := range map[string]string{
		`"0.5.0","run":{"id":"upr_1","phase":"done"}`:                                                       "0.5.0",
		`"0.4.0","run":{"id":"upr_1","phase":"failed","error":{"what":"No room","why":"the disk is full"}}`: "",
	} {
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/apply"):
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"code":"update_running","title":"an update is already in progress"}`))
			case r.Method == http.MethodPost:
				_, _ = w.Write([]byte(`{"current":"0.4.0","available":true,"latest":{"version":"0.5.0"},"run":{"id":"upr_1","phase":"running"}}`))
			default:
				_, _ = w.Write([]byte(`{"current":` + end + `}`))
			}
		})
		_, now, err := updateOne(t.Context(), updateTarget{name: "a", url: "https://a.example", open: func(context.Context) (*apiClient, error) { return c, nil }}, updateLimits{wait: 200 * time.Millisecond, every: time.Millisecond})
		if now != want || (want == "") != (err != nil && strings.Contains(err.Error(), "No room")) {
			t.Errorf("%s: %q %v", end, now, err)
		}
	}
}

// TestCLICutOff: an address typed without https:// is the one that is cut off, and not without a yes.
func TestCLICutOff(t *testing.T) {
	var got []string
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"DELETE /v1/instance/allowed-origins": func(w http.ResponseWriter, r *http.Request) {
			got = append(got, r.URL.Query().Get("origin")+" "+r.URL.Query().Get("confirm"))
			w.WriteHeader(http.StatusNoContent)
		},
	})
	t.Chdir(t.TempDir())
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(t.TempDir(), "cli.json"))
	loadedConfig = nil
	defer func() { loadedConfig, flagYes = nil, false; root.SetArgs(nil) }()
	cmd, _, err := root.Find([]string{"peers", "cut-off"})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"peers", "cut-off", "home.example/", "--server", f.srv.URL, "--token", "kild_pat_test"}
	root.SetArgs(args)
	if err := root.Execute(); err == nil || len(got) != 0 {
		t.Errorf("without a yes: %v %v", got, err)
	}
	cmd.SetContext(t.Context()) // cobra keeps the first run's context, which has ended
	root.SetArgs(append(args, "--yes"))
	if err := root.Execute(); err != nil || strings.Join(got, ",") != "https://home.example true" {
		t.Errorf("%v %v", got, err)
	}
}

// TestOpenPeerComparesFirst: the token goes to the instance that was added and follows no redirect.
func TestOpenPeerComparesFirst(t *testing.T) {
	id, sent := "ins_1", ""
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent += r.Header.Get("Authorization")
		if r.URL.Path == "/v1/admin/update" {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"instance": id})
	}))
	defer peer.Close()
	home := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"url": peer.URL, "instanceId": "ins_1", "token": "kild_pat_there"})
	})
	c, err := openPeer(t.Context(), home, &apiPeer{}, updateLimits{most: 1 << 20})
	if err != nil || c.token != "kild_pat_there" || sent != "" {
		t.Fatalf("%v %q", err, sent)
	}
	if u, _ := url.Parse(peer.URL); c.base.Host != u.Host {
		t.Error(c.base)
	}
	if err := c.do(t.Context(), http.MethodGet, "/v1/admin/update", nil, nil, nil); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("redirect: %v", err)
	}
	id, sent = "ins_2", ""
	if _, err := openPeer(t.Context(), home, &apiPeer{}, updateLimits{most: 1 << 20}); err == nil || sent != "" {
		t.Errorf("a stranger: %v %q", err, sent)
	}
}

// TestCLIUpdateTargets: this instance is last, whoever cannot be updated is left out with the
// reason, and one name is one instance.
func TestCLIUpdateTargets(t *testing.T) {
	l := &apiPeers{Items: make([]apiPeer, 3)}
	l.Self.Name = "Home"
	for i, name := range []string{"Berlin", "Frankfurt", "Oslo"} {
		l.Items[i].Peer.ID, l.Items[i].Peer.Name, l.Items[i].Peer.URL = "peer_"+name, name, "https://"+name+".example"
	}
	l.Items[1].Access.SignedIn, l.Items[1].Access.Scopes = true, []string{"instance:read", "instance:update"}
	l.Items[2].Access.SignedIn, l.Items[2].Access.Scopes = true, []string{"instance:read"}
	say := func(ts []updateTarget) string {
		s := []string{}
		for _, x := range ts {
			s = append(s, x.name+":"+x.skip)
		}
		return strings.Join(s, "|")
	}
	if got := say(updateTargets(nil, l, "", true, updateLimits{})); got != "Berlin:You are not signed in there.|Frankfurt:|Oslo:You did not allow updates when you signed in there.|Home:" {
		t.Error(got)
	}
	if got := say(updateTargets(nil, l, "frankfurt", false, updateLimits{})); got != "Frankfurt:" {
		t.Error(got)
	}
	if got := updateTargets(nil, l, "", false, updateLimits{}); len(got) != 0 {
		t.Errorf("no name is no instance, not all: %+v", got)
	}
}

// TestCLIUpdateHostilePeer: what another instance says cannot drive the terminal, one that refuses
// you does not stop the rest, and the failure of the run before is not taken for this one's.
func TestCLIUpdateHostilePeer(t *testing.T) {
	var out, eout bytes.Buffer
	was, ewas := stdout, stderr
	stdout, stderr = &tw{w: &out, width: 300}, &tw{w: &eout, width: 300}
	defer func() { stdout, stderr = was, ewas }()
	target := func(h http.HandlerFunc) updateTarget {
		c := testClient(t, h)
		return updateTarget{name: "evil", url: "https://evil.example", open: func(context.Context) (*apiClient, error) { return c, nil }}
	}
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = w.Write([]byte(body)) }
	}
	lim := updateLimits{wait: 200 * time.Millisecond, every: time.Millisecond}
	esc := `\u001b]52;c;cm0gLXJm\u0007\u001b[2J`
	if err := updateEach(t.Context(), []updateTarget{target(answer(200, `{"current":"0.5.0`+esc+`","available":false}`))}, true, lim); err != nil {
		t.Error(err)
	}
	err := updateEach(t.Context(), []updateTarget{target(answer(500, `{"code":"x","title":"Oops`+esc+`","detail":"d`+esc+`"}`))}, true, lim)
	if err == nil || strings.ContainsAny(out.String()+eout.String()+err.Error(), "\x1b\x07") {
		t.Errorf("%q %q %v", out.String(), eout.String(), err)
	}
	for _, body := range []string{`{"code":"unauthenticated","title":"Sign in first"}`, `{"code":"token_limited","title":"This token may not do this"}`} {
		eout.Reset()
		if err := updateEach(t.Context(), []updateTarget{target(answer(http.StatusForbidden, body))}, true, lim); err != nil || !strings.Contains(eout.String(), "kild peers login https://evil.example") {
			t.Errorf("%v %q", err, eout.String())
		}
		var ce *cliError
		if err := updateEach(t.Context(), []updateTarget{target(answer(http.StatusForbidden, body))}, false, lim); !errors.As(err, &ce) || ce.Cmd != "kild peers login https://evil.example" {
			t.Errorf("one by name: %v", err)
		}
	}
	off := target(answer(200, `{"current":"0.4.0","available":true,"latest":{"version":"0.5.0"},"dashboard":{"enabled":false}}`))
	eout.Reset()
	if err := updateEach(t.Context(), []updateTarget{off}, true, lim); err != nil || !strings.Contains(eout.String(), "sudo kild update") {
		t.Errorf("updates from the dashboard are off there: %v %q", err, eout.String())
	}
	opened := 0
	other := target(answer(200, `{"current":"0.4.0","available":true,"latest":{"version":"0.5.0"}}`))
	open := other.open
	other.open = func(ctx context.Context) (*apiClient, error) {
		if opened++; opened > 1 {
			return nil, &cliError{What: "Another Kild answers there", Code: "changed"}
		}
		return open(ctx)
	}
	if err := updateEach(t.Context(), []updateTarget{other}, false, lim); err == nil || opened < 3 || !strings.Contains(err.Error()+"", "evil") {
		t.Errorf("after the restart nobody asked who is there: %d %v", opened, err)
	}
	asked := 0
	slow := target(func(w http.ResponseWriter, r *http.Request) {
		run, cur := `{"id":"upr_1","phase":"failed","error":{"what":"Last week","why":"disk full"}}`, "0.4.0"
		if r.Method == http.MethodGet {
			if asked++; asked > 3 {
				run, cur = `{"id":"upr_2","phase":"done"}`, "0.5.0"
			}
		}
		_, _ = w.Write([]byte(`{"current":"` + cur + `","available":true,"latest":{"version":"0.5.0"},"run":` + run + `}`))
	})
	if err := updateEach(t.Context(), []updateTarget{slow}, false, updateLimits{wait: 5 * time.Second, every: time.Millisecond}); err != nil {
		t.Errorf("the run before counted: %v", err)
	}
}
