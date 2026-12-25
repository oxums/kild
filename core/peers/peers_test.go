package peers

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/monitors/checks"
	"github.com/lu2000luk/kild/core/monitors/probe"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/tokens"
)

const (
	idHere  = "ins_00000000000000000000000001"
	idThere = "ins_00000000000000000000000002"
	idOther = "ins_00000000000000000000000003"
	tokA    = "tok_00000000000000000000000001"
)

type told struct {
	mu  sync.Mutex
	all []notify.Notification
}

func (n *told) Send(_ context.Context, x notify.Notification) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.all = append(n.all, x)
	return nil
}

func (n *told) take() []notify.Notification {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.all
	n.all = nil
	return out
}

type world struct {
	*Service
	told *told
	now  time.Time
	log  *bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()
	ctx := t.Context()
	keys, err := secrets.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w := &world{told: &told{}, now: time.Date(2027, 1, 2, 14, 0, 0, 0, time.UTC), log: &bytes.Buffer{}}
	w.Service = New(Options{Store: st, Config: config.NewResolver(st.ConfigStore(), nil), Notify: w.told, Version: "0.5.0", Logger: slog.New(slog.NewTextHandler(w.log, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Self: func(context.Context) string { return idHere }, Name: func() string { return "Home" }, Now: func() time.Time { return w.now }})
	w.Loopback = true
	w.set(t, "peers.timeout", 500)
	return w
}

func (w *world) set(t *testing.T, key string, v any) {
	t.Helper()
	if err := w.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""); err != nil {
		t.Fatal(key, err)
	}
}

// other is an instance that says what it is told to say, and keeps every token it was sent.
type other struct {
	*httptest.Server
	mu     sync.Mutex
	id     string
	ver    string
	down   bool
	tokens []string
	routes map[string]http.HandlerFunc
}

func newOther(t *testing.T) *other {
	o := &other{id: idThere, ver: "0.5.0", routes: map[string]http.HandlerFunc{}}
	o.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		id, ver, down, h := o.id, o.ver, o.down, o.routes[r.Method+" "+r.URL.Path]
		if a := r.Header.Get("Authorization") + r.Header.Get(probe.TokenHeader); a != "" {
			o.tokens = append(o.tokens, a)
		}
		o.mu.Unlock()
		if down {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case h != nil:
			h(w, r)
		case r.URL.Path == "/v1/health":
			_ = json.NewEncoder(w).Encode(Health{Status: "ok", Version: ver, Instance: id})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":"not_found","title":"Not found","detail":"Nothing here"}`)
		}
	}))
	t.Cleanup(o.Close)
	return o
}

func (o *other) be(fn func()) { o.mu.Lock(); defer o.mu.Unlock(); fn() }

func (o *other) sent() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string{}, o.tokens...)
}

func (o *other) on(route string, h http.HandlerFunc) { o.be(func() { o.routes[route] = h }) }

func wantCode(t *testing.T, err error, code string, words ...string) {
	t.Helper()
	if err == nil || codeOf(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
	for _, w := range words {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%q does not say %q", err, w)
		}
	}
}

