package caddy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/letsencrypt/pebble/v2/ca"
	pdb "github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/lu2000luk/kild/core/component"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// freePort returns a port free now, below every OS's ephemeral range: Caddy binds
// it only when a route needs it, and a port 0 picked from that range is often
// taken by then by another package's outgoing connection (Windows CI flake).
func freePort(t *testing.T) int {
	t.Helper()
	for range 100 {
		p := 20000 + rand.IntN(12000)
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p)); err == nil {
			_ = l.Close()
			return p
		}
	}
	t.Fatal("no free port in 20000-31999")
	return 0
}

func testConfig(t *testing.T, extra map[string]any) (json.RawMessage, int, int) {
	h, s := freePort(t), freePort(t)
	c := map[string]any{"httpPort": h, "httpsPort": s, "bindHost": "127.0.0.1", "publicIssuer": "internal", "acmeCA": "",
		"internalSuffixes": []string{".localhost"}, "dialTimeoutMillis": 300, "dnsCheckSeconds": 5, "statusIntervalMillis": 100,
		"accessLogBacklog": 100, "accessLogBatchMillis": 20, "logLevel": "WARN"}
	for k, v := range extra {
		c[k] = v
	}
	raw, _ := json.Marshal(c)
	return raw, h, s
}

func TestConformance(t *testing.T) {
	cfg, _, _ := testConfig(t, nil)
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "ingress", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func startRouter(t *testing.T, cfg json.RawMessage) *router {
	t.Helper()
	r, err := newRouter(&sdk.Env{InstanceID: "test", StateDir: t.TempDir(), Logger: sdk.NewLogger(io.Discard, "error")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	if err := r.configure(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	return r
}

func waitReady(t *testing.T, r *router, id string, within time.Duration) *ingressv1.RouteStatus {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		res, err := r.GetStatus(context.Background(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range res.Msg.Statuses {
			if st.RouteId == id && st.State == ingressv1.RouteState_ROUTE_STATE_READY {
				return st
			}
			if st.RouteId == id && time.Now().After(deadline) {
				t.Fatalf("route %s not ready: %v", id, st)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// localClient dials 127.0.0.1 whatever the URL's host, trusting roots.
func localClient(roots *x509.CertPool) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		},
	}}
}

type cnameTo struct{ from, to string }

func (c cnameTo) LookupCNAME(_ context.Context, h string) (string, error) {
	if strings.EqualFold(strings.TrimSuffix(h, "."), c.from) {
		return c.to + ".", nil
	}
	return h, nil
}
func (c cnameTo) LookupHost(context.Context, string) ([]string, error) {
	return []string{"127.0.0.1"}, nil
}

func TestServesHTTPSAndTCPWithLocalCA(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from "+r.Host)
	}))
	defer backend.Close()
	be := strings.TrimPrefix(backend.URL, "http://")
	cfg, _, httpsPort := testConfig(t, nil)
	r := startRouter(t, cfg)
	r.resolver = cnameTo{"api.example.com", "web.localhost"}
	l4Port := uint32(freePort(t))
	ep := []*ingressv1.Endpoint{{Address: be, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, DeploymentId: "dep-1", Replica: "0", Weight: 1}}
	snap := &ingressv1.RouteSnapshot{Generation: 1,
		HttpRoutes: []*ingressv1.HttpRoute{
			{Id: "web", Hosts: []string{"web.localhost", "api.example.com"}, DnsTarget: "web.localhost", Endpoints: ep, ResponseHeaders: map[string]string{"X-Kild": "yes"}},
			{Id: "down", Hosts: []string{"down.localhost"}},
		},
		L4Routes: []*ingressv1.L4Route{{Id: "tcp", Protocol: "tcp", Port: l4Port, Endpoints: ep}},
	}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "down", 30*time.Second)
	st := waitReady(t, r, "web", 30*time.Second)
	for _, h := range st.Hosts {
		if !h.DnsReady || !h.CertificateReady {
			t.Errorf("host not ready: %v", h)
		}
	}

	rootPEM, err := os.ReadFile(filepath.Join(r.storage(), "pki", "authorities", "local", "root.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)
	c := localClient(roots)
	res, err := c.Get("https://web.localhost:" + itoa(httpsPort) + "/hi")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || string(body) != "hello from web.localhost:"+itoa(httpsPort) || res.Header.Get("X-Kild") != "yes" {
		t.Errorf("got %d %q %v", res.StatusCode, body, res.Header)
	}
	if res, err := c.Get("https://down.localhost:" + itoa(httpsPort) + "/"); err != nil || res.StatusCode != 502 {
		t.Errorf("a route without endpoints should answer 502: %v %v", res, err)
	} else {
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if !strings.Contains(string(b), "no running deployment") {
			t.Errorf("502 body does not explain: %q", b)
		}
	}

	// Access log in the fixed schema, with the deployment that served it.
	var entry *ingressv1.AccessLogEntry
	for i := 0; i < 50 && entry == nil; i++ {
		r.logMu.Lock()
		for _, e := range r.backlog {
			if e.RouteId == "web" && e.Path == "/hi" {
				entry = e
			}
		}
		r.logMu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if entry == nil || entry.Status != 200 || entry.DeploymentId != "dep-1" || entry.Replica != "0" || entry.TraceId == "" || entry.Method != "GET" {
		r.logMu.Lock()
		t.Errorf("access log entry: %v (backlog %v)", entry, r.backlog)
		r.logMu.Unlock()
	}

	// TCP proxy.
	conn, err := net.Dial("tcp", "127.0.0.1:"+itoa(int(l4Port)))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET /tcp HTTP/1.0\r\nHost: tcp.test\r\n\r\n")
	got, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(got), "hello from tcp.test") {
		t.Errorf("TCP proxy answered %q", got)
	}

	// A taken port explains itself.
	snap.Generation, snap.L4Routes = 2, []*ingressv1.L4Route{{Id: "clash", Protocol: "tcp", Port: uint32(freePortHeld(t)), Endpoints: ep}}
	res2, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap}))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range res2.Msg.Statuses {
		if s.RouteId == "clash" && (s.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(s.Message, "port")) {
			t.Errorf("clashing TCP port: %v", s)
		}
	}
}

