package checks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

var local = Options{AllowLocal: true, Timeout: 2 * time.Second}

func listen(t *testing.T, serve func(net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); serve(c) }()
		}
	}()
	a := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

// Edge case 1: a port that accepts and says nothing is up without an
// expect, and down with one; send and expect work together.
func TestTCPExpect(t *testing.T) {
	host, silent := listen(t, func(c net.Conn) { time.Sleep(3 * time.Second) })
	r := Run(context.Background(), Spec{Type: TCP, Host: host, Port: silent}, local)
	if !r.Up {
		t.Fatalf("silent port without expect: %+v", r)
	}
	r = Run(context.Background(), Spec{Type: TCP, Host: host, Port: silent, Expect: "+PONG", TimeoutMs: 300}, local)
	if r.Up || r.Reason != "expect" || !strings.Contains(r.Message, "nothing came back") {
		t.Fatalf("silent port with expect: %+v", r)
	}
	_, echo := listen(t, func(c net.Conn) {
		b := make([]byte, 64)
		n, _ := c.Read(b)
		if string(b[:n]) == "PING\r\n" {
			_, _ = c.Write([]byte("+PONG\r\n"))
		} else {
			_, _ = c.Write([]byte("-ERR\r\n"))
		}
	})
	r = Run(context.Background(), Spec{Type: TCP, Host: host, Port: echo, Send: `PING\r\n`, Expect: "+PONG"}, local)
	if !r.Up {
		t.Fatalf("ping pong: %+v", r)
	}
	r = Run(context.Background(), Spec{Type: TCP, Host: host, Port: echo, Send: "HELLO", Expect: "+PONG", TimeoutMs: 500}, local)
	if r.Up || r.Reason != "expect" || !strings.Contains(r.Message, "-ERR") {
		t.Fatalf("wrong reply: %+v", r)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	r = Run(context.Background(), Spec{Type: TCP, Host: host, Port: closed}, local)
	if r.Up || r.Reason != "refused" {
		t.Fatalf("closed port: %+v", r)
	}
}

// Edge case 4: every check type refuses a local destination at connect time.
func TestLocalRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer srv.Close()
	host, port := listen(t, func(net.Conn) {})
	off := Options{Timeout: time.Second}
	for name, s := range map[string]Spec{
		"http":     {Type: HTTP, URL: srv.URL},
		"tcp":      {Type: TCP, Host: host, Port: port},
		"cert":     {Type: Cert, Host: host, Port: port},
		"resolver": {Type: DNS, Host: "example.com", Record: "A", Resolver: "127.0.0.1:" + strconv.Itoa(port)},
		"metadata": {Type: TCP, Host: "169.254.169.254", Port: 80},
	} {
		r := Run(context.Background(), s, off)
		if r.Up || r.Reason != "local" || !strings.Contains(r.Message, "allow_local") {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if r := Run(context.Background(), Spec{Type: TCP, Host: host, Port: port}, local); !r.Up {
		t.Errorf("allowed: %+v", r)
	}
	guard := Dialer(time.Second, false, "allow_local").Control
	for addr, want := range map[string]bool{"168.63.129.16:80": true, "168.63.129.16:32526": true, "[fd00:ec2::254]:80": true, "[fe80::1%eth0]:80": true, "[fe80::1]:80": true,
		"168.63.129.16:53": false, "10.0.0.5:80": false, "[fd00::5]:80": false, "93.184.215.14:443": false} {
		if got := errors.Is(guard("tcp", addr, nil), ErrLocal); got != want {
			t.Errorf("%s refused: %v", addr, got)
		}
	}
}

func TestRetriesBeforeDown(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n == 1 || n < 0 {
			w.WriteHeader(502)
		}
	}))
	defer srv.Close()
	r := Run(context.Background(), Spec{URL: srv.URL, Retries: 2, RetryDelayMs: 10}, local)
	if !r.Up || r.Attempts != 2 {
		t.Fatalf("a blip must not be down: %+v", r)
	}
	n = -100
	r = Run(context.Background(), Spec{URL: srv.URL, Retries: 2, RetryDelayMs: 10}, local)
	if r.Up || r.Attempts != 3 || !strings.Contains(r.Message, "3 attempts") {
		t.Fatalf("down after every attempt: %+v", r)
	}
}

// fakeDNS answers example.test A 192.0.2.1 and TXT, NXDOMAIN for other
// names, and never answers slow.test.
func fakeDNS(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if m.Unpack(buf[:n]) != nil || len(m.Questions) == 0 {
				continue
			}
			q := m.Questions[0]
			name := strings.TrimSuffix(q.Name.String(), ".")
			if name == "slow.test" {
				continue
			}
			m.Response, m.Authoritative = true, true
			switch {
			case name == "example.test" && q.Type == dnsmessage.TypeA:
				m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 60},
					Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}}}
			case name == "example.test" && q.Type == dnsmessage.TypeTXT:
				m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 60},
					Body: &dnsmessage.TXTResource{TXT: []string{"v=spf1 include:mail.test -all"}}}}
			case name == "example.test":
			default:
				m.RCode = dnsmessage.RCodeNameError
			}
			out, _ := m.Pack()
			_, _ = pc.WriteTo(out, from)
		}
	}()
	return pc.LocalAddr().String()
}

