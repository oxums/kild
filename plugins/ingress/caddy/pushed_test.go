package caddy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// testCA signs what the server would send to a node.
type testCA struct {
	t     testing.TB
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	roots *x509.CertPool
	n     int64
}

func newTestCA(t testing.TB) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	ca := &testCA{t: t, cert: cert, key: key, roots: x509.NewCertPool(), n: 1}
	ca.roots.AddCert(cert)
	return ca
}

func (ca *testCA) issue(from, until time.Time, names ...string) *ingressv1.HostCertificate {
	ca.t.Helper()
	ca.n++
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		ca.t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(ca.n), DNSNames: names, NotBefore: from, NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		ca.t.Fatal(err)
	}
	kd, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		ca.t.Fatal(err)
	}
	return &ingressv1.HostCertificate{Hosts: names, CertificatePem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		PrivateKeyPem: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd})), NotAfterMs: until.UnixMilli()}
}

func (ca *testCA) forHosts(names ...string) *ingressv1.HostCertificate {
	return ca.issue(time.Now().Add(-time.Hour), time.Now().Add(12*time.Hour), names...)
}

// keyText is a line of the key, to look for where it must not be.
func keyText(hc *ingressv1.HostCertificate) string { return strings.Split(hc.PrivateKeyPem, "\n")[1] }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// startNode starts a router with the settings and the directory a node's has.
func startNode(t *testing.T, dir string, log io.Writer, extra map[string]any) (r *router, httpPort, httpsPort int) {
	t.Helper()
	cfg := map[string]any{"publicIssuer": "acme", "acmeCA": "https://127.0.0.1:1/never-asked", "dnsCheckSeconds": 0, "installTrust": false, "logLevel": "DEBUG"}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, httpPort, httpsPort := testConfig(t, cfg)
	r, err := newRouter(&sdk.Env{InstanceID: "node", StateDir: dir, Logger: sdk.NewLogger(log, "debug")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	if err := r.configure(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	return r, httpPort, httpsPort
}

func apply(t *testing.T, r *router, s *ingressv1.RouteSnapshot) map[string]*ingressv1.RouteStatus {
	t.Helper()
	res, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: s}))
	if err != nil {
		t.Fatal(err)
	}
	return byRoute(res.Msg.Statuses)
}

func status(t *testing.T, r *router) map[string]*ingressv1.RouteStatus {
	t.Helper()
	res, err := r.GetStatus(context.Background(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return byRoute(res.Msg.Statuses)
}

func byRoute(sts []*ingressv1.RouteStatus) map[string]*ingressv1.RouteStatus {
	out := map[string]*ingressv1.RouteStatus{}
	for _, st := range sts {
		out[st.RouteId] = st
	}
	return out
}

// served is the serial number of the certificate a visitor of host gets.
func (ca *testCA) served(port int, host string) (string, error) {
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", "127.0.0.1:"+itoa(port), &tls.Config{ServerName: host, RootCAs: ca.roots, MinVersion: tls.VersionTLS12})
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.String(), nil
}

func serial(t *testing.T, hc *ingressv1.HostCertificate) string {
	t.Helper()
	c, why := readCert(hc)
	if c == nil {
		t.Fatal(why)
	}
	return c.Leaf.SerialNumber.String()
}

// holds lists the files under dir with text in them.
func holds(t *testing.T, dir, text string) (files []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), text) {
			files = append(files, filepath.Base(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func webApp(t *testing.T) *ingressv1.Endpoint {
	t.Helper()
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "app "+r.URL.Path) }))
	t.Cleanup(app.Close)
	return active1(strings.TrimPrefix(app.URL, "http://"), 1)
}

func provided(id string, ep *ingressv1.Endpoint, hosts ...string) *ingressv1.HttpRoute {
	return &ingressv1.HttpRoute{Id: id, Hosts: hosts, Endpoints: []*ingressv1.Endpoint{ep}, Tls: &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_PROVIDED}}
}

