package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// fakeKildStream is Kild's http-mode stream in miniature: a WebSocket carrying an
// SSH server whose forwards reach target (any host), or are refused for
// dead.internal with the gateway's kind of reason. Token "tok" works;
// "revoked" gets the 410 problem; /plain answers like a proxy that does not
// pass WebSockets.
func fakeKildStream(t *testing.T, target string) (*httptest.Server, string) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/plain":
			_, _ = io.WriteString(w, "<html>blocked by policy</html>")
			return
		case r.Header.Get("Authorization") == "Bearer revoked":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, `{"title":"Device revoked","detail":"Ana revoked laptop at 10:00.","code":"peer_revoked","status":410}`)
			return
		case r.Header.Get("Authorization") != "Bearer tok":
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		nc := websocket.NetConn(r.Context(), ws, websocket.MessageBinary)
		cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) != "tok" {
				return nil, errors.New("no")
			}
			return nil, nil
		}}
		cfg.AddHostKey(signer)
		_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nch := range chans {
			var req struct {
				Host     string
				Port     uint32
				OrigHost string
				OrigPort uint32
			}
			_ = ssh.Unmarshal(nch.ExtraData(), &req)
			if req.Host == "dead.internal" {
				_ = nch.Reject(ssh.ConnectionFailed, "kild: nothing answers on dead.internal:80 inside the workload")
				continue
			}
			ch, creqs, err := nch.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(creqs)
			go func() {
				rc, err := net.Dial("tcp", target)
				if err != nil {
					_ = ch.Close()
					return
				}
				go func() { _, _ = io.Copy(rc, ch); closeWrite(rc) }()
				_, _ = io.Copy(ch, rc)
				_ = ch.Close()
				_ = rc.Close()
			}()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
}

// httpTarget answers every request with the Host it was asked for.
func httpTarget(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hi "+r.Host) }))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func httpSession(hostKey, token string) *connectSession {
	s := session()
	s.Token, s.Stream, s.Gateway.User, s.Gateway.HostKey = token, "/v1/connect/peers/cpr_1/stream", "web.lab.prj", hostKey
	s.KeepaliveSeconds, s.HandshakeSeconds = 5, 5
	return s
}

func testAPIClient(t *testing.T, srv *httptest.Server) *apiClient {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	return &apiClient{base: u, hc: srv.Client(), timeout: 5 * time.Second}
}

