// Package checks runs one uptime check: HTTP, TCP, DNS or a TLS
// certificate's expiry (D218, D283). It holds no store and no settings, so
// the server's monitors (core/monitors) and `kild probe` (the slim CLI) run
// the very same code. Standard library only: the slim build links it.
//
// Every connection goes through one guarded dialer that refuses loopback,
// link-local, unspecified and multicast addresses and the clouds' own at
// connect time (after DNS), unless Options.AllowLocal, so a project member
// cannot point a check at this server or a cloud metadata service.
//
// A failed attempt is retried Spec.Retries times, Spec.RetryDelay apart,
// before the result says down (Uptime Kuma's retries, Better Stack's
// confirmation period): one dropped packet does not page anyone.
package checks

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Check types.
const (
	HTTP = "http"
	TCP  = "tcp"
	DNS  = "dns"
	Cert = "cert"
)

// Spec is one check, as monitors store it and probes receive it.
type Spec struct {
	Type string `json:"type" enum:"http,tcp,dns,cert" doc:"http (default), tcp, dns or cert."`

	URL          string `json:"url,omitempty" doc:"http: the address to check."`
	Method       string `json:"method,omitempty" doc:"http: GET, HEAD or POST."`
	ExpectStatus string `json:"expectStatus,omitempty" doc:"http: accepted status codes, like 200-399."`
	Keyword      string `json:"keyword,omitempty" doc:"http: text the body must contain."`

	Host   string `json:"host,omitempty" doc:"tcp, cert: the host to connect to. dns: the name to look up."`
	Port   int    `json:"port,omitempty" doc:"tcp: required. cert: default 443."`
	Send   string `json:"send,omitempty" doc:"tcp: bytes to send once connected; \\n, \\r and \\t are escapes."`
	Expect string `json:"expect,omitempty" doc:"tcp: text the reply must contain. dns: a value the answer must hold (TXT: contain)."`

	Record   string `json:"record,omitempty" doc:"dns: A, AAAA, CNAME, MX, NS or TXT."`
	Resolver string `json:"resolver,omitempty" doc:"dns: a resolver's address (1.1.1.1 or 1.1.1.1:53). Empty: the system's."`

	ExpiresWithinDays int `json:"expiresWithinDays,omitempty" doc:"cert: down when the certificate expires within this many days."`

	TimeoutMs    int     `json:"timeoutMs,omitempty" doc:"Per attempt."`
	MaxMs        float64 `json:"maxMs,omitempty" doc:"http: slower than this is down. 0: any."`
	Retries      int     `json:"retries,omitempty" doc:"Attempts after a failure before saying down."`
	RetryDelayMs int     `json:"retryDelayMs,omitempty" doc:"Between attempts."`
}

// Options are the runner's limits, not part of a check.
type Options struct {
	AllowLocal bool          // allow loopback and link-local targets
	Timeout    time.Duration // per attempt when the spec sets none
	DNSTimeout time.Duration // per DNS attempt when the spec sets none
	MaxBody    int64         // bytes read looking for a keyword or an expect
	UserAgent  string        // http
	Now        func() time.Time
	// Roots verifies certificates (nil: the system's). Tests set it.
	Roots *x509.CertPool
	// Refuse, when set, is asked about every address too: checks another instance made may reach
	// public addresses only (core/peers), whatever AllowLocal says.
	Refuse func(net.IP) error
	// LocalHint names the setting that allows local targets, for messages.
	LocalHint string
}