// signIn puts a working access of user on p.
func (w *world) signIn(t *testing.T, p *Peer, user string) {
	t.Helper()
	a := &access{PeerID: p.ID, UserID: user, InstanceID: p.InstanceID, TokenID: tokA, Scopes: []string{"instance:read"}, Origin: "https://home.example", GotAt: w.now, ExpiresAt: w.now.Add(90 * 24 * time.Hour)}
	var err error
	if a.Secret, err = w.seal(t.Context(), a.ad(), "kild_pat_"+user); err == nil {
		err = putAccess(t.Context(), w.st, a)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) add(t *testing.T, o *other) *Peer {
	t.Helper()
	p, err := w.Add(t.Context(), "usr_1", o.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestPeerAddressGuard: an address into this machine or this network is refused when connecting,
// so a name that resolves to it is refused too.
func TestPeerAddressGuard(t *testing.T) {
	for _, c := range []struct {
		ip             string
		private, plain bool
		ok             bool
	}{
		{"93.184.215.14", false, false, true}, {"2606:4700::1111", false, false, true}, {"93.184.215.14", true, true, false}, // the internet needs https
		{"10.1.2.3", false, false, false}, {"10.1.2.3", true, false, true}, {"192.168.1.5", true, true, true}, {"100.90.1.2", true, false, true}, {"100.90.1.2", false, false, false},
		{"fd12::1", true, false, true}, {"fd12::1", false, false, false},
		{"127.0.0.1", true, false, false}, {"::1", true, false, false}, {"::ffff:127.0.0.1", true, false, false}, {"0.0.0.0", true, false, false},
		{"169.254.169.254", true, false, false}, {"::ffff:169.254.169.254", true, false, false}, {"fe80::1%eth0", true, false, false}, {"fd00:ec2::254", true, false, false}, {"100.100.100.200", true, false, false},
		{"fd20:ce::254", true, false, false}, {"fd00:c1::a9fe:a9fe", true, false, false}, {"168.63.129.16", true, false, false},
		{"::ffff:10.0.0.1", false, false, false},
	} {
		if err := judge(netip.MustParseAddr(c.ip), c.private, c.plain, false); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
	w := newWorld(t)
	w.Loopback = false
	_, err := w.Look(t.Context(), "https://169.254.169.254")
	wantCode(t, err, "address_refused", "metadata")
	_, err = w.Look(t.Context(), "https://localhost:1") // a name that leads here
	wantCode(t, err, "address_refused")
	_, err = w.Look(t.Context(), "https://10.255.255.1")
	wantCode(t, err, "private_address", "kild config set peers.private_addresses true")
	_, err = w.Look(t.Context(), "http://kild.example.com:8080")
	wantCode(t, err, "needs_https", "kild publish kild", "peers.private_addresses")
	for _, bad := range []string{"", "ftp://a.example", "https://user:pass@a.example", "https://", "ht tp://x"} {
		_, err = w.Look(t.Context(), bad)
		wantCode(t, err, "bad_address", "https://kild.example.com")
	}
	for raw, want := range map[string]string{" Kild.Example.com./projects?x=1 ": "https://kild.example.com", "https://Kild.example.com.:8443/": "https://kild.example.com:8443",
		"https://kild.example.com:443": "https://kild.example.com", "münchen.example": "https://xn--mnchen-3ya.example", "https://[2606:4700::1111]:8443": "https://[2606:4700::1111]:8443"} {
		if got, err := w.Address(raw); err != nil || got != want { // as the browser there writes its own address: Asked compares it
			t.Errorf("an address copied from the browser: %q %v", got, err)
		}
	}
}

// TestPeerWithoutHTTPS: a dashboard has no https address until somebody gives it one, so whichever way
// people miss that, the message says how.
func TestPeerWithoutHTTPS(t *testing.T) {
	w, port := newWorld(t), newOther(t)
	proxy := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(proxy.Close)
	router := httptest.NewUnstartedServer(http.NotFoundHandler()) // Kild's own, asked for a name that no app has
	router.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, errors.New("no certificate for it") }}
	router.StartTLS()
	t.Cleanup(router.Close)
	for code, address := range map[string]string{"not_tls": strings.Replace(port.URL, "http:", "https:", 1), "bad_certificate": proxy.URL, "no_certificate": router.URL} {
		_, err := w.Look(t.Context(), address)
		wantCode(t, err, code, "kild publish kild")
	}
}

// TestPeerRedirect: nobody's token follows a redirect.
func TestPeerRedirect(t *testing.T) {
	w, o, trap := newWorld(t), newOther(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	elsewhere := func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, trap.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}
	o.on("GET /v1/health", elsewhere)
	_, err := w.Look(t.Context(), o.URL)
	wantCode(t, err, "redirect", trap.URL)
	o.be(func() { delete(o.routes, "GET /v1/health") })
	o.on("DELETE /v1/me/tokens/"+tokA, elsewhere)
	_, left, err := w.Remove(t.Context(), p.ID)
	if err != nil || len(left) != 1 || !strings.Contains(left[0].Why, "redirect") {
		t.Errorf("left %+v, %v", left, err)
	}
	if got := trap.sent(); len(got) != 0 {
		t.Errorf("the token followed a redirect: %v", got)
	}
}

// TestPeerHugeAnswer: reading stops at the limit, and an answer that never ends stops at the time limit.
func TestPeerHugeAnswer(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	w.set(t, "peers.max_answer_bytes", 16<<10)
	o.on("GET /v1/health", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, `{"status":"ok","version":"`+strings.Repeat("9", 1<<20)+`"}`)
	})
	_, err := w.Look(t.Context(), o.URL)
	wantCode(t, err, "too_big", "peers.max_answer_bytes")
	o.on("GET /v1/health", func(rw http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			_, _ = io.WriteString(rw, " ")
			rw.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	})
	start := time.Now()
	_, err = w.Look(t.Context(), o.URL)
	wantCode(t, err, "timeout", "peers.timeout")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("it read for %s", d)
	}
}