// A node's router starts again while the server is gone for an hour, serves the
// last table with the last certificates, and forgets both when told to.
func TestNodeServesWithoutTheServer(t *testing.T) {
	ca, ep, dir, log := newTestCA(t), webApp(t), t.TempDir(), &syncBuffer{}
	r, plainPort, port := startNode(t, dir, log, nil)
	a, wild := ca.forHosts("a.example.com"), ca.forHosts("*.apps.example.com")
	snap := func(gen uint64, certs ...*ingressv1.HostCertificate) *ingressv1.RouteSnapshot {
		return &ingressv1.RouteSnapshot{Generation: gen, ChallengeUpstream: "127.0.0.1:1", Certificates: certs, HttpRoutes: []*ingressv1.HttpRoute{
			provided("a", ep, "a.example.com"), provided("wild", ep, "*.apps.example.com"), provided("later", ep, "later.example.com"),
			{Id: "local", Hosts: []string{"x.localhost"}, Endpoints: []*ingressv1.Endpoint{ep}}}} // nothing here asks a CA for it, not even its own
	}
	check := func(when string) {
		t.Helper()
		for host, want := range map[string]string{"a.example.com": serial(t, a), "one.apps.example.com": serial(t, wild)} {
			if got, err := ca.served(port, host); err != nil || got != want {
				t.Fatalf("%s: %s got certificate %s (%v), want %s", when, host, got, err, want)
			}
		}
		for _, host := range []string{"later.example.com", "x.localhost", "stranger.example.com"} {
			if got, err := ca.served(port, host); err == nil {
				t.Errorf("%s: %s got certificate %s", when, host, got)
			}
		}
		st := status(t, r)
		if !st["a"].CertificateReady || st["a"].State != ingressv1.RouteState_ROUTE_STATE_READY || !st["wild"].Hosts[0].CertificateReady {
			t.Errorf("%s: status of what is served: %v", when, st)
		}
		if l := st["later"]; l.CertificateReady || l.State != ingressv1.RouteState_ROUTE_STATE_PENDING || !strings.Contains(l.Message, "from the server") {
			t.Errorf("%s: status of a host without its certificate: %v", when, l)
		}
		c := localClient(ca.roots)
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		for _, host := range []string{"a.example.com", "later.example.com"} {
			res, err := c.Get("http://" + host + ":" + itoa(plainPort) + "/x?y=1")
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != 308 || res.Header.Get("Location") != "https://"+host+"/x?y=1" {
				t.Errorf("%s: plain HTTP on %s: %d to %q", when, host, res.StatusCode, res.Header.Get("Location"))
			}
		}
		res, err := c.Get("https://a.example.com:" + itoa(port) + "/hello")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(b) != "app /hello" {
			t.Errorf("%s: answered %q", when, b)
		}
	}
	apply(t, r, snap(7, a, wild))
	check("with the server")
	r.close()

	r, plainPort, port = startNode(t, dir, log, nil)
	check("restarted without it")
	res, err := r.GetStatus(context.Background(), connect.NewRequest(&ingressv1.GetStatusRequest{}))
	if err != nil || res.Msg.AppliedGeneration != 7 || res.Msg.LocalCaPem != "" {
		t.Errorf("generation %d, a CA of its own %t, %v", res.Msg.GetAppliedGeneration(), res.Msg.GetLocalCaPem() != "", err)
	}

	// Where the key is: in the last table alone, for root alone.
	if got := holds(t, dir, keyText(a)); len(got) != 1 || got[0] != "routes.json" {
		t.Errorf("the key is in %v", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "routes.json")); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("routes.json: %v %v", fi, err)
	}
	if cfg, err := r.cfg.Get().caddyJSON(r.snapshot, r.storage()); err != nil || strings.Contains(string(cfg), keyText(a)) || strings.Contains(string(cfg), "PRIVATE KEY") {
		t.Error("the key is in Caddy's configuration")
	}

	// The server could not ask its own router for all of them: nothing here is given up for it.
	some := snap(8, wild)
	some.KeepCertificates = true
	apply(t, r, some)
	check("the server could not send them all")
	if got := holds(t, dir, keyText(a)); len(got) != 1 || got[0] != "routes.json" {
		t.Errorf("the key kept is in %v", got)
	}

	// The next table does not carry a's certificate.
	st := apply(t, r, snap(9, wild))
	if st["a"].CertificateReady || !st["wild"].CertificateReady {
		t.Errorf("status %v", st)
	}
	if got := holds(t, dir, keyText(a)); len(got) != 0 {
		t.Errorf("the key is still in %v", got)
	}
	if _, err := ca.served(port, "a.example.com"); err == nil {
		t.Error("still served from memory")
	}
	if s := log.String(); strings.Contains(s, keyText(a)) || strings.Contains(s, keyText(wild)) || strings.Contains(s, "PRIVATE KEY") {
		t.Error("a key is in the log")
	}
	if strings.Contains(log.String(), "never-asked") {
		t.Error("it asked a CA")
	}
}