// The client end to end against an in-process server: the WebSocket, SSH
// over it, the local proxy's three protocols and its PAC file, a refused
// target as a 502 with the reason, and outside names dialled directly.
func TestHTTPModeProxy(t *testing.T) {
	target := httpTarget(t)
	srv, hk := fakeKildStream(t, target)
	r, _ := testRun(t, httpSession(hk, "tok"))
	r.dial, r.via = wsDialer(testAPIClient(t, srv)), "kild"
	go func() { _ = r.keep() }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var direct atomic.Value
	lp := &localProxy{run: r, inside: insideHost([]connectForward{{Host: "web.internal", Port: 80}}),
		direct: func(_ context.Context, _, addr string) (net.Conn, error) {
			direct.Store(addr)
			return net.Dial("tcp", target)
		}}
	go lp.serve(ln)
	proxy := ln.Addr().String()

	// Plain HTTP proxying, as curl does with http_proxy.
	pu, _ := url.Parse("http://" + proxy)
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}
	for _, host := range []string{"web.internal", "web"} { // the bare service name too
		res, err := hc.Get("http://" + host + "/x")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(b) != "hi "+host {
			t.Fatalf("%s: %q", host, b)
		}
	}
	if direct.Load() != nil {
		t.Fatalf(".internal went direct: %v", direct.Load())
	}

	// CONNECT, as browsers and HTTPS_PROXY do.
	c, _ := net.Dial("tcp", proxy)
	_, _ = io.WriteString(c, "CONNECT web.internal:443 HTTP/1.1\r\nHost: web.internal:443\r\n\r\nGET / HTTP/1.1\r\nHost: web.internal\r\nConnection: close\r\n\r\n")
	if b := readAll(t, c); !strings.HasPrefix(b, "HTTP/1.1 200 Connection established") || !strings.HasSuffix(b, "hi web.internal") {
		t.Fatalf("CONNECT: %q", b)
	}

	// SOCKS5 with a domain name (socks5h), as ALL_PROXY does.
	c, _ = net.Dial("tcp", proxy)
	host := "web.internal"
	msg := append([]byte{5, 1, 0, 5, 1, 0, 3, byte(len(host))}, host...)
	msg = binary.BigEndian.AppendUint16(msg, 80)
	_, _ = c.Write(append(msg, "GET / HTTP/1.1\r\nHost: web.internal\r\nConnection: close\r\n\r\n"...))
	if b := readAll(t, c); !strings.HasPrefix(b, "\x05\x00\x05\x00") || !strings.HasSuffix(b, "hi web.internal") {
		t.Fatalf("SOCKS5: %q", b)
	}

	// A target that does not answer: the gateway's reason, at once.
	c, _ = net.Dial("tcp", proxy)
	_, _ = io.WriteString(c, "CONNECT dead.internal:80 HTTP/1.1\r\nHost: dead.internal:80\r\n\r\n")
	if b := readAll(t, c); !strings.HasPrefix(b, "HTTP/1.1 502") || !strings.Contains(b, "nothing answers on dead.internal:80") {
		t.Fatalf("dead target: %q", b)
	}

	// Outside the environment: dialled from this computer.
	c, _ = net.Dial("tcp", proxy)
	_, _ = io.WriteString(c, "CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	_ = c.Close()
	if !strings.Contains(line, "200") || direct.Load() != "example.test:443" {
		t.Fatalf("outside: %q %v", line, direct.Load())
	}

	// The PAC file.
	res, err := http.Get("http://" + proxy + "/proxy.pac")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if !strings.Contains(string(b), `dnsDomainIs(host, ".internal")`) || !strings.Contains(string(b), "SOCKS5 "+proxy) {
		t.Fatalf("pac: %s", b)
	}
	if r.rx.Load() == 0 || r.tx.Load() == 0 {
		t.Fatalf("traffic not counted: %d %d", r.rx.Load(), r.tx.Load())
	}
}

func readAll(t *testing.T, c net.Conn) string {
	t.Helper()
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	b, _ := io.ReadAll(c)
	return string(b)
}

// Refusals that reconnecting cannot fix end the run with Kild's reason;
// a proxy that will not switch to a WebSocket says so and suggests ports mode.
func TestHTTPModeRefusals(t *testing.T) {
	srv, hk := fakeKildStream(t, "127.0.0.1:1")
	c := testAPIClient(t, srv)
	r, _ := testRun(t, httpSession(hk, "revoked"))
	r.dial = wsDialer(c)
	var ce *cliError
	if err := r.keep(); !errors.As(err, &ce) || ce.Code != "peer_revoked" || !strings.Contains(ce.Why, "Ana revoked") {
		t.Fatalf("revoked: %v", err)
	}
	s := httpSession(hk, "tok")
	s.Stream = "/plain"
	if _, err := wsDialer(c)(context.Background(), s); !errors.As(err, &ce) || ce.Code != "upgrade_refused" || !strings.Contains(ce.Cmd, "--mode ports") || !connectFatal(ce.Code) {
		t.Fatalf("plain answer: %v", err)
	}
	s.Stream, s.Token = "/x", "expired"
	if _, err := wsDialer(c)(context.Background(), s); !errors.As(err, &ce) || ce.Code != "auth_refused" {
		t.Fatalf("expired token: %v", err)
	}

	// A token gone because the device was revoked: the heartbeat says so, and
	// the run ends instead of starting a new session.
	r2, _ := testRun(t, httpSession(hk, "expired"))
	r2.dial = wsDialer(c)
	var renewed atomic.Bool
	r2.start = func(context.Context) (*connectSession, error) {
		renewed.Store(true)
		return httpSession(hk, "tok"), nil
	}
	r2.beat = func(context.Context, string, int64, int64) error {
		return &cliError{What: "Device revoked", Why: "Ana revoked laptop.", Code: "peer_revoked"}
	}
	if err := r2.keep(); !errors.As(err, &ce) || ce.Code != "peer_revoked" || renewed.Load() {
		t.Fatalf("revoked, then 401: %v (renewed %v)", err, renewed.Load())
	}
}