// TestPeerBehindLogin: something else answers, and the message says with which words.
func TestPeerBehindLogin(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	o.on("GET /v1/health", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(rw, "<html><head><title>Sign in · Cloudflare Access</title></head><body>x</body></html>")
	})
	_, err := w.Look(t.Context(), o.URL)
	wantCode(t, err, "not_kild", "Sign in · Cloudflare Access", "let /v1/ through")
	o.on("GET /v1/health", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, "<script>alert(1)</script>Wel\x1b[31mcome\u202e <b>home</b>")
	})
	_, err = w.Look(t.Context(), o.URL)
	wantCode(t, err, "not_kild", "Wel")
	if strings.ContainsAny(err.Error(), "\x1b\u202e<") || strings.Contains(err.Error(), "alert(1)") {
		t.Errorf("its words came through as they are: %q", err)
	}
}

// TestOlderPeer: a Kild that knows nothing of peers says so, and one that was rolled back is not "down".
func TestOlderPeer(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	o.be(func() { o.id, o.ver = "", "0.3.0" })
	_, err := w.Look(t.Context(), o.URL)
	wantCode(t, err, "too_old", "0.3.0", "sudo kild update")
	o.be(func() { o.id = idThere })
	p := w.add(t, o)
	o.be(func() { o.id = "" })
	p, err = w.Check(t.Context(), p.ID)
	if err != nil || !p.State.Up || p.Version != "0.3.0" {
		t.Errorf("rolled back: %+v %v", p, err)
	}
}

// TestPeerIdentityChanged: another machine at the same address gets no token.
func TestPeerIdentityChanged(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	o.be(func() { o.id = idOther })
	w.now = w.now.Add(80 * 24 * time.Hour) // the token would be renewed now
	tok, err := w.Token(t.Context(), p.ID, "usr_1")
	if err != nil || tok.InstanceID != idThere { // the browser compares it itself before it sends the token
		t.Fatalf("%+v %v", tok, err)
	}
	got, err := w.Check(t.Context(), p.ID)
	if err != nil || got.State.Up || got.State.Code != "changed" || !strings.Contains(got.State.Problem, "remove this one and add it again") {
		t.Errorf("%+v %v", got, err)
	}
	if _, err := w.StartLink(t.Context(), p.ID, "usr_1", "https://home.example"); codeOf(err) != "changed" {
		t.Errorf("signing in there: %v", err)
	}
	_, left, err := w.Remove(t.Context(), p.ID)
	if err != nil || len(left) != 1 {
		t.Errorf("left %+v %v", left, err)
	}
	if got := o.sent(); len(got) != 0 {
		t.Errorf("a stranger got %v", got)
	}
}