// Result is one check's outcome.
type Result struct {
	Up       bool    `json:"up"`
	Value    float64 `json:"value" doc:"http, tcp, dns: milliseconds (-1 when it failed before an answer). cert: days left."`
	Message  string  `json:"message" doc:"What the check saw, in a sentence."`
	Reason   string  `json:"reason,omitempty" doc:"Why it is down, as a word: refused, local, timeout, status, keyword, slow, expect, nxdomain, mismatch, expired, not_yet_valid, wrong_name, self_signed, unknown_issuer, not_tls, expiring, error."`
	Attempts int     `json:"attempts"`
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Normalize fills defaults and validates. Errors say what to change.
func Normalize(s *Spec) error {
	if s.Type == "" {
		s.Type = HTTP
	}
	if s.Retries < 0 || s.Retries > 10 {
		return fmt.Errorf("retries %d: use 0 to 10", s.Retries)
	}
	if s.TimeoutMs < 0 || s.TimeoutMs > 120_000 {
		return fmt.Errorf("timeoutMs %d: use 0 to 120000", s.TimeoutMs)
	}
	switch s.Type {
	case HTTP:
		return normalizeHTTP(s)
	case TCP:
		if err := checkHost(s.Host); err != nil {
			return err
		}
		if s.Port < 1 || s.Port > 65535 {
			return fmt.Errorf("port %d: a TCP check needs a port from 1 to 65535", s.Port)
		}
	case DNS:
		if err := checkHost(s.Host); err != nil {
			return err
		}
		s.Record = strings.ToUpper(strings.TrimSpace(s.Record))
		if s.Record == "" {
			s.Record = "A"
		}
		if !validRecord[s.Record] {
			return fmt.Errorf("record %q: use A, AAAA, CNAME, MX, NS or TXT", s.Record)
		}
		if s.Resolver != "" {
			if _, err := resolverAddr(s.Resolver); err != nil {
				return err
			}
		}
	case Cert:
		if err := checkHost(s.Host); err != nil {
			return err
		}
		if s.Port == 0 {
			s.Port = 443
		}
		if s.Port < 1 || s.Port > 65535 {
			return fmt.Errorf("port %d: use 1 to 65535 (443 for HTTPS)", s.Port)
		}
		if s.ExpiresWithinDays < 0 || s.ExpiresWithinDays > 365 {
			return fmt.Errorf("expiresWithinDays %d: use 0 to 365", s.ExpiresWithinDays)
		}
	default:
		return fmt.Errorf("check type %q: use http, tcp, dns or cert", s.Type)
	}
	return nil
}

func checkHost(h string) error {
	h = strings.TrimSpace(h)
	if h == "" {
		return errors.New("host: give a host name or address, like example.com")
	}
	if strings.ContainsAny(h, "/ :@") && net.ParseIP(h) == nil {
		return fmt.Errorf("host %q: give only the host name, like example.com (the port has its own field)", h)
	}
	return nil
}

var validRecord = map[string]bool{"A": true, "AAAA": true, "CNAME": true, "MX": true, "NS": true, "TXT": true}

func resolverAddr(r string) (string, error) {
	if _, _, err := net.SplitHostPort(r); err == nil {
		return r, nil
	}
	if ip := net.ParseIP(strings.Trim(r, "[]")); ip != nil {
		return net.JoinHostPort(ip.String(), "53"), nil
	}
	return "", fmt.Errorf("resolver %q: give an IP address, like 1.1.1.1 or 1.1.1.1:53", r)
}

// Run runs a check, retrying a failure before it says down. ctx bounds the
// whole run, retries included.
func Run(ctx context.Context, s Spec, o Options) Result {
	attempts := 1 + max(s.Retries, 0)
	delay := time.Duration(s.RetryDelayMs) * time.Millisecond
	var r Result
	for i := 1; i <= attempts; i++ {
		r = once(ctx, s, o)
		r.Attempts = i
		if r.Up || i == attempts || ctx.Err() != nil {
			break
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
		if ctx.Err() != nil {
			break
		}
	}
	if !r.Up && r.Attempts > 1 {
		r.Message += fmt.Sprintf(" (%d attempts, %s apart)", r.Attempts, delay)
	}
	return r
}

func once(ctx context.Context, s Spec, o Options) Result {
	timeout := o.Timeout
	if s.Type == DNS && o.DNSTimeout > 0 {
		timeout = o.DNSTimeout
	}
	if s.TimeoutMs > 0 {
		timeout = time.Duration(s.TimeoutMs) * time.Millisecond
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	switch s.Type {
	case "", HTTP:
		return runHTTP(ctx, s, o, timeout)
	case TCP:
		return runTCP(ctx, s, o, timeout)
	case DNS:
		return runDNS(ctx, s, o, timeout)
	case Cert:
		return runCert(ctx, s, o, timeout)
	}
	return Result{Value: -1, Reason: "error", Message: fmt.Sprintf("unknown check type %q", s.Type)}
}

// ErrLocal matches a refused local destination (errors.Is).
var ErrLocal = errors.New("local address refused")

type localError struct {
	ip   net.IP
	hint string
}

func (e localError) Error() string {
	return fmt.Sprintf("%s is a local address; checks of local addresses are off (%s)", e.ip, e.hint)
}
func (e localError) Is(t error) bool { return t == ErrLocal }

// cloudHosts give a machine its secrets at an address that looks public or private: Azure's host
// service, Alibaba's metadata, and AWS's, Google's and Oracle's over IPv6. The others are link-local.
var cloudHosts = map[string]bool{"168.63.129.16": true, "100.100.100.200": true, "fd00:ec2::254": true, "fd20:ce::254": true, "fd00:c1::a9fe:a9fe": true}

// Dialer refuses loopback, link-local and cloudHosts destinations unless
// allowLocal, checked at connect time so DNS cannot point a name at them
// afterwards. hint names the switch that allows them.
func Dialer(timeout time.Duration, allowLocal bool, hint string) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: func(_, address string, _ syscall.RawConn) error {
		host, port, _ := net.SplitHostPort(address)
		host, _, _ = strings.Cut(host, "%") // fe80::1%eth0: ParseIP knows no zones
		ip := net.ParseIP(host)
		if !allowLocal && ip != nil && (ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() ||
			cloudHosts[ip.String()] && port != "53") { // Azure's name server has the same address, and names are no secret
			return localError{ip, hint}
		}
		return nil
	}}
}

// errNotPublic is all that another instance learns about a target Refuse turned down or that has no
// address: which of the two, and which address, would tell it about this network and its names.
var errNotPublic = errors.New("it does not lead to a public address, and nothing else is reached for another Kild")

type dialer struct {
	*net.Dialer
	quiet bool
}

func (d dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := d.Dialer.DialContext(ctx, network, address)
	var dns *net.DNSError
	if err != nil && d.quiet && (errors.Is(err, errNotPublic) || errors.As(err, &dns)) {
		return nil, errNotPublic
	}
	return c, err
}

// dialer is Dialer with these options.
func (o Options) dialer(timeout time.Duration) dialer {
	if o.Refuse == nil {
		return dialer{Dialer: Dialer(timeout, o.AllowLocal, o.hint())}
	}
	return dialer{quiet: true, Dialer: &net.Dialer{Timeout: timeout, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, _ := net.SplitHostPort(address)
		if o.Refuse(net.ParseIP(host)) != nil {
			return errNotPublic
		}
		return nil
	}}}
}

// why is err in words for the result. For another instance it names no address of this machine:
// Go puts both ends of a connection into its errors.
func (o Options) why(err error) string {
	if o.Refuse == nil {
		return err.Error()
	}
	for op := (*net.OpError)(nil); errors.As(err, &op); {
		err = op.Err
	}
	return err.Error()
}

func (o Options) hint() string {
	if o.LocalHint != "" {
		return o.LocalHint
	}
	return "setting monitors.uptime.allow_local"
}

// dialReason names a connection failure.
func dialReason(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, ErrLocal):
		return "local"
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(strings.ToLower(err.Error()), "refused"):
		return "refused"
	}
	return "error"
}

func ms(d time.Duration) float64 { return float64(d.Milliseconds()) }

func round(d time.Duration) time.Duration { return d.Round(time.Millisecond) }

// Unescape reads \n, \r, \t, \\ and \xNN in a send string.
func Unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 == len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '\\':
			b.WriteByte('\\')
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 2
					continue
				}
			}
			b.WriteString(`\x`)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
