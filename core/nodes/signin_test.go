package nodes

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// book is everything that is written down or sent out while a test runs.
type book struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *book) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *book) holds(s string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Contains(b.String(), s)
}

// signing is a rig on a tailnet whose Kild may have keys made there.
func signing(t *testing.T) (*rig, *tail, *tailscaletest.API, *book) {
	t.Helper()
	a, b := tailscaletest.NewAPI(t), &book{}
	r, x, _ := onTailnet(t, func(o *Options) {
		o.TailscaleAPI = func() *tailscale.API { return a.Credentials().API(SignInHelp) }
		o.Logger = slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug}))
		o.Publish = func(e domain.Event) { _ = json.NewEncoder(b).Encode(e) }
	})
	return r, x, a, b
}

func (r *rig) signIn(name string) *JoinToken {
	r.t.Helper()
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: name, SignIn: true})
	must(r.t, err)
	return tok
}

func revoked(a *tailscaletest.API, i int) func() bool {
	return func() bool { return a.Keys()[i].Revoked }
}

// A key is made only for a command somebody asked that for: for one machine, the tag of
// nodes, and as long as the command. Kild keeps its id alone, and revokes it with the
// command, after a join, and also when it was restarted in between.
func TestCommandSignsIn(t *testing.T) {
	r, _, a, b := signing(t)
	if tok := r.by("plain", Via{Via: link.ViaTailscale}); tok.SignIn || tok.SignInKey != "" || len(a.Keys()) != 0 {
		t.Fatalf("nobody asked: %+v, %v", tok, a.Keys())
	}
	if !r.s.Tailnet().SignIn {
		t.Error("the page does not know that it can be asked for")
	}
	tok := r.signIn("berlin")
	k := a.Keys()[0]
	if !tok.SignIn || tok.SignInProblem != "" || tok.SignInKey != k.Key || tok.Via != link.ViaTailscale || k.Reusable || k.Ephemeral || !k.Auto || strings.Join(k.Tags, " ") != "tag:kild-node" || k.Life > time.Hour || k.Life < 59*time.Minute || len(k.Note) > 50 {
		t.Fatalf("%+v of %+v", tok, k)
	}

	// Nothing holds the key: not the answer in JSON, the lists, the database, the audit log, the log or the live topic.
	list, err := r.s.Tokens(r.ctx)
	must(t, err)
	docs, err := r.st.ListRecords(r.ctx, store.RecordFilter{Kind: kindJoin}, store.Page{Limit: 100})
	must(t, err)
	said, err := json.Marshal(map[string]any{"answer": tok, "list": list, "docs": docs, "audit": r.audits("node.join_token.create"), "page": r.s.Listener(r.ctx)})
	must(t, err)
	if strings.Contains(string(said), "FAKESECRET") || b.holds("FAKESECRET") || b.holds(tailscaletest.Secret) {
		t.Fatalf("the key is in %s\n%s", said, b)
	}
	if !strings.Contains(string(said), `"signsIn":true`) {
		t.Error("the audit log does not say that this command signs a machine in")
	}

	must(t, r.s.RevokeToken(r.ctx, tok.ID))
	eventually(t, "revoked with the command", revoked(a, 0))

	used := r.signIn("rome")
	m := r.machine("a")
	m.https = true
	_, err = m.join(used.Token, func(q *nodev1.JoinRequest) { q.Via = link.ViaTailscale })
	must(t, err)
	eventually(t, "revoked once a machine joined, which may not have needed it", revoked(a, 1))

	left := r.signIn("oslo")
	a.Refuse("try later")
	must(t, r.s.RevokeToken(r.ctx, left.ID))
	eventually(t, "Tailscale was asked", func() bool { return a.Revokes() > 2 })
	r.close()
	a.Refuse("")
	r.open()
	eventually(t, "revoked after a restart", revoked(a, 2))
	eventually(t, "it is forgotten then", func() bool {
		d, err := getToken(r.ctx, r.st, left.ID)
		return err == nil && d.Key == ""
	})

	r.signIn("bonn")
	n := a.Revokes()
	r.advance(2 * time.Hour)
	eventually(t, "nothing is left", func() bool { r.s.mu.Lock(); defer r.s.mu.Unlock(); return len(r.s.keys) == 0 })
	if a.Revokes() != n {
		t.Error("one that ended by itself was revoked")
	}
	if b.holds("FAKESECRET") || b.holds(tailscaletest.Secret) {
		t.Errorf("a secret in the log:\n%s", b)
	}
}

// Tailscale takes a while to make a key. A command that somebody revokes meanwhile stays
// revoked, and nobody gets its key.
func TestRevokedWhileItsKeyIsMade(t *testing.T) {
	r, _, a, _ := signing(t)
	id := ""
	a.During(func() {
		a.Refuse("try later") // the first time it is asked to revoke the key
		list, err := r.s.Tokens(r.ctx)
		if err != nil || len(list) != 1 {
			t.Errorf("%v, %v", list, err)
			return
		}
		id = list[0].ID
		if err := r.s.RevokeToken(r.ctx, id); err != nil {
			t.Error(err)
		}
	})
	tok, err := r.s.CreateToken(r.ctx, NewToken{Name: "berlin", SignIn: true})
	if p := problemOf(t, err, 409, "conflict"); tok != nil || p.Title != "The command was revoked" {
		t.Errorf("%+v, %+v", tok, p)
	}
	if d, err := getToken(r.ctx, r.st, id); err != nil || d.RevokedAt.IsZero() || d.open(r.s.now()) || d.SignIn {
		t.Errorf("it works again: %+v, %v", d, err)
	}
	eventually(t, "Tailscale was asked", func() bool { return a.Revokes() > 0 })
	a.Refuse("")
	r.advance(16 * time.Second)
	eventually(t, "its key ends all the same", revoked(a, 0))
}

