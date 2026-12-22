package caddy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// A TCP route with tls_terminate shares the HTTPS port with web routes: its
// server name reaches the endpoint in plain text behind a PROXY header, web
// hosts keep HTTP/2, and an open connection outlives a route change (D317).
func TestTLSTerminatedTCPSharesTheHTTPSPort(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "web") }))
	defer web.Close()
	head := make(chan string, 4)
	echo := upstream(t, func(c net.Conn) {
		b := make([]byte, 28)
		_, _ = io.ReadFull(c, b)
		head <- string(b[:12])
		_, _ = io.Copy(c, c)
		_ = c.Close()
	})
	cfg, _, port := testConfig(t, nil)
	r := startRouter(t, cfg)
	on := ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE
	kv := &ingressv1.L4Route{Id: "kv", Protocol: "tcp", ServerName: "kv.localhost", TlsTerminate: true, ProxyProtocol: true,
		Endpoints: []*ingressv1.Endpoint{{Address: echo.Addr().String(), State: on}}}
	apply := func(gen uint64, l4 []*ingressv1.L4Route, hosts ...string) {
		t.Helper()
		s := &ingressv1.RouteSnapshot{Generation: gen, L4Routes: l4}
		for _, h := range hosts {
			s.HttpRoutes = append(s.HttpRoutes, &ingressv1.HttpRoute{Id: h, Hosts: []string{h},
				Endpoints: []*ingressv1.Endpoint{{Address: strings.TrimPrefix(web.URL, "http://"), State: on}}})
		}
		if _, err := r.ApplyRoutes(context.Background(), connect.NewRequest(&ingressv1.ApplyRoutesRequest{Snapshot: s})); err != nil {
			t.Fatal(err)
		}
	}
	apply(1, []*ingressv1.L4Route{kv}) // alone: TLS works with no web host at all
	if st := waitReady(t, r, "kv", 30*time.Second); !st.CertificateReady || st.PublicUrls[0] != "tls://kv.localhost:"+itoa(port) {
		t.Fatalf("status %v", st)
	}
	pem, err := os.ReadFile(filepath.Join(r.storage(), "pki", "authorities", "local", "root.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)
	c, err := tls.Dial("tcp", "127.0.0.1:"+itoa(port), &tls.Config{ServerName: "kv.localhost", RootCAs: roots, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	in := bufio.NewReader(c)
	say := func(s string) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = io.WriteString(c, s+"\n")
		if got, err := in.ReadString('\n'); err != nil || got != s+"\n" {
			t.Fatalf("echoed %q, %v", got, err)
		}
	}
	say("PING")
	if h := <-head; h != "\r\n\r\n\x00\r\nQUIT\n" {
		t.Errorf("the endpoint got %q before the client's bytes, want a PROXY v2 header", h)
	}
	apply(2, []*ingressv1.L4Route{kv}, "web.localhost")
	waitReady(t, r, "web.localhost", 30*time.Second)
	say("still open after a reload")
	cl := localClient(roots)
	cl.Transport.(*http.Transport).ForceAttemptHTTP2 = true
	res, err := cl.Get("https://web.localhost:" + itoa(port) + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(b) != "web" || res.ProtoMajor != 2 {
		t.Errorf("the web host answered %q over %s, want HTTP/2", b, res.Proto)
	}
	apply(3, nil, "web.localhost") // the route is gone: its connections close
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := in.ReadByte(); err == nil {
		t.Error("the connection survived its route")
	}
	clash := &ingressv1.RouteSnapshot{HttpRoutes: []*ingressv1.HttpRoute{{Id: "a", Hosts: []string{"kv.localhost"}}}, L4Routes: []*ingressv1.L4Route{kv}}
	if d := r.validate(clash); len(d.Errors) != 1 || !strings.Contains(d.Errors[0].Message, "already used") {
		t.Errorf("a server name that is also a web host: %v", d.Errors)
	}
}

// Caddy opens the next listener before it closes the last at every reload: a
// connection that was still in its handshake goes on with the next one.
func TestReloadKeepsHandshakes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wrap := func() *sniListener { return sniWrapper{HandshakeMillis: 1000}.WrapListener(ln).(*sniListener) }
	old := wrap()
	next := wrap()
	defer func() { _ = next.Close() }()
	_ = old.Close()
	ours, theirs := net.Pipe()
	defer func() { _ = theirs.Close() }()
	go old.send(accepted{c: ours})
	got := make(chan net.Conn, 1)
	go func() {
		for {
			c, err := next.Accept()
			if err == nil { // the errors are the shared listener's, which old closed
				got <- c
				return
			}
		}
	}()
	select {
	case c := <-got:
		if c != ours {
			t.Error("another connection")
		}
	case <-time.After(5 * time.Second):
		t.Error("the connection was dropped")
	}
}
