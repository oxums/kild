package link

import (
	"bufio"
	"cmp"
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
	Stagger   time.Duration    // after which the next address is tried beside the one before; 0: when that failed
	Now       func() time.Time // nil: time.Now
	Outer     *tls.Config      // for https:// addresses; nil: this machine's own authorities

	root []byte
	at   string
}

// Root is the pinned root itself (DER), once a server has shown it.
func (d *Dialer) Root() []byte { return d.root }

// At is the address the last Dial got through at, as it was given.
func (d *Dialer) At() string { return d.at }

func (d *Dialer) limit() time.Duration { return max(d.Timeout, 500*time.Millisecond) }

func (d *Dialer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Dial tries the addresses in order and returns the first that proves to be the
// server: each has a head start of Stagger before the next is tried beside it, so
// one that only swallows packets costs a moment and not a whole Timeout (Happy
// Eyeballs, RFC 8305). When it returns, the server has shown that it holds the key
// behind the pinned root and the clocks agree: only then may a secret be sent.
func (d *Dialer) Dial(ctx context.Context, addrs []string) (*tls.Conn, error) {
	if len(addrs) == 0 {
		return nil, &DialError{Kind: "address", Err: errors.New("no server address is known")}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type try struct {
		at   int
		conn *tls.Conn
		root []byte
		err  error
	}
	done, next, running := make(chan try, len(addrs)), 0, 0
	start := func() {
		i, one := next, *d
		next, running = next+1, running+1
		go func() {
			c, err := one.dial(ctx, addrs[i])
			done <- try{i, c, one.root, err}
		}()
	}
	defer func() { // what still runs ends with ctx; one that got through at the last moment is not needed
		go func() {
			for range running {
				if t := <-done; t.conn != nil {
					_ = t.conn.Close()
				}
			}
		}()
	}()
	failed := make(failures, len(addrs))
	for start(); ; {
		var turn <-chan time.Time
		if next < len(addrs) && d.Stagger > 0 {
			turn = time.After(d.Stagger)
		}
		select {
		case <-turn:
			start()
			continue
		case t := <-done:
			running--
			if t.err == nil {
				d.root, d.at = t.root, addrs[t.at]
				return t.conn, nil
			}
			failed[t.at] = t.err
			var clock *ClockError
			if ctx.Err() != nil || errors.As(t.err, &clock) { // the right server: another address of it says the same
				return nil, t.err
			}
		}
		switch {
		case next < len(addrs):
			start()
		case running == 0 && len(addrs) == 1:
			return nil, failed[0]
		case running == 0:
			return nil, failed
		}
	}
}

// failures are why each address did not work, in the order they were given.
type failures []error

func (f failures) Error() string {
	var out []string
	for _, e := range f {
		out = append(out, e.Error())
	}
	return strings.Join(out, ". ")
}

func (f failures) Unwrap() []error { return f }

func (d *Dialer) dial(ctx context.Context, addr string) (*tls.Conn, error) {
	addr, err := Address(addr, DefaultPort)
	if err != nil {
		return nil, err
	}
	limit := d.limit()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var raw net.Conn
	why := func(err error) error { return dialError(addr, err) }
	if HTTPS(addr) {
		if raw, err = d.https(ctx, addr); err != nil {
			return nil, err
		}
		why = func(err error) error { return inside(addr, err, limit) }
	} else if raw, err = dialOutside(ctx, "tcp", addr); err != nil {
		return nil, why(err)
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
		return nil, why(err)
	}
	if skewed || d.Tolerance > 0 {
		there, err := serverTime(ctx, conn)
		here := d.now()
		if err != nil {
			_ = conn.Close()
			return nil, why(err)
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
// without brackets, a port or none. With https:// in front (or http://, where the
// dashboard has no certificate) it is the dashboard's address, and stays one:
// whatever path was copied along is dropped. port is the nodes' own: behind
// https:// too it names the node port, as it always did.
func Address(s, port string) (string, error) {
	a, scheme, own := strings.TrimSpace(s), "", port
	for _, p := range []string{"https://", "http://", "tcp://"} {
		if len(a) >= len(p) && strings.EqualFold(a[:len(p)], p) {
			if a = a[len(p):]; p != "tcp://" {
				a, _, _ = strings.Cut(a, "/")
				scheme, port = p, ""
			}
			break
		}
	}
	a = strings.TrimSuffix(a, "/")
	host := a
	if h, p, err := net.SplitHostPort(a); err == nil {
		host, port = h, p
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if port == own || port == DefaultPort {
		scheme = ""
	}
	n, err := net.LookupPort("tcp", cmp.Or(port, "443"))
	switch {
	case !hostRE.MatchString(host) || err != nil || n < 1:
		return "", says(s, "address", "%q is not an address. Give a host name or IP address and a port, such as 203.0.113.7:%s or [2001:db8::7]:%s, or the address the dashboard opens with, such as https://kild.example.com", s, DefaultPort, DefaultPort)
	case scheme == "":
		return net.JoinHostPort(host, port), nil
	case port == "" || scheme == "https://" && port == "443" || scheme == "http://" && port == "80":
		return scheme + strings.TrimSuffix(net.JoinHostPort(host, ""), ":"), nil
	}
	return scheme + net.JoinHostPort(host, port), nil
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
	// address, refused, timeout, dns, route, pin, tls, cut, loop, other. Over HTTP
	// also what stands in front of Kild: access, login, challenge, blocked,
	// limited, down, upgrade, notkild, held, proxy (on this machine's side), or
	// Kild itself: closed, off, old. Over Tailscale also what this machine's own
	// Tailscale says (core/agent/tailnet.go): tailscale_missing, _off, _dead,
	// _approval, _starting, _userspace, _other, _rules.
	Kind string
	Err  error

	whole bool // Err says it all
}

func (e *DialError) Unwrap() error { return e.Err }

// InFront: something in front of Kild turned the connection away, and will do so
// to every machine until somebody changes it.
func (e *DialError) InFront() bool {
	switch e.Kind {
	case "access", "login", "challenge", "blocked", "upgrade", "notkild", "pin", "tls":
		return true
	}
	return false
}

// Error is safe to show: whoever answered at that address has words in it, and
// the one who reads them is root at a terminal.
func (e *DialError) Error() string { return Clean(e.text(), 2000) }

// Clean makes foreign text printable, short, one line. Terminals and logs would
// act on control characters.
func Clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r >= 0x80 && r < 0xa0 || r >= 0x200b && r <= 0x200f || r >= 0x2028 && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r == 0xfeff || r == '\ufffd' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
	}
	return strings.TrimSpace(s)
}

func (e *DialError) text() string {
	if e.whole {
		return e.Err.Error()
	}
	if HTTPS(e.Addr) {
		if s := notReached(e); s != "" {
			return s
		}
	}
	if strings.HasPrefix(e.Kind, "tailscale_") {
		return e.Err.Error()
	}
	host, port, _ := net.SplitHostPort(e.Addr)
	switch e.Kind {
	case "address", "loop":
		return e.Err.Error()
	case "refused":
		return fmt.Sprintf("%s refused the connection: the machine is there, but nothing listens on port %s. On the server, check that Settings, Nodes shows the node address as open (kild nodes list), and that the address and port are the ones from Add a node", e.Addr, port)
	case "timeout":
		if Tailnet(host) {
			return fmt.Sprintf("%s did not answer. If that is the server's Tailscale address: this machine has to be on the same tailnet (tailscale status), and the tailnet's rules have to let it reach TCP port %s. Otherwise a firewall between the two machines probably drops that port", e.Addr, port)
		}
		return fmt.Sprintf("%s did not answer: a firewall between the two machines probably drops TCP port %s. Open it on the server (sudo ufw allow %s/tcp, or your provider's firewall page). Nothing has to be opened on this machine", e.Addr, port, port)
	case "cut":
		return fmt.Sprintf("%s took the connection and then ended it (%v). Some firewalls do that to what they do not know, and a server that is restarting does it too", e.Addr, e.Err)
	case "dns":
		return fmt.Sprintf("the name in %s does not resolve on this machine (%v). Use the server's IP address, or set cluster.advertise on the server", e.Addr, e.Err)
	case "route":
		return fmt.Sprintf("this machine has no route to %s (%v). If that is an IPv6 address and this machine only has IPv4 (or the other way round), use the server's other address", e.Addr, e.Err)
	case "pin":
		return fmt.Sprintf("%s showed another certificate authority than the one this machine expects, so it is not the server the command came from: a wrong address, a reinstalled server, or someone between the two. Nothing secret was sent. Compare the address with Settings, Nodes on the server and copy a new command", e.Addr)
	case "tls":
		return fmt.Sprintf("%s answered, but not as Kild's node address (%v). It may be the dashboard's port, or a proxy in front of it. Those take nodes at the address the dashboard opens with, written in full, such as https://kild.example.com. Otherwise use the server's own address with port %s", e.Addr, e.Err, DefaultPort)
	}
	return fmt.Sprintf("connect to %s: %v", e.Addr, e.Err)
}

func dialError(addr string, err error) error {
	kind := "other"
	var loop *loopError
	if errors.As(err, &loop) {
		return &DialError{Addr: addr, Kind: "loop", Err: loop}
	}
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