// TestPeerTokenIsYours: nobody gets somebody else's token, it is sealed, and it never reaches the log.
func TestPeerTokenIsYours(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	if _, err := w.Token(t.Context(), p.ID, "usr_2"); codeOf(err) != "not_signed_in" {
		t.Errorf("somebody else: %v", err)
	}
	tok, err := w.Token(t.Context(), p.ID, "usr_1")
	if err != nil || tok.Token != "kild_pat_usr_1" {
		t.Fatalf("%+v %v", tok, err)
	}
	l, err := w.st.ListRecords(t.Context(), store.RecordFilter{Kind: KindToken}, store.Page{Limit: 10})
	if err != nil || len(l.Items) != 1 || strings.Contains(string(l.Items[0].Data), "kild_pat_") {
		t.Errorf("not sealed: %s %v", l.Items[0].Data, err)
	}
	// Renewed when a third of its life is left; what the other one answers is checked.
	w.now = w.now.Add(61 * 24 * time.Hour)
	o.on("POST /v1/me/tokens/"+tokA+"/rotate", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(rw, `{"token":{"id":"tok_00000000000000000000000009","expiresAt":%q},"secret":"kild_pat_new"}`, w.now.Add(90*24*time.Hour).Format(time.RFC3339))
	})
	if tok, err = w.Token(t.Context(), p.ID, "usr_1"); err != nil || tok.Token != "kild_pat_new" {
		t.Errorf("renewed: %+v %v", tok, err)
	}
	o.on("POST /v1/me/tokens/tok_00000000000000000000000009/rotate", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(rw, `{"code":"unauthenticated","title":"Sign in"}`)
	})
	w.now = w.now.Add(61 * 24 * time.Hour)
	for range 2 { // refused once, and then nobody asks again
		_, err = w.Token(t.Context(), p.ID, "usr_1")
		wantCode(t, err, "signed_out", "kild peers login")
		wantCode(t, err, "signed_out", "/audit") // before its time: somebody else may have it
	}
	if n := strings.Count(strings.Join(o.sent(), " "), "kild_pat_new"); n != 1 {
		t.Errorf("a refused token was sent %d times", n)
	}
	w.now = w.now.Add(91 * 24 * time.Hour)
	if _, err = w.Token(t.Context(), p.ID, "usr_1"); err == nil || strings.Contains(err.Error(), "/audit") || !strings.Contains(err.Error(), "it ran out") {
		t.Errorf("after its time: %v", err)
	}
	if strings.Contains(w.log.String(), "kild_pat_") {
		t.Error("a token is in the log")
	}
}

// TestPeerIsSelf: the instance you are on is on the page already, and so is one you added before.
func TestPeerIsSelf(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	o.be(func() { o.id = idHere })
	_, err := w.Add(t.Context(), "usr_1", o.URL, "")
	wantCode(t, err, "is_self")
	o.be(func() { o.id = idThere })
	w.add(t, o)
	_, err = w.Add(t.Context(), "usr_1", o.URL+"/projects", "")
	wantCode(t, err, "already_added", "Sign in")
}

// TestPeerDownIsAView: told once after peers.down_after, as the view from here, and once when it is back.
func TestPeerDownIsAView(t *testing.T) {
	w, o, o2 := newWorld(t), newOther(t), newOther(t)
	p := w.add(t, o)
	if _, err := w.SetWatch(t.Context(), p.ID, true); err != nil {
		t.Fatal(err)
	}
	step := func(d time.Duration, down bool) []notify.Notification {
		w.now = w.now.Add(d)
		o.be(func() { o.down = down })
		w.WatchOnce(t.Context())
		return w.told.take()
	}
	if n := step(time.Minute, true); len(n) != 0 {
		t.Errorf("told at once: %+v", n)
	}
	if n := step(time.Minute, false); len(n) != 0 { // a restart
		t.Errorf("told about a restart: %+v", n)
	}
	step(time.Minute, true)
	n := step(3*time.Minute, true)
	if len(n) != 1 || n[0].Event != "peer.down" || !strings.Contains(n[0].Body, "Seen from Home") || !strings.Contains(n[0].Body, "may still answer others") {
		t.Fatalf("%+v", n)
	}
	if n := step(time.Hour, true); len(n) != 0 {
		t.Errorf("told twice: %+v", n)
	}
	if n := step(time.Minute, false); len(n) != 1 || n[0].Event != "peer.up" {
		t.Errorf("%+v", n)
	}
	// All of them at once: the message says that this side is the likelier cause.
	o2.be(func() { o2.id = idOther })
	p2 := w.add(t, o2)
	if _, err := w.SetWatch(t.Context(), p2.ID, true); err != nil {
		t.Fatal(err)
	}
	o2.be(func() { o2.down = true })
	step(time.Minute, true)
	if n := step(3*time.Minute, true); len(n) != 2 || !strings.Contains(n[0].Body, "the network of this server") {
		t.Errorf("%+v", n)
	}
	got, err := w.Get(t.Context(), p.ID)
	if err != nil || len(got.History) < 4 || !got.State.Down {
		t.Errorf("history %+v %v", got, err)
	}
}

