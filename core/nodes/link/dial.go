package link

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	// ServerName is the one name in the server's certificate. Nodes check it
	// whatever address they dial, so a bare IP address works, and a node's own
	// certificate (same root, other name, no server use) can never pass for it.
	ServerName = "kild-server"
	// DefaultPort is dialled when an address names none.
	DefaultPort = "7443"
)

// VerifyServer checks a server's certificate chain as a node does: the root is
// the pinned one, the leaf was signed by it for ServerName and server use. It
// returns the root, and errClock when everything holds except the dates.
func VerifyServer(chain []*x509.Certificate, rootHash string, now time.Time) ([]byte, error) {
	if len(chain) == 0 {
		return nil, errPin
	}
	roots := x509.NewCertPool()
	var root *x509.Certificate
	for _, c := range chain {
		if Hash(c.Raw) == rootHash {
			root = c
			roots.AddCert(c)
		}
	}
	if root == nil {
		return nil, errPin
	}
	opts := x509.VerifyOptions{Roots: roots, DNSName: ServerName, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	_, err := chain[0].Verify(opts)
	var inv x509.CertificateInvalidError
	if errors.As(err, &inv) && inv.Reason == x509.Expired {
		// Is it only the dates? Ask again at a time both certificates are valid.
		opts.CurrentTime = chain[0].NotBefore.Add(chain[0].NotAfter.Sub(chain[0].NotBefore) / 2)
		if _, err2 := chain[0].Verify(opts); err2 == nil {
			return root.Raw, errClock
		}
	}
	return root.Raw, err
}

var (
	errPin   = errors.New("the server's root certificate is not the expected one")
	errClock = errors.New("the server's certificate is not valid at this machine's time")
)

// Dialer opens a verified connection to the server.
type Dialer struct {
	RootHash  string           // the pinned root
	Cert      *tls.Certificate // the node's own, nil while joining
	Timeout   time.Duration    // per address
	Tolerance time.Duration    // of the two clocks; 0: only what the certificates allow
	Now       func() time.Time // nil: time.Now

	root []byte
}

// Root is the pinned root itself (DER), once a server has shown it.
func (d *Dialer) Root() []byte { return d.root }

func (d *Dialer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Dial tries the addresses in order and returns the first that proves to be the
// server. When it returns, the server has shown that it holds the key behind the
// pinned root and the clocks agree: only then may a secret be sent.
func (d *Dialer) Dial(ctx context.Context, addrs []string) (*tls.Conn, error) {
	err := error(&DialError{Kind: "address", Err: errors.New("no server address is known")})
	for _, a := range addrs {
		var c *tls.Conn
		if c, err = d.dial(ctx, a); err == nil || ctx.Err() != nil {
			return c, err
		}
		var clock *ClockError
		if errors.As(err, &clock) { // the right server: another address of it says the same
			return nil, err
		}
	}
	return nil, err
}

func (d *Dialer) dial(ctx context.Context, addr string) (*tls.Conn, error) {
	addr, err := Address(addr, DefaultPort)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, max(d.Timeout, 500*time.Millisecond))
	defer cancel()
	var nd net.Dialer
	raw, err := nd.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, dialError(addr, err)
	}
	skewed := false
	conn := tls.Client(raw, &tls.Config{
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{"http/1.1"}, // the upgrade to a tunnel needs HTTP/1.1
		// The chain is checked by VerifyConnection below: a joining node has only
		// the root's hash, which crypto/tls has no field for.
		InsecureSkipVerify: true, //nolint:gosec // VerifyServer pins the root, the chain, the name and the use
		VerifyConnection: func(cs tls.ConnectionState) error {
			root, err := VerifyServer(cs.PeerCertificates, d.RootHash, d.now())
			d.root = root
			if errors.Is(err, errClock) {
				skewed = true // finish the handshake to read the server's clock, then stop
				return nil
			}
			return err
		},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if d.Cert == nil || skewed {
				return &tls.Certificate{}, nil
			}
			return d.Cert, nil
		},
	})
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, dialError(addr, err)
	}
	if skewed || d.Tolerance > 0 {
		there, err := serverTime(ctx, conn)
		here := d.now()
		if err != nil {
			_ = conn.Close()
			return nil, dialError(addr, err)
		}
		if skewed || here.Sub(there).Abs() > d.Tolerance {
			_ = conn.Close()
			return nil, &ClockError{Here: here, Server: there}
		}
	}
	return conn, nil
}

// serverTime reads the server's clock over the verified connection.
func serverTime(ctx context.Context, conn net.Conn) (time.Time, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ServerName+"/time", nil)
	if err != nil {
		return time.Time{}, err
	}
	if err := req.Write(conn); err != nil {
		return time.Time{}, err
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req) // 204, no body: nothing is left in the reader
	if err != nil {
		return time.Time{}, err
	}
	_ = res.Body.Close()
	return http.ParseTime(res.Header.Get("Date"))
}