// A renewal is taken for new handshakes, and an open connection goes on.
func TestRenewalKeepsConnections(t *testing.T) {
	ca, ep := newTestCA(t), webApp(t)
	r, _, port := startNode(t, t.TempDir(), io.Discard, nil)
	snap := &ingressv1.RouteSnapshot{Generation: 1, ChallengeUpstream: "127.0.0.1:1", HttpRoutes: []*ingressv1.HttpRoute{provided("a", ep, "a.example.com")},
		Certificates: []*ingressv1.HostCertificate{ca.issue(time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "a.example.com")}}
	apply(t, r, snap)
	c, err := tls.Dial("tcp", "127.0.0.1:"+itoa(port), &tls.Config{ServerName: "a.example.com", RootCAs: ca.roots, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	in := bufio.NewReader(c)
	ask := func(when string) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: a.example.com\r\n\r\n")
		res, err := http.ReadResponse(in, nil)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode != 200 || res.Close {
			t.Fatalf("%s: %d, closing %t", when, res.StatusCode, res.Close)
		}
	}
	ask("before")
	next := ca.forHosts("a.example.com")
	snap.Generation, snap.Certificates = 2, []*ingressv1.HostCertificate{next}
	apply(t, r, snap)
	ask("after the renewal")
	if got, err := ca.served(port, "a.example.com"); err != nil || got != serial(t, next) {
		t.Errorf("a new visitor got %s (%v), want %s", got, err, serial(t, next))
	}
}

// What is wrong with one certificate is the error of its hosts alone, and says
// nothing of the key.
func TestBrokenPushedCertificates(t *testing.T) {
	ca, ep, log := newTestCA(t), webApp(t), &syncBuffer{}
	r, _, port := startNode(t, t.TempDir(), log, nil)
	good, swapped, other := ca.forHosts("good.example.com"), ca.forHosts("swapped.example.com"), ca.forHosts("elsewhere.example.com")
	swapped.PrivateKeyPem = other.PrivateKeyPem
	other.Hosts = []string{"names.example.com"}
	cut := ca.forHosts("cut.example.com")
	cut.CertificatePem = cut.CertificatePem[:len(cut.CertificatePem)/2]
	noKey := ca.forHosts("nokey.example.com")
	noKey.PrivateKeyPem = "-----BEGIN PRIVATE KEY-----\n" + keyText(noKey) + "\n"
	junk := ca.forHosts("junk.example.com")
	junk.CertificatePem = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: bytes.Repeat([]byte{0x30, 0x84, 0xff}, 5000)}))
	old := ca.issue(time.Now().Add(-3*time.Hour), time.Now().Add(-time.Hour), "old.example.com")
	certs := []*ingressv1.HostCertificate{swapped, other, cut, noKey, junk, old, good, {}, {Hosts: []string{"empty.example.com"}}}
	s := &ingressv1.RouteSnapshot{Generation: 1, ChallengeUpstream: "127.0.0.1:1", Certificates: certs}
	for _, h := range []string{"good", "swapped", "names", "cut", "nokey", "junk", "old", "empty"} {
		s.HttpRoutes = append(s.HttpRoutes, provided(h, ep, h+".example.com"))
	}
	st := apply(t, r, s)
	if got, err := ca.served(port, "good.example.com"); err != nil || got != serial(t, good) || st["good"].State != ingressv1.RouteState_ROUTE_STATE_READY {
		t.Errorf("the good one: %s %v %v", got, err, st["good"])
	}
	for h, want := range map[string]string{"swapped": "private key", "names": "other names", "cut": "PEM", "nokey": "private key", "junk": "cannot be read", "empty": "PEM"} {
		x := st[h]
		if x.State != ingressv1.RouteState_ROUTE_STATE_ERROR || x.CertificateReady || !strings.Contains(x.Message, want) || !strings.Contains(x.Message, "renew or upload") {
			t.Errorf("%s: %v", h, x)
		}
	}
	if x := st["old"]; x.CertificateReady || !strings.Contains(x.Message, "expired") {
		t.Errorf("an expired one: %v", x)
	}
	said := log.String() + fmt.Sprint(st)
	for _, hc := range certs[:7] {
		if strings.Contains(said, keyText(hc)) {
			t.Error("a key is in the log or the status")
		}
	}
	// A second one that works takes the place of the broken one.
	s.Generation, s.Certificates = 2, append(s.Certificates, ca.forHosts("swapped.example.com"))
	if st := apply(t, r, s); !st["swapped"].CertificateReady {
		t.Errorf("%v", st["swapped"])
	}
}