// TestPeerUpdateAvailable: told once for each version.
func TestPeerUpdateAvailable(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	w.Newest = func(v string) (string, bool) { return "0.6.0", v != "0.6.0" }
	p := w.add(t, o)
	_, _ = w.SetWatch(t.Context(), p.ID, true)
	w.WatchOnce(t.Context())
	w.WatchOnce(t.Context())
	if n := w.told.take(); len(n) != 1 || n[0].Event != "peer.update_available" || !strings.Contains(n[0].Body, "kild peers update "+o.URL) {
		t.Errorf("%+v", n)
	}
}

// TestRemoveUnreachablePeer: it goes away here, and the answer says where the token is revoked by hand.
func TestRemoveUnreachablePeer(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	o.Close()
	_, left, err := w.Remove(t.Context(), p.ID)
	if err != nil || len(left) != 1 || left[0].UserID != "usr_1" || left[0].URL != p.URL+"/tokens" || left[0].Why == "" {
		t.Fatalf("%+v %v", left, err)
	}
	if l, _ := w.st.ListRecords(t.Context(), store.RecordFilter{Kind: KindToken}, store.Page{Limit: 10}); len(l.Items) != 0 {
		t.Error("the token is still here")
	}
	if _, err := w.Get(t.Context(), p.ID); codeOf(err) != "not_found" {
		t.Errorf("still on the page: %v", err)
	}
}

// TestHostilePeerSignIn: codes, tokens and names that another instance makes up do not get far.
func TestHostilePeerSignIn(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	var code string
	o.on("POST /v1/auth/device", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(rw, `{"device_code":"d","user_code":%q,"verification_uri":"https://evil.example","expires_in":600,"interval":1}`, code)
	})
	for _, code = range []string{`javascript:alert(1)`, "WDJB-MJHT", // of kild link on a third instance: whoever finds it there again gives the CLI everything
		tokens.PeerCode("482915", "https://home.example", "https://third.example"), tokens.PeerCode("482915", o.URL, "https://third.example"),
		tokens.PeerCode("482915", o.URL, o.URL), tokens.PeerCode("482915", "https://home.example", o.URL) + "\n"} {
		_, err := w.StartLink(t.Context(), p.ID, "usr_1", "https://home.example")
		wantCode(t, err, "wrong_code", "allow nothing")
	}
	code = tokens.PeerCode("482915", "https://home.example", o.URL)
	l, err := w.StartLink(t.Context(), p.ID, "usr_1", "https://home.example")
	if err != nil || !strings.HasPrefix(l.URL, o.URL+"/cli/authorize?") { // never the address it offers
		t.Fatalf("%+v %v", l, err)
	}
	if l := w.Link(p.ID, "usr_2"); l.State != "none" {
		t.Errorf("somebody else sees the code: %+v", l)
	}
	if !w.Asked(code, o.URL) || w.Asked(code, "https://third.example") || w.Asked(code, "") || w.Asked("000000-000000", o.URL) || w.Asked("", o.URL) {
		t.Error("it does not know what it asked for")
	}
	w.set(t, "peers.enabled", false)
	if w.Asked(code, o.URL) {
		t.Error("turned off, and it still asks")
	}
	w.set(t, "peers.enabled", true)
	g := &grant{AccessToken: "x", TokenID: "../../v1/users"}
	wantCode(t, w.keep(t.Context(), p, "usr_1", "https://home.example", g), "not_kild")
	g = &grant{AccessToken: "kild_pat_x", TokenID: tokA, Scope: "instance:read * project:manage", ExpiresAt: w.now.Add(time.Hour)}
	g.User.Email = "a@b.example\x1b[2J\n\u202e" + strings.Repeat("x", 500)
	o.on("GET /v1/instance", func(rw http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(rw).Encode(map[string]string{"name": "Frank\u202efurt\n" + strings.Repeat("y", 500)})
	})
	if err := w.keep(t.Context(), p, "usr_1", "https://home.example", g); err != nil {
		t.Fatal(err)
	}
	acc, err := w.Accesses(t.Context(), "usr_1")
	if a := acc[p.ID]; err != nil || len(a.Scopes) != 1 || len([]rune(a.As)) > 120 || strings.ContainsAny(a.As, "\x1b\n\u202e") {
		t.Errorf("%+v %v", a, err)
	}
	if got, _ := w.Get(t.Context(), p.ID); len([]rune(got.Name)) > 60 || !strings.HasPrefix(got.Name, "Frankfurt ") {
		t.Errorf("name %q", got.Name)
	}
	_, err = w.StartLink(t.Context(), p.ID, "usr_1", "")
	wantCode(t, err, "no_public_url", "kild config set server.public_url ")
}