// hostRE is a name, an IPv4 or an IPv6 address, zone included. Addresses end up
// in a command people paste into a root shell, so nothing else gets through.
var hostRE = regexp.MustCompile(`^[A-Za-z0-9_:][A-Za-z0-9._:%-]*$`)

// Address completes an address someone typed: a host, an IP address with or
// without brackets, a port or none, an https:// in front.
func Address(s, port string) (string, error) {
	a := strings.TrimSpace(s)
	for _, p := range []string{"https://", "http://", "tcp://"} {
		a = strings.TrimPrefix(a, p)
	}
	a = strings.TrimSuffix(a, "/")
	host := a
	if h, p, err := net.SplitHostPort(a); err == nil {
		host, port = h, p
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if n, err := net.LookupPort("tcp", port); !hostRE.MatchString(host) || err != nil || n < 1 {
		return "", &DialError{Addr: s, Kind: "address", Err: fmt.Errorf("%q is not an address. Give a host name or IP address and a port, such as 203.0.113.7:%s or [2001:db8::7]:%s", s, DefaultPort, DefaultPort)}
	}
	return net.JoinHostPort(host, port), nil
}

// Addresses splits a comma separated setting into complete addresses, dropping
// what is not one.
func Addresses(list, port string) []string {
	var out []string
	for a := range strings.SplitSeq(list, ",") {
		if strings.TrimSpace(a) == "" {
			continue
		}
		if a, err := Address(a, port); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// ClockError: the server is the right one, but the two clocks are too far apart
// for certificates to work.
type ClockError struct{ Here, Server time.Time }

func (e *ClockError) Error() string {
	d := e.Here.Sub(e.Server)
	side := "ahead of"
	if d < 0 {
		side = "behind"
	}
	const f = "2006-01-02 15:04:05"
	return fmt.Sprintf("this machine's clock is %s %s the server's: here it is %s UTC, on the server %s UTC. Certificates need both to agree. "+
		"Turn on time sync on the machine that is wrong: sudo timedatectl set-ntp true (without systemd: sudo apt-get install -y chrony), then try again",
		d.Abs().Round(time.Second), side, e.Here.UTC().Format(f), e.Server.UTC().Format(f))
}

// DialError says why no verified connection came about.
type DialError struct {
	Addr string
	Kind string // address, refused, timeout, dns, route, pin, tls, other
	Err  error
}

func (e *DialError) Unwrap() error { return e.Err }

func (e *DialError) Error() string {
	_, port, _ := net.SplitHostPort(e.Addr)
	switch e.Kind {
	case "address":
		return e.Err.Error()
	case "refused":
		return fmt.Sprintf("%s refused the connection: the machine is there, but nothing listens on port %s. On the server, check that Settings, Nodes shows the node address as open (kild nodes list), and that the address and port are the ones from Add a node", e.Addr, port)
	case "timeout":
		return fmt.Sprintf("%s did not answer: a firewall between the two machines probably drops TCP port %s. Open it on the server (sudo ufw allow %s/tcp, or your provider's firewall page). Nothing has to be opened on this machine", e.Addr, port, port)
	case "dns":
		return fmt.Sprintf("the name in %s does not resolve on this machine (%v). Use the server's IP address, or set cluster.advertise on the server", e.Addr, e.Err)
	case "route":
		return fmt.Sprintf("this machine has no route to %s (%v). If that is an IPv6 address and this machine only has IPv4 (or the other way round), use the server's other address", e.Addr, e.Err)
	case "pin":
		return fmt.Sprintf("%s showed another certificate authority than the one this machine expects, so it is not the server the command came from: a wrong address, a reinstalled server, or someone between the two. Nothing secret was sent. Compare the address with Settings, Nodes on the server and copy a new command", e.Addr)
	case "tls":
		return fmt.Sprintf("%s answered, but not as Kild's node address (%v). It may be the dashboard's port or a proxy: Cloudflare Tunnel and HTTP proxies cannot carry this connection. Use the server's own address with port %s, or set cluster.advertise on the server", e.Addr, e.Err, DefaultPort)
	}
	return fmt.Sprintf("connect to %s: %v", e.Addr, e.Err)
}

func dialError(addr string, err error) error {
	kind := "other"
	var dns *net.DNSError
	var ne net.Error
	var rec tls.RecordHeaderError
	var op *net.OpError
	s := err.Error()
	switch {
	case errors.Is(err, errPin):
		kind = "pin"
	case errors.As(err, &dns):
		kind = "dns"
	case errors.Is(err, syscall.ECONNREFUSED), strings.Contains(s, "actively refused"): // the second: Windows
		kind = "refused"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		kind = "timeout"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH), strings.Contains(s, "unreachable"):
		kind = "route"
	case errors.As(err, &rec), strings.Contains(s, "tls:"), strings.Contains(s, "x509:"), !errors.As(err, &op) && strings.HasSuffix(s, "EOF"):
		kind = "tls"
	}
	return &DialError{Addr: addr, Kind: kind, Err: err}
}