// Challenges for the table's hosts go to the router that asks for the
// certificates, before anything else on the HTTP port, and nothing else does.
func TestChallengePassOn(t *testing.T) {
	type seen struct{ method, host, path, cookie string }
	const anyStatus = 0
	got := make(chan seen, 16)
	asks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{r.Method, r.Host, r.URL.RequestURI(), r.Header.Get("Cookie") + r.Header.Get("Authorization")}
		switch strings.TrimPrefix(r.URL.Path, challengePath) {
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		case "long":
			_, _ = w.Write(make([]byte, 5000))
		case "moved":
			http.Redirect(w, r, "http://b.example.com/elsewhere", http.StatusFound)
		case "unknown":
			http.NotFound(w, r)
		default:
			_, _ = io.WriteString(w, "token.thumbprint")
		}
	}))
	defer asks.Close()
	upstream := strings.TrimPrefix(asks.URL, "http://")
	r, port, _ := startNode(t, t.TempDir(), io.Discard, map[string]any{"challengeTimeoutMillis": 700, "challengeMaxBytes": 4096, "plainHttpSuffixes": []string{".both.example.com"}})
	ep := webApp(t)
	gated := provided("gated", ep, "gated.both.example.com") // on the HTTP port too, with its rules
	gated.RulesJson = `[{"id":"all","then":{"type":"block","status":403}}]`
	plain := &ingressv1.HttpRoute{Id: "plain", Hosts: []string{"plain.example.com"}, Tls: plainHTTP, Endpoints: []*ingressv1.Endpoint{ep}}
	st := apply(t, r, &ingressv1.RouteSnapshot{Generation: 1, ChallengeUpstream: upstream, HttpRoutes: []*ingressv1.HttpRoute{provided("a", ep, "a.example.com"), gated, plain}})
	if len(st) != 3 || st["gated"].State == ingressv1.RouteState_ROUTE_STATE_ERROR {
		t.Fatalf("status %v", st)
	}
	c := localClient(nil)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, x := range []struct {
		name, method, host, path string
		header                   map[string]string
		status                   int
		passed                   bool
		body                     string
	}{
		{"a challenge", "GET", "a.example.com", challengePath + "tok-EN_1", nil, 200, true, "token.thumbprint"},
		{"before the rules", "GET", "gated.both.example.com", challengePath + "tok", nil, 200, true, "token.thumbprint"},
		{"the rules are there", "GET", "gated.both.example.com", "/", nil, 403, false, ""},
		{"an unknown token", "GET", "a.example.com", challengePath + "unknown", nil, 404, true, ""},
		{"the CA is sent on", "GET", "a.example.com", challengePath + "moved", nil, 302, true, ""},
		{"no secrets go along", "GET", "a.example.com", challengePath + "tok", map[string]string{"Cookie": "session=1", "Authorization": "Bearer x"}, 200, true, "token.thumbprint"},
		{"no query goes along", "GET", "a.example.com", challengePath + "tok?next=1", nil, 200, true, "token.thumbprint"},
		{"too slow", "GET", "a.example.com", challengePath + "slow", nil, 502, true, "could not be passed on"},
		{"too long", "GET", "a.example.com", challengePath + "long", nil, 502, true, "could not be passed on"},
		{"a host of nobody", "GET", "stranger.example.com", challengePath + "tok", nil, 404, false, ""},
		{"the upstream itself as host", "GET", upstream, challengePath + "tok", nil, 404, false, ""},
		{"a host without TLS", "GET", "plain.example.com", challengePath + "tok", nil, 200, false, "app "},
		{"another method", "POST", "a.example.com", challengePath + "tok", nil, 308, false, ""},
		{"another path", "GET", "a.example.com", "/.well-known/other", nil, 308, false, ""},
		{"no token", "GET", "a.example.com", challengePath, nil, 404, false, ""},
		{"a way out of the directory", "GET", "a.example.com", challengePath + "..%2f..%2fadmin", nil, anyStatus, false, ""},
		{"a deeper path", "GET", "a.example.com", challengePath + "x/y", nil, 404, false, ""},
		{"round and round", "GET", "a.example.com", challengePath + "tok", map[string]string{challengeMark: "1"}, 508, false, ""},
	} {
		req, err := http.NewRequest(x.method, "http://127.0.0.1:"+itoa(port)+x.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = x.host
		for k, v := range x.header {
			req.Header.Set(k, v)
		}
		start := time.Now()
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if x.status != anyStatus && res.StatusCode != x.status || !strings.Contains(string(b), x.body) {
			t.Errorf("%s: %d %q, want %d %q", x.name, res.StatusCode, b, x.status, x.body)
		}
		if took := time.Since(start); took > 4*time.Second {
			t.Errorf("%s: took %v", x.name, took)
		}
		select {
		case s := <-got:
			if want := (seen{"GET", x.host, strings.TrimSuffix(x.path, "?next=1"), ""}); !x.passed || s != want {
				t.Errorf("%s: the other router was asked %+v, want %+v (passed on: %t)", x.name, s, want, x.passed)
			}
		default:
			if x.passed {
				t.Errorf("%s: not passed on", x.name)
			}
		}
	}
	// Nobody there: said once in the log, and to the CA as a 502.
	asks.CloseClientConnections()
	_ = asks.Listener.Close()
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+itoa(port)+challengePath+"tok", nil)
	req.Host = "a.example.com"
	if res, err := c.Do(req); err != nil || res.StatusCode != 502 {
		t.Errorf("with the other router away: %v %v", res, err)
	} else {
		_ = res.Body.Close()
	}
}