// Edge case 2: NXDOMAIN, a timeout and a wrong value give three messages.
func TestDNSOutcomes(t *testing.T) {
	res := fakeDNS(t)
	o := Options{AllowLocal: true, DNSTimeout: 500 * time.Millisecond}
	cases := []struct {
		spec   Spec
		up     bool
		reason string
		words  string
	}{
		{Spec{Type: DNS, Host: "example.test", Record: "A", Resolver: res, Expect: "192.0.2.1"}, true, "", "192.0.2.1"},
		{Spec{Type: DNS, Host: "example.test", Record: "TXT", Resolver: res, Expect: "include:mail.test"}, true, "", "spf1"},
		{Spec{Type: DNS, Host: "missing.test", Record: "A", Resolver: res}, false, "nxdomain", "NXDOMAIN"},
		{Spec{Type: DNS, Host: "slow.test", Record: "A", Resolver: res}, false, "timeout", "No answer"},
		{Spec{Type: DNS, Host: "example.test", Record: "A", Resolver: res, Expect: "192.0.2.9"}, false, "mismatch", "expected 192.0.2.9"},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if err := Normalize(&c.spec); err != nil {
			t.Fatal(err)
		}
		r := Run(context.Background(), c.spec, o)
		if r.Up != c.up || r.Reason != c.reason || !strings.Contains(r.Message, c.words) {
			t.Errorf("%s %s: %+v", c.spec.Host, c.spec.Record, r)
		}
		if !c.up {
			if seen[r.Message] {
				t.Errorf("two outcomes share a message: %s", r.Message)
			}
			seen[r.Message] = true
		}
	}
}

type certs struct {
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	caPool *x509.CertPool
}

func newCA(t *testing.T) certs {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(1000 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return certs{ca, key, pool}
}

func (c certs) leaf(t *testing.T, name string, from, to time.Time, self bool) tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: from, NotAfter: to, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	parent, signer := c.ca, c.caKey
	if self {
		parent, signer = tpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func tlsServer(t *testing.T, cert tls.Certificate) int {
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// Edge case 3: expired, not yet valid, wrong name, self-signed, an unknown
// issuer, a port that is not TLS and one about to expire: each named.
func TestCertOutcomes(t *testing.T) {
	ca := newCA(t)
	other := newCA(t)
	now := time.Now()
	day := 24 * time.Hour
	o := Options{AllowLocal: true, Timeout: 2 * time.Second, Roots: ca.caPool}
	_, plain := listen(t, func(c net.Conn) { _, _ = c.Write([]byte("SSH-2.0-OpenSSH_9.6\r\n")); time.Sleep(time.Second) })
	cases := map[string]struct {
		port   int
		host   string
		within int
		reason string
	}{
		"valid":          {tlsServer(t, ca.leaf(t, "localhost", now.Add(-day), now.Add(90*day), false)), "localhost", 14, ""},
		"expiring":       {tlsServer(t, ca.leaf(t, "localhost", now.Add(-day), now.Add(5*day), false)), "localhost", 14, "expiring"},
		"expired":        {tlsServer(t, ca.leaf(t, "localhost", now.Add(-90*day), now.Add(-2*day), false)), "localhost", 14, "expired"},
		"not yet valid":  {tlsServer(t, ca.leaf(t, "localhost", now.Add(2*day), now.Add(90*day), false)), "localhost", 14, "not_yet_valid"},
		"wrong name":     {tlsServer(t, ca.leaf(t, "other.test", now.Add(-day), now.Add(90*day), false)), "localhost", 14, "wrong_name"},
		"self-signed":    {tlsServer(t, ca.leaf(t, "localhost", now.Add(-day), now.Add(90*day), true)), "localhost", 14, "self_signed"},
		"unknown issuer": {tlsServer(t, other.leaf(t, "localhost", now.Add(-day), now.Add(90*day), false)), "localhost", 14, "unknown_issuer"},
		"not tls":        {plain, "localhost", 14, "not_tls"},
	}
	msgs := map[string]string{}
	for name, c := range cases {
		r := Run(context.Background(), Spec{Type: Cert, Host: c.host, Port: c.port, ExpiresWithinDays: c.within}, o)
		if r.Up != (c.reason == "") || r.Reason != c.reason {
			t.Errorf("%s: %+v", name, r)
		}
		if prev, dup := msgs[r.Message]; dup {
			t.Errorf("%s and %s share a message", name, prev)
		}
		msgs[r.Message] = name
	}
}

func TestNormalize(t *testing.T) {
	for name, s := range map[string]Spec{
		"no port":   {Type: TCP, Host: "a.test"},
		"url host":  {Type: TCP, Host: "https://a.test", Port: 1},
		"bad type":  {Type: "icmp"},
		"bad rec":   {Type: DNS, Host: "a.test", Record: "SRV"},
		"bad res":   {Type: DNS, Host: "a.test", Resolver: "dns.google"},
		"bad http":  {URL: "ftp://x"},
		"bad codes": {URL: "https://x", ExpectStatus: "abc"},
	} {
		if err := Normalize(&s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	s := Spec{Type: Cert, Host: "a.test"}
	if err := Normalize(&s); err != nil || s.Port != 443 {
		t.Errorf("cert defaults: %v %+v", err, s)
	}
	if Unescape(`a\r\n\x41\q`) != "a\r\nA\\q" {
		t.Errorf("unescape: %q", Unescape(`a\r\n\x41\q`))
	}
}