// freePortHeld returns a port that stays taken for the test.
func freePortHeld(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l.Addr().(*net.TCPAddr).Port
}

func itoa(i int) string { return strconv.Itoa(i) }

// dnsAll answers every A query with 127.0.0.1 over TCP (Pebble's VA uses TCP).
func dnsAll(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				for {
					var n [2]byte
					if _, err := io.ReadFull(c, n[:]); err != nil {
						return
					}
					q := make([]byte, int(n[0])<<8|int(n[1]))
					if _, err := io.ReadFull(c, q); err != nil {
						return
					}
					var p dnsmessage.Parser
					h, err := p.Start(q)
					if err != nil {
						return
					}
					qq, _ := p.Question()
					b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true})
					_ = b.StartQuestions()
					_ = b.Question(qq)
					_ = b.StartAnswers()
					if qq.Type == dnsmessage.TypeA {
						_ = b.AResource(dnsmessage.ResourceHeader{Name: qq.Name, Class: dnsmessage.ClassINET, TTL: 1}, dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}})
					}
					out, _ := b.Finish()
					_, _ = c.Write(append([]byte{byte(len(out) >> 8), byte(len(out))}, out...))
				}
			}()
		}
	}()
	return l.Addr().String()
}

// TestACMEWithPebble obtains a real ACME certificate from an in-process Pebble
// over HTTP-01: Pebble resolves the host to 127.0.0.1 and fetches the
// challenge from the router's HTTP port, as Let's Encrypt would on a VPS.
func TestACMEWithPebble(t *testing.T) {
	if testing.Short() {
		t.Skip("runs an ACME exchange")
	}
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	cfg, httpPort, httpsPort := testConfig(t, nil)
	logger := log.New(io.Discard, "", 0)
	db := pdb.NewMemoryStore()
	authority := ca.New(logger, db, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "test"}})
	v := va.New(logger, httpPort, httpsPort, false, dnsAll(t), db)
	front := wfe.New(logger, db, v, authority, nil, false, false, 1, 1)
	acme := httptest.NewTLSServer(front.Handler())
	defer acme.Close()
	rootFile := filepath.Join(t.TempDir(), "pebble-tls.pem")
	if err := os.WriteFile(rootFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: acme.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(cfg, &m)
	m["publicIssuer"], m["acmeCA"], m["acmeTrustedRoots"], m["acmeEmail"] = "acme", acme.URL+wfe.DirectoryPath, rootFile, "ops@kild.example"
	m["bindHost"] = "" // Pebble dials 127.0.0.1 on the HTTP port
	cfg, _ = json.Marshal(m)
	r := startRouter(t, cfg)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer backend.Close()
	host := "shop.kild-pebble.example"
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{{Id: "shop", Hosts: []string{host},
		Tls:       &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO},
		Endpoints: []*ingressv1.Endpoint{{Address: strings.TrimPrefix(backend.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}}}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "shop", 90*time.Second)
	files := certFile(r.storage(), host)
	if len(files) == 0 || strings.Contains(files[0], string(filepath.Separator)+"local"+string(filepath.Separator)) {
		t.Fatalf("no ACME certificate for %s: %v", host, files)
	}
	data, _ := os.ReadFile(files[0])
	blk, _ := pem.Decode(data)
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cert.Issuer.CommonName, "Pebble") || cert.Subject.CommonName != host && (len(cert.DNSNames) == 0 || cert.DNSNames[0] != host) {
		t.Errorf("certificate from %q for %v", cert.Issuer.CommonName, cert.DNSNames)
	}
}

