// Package fnstream calls functions through a runner's StreamEndpoint
// (kild.function.v1): HTTP/2 without TLS, signed per call, with how the call
// ended in a trailer. The core streams HTTP triggers with it and a runner can
// answer its own buffered Invoke with it, so there is one way in.
package fnstream

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Prefix is what every header of the protocol starts with; none of them comes
// from or reaches a function.
const Prefix = "X-Kild-Fn-"

const (
	headerResult = Prefix + "Result"
	headerError  = Prefix + "Error"
)

// The words of x-kild-fn-error: why the runner answered in the function's place.
const (
	Unauthorized = "unauthorized" // not signed with the current key: ask for the endpoint again
	NotFound     = "not_found"    // the runner lost the function: deploy it again
	Busy         = "busy"
	Timeout      = "timeout"
	Failed       = "failed"
)

// ErrUnreachable wraps an error to connect: nothing was sent.
var ErrUnreachable = errors.New("the runner is not listening")

// UnsendableError is a request the runner's HTTP/2 library does not take.
// Nothing was sent: it would answer by resetting the stream, Go's client would
// send the request again for over a minute, and enough resets end the
// connection that every other call uses.
type UnsendableError struct {
	Status int // the HTTP status that says so
	Why    string
}

func (e *UnsendableError) Error() string { return e.Why }

const (
	maxHeaderName = 1 << 10   // the library stops at 64 KiB; no real name comes near
	maxTarget     = 64_000    // path and query; the library stops at 65,534
	maxHeaders    = 768 << 10 // names and values; the runner stops at 1 MiB, counting 32 more for each
)

// A name, an IPv4 address or an IPv6 one in brackets, with or without a port.
var hostForm = regexp.MustCompile(`^(?:\[([0-9A-Fa-f:.]+)\]|[A-Za-z0-9._-]+)(?::[0-9]{0,5})?$`)

func hostOK(host string) bool {
	m := hostForm.FindStringSubmatch(host)
	if m == nil || len(host) > maxHeaderName {
		return false
	}
	_, err := netip.ParseAddr(m[1])
	return m[1] == "" || err == nil
}

func sendable(r *http.Request) error {
	if r.Method == http.MethodConnect {
		return &UnsendableError{http.StatusMethodNotAllowed, "CONNECT opens a tunnel, which a function cannot be: use another method"}
	}
	if n := len(r.URL.RequestURI()); n > maxTarget {
		return &UnsendableError{http.StatusRequestURITooLong, fmt.Sprintf("the address is %d bytes long and a function takes at most %d: send long data in the body", n, maxTarget)}
	}
	if !hostOK(r.Host) {
		return &UnsendableError{http.StatusBadRequest, "the Host header is not a host name or an address, with a port if needed: send the name the function is reached at"}
	}
	size := 0
	for k, vs := range r.Header {
		if len(k) > maxHeaderName {
			return &UnsendableError{http.StatusRequestHeaderFieldsTooLarge, fmt.Sprintf("a header's name is %d bytes long and a function takes at most %d: shorten it", len(k), maxHeaderName)}
		}
		for _, v := range vs {
			size += len(k) + len(v) + 32
			if k == "Cookie" { // sent as one header for each cookie
				size += strings.Count(v, ";") * (len(k) + 32)
			}
		}
	}
	if size > maxHeaders {
		return &UnsendableError{http.StatusRequestHeaderFieldsTooLarge, fmt.Sprintf("the headers take %d bytes and a function takes at most %d: send fewer cookies, or long data in the body", size, maxHeaders)}
	}
	return nil
}

// Call names one invocation.
type Call struct {
	FunctionID   string
	InvocationID string // unique: the runner refuses a second use
	Trigger      string // "http", "schedule" or "queue"
	Timeout      time.Duration
}

// Client sends calls to one endpoint, each function's over a connection of its
// own: a client or a function that makes HTTP/2 give up on a connection ends
// only calls of that function.
type Client struct {
	key []byte
	tr  *http.Transport
	now func() time.Time
}

// New is a client for ep.
func New(ep *functionv1.StreamEndpoint) *Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	dialer := net.Dialer{Timeout: 5 * time.Second}
	return &Client{key: ep.GetKey(), now: time.Now, tr: &http.Transport{
		Protocols:              &protocols,
		IdleConnTimeout:        90 * time.Second,
		DisableCompression:     true, // the function's encoding is its own business
		MaxResponseHeaderBytes: 1 << 20,
		// Per call, far below the connection's 1 GiB: clients that read slowly
		// hold back their own answers, not the others on the connection.
		HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 256 << 10},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, ep.GetNetwork(), ep.GetAddress())
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
			}
			return c, nil
		},
	}}
}

