package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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
				run = `,"run":{"phase":"done"}`
				switch outcome {
				case "ok":
					cur = "0.5.0"
				case "rolled_back":
					run = `,"run":{"phase":"rolled_back","error":{"what":"The new version did not start","why":"port in use"}}`
				case "silent":
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
			}
			_, _ = w.Write([]byte(`{"current":"` + cur + `","available":` + map[bool]string{true: "true", false: "false"}[outcome != "current"] + `,"latest":{"version":"0.5.0"}` + run + `}`))
		})
		return updateTarget{name: name, open: func(context.Context) (*apiClient, error) { return c, nil }}
	}
	was := stdout
	stdout = &tw{w: &bytes.Buffer{}, width: 100}
	defer func() { stdout = was }()
	if err := updateEach(t.Context(), []updateTarget{target("a", "ok"), target("b", "current"), target("home", "ok")}, time.Second, time.Millisecond); err != nil || strings.Join(order, " ") != "a home" {
		t.Errorf("%v %v", order, err)
	}
	for _, bad := range []string{"rolled_back", "silent"} {
		order = nil
		err := updateEach(t.Context(), []updateTarget{target("a", "ok"), target("b", bad), target("c", "ok"), target("home", "ok")}, 200*time.Millisecond, time.Millisecond)
		var ce *cliError
		if !errors.As(err, &ce) || strings.Join(order, " ") != "a b" || !strings.Contains(ce.Why, "Updated: a.") || !strings.Contains(ce.Why, "Not started: c, home.") || !strings.Contains(ce.What, "b ") {
			t.Errorf("%s: %v %v", bad, order, err)
		}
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
	c, err := openPeer(t.Context(), home, &apiPeer{})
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
	if _, err := openPeer(t.Context(), home, &apiPeer{}); err == nil || sent != "" {
		t.Errorf("a stranger: %v %q", err, sent)
	}
}