func TestConfigRendering(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", ACMECA: "https://acme.example/dir", ACMEEmail: "a@b.c",
		InternalSuffixes: []string{".localhost"}, DialTimeoutMillis: 1000, LogLevel: "INFO"}
	snap := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "a", Hosts: []string{"a.localhost"}, PathPrefix: "/api", Sticky: true, Endpoints: []*ingressv1.Endpoint{
			{Address: "10.0.0.2:80", State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING},
			{Address: "10.0.0.3:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}},
		{Id: "b", Hosts: []string{"shop.example.com"}, RedirectTo: "https://www.example.com/"},
		{Id: "c", Hosts: []string{"plain.example.com"}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_OFF}},
	}}
	out, err := c.caddyJSON(snap, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{`"issuers":[{"module":"internal"}],"subjects":["a.localhost"]`, `"ca":"https://acme.example/dir"`,
		`"path":["/api","/api/*"]`, `"policy":"cookie"`, `"dial":"10.0.0.3:80"`, `"status_code":308`, `"kild_http"`, `"install_trust":false`, `"disabled":true`} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s:\n%s", want, s)
		}
	}
	if strings.Contains(s, "10.0.0.2:80") {
		t.Error("a draining endpoint gets new requests while an active one exists")
	}
	if strings.Contains(s, `"subjects":["plain.example.com"`) {
		t.Error("a TLS-off host is in a certificate policy")
	}
}

// TestServerTimingRendering (D168): the reverse proxy adds kild-router and
// kild-upstream to the answer, unless the route's environment
// (net.server_timing) or the instance (serverTiming) turned them off.
func TestServerTimingRendering(t *testing.T) {
	eps := []*ingressv1.Endpoint{{Address: "10.0.0.3:80", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}
	render := func(c *Config, off bool) string {
		snap := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "a", Hosts: []string{"a.localhost"}, Endpoints: eps, NoServerTiming: off}}}
		out, err := c.caddyJSON(snap, "/data/caddy")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	want := `"add":{"Server-Timing":["kild-router;dur={http.request.duration_ms}","kild-upstream;dur={http.reverse_proxy.upstream.latency_ms}"]}`
	if s := render(&Config{HTTPPort: 80, HTTPSPort: 443}, false); !strings.Contains(s, want) {
		t.Errorf("default: no Server-Timing entries:\n%s", s)
	}
	if s := render(&Config{HTTPPort: 80, HTTPSPort: 443}, true); strings.Contains(s, "Server-Timing") {
		t.Error("net.server_timing off for the route still adds Server-Timing")
	}
	off := false
	if s := render(&Config{HTTPPort: 80, HTTPSPort: 443, ServerTiming: &off}, false); strings.Contains(s, "Server-Timing") {
		t.Error("serverTiming off on the instance still adds Server-Timing")
	}
}

