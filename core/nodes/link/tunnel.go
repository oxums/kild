package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// The tunnel: the node dials, both sides say hello over HTTP/1.1, then the roles
// turn round and the server is the HTTP/2 client on that one connection, the
// shape of golang.org/x/build/revdial/v2 and github.com/aojea/h2rev2. The
// node's machine needs no open port and no address of its own.
const (
	upgrade       = "kild-tunnel"
	helloHeader   = "Kild-Tunnel-Hello"
	welcomeHeader = "Kild-Tunnel-Welcome"

	// One stalled stream may hold a quarter of the connection's window, never
	// all of it, so it cannot stop the others.
	connWindow   = 4<<20 - 1
	streamWindow = 1 << 20
)

// Refused is the server's reason for turning this machine away.
type Refused struct{ *nodev1.Refusal }

func (e *Refused) Error() string {
	if e.Fix == "" {
		return e.Message
	}
	return e.Message + ". " + e.Fix
}

// RefusalOf finds the refusal in the error of a Join, Renew or OpenTunnel.
func RefusalOf(err error) (*nodev1.Refusal, bool) {
	var r *Refused
	if errors.As(err, &r) {
		return r.Refusal, true
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		for _, d := range ce.Details() {
			if v, err := d.Value(); err == nil {
				if ref, ok := v.(*nodev1.Refusal); ok {
					return ref, true
				}
			}
		}
	}
	return nil, false
}

// WriteRefusal answers a tunnel request with r.
func WriteRefusal(w http.ResponseWriter, status int, r *nodev1.Refusal) {
	b, _ := protojson.Marshal(r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func encode(m proto.Message) string {
	b, _ := proto.Marshal(m)
	return base64.StdEncoding.EncodeToString(b)
}

func decode(s string, m proto.Message) error {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return err
	}
	return proto.Unmarshal(b, m)
}

// plain is a connection that is not visibly a *tls.Conn: net/http would look for
// a negotiated protocol on one and never start HTTP/2 with prior knowledge. It
// reads through the reader the HTTP/1.1 half used, which may hold bytes already.
type plain struct {
	net.Conn
	r *bufio.Reader
}

func (p *plain) Read(b []byte) (int, error) { return p.r.Read(b) }

// OpenTunnel is the node's half of the upgrade. The error is a *Refused when the
// server answered no.
func OpenTunnel(ctx context.Context, conn *tls.Conn, hello *nodev1.TunnelHello, timeout time.Duration) (net.Conn, *nodev1.TunnelWelcome, error) {
	c, h, err := upgraded(ctx, conn, "/tunnel", upgrade, http.Header{helloHeader: {encode(hello)}}, timeout)
	if err != nil {
		return nil, nil, err
	}
	welcome := &nodev1.TunnelWelcome{}
	if err := decode(h.Get(welcomeHeader), welcome); err != nil {
		return nil, nil, fmt.Errorf("%w: its welcome is unreadable: %w", ErrAnswer, err)
	}
	return c, welcome, nil
}

// ErrAnswer: the server did answer, so nothing in between ended the connection.
var ErrAnswer = errors.New("the server did not open the connection")

// upgraded turns a connection to the server into something else than HTTP.
func upgraded(ctx context.Context, conn *tls.Conn, path, to string, h http.Header, timeout time.Duration) (net.Conn, http.Header, error) {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ServerName+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header = h
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", to)
	if err := req.Write(conn); err != nil {
		return nil, nil, fmt.Errorf("open the connection to the server: %w", err)
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, nil, fmt.Errorf("open the connection to the server: %w", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if to == packetsUpgrade && res.StatusCode == http.StatusNotFound {
			return nil, nil, ErrNoPackets
		}
		ref := &nodev1.Refusal{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, ref); err != nil || ref.Code == "" {
			return nil, nil, fmt.Errorf("%w: it answered %s", ErrAnswer, res.Status)
		}
		return nil, nil, &Refused{ref}
	}
	_ = conn.SetDeadline(time.Time{})
	return &plain{Conn: conn, r: br}, res.Header, nil
}

// ReadHello reads a tunnel request on the server.
func ReadHello(r *http.Request) (*nodev1.TunnelHello, error) {
	if r.Method != http.MethodGet || r.Header.Get("Upgrade") != upgrade {
		return nil, fmt.Errorf("this address only takes connections from Kild nodes")
	}
	h := &nodev1.TunnelHello{}
	if err := decode(r.Header.Get(helloHeader), h); err != nil {
		return nil, fmt.Errorf("the node's hello is unreadable: %w", err)
	}
	return h, nil
}

// AcceptTunnel is the server's half of the upgrade: it answers 101 and returns
// the bare connection.
func AcceptTunnel(w http.ResponseWriter, welcome *nodev1.TunnelWelcome, timeout time.Duration) (net.Conn, error) {
	return takeOver(w, upgrade, welcomeHeader+": "+encode(welcome)+"\r\n", timeout)
}

func takeOver(w http.ResponseWriter, to, header string, timeout time.Duration) (net.Conn, error) {
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	_ = c.SetDeadline(time.Now().Add(timeout))
	_, err = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n%s\r\n", to, header)
	if err = errors.Join(err, rw.Flush()); err != nil {
		_ = c.Close()
		return nil, err
	}
	_ = c.SetDeadline(time.Time{})
	return &plain{Conn: c, r: rw.Reader}, nil
}

// quietest is how long a connection may carry nothing. Proxies end silent ones:
// nginx and Traefik after 60 s, Cloudflare after 100 s.
const quietest = 25 * time.Second

// timing turns "silent for this long means dead" into HTTP/2's own checks: ask
// after half of it, give the answer the other half.
func timing(silence time.Duration, c *http.HTTP2Config) *http.HTTP2Config {
	c.SendPingTimeout, c.PingTimeout, c.WriteByteTimeout = min(silence/2, quietest), silence/2, silence
	return c
}

// NewClient makes the server the HTTP/2 client on an accepted tunnel.
func NewClient(ctx context.Context, conn net.Conn, silence time.Duration) (*http.ClientConn, error) {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	used := false
	tr := &http.Transport{
		Protocols:              &p,
		HTTP2:                  timing(silence, &http.HTTP2Config{}),
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, net.ErrClosed
			}
			used = true
			return conn, nil
		},
	}
	cc, err := tr.NewClientConn(ctx, "http", "node:80")
	if err != nil {
		_ = conn.Close()
	}
	return cc, err
}