// TestHostileProbePlan: another instance's checks reach public addresses only, send nothing it
// chose, are few and slow enough, and never post anywhere else.
func TestHostileProbePlan(t *testing.T) {
	w := newWorld(t)
	w.Loopback = false
	w.set(t, "peers.probe.max_checks", 2)
	w.Checks = func() checks.Options { return checks.Options{AllowLocal: true, Timeout: time.Second} } // allowed for this instance's own
	ok := checks.Spec{Type: checks.HTTP, URL: "https://shop.example", Retries: 10, RetryDelayMs: 1 << 30, TimeoutMs: 120_000}
	plan := &probe.Plan{PollSeconds: 0, Fallback: []string{"https://evil.example/hook"}, Checks: []probe.Check{
		{MonitorID: "post", Spec: checks.Spec{Type: checks.HTTP, URL: "https://shop.example", Method: "POST"}},
		{MonitorID: "send", Spec: checks.Spec{Type: checks.TCP, Host: "shop.example", Port: 25, Send: "MAIL FROM"}},
		{MonitorID: "dns", Spec: checks.Spec{Type: checks.DNS, Host: "shop.example"}},
		{MonitorID: "dns2", Spec: checks.Spec{Type: checks.DNS, Host: "nas", Resolver: "93.184.215.14"}}, // the hosts file answers first
		{MonitorID: "bad", Spec: checks.Spec{Type: "exec"}},
		{MonitorID: "a", IntervalSeconds: 0, Spec: ok}, {MonitorID: "b", IntervalSeconds: 1, Spec: ok}, {MonitorID: "c", Spec: ok}}}
	plan.Checks = append(plan.Checks, probe.Check{MonitorID: strings.Repeat("x", 1<<16), Spec: ok})
	if n := w.trim(plan); n != 7 || len(plan.Checks) != 2 || plan.Fallback != nil || plan.PollSeconds < 30 { // no sooner than a check may run, or new ids would
		t.Fatalf("%d left out, %+v", n, plan)
	}
	for _, c := range plan.Checks {
		if c.IntervalSeconds < 30 || c.Spec.Retries > 3 || c.Spec.RetryDelayMs > 10_000 || c.Spec.TimeoutMs > 30_000 {
			t.Errorf("%+v", c)
		}
	}
	o := w.options()
	for _, ip := range []string{"10.0.0.1", "127.0.0.1", "192.168.1.1", "169.254.169.254", "168.63.129.16", "100.64.0.1", "::1", "fd12::1"} {
		if o.Refuse(net.ParseIP(ip)) == nil {
			t.Errorf("a check of another instance may reach %s", ip)
		}
	}
	if err := o.Refuse(net.ParseIP("93.184.215.14")); err != nil {
		t.Error(err)
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range own { // a public one among them is on the inside of the firewall
		if n, ok := a.(*net.IPNet); ok && o.Refuse(n.IP) == nil {
			t.Errorf("a check of another instance may reach this machine at %s", n.IP)
		}
	}
	// And in earnest: a check on a server of this machine.
	hit := false
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer inside.Close()
	sp := checks.Spec{Type: checks.HTTP, URL: inside.URL}
	if err := checks.Normalize(&sp); err != nil {
		t.Fatal(err)
	}
	res := checks.Run(t.Context(), sp, o)
	if res.Up || hit {
		t.Errorf("it reached this machine: %+v", res)
	}
	// A name of this network, a name there is not and an address in it: the answer is the same, and names none.
	why := func(r checks.Result) string { _, w, _ := strings.Cut(r.Message, "it does not lead"); return w }
	for _, sp := range []checks.Spec{{Type: checks.HTTP, URL: "https://no-such-name.invalid"}, {Type: checks.TCP, Host: "10.1.2.3", Port: 443}, {Type: checks.Cert, Host: "localhost", Port: 443}} {
		if err := checks.Normalize(&sp); err != nil {
			t.Fatal(err)
		}
		if r := checks.Run(t.Context(), sp, o); why(r) == "" || why(r) != why(res) || strings.Contains(r.Message, "127.0.0.1") || strings.Contains(r.Message, "no such host") {
			t.Errorf("%+v tells about this network", r)
		}
	}
}

// TestPeerProbeRuns: the checks of a peer run from here with the plan cut down, are not asked for
// again before a check may run, and stop when the probe is refused over there.
func TestPeerProbeRuns(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	shop := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer shop.Close()
	results, refused, plans := make(chan probe.Results, 10), atomic.Bool{}, atomic.Int32{}
	o.on("GET "+probe.PathChecks, func(rw http.ResponseWriter, _ *http.Request) {
		plans.Add(1)
		if refused.Load() {
			rw.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(rw, `{"code":"unauthenticated","title":"The probe was deleted"}`)
			return
		}
		_ = json.NewEncoder(rw).Encode(probe.Plan{ProbeName: "Shop", Checks: []probe.Check{{MonitorID: "mon_up", Spec: checks.Spec{Type: checks.HTTP, URL: shop.URL}},
			{MonitorID: "mon_post", Spec: checks.Spec{Type: checks.HTTP, URL: shop.URL, Method: "POST"}}}})
	})
	o.on("POST "+probe.PathResults, func(_ http.ResponseWriter, r *http.Request) {
		var rs probe.Results
		_ = json.NewDecoder(r.Body).Decode(&rs)
		results <- rs
	})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	const token = "kpr_prb1.secret"
	p, err := w.AddProbe(ctx, p.ID, token)
	if err != nil || len(p.Probes) != 1 || p.Probes[0].Checks != 1 || p.Probes[0].Skipped != 1 || !p.Watch || strings.Contains(p.Probes[0].Token, "secret") {
		t.Fatalf("%+v %v", p, err)
	}
	w.WatchOnce(ctx) // starts the runner
	select {
	case rs := <-results:
		if len(rs.Results) != 1 || rs.Results[0].MonitorID != "mon_up" || !rs.Results[0].Up {
			t.Errorf("%+v", rs)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
	if n := plans.Load(); n > 2 { // once when it was added, once by the runner
		t.Errorf("the plan was asked for %d times at once", n)
	}
	// A new token for the same probe replaces the runner; refused, it says so and is not started again.
	refused.Store(true)
	if _, err := w.AddProbe(ctx, p.ID, token); codeOf(err) != "bad_probe_token" {
		t.Errorf("a refused token: %v", err)
	}
	sealed, _ := w.seal(ctx, "peer.probe:"+p.ID+":prb1", token)
	if _, err := w.change(ctx, p.ID, func(p *Peer) error { p.Probes[0].Token = sealed; return nil }); err != nil {
		t.Fatal(err)
	}
	w.WatchOnce(ctx)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if p, err = w.Get(ctx, p.ID); err == nil && strings.HasPrefix(p.Probes[0].Problem, "It stopped: ") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%+v %v", p, err)
		}
	}
	w.WatchOnce(ctx)
	w.mu.Lock()
	n := len(w.runners)
	w.mu.Unlock()
	if n != 0 {
		t.Errorf("%d still run", n)
	}
	if p, err = w.RemoveProbe(ctx, p.ID, "prb1"); err != nil || len(p.Probes) != 0 {
		t.Errorf("%+v %v", p, err)
	}
	_, err = w.RemoveProbe(ctx, p.ID, "prb1")
	wantCode(t, err, "not_found")
}

// TestRemoveWhileRenewing: an access that is renewed while its instance is removed is given back too.
func TestRemoveWhileRenewing(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	const fresh = "tok_00000000000000000000000009"
	var back atomic.Bool
	o.on("DELETE /v1/me/tokens/"+fresh, func(http.ResponseWriter, *http.Request) { back.Store(true) })
	removed := make(chan error, 1)
	o.on("POST /v1/me/tokens/"+tokA+"/rotate", func(rw http.ResponseWriter, r *http.Request) {
		go func() {
			_, _, err := w.Remove(t.Context(), p.ID)
			removed <- err
		}()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) { // until the peer is gone; Remove then waits for this renewal
			if _, err := w.Get(t.Context(), p.ID); err != nil {
				break
			}
		}
		_, _ = fmt.Fprintf(rw, `{"token":{"id":%q,"expiresAt":%q},"secret":"kild_pat_new"}`, fresh, w.now.Add(90*24*time.Hour).Format(time.RFC3339))
	})
	w.now = w.now.Add(80 * 24 * time.Hour)
	_, err := w.Token(t.Context(), p.ID, "usr_1")
	wantCode(t, err, "not_found")
	if err := <-removed; err != nil {
		t.Error(err)
	}
	if !back.Load() {
		t.Error("the new access lives on over there")
	}
	if l, _ := w.st.ListRecords(t.Context(), store.RecordFilter{Kind: KindToken}, store.Page{Limit: 10}); len(l.Items) != 0 {
		t.Error("the token is still here")
	}
}