// This machine's clock may be off: what Tailscale says of the end of a key is by another one.
func TestKeyWithAClockThatIsAhead(t *testing.T) {
	r, _, a, _ := signing(t)
	r.advance(3 * time.Hour)
	time.Sleep(1200 * time.Millisecond) // the hourly cleaning reads the keys again, so it goes first
	tok := r.signIn("berlin")
	time.Sleep(1200 * time.Millisecond) // a turn of the loop
	m := r.machine("a")
	m.https = true
	_, err := m.join(tok.Token, func(q *nodev1.JoinRequest) { q.Via = link.ViaTailscale })
	must(t, err)
	eventually(t, "revoked with the command", revoked(a, 0))
}

// Without a key the command is made all the same, and says why in one line.
func TestCommandWithoutKey(t *testing.T) {
	r, x, a, b := signing(t)
	bare := func(what string, want ...string) {
		t.Helper()
		tok := r.signIn("")
		if tok.SignIn || tok.SignInKey != "" || tok.Token == "" || len(tok.Ways[2].Servers) == 0 {
			t.Fatalf("%s: %+v", what, tok)
		}
		for _, w := range want {
			if !strings.Contains(tok.SignInProblem, w) || strings.Contains(tok.SignInProblem, "\n") {
				t.Errorf("%s: %q does not hold %q", what, tok.SignInProblem, w)
			}
		}
	}
	a.Refuse("requested tags [tag:kild-node] are invalid or not permitted")
	bare("the client lost its tag", "not permitted", "auth_keys", "cluster.tailscale.tag")
	a.Refuse("")
	a.Longer(48 * time.Hour)
	bare("Tailscale makes one that works for longer", "longer than was asked for")
	if !a.Keys()[0].Revoked {
		t.Error("it still works")
	}
	a.Longer(0)
	r.s.o.TailscaleAPI = func() *tailscale.API {
		return (&tailscale.Credentials{APIKey: "tskey-api-x", APIBase: "http://127.0.0.1:1"}).API("")
	}
	bare("it does not answer", "could not reach the Tailscale API", "internet")

	// Tailscale's keys lead to Tailscale's own tailnets.
	r.s.o.TailscaleAPI = func() *tailscale.API { return a.Credentials().API("") }
	x.edit(func() { x.prefs.ControlURL = "https://headscale.example.com" })
	r.s.ReadTailnet(r.ctx)
	if r.s.Tailnet().SignIn {
		t.Error("offered for a tailnet that Tailscale does not run")
	}
	if tok := r.signIn(""); tok.SignInKey != "" || tok.LoginServer != "https://headscale.example.com" {
		t.Errorf("%+v", tok)
	}
	x.edit(func() { x.mute = true })
	r.s.ReadTailnet(r.ctx)
	if tok := r.signIn(""); tok.SignInKey != "" || tok.LoginServer != "https://headscale.example.com" {
		t.Errorf("Tailscale does not say any more who runs it: %+v", tok)
	}
	r.close()
	r.open()
	r.s.o.TailscaleAPI = func() *tailscale.API { return a.Credentials().API("") }
	r.s.ReadTailnet(r.ctx)
	if r.s.Tailnet().SignIn {
		t.Error("offered for a tailnet that nobody knows")
	}
	bare("it never said who runs it", "could not read who runs this server's tailnet")
	if w := r.by("", Via{Via: link.ViaTailscale}).Ways[2]; !strings.Contains(w.Problem, "--login-server") {
		t.Errorf("a command without a key does not say it: %+v", w)
	}
	x.edit(func() { x.mute = false })
	x.edit(func() { x.prefs.ControlURL = "https://x.example.com/'; rm -rf / #" }) // it would end up in a command for a root shell
	r.s.ReadTailnet(r.ctx)
	if tok := r.signIn(""); tok.LoginServer != "" {
		t.Errorf("%q", tok.LoginServer)
	}
	x.edit(func() { x.prefs.ControlURL = "" })
	r.s.ReadTailnet(r.ctx)
	r.s.o.TailscaleAPI = func() *tailscale.API { return nil }
	if r.s.Tailnet().SignIn {
		t.Error("offered without access to the API")
	}
	bare("no credentials", "no access to Tailscale's API")
	for _, v := range []string{"", "kild-node", "tag:", "tag:1", "tag:a b", "tag:a,tag:b"} {
		if r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "cluster.tailscale.tag", v, "") == nil {
			t.Errorf("%q is no tag", v)
		}
	}
	if len(a.Keys()) != 1 {
		t.Errorf("%+v", a.Keys())
	}
	for _, v := range []Via{{Via: link.ViaHTTP}, {Via: link.ViaTCP, Server: "192.168.1.5"}} {
		_, err := r.s.CreateToken(r.ctx, NewToken{Via: v, SignIn: true})
		_ = problemOf(t, err, 422, "invalid")
	}
	if b.holds("tskey-api-x") {
		t.Error("the token is in the log")
	}
}
