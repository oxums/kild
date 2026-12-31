package netx

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// What one side writes the other reads, and what comes after the header stays unread.
func TestReadProxyHeader(t *testing.T) {
	addr := func(s string) *net.TCPAddr {
		a, err := net.ResolveTCPAddr("tcp", s)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	for _, c := range [][2]string{{"203.0.113.9:51234", "198.51.100.7:25565"}, {"[2001:db8::9]:51234", "[2001:db8::7]:25565"}, {"[2001:db8::9]:1", "198.51.100.7:65535"}} {
		r := bytes.NewReader(append(ProxyHeader(addr(c[0]), addr(c[1])), "hello"...))
		src, dst, err := ReadProxyHeader(r)
		if err != nil || src.String() != c[0] || dst.String() != c[1] {
			t.Errorf("%v: %v %v %v", c, src, dst, err)
		}
		if rest, _ := io.ReadAll(r); string(rest) != "hello" {
			t.Errorf("%v: %q is left", c, rest)
		}
	}
	if src, dst, err := ReadProxyHeader(bytes.NewReader(ProxyHeader(&net.UnixAddr{}, &net.UnixAddr{}))); err != nil || src.IsValid() || dst.IsValid() {
		t.Errorf("a check of the proxy's own: %v %v %v", src, dst, err)
	}
	v4 := string(make([]byte, 12))
	for what, in := range map[string]string{
		"nothing": "", "a request": "GET / HTTP/1.1\r\n\r\n", "version 1": "PROXY TCP4 203.0.113.9 10.0.0.1 1 2\r\n",
		"another version": ProxySignature + "\x11\x11\x00\x0c" + v4, "an unknown command": ProxySignature + "\x22\x11\x00\x0c" + v4,
		"UDP": ProxySignature + "\x21\x12\x00\x0c" + v4, "a unix address": ProxySignature + "\x21\x31\x00\x0c" + v4,
		"a short address": ProxySignature + "\x21\x11\x00\x02ab", "half of it": ProxySignature + "\x21\x11\x00\x0cabc",
	} {
		if src, _, err := ReadProxyHeader(strings.NewReader(in)); err == nil {
			t.Errorf("%s was taken for a header from %s", what, src)
		}
	}
}

// One port, two services: neither gets anything of the other's callers, and whoever says nothing is not waited for.
func TestSplitProxied(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const wait = 200 * time.Millisecond
	l := SplitProxied(ln, func() time.Duration { return wait }, func(c net.Conn) {
		defer func() { _ = c.Close() }()
		src, dst, err := ReadProxyHeader(c)
		if err != nil {
			return
		}
		_ = c.SetReadDeadline(time.Time{})
		_, _ = io.WriteString(c, src.String()+" to "+dst.String()+": ")
		_, _ = io.Copy(c, c)
	})
	srv := &httptest.Server{Listener: l, Config: &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	})}}
	srv.Start()
	defer srv.Close()
	big := strings.Repeat("0123456789", 100_000)
	res, err := http.Post(srv.URL, "text/plain", strings.NewReader(big)) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if string(got) != big {
		t.Fatalf("%d bytes of %d came back", len(got), len(big))
	}

	dial := func(say string) net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.WriteString(c, say); err != nil {
			t.Fatal(err)
		}
		return c
	}
	header := string(ProxyHeader(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 5}, &net.TCPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 25565}))
	// A request behind the header is only data for the other service.
	c := dial(header + "GET / HTTP/1.1\r\nHost: a\r\n\r\n")
	time.Sleep(2 * wait) // the time limit was for the header
	_, _ = io.WriteString(c, big)
	_ = c.(*net.TCPConn).CloseWrite()
	got, _ = io.ReadAll(c)
	if want := "203.0.113.9:5 to 198.51.100.7:25565: GET / HTTP/1.1\r\nHost: a\r\n\r\n" + big; string(got) != want {
		t.Errorf("%d bytes came back, want %d: %.80q", len(got), len(want), got)
	}
	// A header can say more behind the addresses. That is the header's too.
	long := []byte(header + strings.Repeat("\x04", 3000))
	long[14], long[15] = byte((len(long)-16)>>8), byte((len(long)-16)&0xff)
	c = dial(string(long) + "hello")
	_ = c.(*net.TCPConn).CloseWrite()
	if got, _ := io.ReadAll(c); string(got) != "203.0.113.9:5 to 198.51.100.7:25565: hello" {
		t.Errorf("behind a long header came %.80q", got)
	}
	for what, say := range map[string]string{"silence": "", "half a header": header[:20]} {
		c, began := dial(say), time.Now()
		if got, _ := io.ReadAll(c); len(got) != 0 {
			t.Errorf("%s was answered with %q", what, got)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("%s was waited for %s", what, took)
		}
	}
	slow, began := dial(""), time.Now()
	for i := 0; i < len(header) && time.Since(began) < 10*time.Second; i++ { // whoever says a byte now and then gets no more time
		if _, err := io.WriteString(slow, header[i:i+1]); err != nil {
			break
		}
		time.Sleep(wait / 5)
	}
	if got, _ := io.ReadAll(slow); len(got) != 0 {
		t.Errorf("a header a byte at a time was answered with %q after %s", got, time.Since(began))
	}

	_ = l.Close()
	if c, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("closed, and it accepts: %v %v", c, err)
	}
	if err := l.Close(); err == nil {
		t.Error("closing it twice says nothing, as no listener does")
	}
}