// Single is an HTTP/1.1 transport that uses conn and never dials.
func Single(conn net.Conn) http.RoundTripper {
	var p http.Protocols
	p.SetHTTP1(true)
	ch := make(chan net.Conn, 1)
	ch <- conn
	return &http.Transport{Protocols: &p, DialContext: func(context.Context, string, string) (net.Conn, error) {
		select {
		case c := <-ch:
			return c, nil
		default:
			return nil, net.ErrClosed
		}
	}}
}

// Serve answers the server's calls on an open tunnel until it closes or ctx
// ends; calls still running are cut off then.
func Serve(ctx context.Context, conn net.Conn, h http.Handler, silence time.Duration, maxStreams int) error {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	// No read or idle timeout: this connection is meant to stay. HTTP/2 pings notice a dead one.
	srv := &http.Server{Handler: h, Protocols: &p, ReadHeaderTimeout: silence, //nolint:gosec // see above
		HTTP2: timing(silence, &http.HTTP2Config{MaxConcurrentStreams: maxStreams, MaxReceiveBufferPerConnection: connWindow, MaxReceiveBufferPerStream: streamWindow})}
	ln := &oneConn{conn: make(chan net.Conn, 1), closed: make(chan struct{}), addr: conn.LocalAddr()}
	ln.conn <- &watched{Conn: conn, closed: ln.stop}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	err := srv.Serve(ln)
	_ = srv.Close()
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		err = nil
	}
	return errors.Join(err, ctx.Err())
}

// oneConn is a listener with a single connection; Accept then blocks until it closes.
type oneConn struct {
	conn   chan net.Conn
	closed chan struct{}
	once   sync.Once
	addr   net.Addr
}

func (l *oneConn) stop() { l.once.Do(func() { close(l.closed) }) }
func (l *oneConn) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *oneConn) Close() error   { l.stop(); return nil }
func (l *oneConn) Addr() net.Addr { return l.addr }

type watched struct {
	net.Conn
	closed func()
}

func (w *watched) Close() error {
	defer w.closed()
	return w.Conn.Close()
}
