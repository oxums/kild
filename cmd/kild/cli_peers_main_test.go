package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const basel = `{"self":{"name":"Frankfurt"},"items":[{"peer":{"id":"peer_1","name":"Basel","url":"https://basel.example"}},{"peer":{"id":"peer_2","name":"Zug","url":"https://zug.example"},"main":true}]}`

// runMain runs kild peers main <args> against f and returns what it printed.
func runMain(t *testing.T, f *fakeKild, yes bool, args ...string) (string, error) {
	t.Helper()
	return runCmd(t, peersMainCmd(), f, yes, args...)
}

// runCmd is runMain for any command. It has to be a new one: cobra keeps flags and contexts.
func runCmd(t *testing.T, cmd *cobra.Command, f *fakeKild, yes bool, args ...string) (string, error) {
	t.Helper()
	t.Chdir(t.TempDir())
	withInstances(t, "", nil)
	var b bytes.Buffer
	was, ewas := stdout, stderr
	stdout, stderr, flagYes = &tw{w: &b, width: 400, uni: true}, &tw{w: &b, width: 400, uni: true}, yes
	defer func() { stdout, stderr, flagYes = was, ewas, false }()
	if f != nil {
		args = append(args, "--server", f.srv.URL, "--token", "kild_pat_test")
	}
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	return b.String(), err
}

// TestCLIMainStatus: every state in words, on both sides.
func TestCLIMainStatus(t *testing.T) {
	const none, end = `{"enabled":false,"clients":[],"untold":[]}`, `"end":{"at":"2026-12-28T12:00:00Z","by":"Ada","sessions":1,"made":2,"accesses":0}`
	for _, x := range []struct{ main, issuer, want string }{
		{`{"state":"none"}`, none, "Nobody signs in here through another Kild"},
		{`{"state":"on","name":"Frankfurt","url":"https://fra.example","connected":3,"sessions":2}`, none, "Accounts connected: 3. Signed in that way now: 2."},
		{`{"state":"silent","name":"Frankfurt","title":"Frankfurt gives no answer","detail":"the reason"}`, none, "the reason"},
		{`{"state":"off","name":"Frankfurt",` + end + `}`, none, "Frankfurt was switched off on Dec 28"},
		{`{"state":"cut_off","name":"Frankfurt",` + end + `}`, none, "It ended 1 session, 2 access tokens, terminal links and tunnels made in them"},
		{`{"state":"none"}`, `{"enabled":true,"clients":[],"untold":[]}`, "On none yet"},
		{`{"state":"none"}`, `{"enabled":true,"title":"This instance does not know its own address","clients":[],"untold":[]}`, "does not know its own address"},
		{`{"state":"none"}`, `{"enabled":true,"clients":[{"peerId":"peer_1","state":"on","people":["a","b"],"signedIn":2}],"untold":[{"instance":"Basel","name":"Eve","until":"2026-12-30T12:00:00Z"}]}`, "Basel could not be told that Eve left"},
	} {
		f := newFakeKild(t, map[string]http.HandlerFunc{"GET /v1/peers/main": rawReply(x.main), "GET /v1/peers/issuer": rawReply(x.issuer), "GET /v1/peers": rawReply(basel)})
		if out, err := runMain(t, f, false, "status"); err != nil || !strings.Contains(out, x.want) {
			t.Errorf("%s %s:\n%s %v", x.main, x.issuer, out, err)
		}
	}
}

// TestCLIMainOffer: the first one asks whether this instance shall sign people in at all.
func TestCLIMainOffer(t *testing.T) {
	on := false
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/peers":          rawReply(basel),
		"PATCH /v1/peers/issuer": func(w http.ResponseWriter, _ *http.Request) { on = true; _, _ = io.WriteString(w, `{}`) },
		"POST /v1/peers/peer_1/signin/offer": func(w http.ResponseWriter, _ *http.Request) {
			if !on {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":"issuer_off","title":"This instance signs nobody in on others","detail":"d"}`)
				return
			}
			_, _ = io.WriteString(w, `{"code":"kild_main_x","command":"kild peers main use kild_main_x","name":"Basel","page":"https://basel.example/settings/instances?main=true","expiresAt":"2026-12-28T12:00:00Z"}`)
		},
	})
	if out, err := runMain(t, f, false, "offer", "basel"); err == nil || on {
		t.Errorf("without a yes: %v\n%s", err, out)
	}
	if out, err := runMain(t, f, true, "offer", "basel"); err != nil || !on || !strings.Contains(out, "\n  kild peers main use kild_main_x\n") {
		t.Errorf("%v\n%s", err, out)
	}
}