// A table of 200 hosts with a certificate each is there at once and small.
func TestTwoHundredCertificates(t *testing.T) {
	const n = 200
	ca, ep := newTestCA(t), webApp(t)
	r, _, port := startNode(t, t.TempDir(), io.Discard, map[string]any{"logLevel": "ERROR"})
	s := &ingressv1.RouteSnapshot{Generation: 1, ChallengeUpstream: "127.0.0.1:1"}
	for i := range n {
		h := fmt.Sprintf("h%d.example.com", i)
		s.HttpRoutes = append(s.HttpRoutes, provided(h, ep, h))
		s.Certificates = append(s.Certificates, ca.forHosts(h))
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before, start := heap(), time.Now()
	st := apply(t, r, s)
	first := time.Since(start)
	grown := int64(heap()) - int64(before) //nolint:gosec // far below 2^63
	for id, x := range st {
		if !x.CertificateReady {
			t.Fatalf("%s: %v", id, x)
		}
	}
	s.Generation, s.Certificates[n-1] = 2, ca.issue(time.Now().Add(-time.Minute), time.Now().Add(20*time.Hour), "h199.example.com")
	start = time.Now()
	apply(t, r, s)
	renewal := time.Since(start)
	if got, err := ca.served(port, "h199.example.com"); err != nil || got != serial(t, s.Certificates[n-1]) {
		t.Errorf("the renewed one: %s %v", got, err)
	}
	start = time.Now()
	newCertStore(s)
	t.Logf("%d hosts: first table %v, a renewal %v, of that the certificates %v; heap grew by %.1f MiB", n, first, renewal, time.Since(start), float64(grown)/(1<<20))
	if first > 10*time.Second || renewal > 5*time.Second || grown > 64<<20 {
		t.Error("too slow or too big")
	}
}

// A saved table that cannot be read is left behind, without a word of it in the log.
func TestDamagedTableIsLeftBehind(t *testing.T) {
	dir, log := t.TempDir(), &syncBuffer{}
	for _, f := range []string{"routes.json", "routes.json.tmp"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(`{"certificates":[{"privateKeyPem":SECRETKEY`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, _, _ := startNode(t, dir, log, nil)
	if len(r.snapshot.HttpRoutes) != 0 || len(holds(t, dir, "SECRETKEY")) != 0 {
		t.Error("the damaged table, or a half-written one, is still there")
	}
	if s := log.String(); strings.Contains(s, "SECRETKEY") || !strings.Contains(s, "damaged") {
		t.Errorf("log:\n%s", s)
	}
	// One of a newer version is read as far as it is known.
	r.close()
	if err := os.WriteFile(filepath.Join(dir, "routes.json"), []byte(`{"generation":"9","somethingNew":{"a":1},"httpRoutes":[{"id":"a","hosts":["a.localhost"],"tls":{"mode":"TLS_MODE_OFF"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _, _ = startNode(t, dir, log, nil)
	if r.snapshot.Generation != 9 || len(r.snapshot.HttpRoutes) != 1 {
		t.Errorf("read %v", r.snapshot)
	}
}

func TestCertificateRendering(t *testing.T) {
	c := &Config{HTTPPort: 80, HTTPSPort: 443, PublicIssuer: "acme", ACMECA: "https://acme.example/dir", InternalSuffixes: []string{".localhost"}, LogLevel: "INFO"}
	auto := func(noALPN bool) *ingressv1.TlsPolicy {
		return &ingressv1.TlsPolicy{Mode: ingressv1.TlsMode_TLS_MODE_AUTO, NoTlsAlpn: noALPN}
	}
	snap := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "one", Hosts: []string{"one.example.com"}, Tls: auto(false)},
		{Id: "many", Hosts: []string{"many.example.com"}, Tls: auto(true)},
		{Id: "local", Hosts: []string{"x.localhost"}, Tls: auto(true)},
		{Id: "dns", Hosts: []string{"dns.example.test"}, Tls: dns01()},
	}, L4Routes: []*ingressv1.L4Route{{Id: "kv", Protocol: "tcp", ServerName: "kv.example.com", TlsTerminate: true}}}
	render := func() string {
		out, err := c.caddyJSON(snap, "/data/caddy")
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	s := render()
	for _, want := range []string{
		`"challenges":{"tls-alpn":{"disabled":true}},"module":"acme"`, `"subjects":["many.example.com","kv.example.com"]`, `"subjects":["one.example.com"]`,
		`"issuers":[{"module":"internal"}],"subjects":["x.localhost"]`, `"http":{"disabled":true},"tls-alpn":{"disabled":true}`} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s:\n%s", want, s)
		}
	}
	if strings.Count(s, `"challenges":{"tls-alpn"`) != 1 || strings.Contains(s, "kild_challenge") || strings.Contains(s, "kild_never") {
		t.Errorf("on the router that asks for the certificates:\n%s", s)
	}
	snap.ChallengeUpstream = "10.89.255.1:80"
	s = render()
	for _, want := range []string{`"disable_certificates":true`, `"disable_redirects":true`, `"handler":"kild_challenge"`, `"policies":[{"get_certificate":[{"via":"kild"}],"issuers":[{"module":"kild_none"}]}]`, `"module":"kild_never"`} {
		if !strings.Contains(s, want) {
			t.Errorf("config lacks %s:\n%s", want, s)
		}
	}
	for _, not := range []string{`"acme"`, "acme.example", `"internal"`, `"pki"`, "dns/fake"} {
		if strings.Contains(s, not) {
			t.Errorf("a router that asks for nothing has %s:\n%s", not, s)
		}
	}
}

// Routes with DNS-01 through a provider are served, wildcards too.
func TestDNS01IsAccepted(t *testing.T) {
	r, _, _ := startNode(t, t.TempDir(), io.Discard, nil)
	d := r.validate(&ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "w", Hosts: []string{"*.app.example.test"}, Tls: dns01("*.app.example.test")},
		{Id: "p", Hosts: []string{"proxied.example.test"}, Tls: dns01()},
	}})
	if len(d.Errors) != 0 {
		t.Errorf("refused: %v", d.Errors)
	}
	d = r.validate(&ingressv1.RouteSnapshot{ChallengeUpstream: "nonsense", HttpRoutes: []*ingressv1.HttpRoute{{Id: "w", Hosts: []string{"*.app.example.test"}}}})
	if len(d.Errors) != 1 || d.Errors[0].Path != "/challengeUpstream" {
		t.Errorf("a challenge upstream without a port: %v", d.Errors)
	}
}

func TestExportCertificates(t *testing.T) {
	raw, _, _ := testConfig(t, nil)
	r := startRouter(t, raw)
	ca, ep := newTestCA(t), webApp(t)
	up := ca.forHosts("up.example.com", "www.up.example.com")
	uploaded := provided("up", ep, "up.example.com", "www.up.example.com")
	uploaded.Tls.CertificatePem, uploaded.Tls.PrivateKeyPem = up.CertificatePem, up.PrivateKeyPem
	apply(t, r, &ingressv1.RouteSnapshot{Generation: 1, HttpRoutes: []*ingressv1.HttpRoute{
		{Id: "local", Hosts: []string{"x.localhost"}, Endpoints: []*ingressv1.Endpoint{ep}}, uploaded}})
	waitReady(t, r, "local", 30*time.Second)
	export := func(hosts ...string) []*ingressv1.HostCertificate {
		t.Helper()
		res, err := r.ExportCertificates(context.Background(), connect.NewRequest(&ingressv1.ExportCertificatesRequest{Hosts: hosts}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Certificates
	}
	got := export("X.localhost", "x.localhost", "up.example.com", "www.up.example.com", "stranger.example.com")
	if len(got) != 2 || got[0].Hosts[0] != "x.localhost" || got[1].CertificatePem != up.CertificatePem || got[1].PrivateKeyPem != up.PrivateKeyPem {
		t.Fatalf("exported %d certificates", len(got))
	}
	if c, why := readCert(got[0]); c == nil || got[0].NotAfterMs != c.Leaf.NotAfter.UnixMilli() {
		t.Errorf("the local CA's: %s", why)
	}
	// What the server's router exports is what a node's serves.
	st := newCertStore(&ingressv1.RouteSnapshot{ChallengeUpstream: "10.0.0.1:80", Certificates: got, HttpRoutes: []*ingressv1.HttpRoute{{Id: "local", Hosts: []string{"x.localhost"}}}})
	if ready, _, msg := st.state("x.localhost", time.Now()); !ready {
		t.Error(msg)
	}

	// Caddy's storage keeps the directories of every CA it ever asked.
	dir := t.TempDir()
	put := func(issuer, name string, hc *ingressv1.HostCertificate, key string) {
		t.Helper()
		d := filepath.Join(dir, "certificates", issuer, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		for ext, text := range map[string]string{".crt": hc.CertificatePem, ".key": key} {
			if err := os.WriteFile(filepath.Join(d, name+ext), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Now()
	older, newer := ca.issue(now.Add(-3*time.Hour), now.Add(9*time.Hour), "a.example.com"), ca.issue(now.Add(-time.Hour), now.Add(2*time.Hour), "a.example.com")
	half, expired := ca.issue(now.Add(-time.Minute), now.Add(time.Hour), "a.example.com"), ca.issue(now.Add(-2*time.Hour), now.Add(-time.Hour), "gone.example.com")
	wild := ca.forHosts("*.apps.example.com")
	put("ca-one", "a.example.com", older, older.PrivateKeyPem)
	put("ca-two", "a.example.com", newer, newer.PrivateKeyPem)
	put("ca-three", "a.example.com", half, newer.PrivateKeyPem) // read between the two files of a renewal
	put("ca-one", "gone.example.com", expired, expired.PrivateKeyPem)
	put("ca-one", "wildcard_.apps.example.com", wild, wild.PrivateKeyPem)
	for host, want := range map[string]*ingressv1.HostCertificate{"a.example.com": newer, "gone.example.com": nil, "one.apps.example.com": wild, "*.apps.example.com": wild, "deep.one.apps.example.com": nil} {
		if got := storedCert(dir, host, now); got.GetCertificatePem() != want.GetCertificatePem() || got.GetPrivateKeyPem() != want.GetPrivateKeyPem() {
			t.Errorf("%s: another certificate than the newest valid one", host)
		}
	}
}