// Close closes the connections no call uses; running calls keep theirs.
func (c *Client) Close() { c.tr.CloseIdleConnections() }

// Do sends r as call: r's method, URL path and query, Host, headers and body
// are what the function sees. The answer streams; read its body to the end,
// then ask Outcome how the call went. The error is an *UnsendableError when
// the request can never be sent, and wraps ErrUnreachable when nobody listens.
func (c *Client) Do(ctx context.Context, r *http.Request, call Call) (*http.Response, error) {
	out := r.Clone(ctx)
	out.RequestURI, out.Close, out.TransferEncoding, out.Trailer = "", false, nil, nil
	if out.Host == "" {
		out.Host = "localhost"
	}
	if out.Body != nil && out.Body != http.NoBody {
		out.Body = &steady{ReadCloser: out.Body}
	}
	// The host only names the connection (Client): the function sees out.Host.
	out.URL = &url.URL{Scheme: "http", Host: "f" + hex.EncodeToString([]byte(call.FunctionID)), Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: safeQuery(r.URL.RawQuery), ForceQuery: r.URL.ForceQuery}
	if out.URL.Path == "" {
		out.URL.Path = "/"
	}
	for k := range out.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), Prefix) {
			delete(out.Header, k)
		}
	}
	if out.Header.Get("User-Agent") == "" {
		out.Header["User-Agent"] = []string{""} // or Go adds its own
	}
	if err := sendable(out); err != nil {
		return nil, err
	}
	millis := strconv.FormatInt(call.Timeout.Milliseconds(), 10)
	at := strconv.FormatInt(c.now().UnixMilli(), 10)
	out.Header.Set(Prefix+"Id", call.FunctionID)
	out.Header.Set(Prefix+"Invocation", call.InvocationID)
	out.Header.Set(Prefix+"Trigger", call.Trigger)
	out.Header.Set(Prefix+"Timeout", millis)
	out.Header.Set(Prefix+"Time", at)
	if tp := out.Header["Traceparent"]; len(tp) > 1 {
		out.Header["Traceparent"] = tp[:1]
	}
	out.Header.Set(Prefix+"Signature", Sign(c.key, call.FunctionID, call.InvocationID, call.Trigger, millis, at,
		out.Method, out.URL.RequestURI(), out.Header.Get("Traceparent")))
	return c.tr.RoundTrip(out)
}

// steady slows down a body that comes in tiny pieces. Each piece is a frame,
// which costs the runner far more memory than the piece has bytes, and its
// library gives up on the connection when too many of them wait.
type steady struct {
	io.ReadCloser
	tiny int
}

func (b *steady) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && n < 256 && err == nil {
		// What comes while it waits goes together.
		if b.tiny++; b.tiny > 1000 {
			time.Sleep(100 * time.Millisecond)
		} else if b.tiny > 16 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return n, err
}

// Sign is the signature over a call's parts (StreamEndpoint in function.proto).
func Sign(key []byte, id, invocation, trigger, timeout, at, method, uri, traceparent string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, strings.Join([]string{"v1", id, invocation, trigger, timeout, at, method, uri, traceparent}, "\n"))
	return hex.EncodeToString(mac.Sum(nil))
}

// Refused is the word the runner answered in the function's place ("" when
// the function itself answered).
func Refused(res *http.Response) string { return res.Header.Get(headerError) }

// Outcome is how the call went, without headers and body: call it once the
// body was read to its end.
func Outcome(res *http.Response) (*functionv1.InvokeResponse, error) {
	v := res.Trailer.Get(headerResult)
	if v == "" {
		v = res.Header.Get(headerResult)
	}
	if v == "" {
		return nil, errors.New("the runner stopped before the call ended")
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("the runner's result is not readable: %w", err)
	}
	out := &functionv1.InvokeResponse{}
	if err := proto.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("the runner's result is not readable: %w", err)
	}
	return out, nil
}

// safeQuery percent-encodes what a request line may not hold and Go passes on
// as the client sent it; the runner's HTTP library refuses such a request.
func safeQuery(q string) string {
	bad := func(c byte) bool { return c <= ' ' || c > '~' || strings.IndexByte(`"#<>`, c) >= 0 }
	n := 0
	for i := range len(q) {
		if bad(q[i]) {
			n++
		}
	}
	if n == 0 {
		return q
	}
	var b strings.Builder
	b.Grow(len(q) + 2*n)
	for i := range len(q) {
		if bad(q[i]) {
			fmt.Fprintf(&b, "%%%02X", q[i])
		} else {
			b.WriteByte(q[i])
		}
	}
	return b.String()
}