// TestCLIMainUse: it says what it means before anything is changed, and an empty code is not "again".
func TestCLIMainUse(t *testing.T) {
	const put = "PUT /v1/peers/main"
	f := newFakeKild(t, map[string]http.HandlerFunc{put: rawReply(`{"plan":{"name":"Frankfurt","url":"https://fra.example","admins":"confirm","again":4},"main":{"state":"on","name":"Frankfurt"}}`)})
	if _, err := runMain(t, f, true, "use", " "); err == nil || f.count(put) != 0 {
		t.Errorf("an empty code: %v", err)
	}
	out, err := runMain(t, f, false, "use", "kild_main_\n abc")
	if err != nil || f.count(put) != 1 || f.body(t, put)["check"] != true || !strings.Contains(out, "Whoever runs it can sign in here as anyone who connects an account") || !strings.Contains(out, "connected again: 4") || !strings.Contains(out, "Nothing changed") {
		t.Errorf("without a yes: %v\n%s", err, out)
	}
	if out, err = runMain(t, f, true, "use", "kild_main_abc"); err != nil || f.count(put) != 3 || f.body(t, put)["check"] != nil || f.body(t, put)["code"] != "kild_main_abc" || !strings.Contains(out, "People sign in here with accounts of Frankfurt") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err = runMain(t, f, false, "use"); err != nil || len(f.body(t, put)) != 0 {
		t.Errorf("again: %v %v", err, f.body(t, put))
	}
}

// TestCLIMainOff: without a name, and with the main instance's, it is this instance that stops. With another
// one's it is the main instance that stops for that one, and that is asked.
func TestCLIMainOff(t *testing.T) {
	const here, there = "DELETE /v1/peers/main", "DELETE /v1/peers/peer_1/signin"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/peers": rawReply(basel), there: rawReply(`{}`),
		here: rawReply(`{"state":"off","name":"Zug","end":{"at":"2026-12-28T12:00:00Z","by":"Ada","sessions":2}}`)})
	if out, err := runMain(t, f, false, "off"); err != nil || f.count(here) != 1 || !strings.Contains(out, "2 sessions ended.") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := runMain(t, f, false, "off", "zug"); err != nil || f.count(here) != 2 {
		t.Errorf("by its name: %v", err)
	}
	if _, err := runMain(t, f, false, "off", "basel"); err != nil || f.count(there) != 0 {
		t.Errorf("without a yes: %v", err)
	}
	if _, err := runMain(t, f, true, "off", "basel"); err != nil || f.count(there) != 1 || f.count(here) != 2 {
		t.Errorf("%v", err)
	}
}

// TestCLIMainCutOff over the API: not without a yes.
func TestCLIMainCutOff(t *testing.T) {
	const cut = "POST /v1/peers/main/cut-off"
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/peers/main": rawReply(`{"state":"on","name":"Frankfurt","sessions":2,"made":1,"accesses":3,"accounts":1}`),
		cut:                  rawReply(`{"state":"cut_off","name":"Frankfurt","end":{"at":"2026-12-28T12:00:00Z","sessions":2,"made":1,"accesses":3,"accounts":1}}`)})
	const stays = "People who came through it made 1 account here themselves"
	out, err := runMain(t, f, false, "cut-off")
	if ce, ok := errors.AsType[*cliError](err); !ok || ce.Cmd != "kild peers main cut-off --yes" || f.count(cut) != 0 ||
		!strings.Contains(out, "This ends 2 sessions, 1 access token, terminal link or tunnel made in them and 3 accesses. It can't be undone.") || !strings.Contains(out, stays) || strings.Contains(out, "Database") {
		t.Errorf("without a yes: %v\n%s", err, out)
	}
	if out, err = runMain(t, f, true, "cut-off"); err != nil || f.count(cut) != 1 || !strings.Contains(out, "Frankfurt is cut off") || strings.Count(out, stays) != 2 {
		t.Errorf("%v\n%s", err, out)
	}
}
