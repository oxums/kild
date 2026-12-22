package fnstream

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"google.golang.org/protobuf/proto"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

func serve(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: h, Protocols: &protocols, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return New(&functionv1.StreamEndpoint{Network: "tcp", Address: ln.Addr().String(), Key: []byte("k")})
}

// The runner's own test signs the same text (tools/f-wasm/src/sign.rs).
func TestSignVector(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	got := Sign(key, "fn_1", "inv_1", "http", "5000", "1766000000000", "POST", "/a%20b?c=1", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	if want := "17fa00c6bef7143ab66009f5544d7f97672d80b58d31b55f96f63193b59d7798"; got != want {
		t.Errorf("Sign = %s, want %s", got, want)
	}
}

func TestDoSignsWhatItSends(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get
		want := Sign([]byte("k"), h("X-Kild-Fn-Id"), h("X-Kild-Fn-Invocation"), h("X-Kild-Fn-Trigger"), h("X-Kild-Fn-Timeout"), h("X-Kild-Fn-Time"), r.Method, r.RequestURI, h("Traceparent"))
		if h("X-Kild-Fn-Signature") != want || len(r.Header["X-Kild-Fn-Id"]) != 1 {
			w.Header().Set("X-Kild-Fn-Error", Unauthorized)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Trailer", "X-Kild-Fn-Result")
		_, _ = io.WriteString(w, r.Host+" "+r.RequestURI+" "+h("User-Agent")+" "+string(body))
		raw, _ := proto.Marshal(&functionv1.InvokeResponse{Status: 200, DurationMs: 7})
		w.Header().Set("X-Kild-Fn-Result", base64.StdEncoding.EncodeToString(raw))
	})
	r := &http.Request{Method: "POST", Host: "app.example.com", URL: &url.URL{Path: "/a/b c", RawPath: "/a%2Fb%20c", RawQuery: `q="x"&r=<é>`},
		Header: http.Header{"X-Kild-Fn-Id": {"forged"}, "Traceparent": {"00-1", "00-2"}}, Body: io.NopCloser(strings.NewReader("hi"))}
	r.URL.Path = "/a/b c"
	res, err := c.Do(context.Background(), r, Call{FunctionID: "fn_1", InvocationID: "inv_1", Trigger: "http", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if want := `app.example.com /a%2Fb%20c?q=%22x%22&r=%3C%C3%A9%3E  hi`; string(body) != want || Refused(res) != "" {
		t.Errorf("the runner saw %q (%s), want %q", body, Refused(res), want)
	}
	out, err := Outcome(res)
	if err != nil || out.DurationMs != 7 {
		t.Errorf("outcome %v, %v", out, err)
	}
	if r.Header.Get("X-Kild-Fn-Id") != "forged" || r.Header.Get("X-Kild-Fn-Signature") != "" {
		t.Error("Do changed the caller's request")
	}
}

func TestEachFunctionHasItsConnection(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.RemoteAddr) })
	from := func(id string) string {
		t.Helper()
		r, _ := http.NewRequest("GET", "http://example.com/", nil)
		res, err := c.Do(t.Context(), r, Call{FunctionID: id, InvocationID: "i", Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if a, b := from("fn_A/x"), from("fn_a/x"); a == b || a != from("fn_A/x") || b != from("fn_a/x") {
		t.Error("want one connection for each function")
	}
}

func TestTinyPiecesSlowDown(t *testing.T) {
	want := strings.Repeat("ab", 24)
	at := time.Now()
	got, err := io.ReadAll(&steady{ReadCloser: io.NopCloser(iotest.OneByteReader(strings.NewReader(want)))})
	if took := time.Since(at); err != nil || string(got) != want || took < 300*time.Millisecond {
		t.Errorf("%q, %v after %v; want it whole and 10 ms for each piece after the 16th", got, err, took)
	}
}

func TestOutcomeFromTheRunner(t *testing.T) {
	// What tools/f-wasm/src/result.rs encodes in its own test.
	res := &http.Response{Header: http.Header{"X-Kild-Fn-Result": {"CPYDIKwCMgJubzoKCICABBACGAUoAw=="}}}
	out, err := Outcome(res)
	want := &functionv1.InvokeResponse{Status: 502, DurationMs: 300, Error: "no",
		Usage: &functionv1.Usage{PeakMemoryBytes: 65536, OutboundRequests: 2, OutboundTxBytes: 5, LogLines: 3}}
	if err != nil || !proto.Equal(out, want) {
		t.Errorf("Outcome = %v, %v, want %v", out, err, want)
	}
	for _, bad := range []string{"", "%%%", "////"} {
		if _, err := Outcome(&http.Response{Header: http.Header{"X-Kild-Fn-Result": {bad}}}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// The runner's HTTP/2 library resets the stream of such a request, and Go's
// client sends it again and again.
func TestUnsendable(t *testing.T) {
	got := 0
	c := serve(t, func(http.ResponseWriter, *http.Request) { got++ })
	long := strings.Repeat("x", 70_000)
	for name, x := range map[string]struct {
		status int
		change func(*http.Request)
	}{
		"path":         {414, func(r *http.Request) { r.URL.Path = "/" + long }},
		"escaped":      {414, func(r *http.Request) { r.URL.Path = "/" + strings.Repeat("ü", 12_000) }},
		"query":        {414, func(r *http.Request) { r.URL.RawQuery = long }},
		"header name":  {431, func(r *http.Request) { r.Header[long] = []string{"1"} }},
		"headers":      {431, func(r *http.Request) { r.Header["Cookie"] = slices.Repeat([]string{long}, 12) }},
		"many headers": {431, func(r *http.Request) { r.Header["A"] = make([]string, 30_000) }},
		"host":         {400, func(r *http.Request) { r.Host = "a b" }},
		"host user":    {400, func(r *http.Request) { r.Host = "a@b" }},
		"host port":    {400, func(r *http.Request) { r.Host = "a:http" }},
		"host v6":      {400, func(r *http.Request) { r.Host = "[::1" }},
		"host colons":  {400, func(r *http.Request) { r.Host = "[1:2:3:4:5:6:7:8:9:a]" }},
		"host zone":    {400, func(r *http.Request) { r.Host = "[fe80::1%eth0]" }},
		"cookies":      {431, func(r *http.Request) { r.Header["Cookie"] = []string{strings.Repeat("a=b;", 30_000)} }},
		"connect":      {405, func(r *http.Request) { r.Method = "CONNECT" }},
	} {
		r, _ := http.NewRequest("GET", "http://example.com/", nil)
		x.change(r)
		_, err := c.Do(t.Context(), r, Call{FunctionID: "f", InvocationID: name, Timeout: time.Second})
		var e *UnsendableError
		if !errors.As(err, &e) || e.Status != x.status {
			t.Errorf("%s: %v, want %d", name, err, x.status)
		}
	}
	if got != 0 {
		t.Errorf("%d were sent", got)
	}
	for _, host := range []string{"example.com", "a_b.example.com:8080", "127.0.0.1:1", "[::1]:443", "[::1]", "[1:2:3:4:5:6:7:8]:80", "[1:2:3:4:5:6:7::]", "", "example.com:"} {
		r, _ := http.NewRequest("GET", "http://example.com/", nil)
		r.Host = host
		r.URL.RawQuery = long[:60_000]
		res, err := c.Do(t.Context(), r, Call{FunctionID: "f", InvocationID: host, Timeout: time.Second})
		if err != nil {
			t.Errorf("host %q: %v", host, err)
			continue
		}
		_ = res.Body.Close()
	}
}

func TestUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c := New(&functionv1.StreamEndpoint{Network: "tcp", Address: addr})
	r, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	if _, err := c.Do(context.Background(), r, Call{}); !errors.Is(err, ErrUnreachable) { //nolint:bodyclose // no answer
		t.Errorf("err = %v, want ErrUnreachable", err)
	}
}
