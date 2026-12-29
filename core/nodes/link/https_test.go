package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/coder/websocket"
)

// front answers like something that stands before Kild; the dialer trusts its certificate.
func front(t *testing.T, h http.HandlerFunc) (string, *tls.Config) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv.URL, srv.Client().Transport.(*http.Transport).TLSClientConfig
}

// overListener says on over when one of its connections was closed.
type overListener struct {
	net.Listener
	over chan struct{}
}

type overConn struct {
	net.Conn
	once sync.Once
	over chan struct{}
}

func (l overListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return &overConn{Conn: c, over: l.over}, err
}
func (c *overConn) Close() error {
	c.once.Do(func() { c.over <- struct{}{} })
	return c.Conn.Close()
}

// Somebody who opens a WebSocket and reads nothing is rid of it when Kild gives
// the connection up, also with an answer still on its way: otherwise a stranger
// could collect connections that no limit counts any more.
func TestConnectionNobodyReadsEnds(t *testing.T) {
	given := make(chan net.Conn, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := AcceptHTTPS(w, r, &net.TCPAddr{}, 100*time.Millisecond); err == nil {
			given <- c
		}
	}))
	over := make(chan struct{}, 1)
	srv.Listener = overListener{srv.Listener, over}
	srv.Start()
	defer srv.Close()
	ws, _, err := websocket.Dial(t.Context(), srv.URL+Path, &websocket.DialOptions{Subprotocols: []string{subprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	c := <-given
	for full := make([]byte, 1<<20); err == nil; {
		_ = c.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = c.Write(full)
	}
	select {
	case <-over:
		t.Fatal("the connection ended before Kild gave it up, so this proves nothing")
	default:
	}
	_ = c.Close()
	select {
	case <-over:
	case <-time.After(3 * time.Second):
		t.Fatal("the connection stays")
	}
}

func dialHTTPS(t *testing.T, addr string, outer *tls.Config) *DialError {
	t.Helper()
	_, err := (&Dialer{RootHash: strings.Repeat("0", 64), Timeout: 5 * time.Second, Outer: outer}).Dial(t.Context(), []string{addr})
	var e *DialError
	if !errors.As(err, &e) {
		t.Fatalf("%s: %v", addr, err)
	}
	return e
}

// Whatever answers in Kild's place is named, with what to change and where.
func TestWhatStandsInFront(t *testing.T) {
	problem := func(status int, code string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"code":%q,"detail":"x"}`, code)
		}
	}
	page := func(status int, body string, header ...string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			for i := 0; i < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	cf := []string{"Server", "cloudflare"}
	for _, c := range []struct {
		name  string
		h     http.HandlerFunc
		kind  string
		front bool
		says  []string
	}{
		{"Cloudflare Access", page(302, "", append(cf, "Location", "https://team.cloudflareaccess.com/cdn-cgi/access/login/kild.example.com?kid=1")...), "access", true, []string{"Cloudflare Access asks for a sign-in", "public path /v1/node-link"}},
		{"Cloudflare Access without a page", page(401, "", append(cf, "Www-Authenticate", `Cloudflare-Access resource_metadata="x"`)...), "access", true, []string{"Zero Trust"}},
		{"Under Attack mode", page(403, "<html>Just a moment...", append(cf, "Cf-Mitigated", "challenge")...), "challenge", true, []string{"check for browsers", "Bot Fight Mode"}},
		{"a rule of the firewall", page(403, "error code: 1020", cf...), "blocked", true, []string{"(error 1020)", "Events names the rule", "/v1/node-link"}},
		{"a rate limit", page(429, "error code: 1015", cf...), "limited", false, []string{"too many requests", "(error 1015)"}},
		{"the tunnel is not connected", page(530, "error code: 1033", cf...), "down", false, []string{"no connection to the server", "(error 1033)", "kild doctor"}},
		{"a login page", page(302, "", "Location", "https://auth.example.com/?rd=x"), "login", true, []string{"asks for a login at auth.example.com", "/v1/node-link"}},
		{"a password", page(401, "", "Www-Authenticate", `Basic realm="x"`), "login", true, []string{"asks for a login first"}},
		{"nginx without its Upgrade headers", problem(426, CodeUpgrade), "upgrade", true, []string{`proxy_set_header Connection "upgrade";`, "turn WebSockets on under Network"}},
		{"Kild behind it is down", page(502, "<html>502 Bad Gateway"), "down", false, []string{"502 Bad Gateway", "kild doctor"}},
		{"another page", page(200, "<html>Welcome to nginx!"), "notkild", true, []string{"200 OK", "Use the address you open the dashboard with"}},
		{"a Kild that expects nobody", problem(404, CodeClosed), "closed", false, []string{"no join command that still works", "kild nodes add"}},
		{"switched off", problem(404, CodeOff), "off", false, []string{"cluster.https.enabled true"}},
		{"a Kild from before", problem(404, "not_found"), "old", false, []string{"too old", "sudo kild update"}},
		{"another address, without https", page(301, "", "Location", "http://10.0.0.5/v1/node-link"), "notkild", true, []string{"only sends machines on, to http://10.0.0.5. ", "use that address"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			addr, trust := front(t, c.h)
			e := dialHTTPS(t, addr, trust)
			if e.Kind != c.kind || e.InFront() != c.front || !strings.Contains(e.Error(), addr) {
				t.Errorf("kind %q (in front: %v): %s", e.Kind, e.InFront(), e)
			}
			for _, s := range c.says {
				if !strings.Contains(e.Error(), s) {
					t.Errorf("%q lacks %q", e, s)
				}
			}
		})
	}
}

// A Kild that moved is found. Nobody has a machine knock at something else in its
// own network, or go round in a circle.
func TestRedirects(t *testing.T) {
	var asked atomic.Int32
	there := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); http.Error(w, "x", http.StatusTeapot) })
	secure, trust := front(t, there)
	plain := httptest.NewServer(there)
	defer plain.Close()
	var to string
	on := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to+r.URL.Path, http.StatusMovedPermanently)
	})
	itself, _ := front(t, on)
	old := httptest.NewServer(on)
	defer old.Close()
	for _, c := range []struct {
		name, from, to, says string
		asked                int32
	}{
		{"from http to https", old.URL, secure, " answered 418", 1},
		{"to another name", itself, secure, " answered 418", 1},
		{"from https to http elsewhere", itself, plain.URL, " only sends machines on, to " + plain.URL + ".", 0},
		{"to itself", itself, itself, " only sends machines on, to " + itself + ".", 0},
	} {
		asked.Store(0)
		to = c.to
		if e := dialHTTPS(t, c.from, trust); !strings.HasPrefix(e.Error(), c.from+c.says) || asked.Load() != c.asked {
			t.Errorf("%s: asked there %d times: %s", c.name, asked.Load(), e)
		}
	}
}

// What a stranger answers ends up on the terminal of root.
func TestForeignTextIsSafeToShow(t *testing.T) {
	raw := func(answer string) *DialError {
		addr, trust := front(t, func(w http.ResponseWriter, _ *http.Request) {
			c, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(c, answer+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			_ = c.Close()
		})
		return dialHTTPS(t, addr, trust)
	}
	const esc = "\x1b]0;owned\x07"
	for name, e := range map[string]*DialError{
		"the words behind the number": raw("HTTP/1.1 502 " + esc + strings.Repeat("x", 5000)),
		"the name of a login page":    raw("HTTP/1.1 302 Found\r\nLocation: https://%C2%9B31mlogin.example.com/"),
		"the names in a certificate":  {Addr: "https://kild.example.com", Kind: "tls", Err: errors.New("x509: certificate is valid for " + esc + strings.Repeat("a.example.com, ", 100) + "not kild.example.com")},
	} {
		s := e.Error()
		if strings.ContainsFunc(s, unicode.IsControl) || len(s) > 1200 {
			t.Errorf("%s: %d bytes: %q", name, len(s), s)
		}
		if !strings.Contains(s, "kild doctor") && !strings.Contains(s, Path) && !strings.Contains(s, "update-ca-certificates") {
			t.Errorf("%s: what to do is gone: %q", name, s)
		}
	}
}

// An address nobody answers at, or not with a certificate this machine trusts.
func TestHTTPSAddressDoesNotAnswer(t *testing.T) {
	addr, _ := front(t, http.NotFound)
	if e := dialHTTPS(t, addr, nil); e.Kind != "tls" || !e.InFront() || !strings.Contains(e.Error(), "does not trust the certificate") || !strings.Contains(e.Error(), "update-ca-certificates") || !strings.Contains(e.Error(), "Nothing secret was sent") {
		t.Errorf("a certificate of nobody: %s %s", e.Kind, e)
	}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	if e := dialHTTPS(t, "https"+strings.TrimPrefix(plain.URL, "http"), nil); !strings.Contains(e.Error(), "does not speak HTTPS there") || !strings.Contains(e.Error(), "http://") {
		t.Errorf("http behind https://: %s %s", e.Kind, e)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := "https://" + ln.Addr().String()
	_ = ln.Close()
	if e := dialHTTPS(t, gone, nil); e.Kind != "refused" || !strings.Contains(e.Error(), "nothing takes web requests there") {
		t.Errorf("nobody there: %s %s", e.Kind, e)
	}
	if e := dialHTTPS(t, "https://no-such-name.invalid", nil); e.Kind != "dns" || !strings.Contains(e.Error(), "does not resolve on this machine") {
		t.Errorf("no such name: %s %s", e.Kind, e)
	}
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	_, err = (&Dialer{Timeout: 500 * time.Millisecond}).Dial(t.Context(), []string{"https://" + silent.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !strings.Contains(err.Error(), "HTTPS_PROXY") {
		t.Errorf("silence: %v", err)
	}
}

// A machine that gets out through a company's proxy only. The agent, a service, does
// as the shell that joined it: core/agent, TestProxyOfTheJoinIsKept.
func TestCompanyProxy(t *testing.T) {
	const name = "https://kild.example.com"
	addr, _ := front(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusTeapot) })
	var asked []string
	status := http.StatusOK
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.Host+" "+r.Header.Get("Proxy-Authorization"))
		if status != http.StatusOK {
			http.Error(w, "x", status)
			return
		}
		to, err := net.Dial("tcp", strings.TrimPrefix(addr, "https://"))
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusOK)
		c, _, _ := w.(http.Hijacker).Hijack()
		go func() { _, _ = io.Copy(to, c); _ = to.Close() }()
		_, _ = io.Copy(c, to)
		_ = c.Close()
	}))
	defer proxy.Close()
	try := func(env string) string {
		t.Helper()
		asked = nil
		t.Setenv("HTTPS_PROXY", env)
		_, err := (&Dialer{RootHash: "0", Timeout: 5 * time.Second, Outer: &tls.Config{InsecureSkipVerify: true}}).Dial(t.Context(), []string{name}) //nolint:gosec // a test
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("no reason, or one with the proxy's password: %v", err)
		}
		return err.Error()
	}
	at := strings.TrimPrefix(proxy.URL, "http://")
	for _, env := range []string{proxy.URL, at, proxy.URL + "/"} {
		if s := try(env); !strings.HasPrefix(s, name+" answered 418 I'm a teapot") || !slices.Equal(asked, []string{"CONNECT kild.example.com:443 "}) {
			t.Errorf("HTTPS_PROXY=%q: %q, %s", env, asked, s)
		}
	}
	status = http.StatusForbidden
	if s := try(proxy.URL); !strings.Contains(s, "(HTTPS_PROXY) answered 403 Forbidden instead of connecting") || !strings.Contains(s, "NO_PROXY=kild.example.com") {
		t.Errorf("a proxy that says no: %s", s)
	}
	status = http.StatusProxyAuthRequired
	if s := try("http://user:hunter2@" + at); !strings.Contains(s, "wants a name and a password") || !strings.Contains(s, "HTTPS_PROXY=http://user:password@"+at+". ") || asked[0] != "CONNECT kild.example.com:443 Basic dXNlcjpodW50ZXIy" {
		t.Errorf("a proxy that wants another password: %q, %s", asked, s)
	}
	if s := try("http://user:hunter2@127.0.0.1:1"); !strings.Contains(s, "HTTP proxy (HTTPS_PROXY) cannot be reached") {
		t.Errorf("a proxy that is gone: %s", s)
	}
	// A password with a character that means something else in an address: Go would go
	// on without the proxy, or take a piece of this for its name.
	for _, sign := range []string{" ", "%", "#", "/", "?", "1#", "1/", "1?"} {
		if s := try("http://user:" + sign + "hunter2@" + at); !strings.Contains(s, "HTTPS_PROXY on this machine cannot be read as an address") || !strings.Contains(s, "# as %23, ? as %3F and % as %25") || asked != nil {
			t.Errorf("a password with %q: %q, %s", sign, asked, s)
		}
	}
	t.Setenv("HTTPS_PROXY", "http://user:%hunter2@"+at)
	r, _ := http.NewRequest(http.MethodGet, name, nil)
	for none, want := range map[string]bool{"": true, "example.org": true, "example.com": false, "*": false} {
		t.Setenv("NO_PROXY", none)
		if u, err := proxyFor(r); u != nil || (err != nil) != want {
			t.Errorf("NO_PROXY=%q: %v %v", none, u, err)
		}
	}
}

func TestAddressForms(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.7": "203.0.113.7:7443", "[2001:db8::7]": "[2001:db8::7]:7443", "kild.example.com:9000": "kild.example.com:9000", "tcp://10.0.0.1": "10.0.0.1:7443",
		"https://kild.example.com": "https://kild.example.com", "HTTPS://kild.example.com/settings/nodes": "https://kild.example.com", "https://kild.example.com:443/": "https://kild.example.com",
		"https://kild.example.com:8443": "https://kild.example.com:8443", "https://[2001:db8::7]": "https://[2001:db8::7]", "http://10.0.0.5:8080": "http://10.0.0.5:8080", "http://10.0.0.5:80": "http://10.0.0.5",
		"https://kild.example.com:7443": "kild.example.com:7443", // the node port, as it was copied into commands before there was another way
	} {
		if got, err := Address(in, DefaultPort); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"https://", "https:///x", "https://a b", "https://x;id", "https://$(id)", "https://user@host", "ftp://x"} {
		if got, err := Address(bad, DefaultPort); err == nil {
			t.Errorf("%s: taken as %q", bad, got)
		}
	}
	all := []string{"https://a", "10.0.0.1:7443", "b:7443", "10.0.0.1:7443", "https://a"}
	if got := Only(ViaTCP, all); !slices.Equal(got, []string{"10.0.0.1:7443", "b:7443"}) {
		t.Error("for TCP, each once:", got)
	}
	if got := Only(ViaHTTP, all); !slices.Equal(got, []string{"https://a"}) {
		t.Error("for HTTP:", got)
	}
}

// One address swallows everything: the next is tried beside it after a moment,
// and the first that proves itself wins.
func TestNextAddressStartsBesideTheFirst(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	addr, trust := front(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusTeapot) })
	d := &Dialer{Timeout: 3 * time.Second, Stagger: 50 * time.Millisecond, Outer: trust}
	began := time.Now()
	_, err = d.Dial(t.Context(), []string{silent.Addr().String(), addr})
	if took := time.Since(began); took > 5*time.Second { // one Timeout for both, not one after the other
		t.Errorf("took %s", took)
	}
	if err == nil || !strings.Contains(err.Error(), "did not answer") || !strings.Contains(err.Error(), ". "+addr+" answered 418") {
		t.Errorf("both reasons, in the order of the addresses: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.Dial(ctx, []string{addr}); err == nil {
		t.Error("dialled after it was called off")
	}
}

// Proxies end a connection that carries nothing: Cloudflare after 100 s, nginx
// after 60 s. Whatever an admin sets, a node's never is.
func TestPingsComeBeforeAnyProxyCuts(t *testing.T) {
	for _, silence := range []time.Duration{time.Second, 30 * time.Second, time.Hour} {
		if c := timing(silence, &http.HTTP2Config{}); c.SendPingTimeout > 30*time.Second || c.SendPingTimeout > silence/2 {
			t.Errorf("cluster.heartbeat.timeout %s: a ping after %s", silence, c.SendPingTimeout)
		}
	}
}