// TestBadRoutesDoNotBlockTheRest (D78): an invalid route, two routes on one
// public port, a port in use, or web routes Caddy can't load never keep the
// other routes, above all the TCP proxies, from being served. Before, any of
// them rejected or rolled back the whole table: nothing listened at all.
func TestBadRoutesDoNotBlockTheRest(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	busy, err := net.Listen("tcp", "127.0.0.1:0") // another program on a public port
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	busyPort := uint32(busy.Addr().(*net.TCPAddr).Port)
	cfg, _, httpsPort := testConfig(t, nil)
	r := startRouter(t, cfg)
	free := uint32(freePort(t))
	ep := []*ingressv1.Endpoint{{Address: echo.Addr().String(), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}
	snap := &ingressv1.RouteSnapshot{Generation: 1,
		HttpRoutes: []*ingressv1.HttpRoute{{Id: "bad", Hosts: []string{"not a host!"}}},
		L4Routes: []*ingressv1.L4Route{
			{Id: "mc", Protocol: "tcp", Port: free, Endpoints: ep},
			{Id: "dup", Protocol: "tcp", Port: free, Endpoints: ep},
			{Id: "busy", Protocol: "tcp", Port: busyPort, Endpoints: ep},
		}}
	res, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap}))
	if err != nil {
		t.Fatalf("one bad route must not reject the table: %v", err)
	}
	ping := func(port uint32) {
		t.Helper()
		c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), 2*time.Second)
		if err != nil {
			t.Fatalf("the TCP proxy on %d doesn't listen: %v", port, err)
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = c.Write([]byte("hi"))
		buf := make([]byte, 2)
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hi" {
			t.Fatalf("through the proxy: %q %v", buf, err)
		}
	}
	ping(free)
	want := map[string]string{"bad": "not a valid hostname", "dup": "already used", "busy": "already in use"}
	for _, st := range res.Msg.Statuses {
		if w, ok := want[st.RouteId]; ok {
			if st.State != ingressv1.RouteState_ROUTE_STATE_ERROR || !strings.Contains(st.Message, w) {
				t.Errorf("%s: want an error saying %q, got %v %q", st.RouteId, w, st.State, st.Message)
			}
			delete(want, st.RouteId)
		}
	}
	if len(want) > 0 {
		t.Errorf("no status for %v", want)
	}

	// Web routes Caddy can't load (its HTTPS port taken): the TCP proxy still
	// follows the table, the web route says why, and the router stays healthy
	// (an unhealthy router was restarted, which closed every TCP listener).
	_ = busy.Close()
	if hold, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(httpsPort))); err == nil {
		defer func() { _ = hold.Close() }()
	}
	moved := uint32(freePort(t))
	snap = &ingressv1.RouteSnapshot{Generation: 2,
		HttpRoutes: []*ingressv1.HttpRoute{{Id: "web", Hosts: []string{"web.localhost"}, Endpoints: ep}},
		L4Routes:   []*ingressv1.L4Route{{Id: "mc", Protocol: "tcp", Port: moved, Endpoints: ep}}}
	_, applyErr := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap}))
	ping(moved)
	if err := r.health(context.Background()); err != nil {
		t.Fatalf("health: %v", err)
	}
	if applyErr != nil {
		st, err := r.GetStatus(context.Background(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range st.Msg.Statuses {
			if s.RouteId == "web" && s.State != ingressv1.RouteState_ROUTE_STATE_ERROR {
				t.Errorf("web route after a failed load: %v", s)
			}
		}
	}
}

// TestPlainHTTPForLocalhost: hosts under plainHttpSuffixes answer over plain
// HTTP too (Caddy's automatic redirect comes after our routes), others are
// still redirected to HTTPS, and GetStatus hands out the local CA.
func TestPlainHTTPForLocalhost(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", ACMECA: "https://acme.example/dir", InternalSuffixes: []string{".localhost"},
		PlainHTTPSuffixes: []string{".localhost"}, DialTimeoutMillis: 1000, LogLevel: "INFO"}
	out, err := c.caddyJSON(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "fn:fn", Hosts: []string{"fn.localhost", "fn.example.com"},
		Endpoints: []*ingressv1.Endpoint{{Address: "127.0.0.1:4100", State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE}}}}}, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match []struct{ Host []string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	hostsOf := func(srv string) (hs []string) {
		for _, r := range cfg.Apps.HTTP.Servers[srv].Routes {
			for _, m := range r.Match {
				hs = append(hs, m.Host...)
			}
		}
		return hs
	}
	if got := hostsOf("kild_http"); strings.Join(got, ",") != "fn.localhost" {
		t.Errorf("kild_http hosts %v: want only the .localhost one", got)
	}
	if got := hostsOf("kild_https"); strings.Join(got, ",") != "fn.localhost,fn.example.com" {
		t.Errorf("kild_https hosts %v", got)
	}
	if s := string(out); !strings.Contains(s, `"issuers":[{"module":"internal"}],"subjects":["fn.localhost"]`) {
		t.Errorf("fn.localhost not in the internal issuer policy:\n%s", s)
	}

	// Live: http://web.localhost answers 200, http://api.localhost.test still gets 308.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "plain "+r.Host) }))
	defer backend.Close()
	raw, httpPort, _ := testConfig(t, map[string]any{"plainHttpSuffixes": []string{".localhost"}, "internalSuffixes": []string{".localhost", ".test"}})
	r := startRouter(t, raw)
	ep := []*ingressv1.Endpoint{{Address: strings.TrimPrefix(backend.URL, "http://"), State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}
	snap := &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{{Id: "web", Hosts: []string{"web.localhost", "web.test"}, Endpoints: ep}}}
	if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: snap})); err != nil {
		t.Fatal(err)
	}
	waitReady(t, r, "web", 30*time.Second)
	hc := localClient(nil)
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := hc.Get("http://web.localhost:" + itoa(httpPort) + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(string(body), "plain web.localhost") {
		t.Errorf("http://web.localhost: %d %q, want 200 from the app", res.StatusCode, body)
	}
	if res, err := hc.Get("http://web.test:" + itoa(httpPort) + "/"); err != nil || res.StatusCode != http.StatusPermanentRedirect {
		t.Errorf("http://web.test: %v %v, want Caddy's 308 to HTTPS", res, err)
	}
	st, err := r.GetStatus(context.Background(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil || !strings.Contains(st.Msg.LocalCaPem, "BEGIN CERTIFICATE") || !st.Msg.AllInternal || len(st.Msg.PlainHttpSuffixes) != 1 {
		t.Errorf("status: local CA %q, all internal %v, plain %v (%v)", st.Msg.GetLocalCaPem(), st.Msg.GetAllInternal(), st.Msg.GetPlainHttpSuffixes(), err)
	}
}

// TestCrashedRouteConfig: a crashed service keeps its route with no
// endpoints; Caddy answers it with the crashed page (and text to programs),
// over HTTPS and, for a .localhost host, plain HTTP too (D125).
func TestCrashedRouteConfig(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", ACMECA: "https://acme.example/dir", InternalSuffixes: []string{".localhost"},
		PlainHTTPSuffixes: []string{".localhost"}, DialTimeoutMillis: 1000, LogLevel: "INFO"}
	out, err := c.caddyJSON(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "res_cp:3923", Hosts: []string{"cp.kild.localhost"},
		Pages: &ingressv1.RoutePages{DeployingHtml: "<p>starting</p>", FailedHtml: "<p>crashed page</p>", FailedState: "crashed"}}}}, "/data/caddy")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]json.RawMessage
			}
		}
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, srv := range []string{"kild_http", "kild_https"} {
		s := string(cfg.Apps.HTTP.Servers[srv])
		for _, want := range []string{`"cp.kild.localhost"`, "crashed page", "has no running deployment: it crashed", `"status_code":503`} {
			if !strings.Contains(s, want) {
				t.Errorf("%s lacks %s:\n%s", srv, want, s)
			}
		}
		if strings.Contains(s, "<p>starting</p>") {
			t.Errorf("%s serves the starting page for a crashed service", srv)
		}
	}
	if s := string(out); !strings.Contains(s, `"subjects":["cp.kild.localhost"]`) {
		t.Errorf("no certificate policy for the crashed service's host:\n%s", s)
	}
}