// TestPeerNameEmpty: an empty name goes back to what it calls itself.
func TestPeerNameEmpty(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	o.on("GET /v1/instance", func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, `{"name":"Frankfurt"}`) })
	p := w.add(t, o)
	host := strings.TrimPrefix(o.URL, "http://")
	if got, err := w.Rename(t.Context(), p.ID, "usr_1", ""); err != nil || got.Name != host {
		t.Errorf("nobody signed in: %+v %v", got, err)
	}
	w.signIn(t, p, "usr_1")
	if got, err := w.Rename(t.Context(), p.ID, "usr_1", "Mine"); err != nil || got.Name != "Mine" {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := w.Rename(t.Context(), p.ID, "usr_1", " "); err != nil || got.Name != "Frankfurt" || got.Renamed {
		t.Errorf("%+v %v", got, err)
	}
}

// TestPeersOff: turned off, nothing is asked of anybody.
func TestPeersOff(t *testing.T) {
	w, o := newWorld(t), newOther(t)
	p := w.add(t, o)
	w.signIn(t, p, "usr_1")
	w.set(t, "peers.enabled", false)
	o.on("GET /v1/health", func(http.ResponseWriter, *http.Request) { t.Error("asked while off") })
	_, err := w.Look(t.Context(), o.URL)
	wantCode(t, err, "peers_off", "peers.enabled")
	_, err = w.Token(t.Context(), p.ID, "usr_1")
	wantCode(t, err, "peers_off")
	_, err = w.Check(t.Context(), p.ID)
	wantCode(t, err, "peers_off")
}
