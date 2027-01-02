// Package outbound is the shared plumbing for calls Kild makes to user-supplied
// URLs: the SSRF-safe HTTP client and Standard Webhooks signing. Used by
// core/webhooks, core/notify and token federation (OIDC discovery).
package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/oxums/kild/core/config"
)

// The one outbound client for user-supplied URLs (docs/13-security.md,
// "Server-side request forgery"): webhook endpoints, notification channels
// and OIDC issuers. The address is checked at connect time (after DNS), so a
// name that resolves to a private address, DNS rebinding and redirects into
// private ranges are all refused. Redirects are never followed and no proxy
// from the environment is used (it would hide the real destination).
var (
	setAllowPrivate = config.NewBool("outbound.allow_private_networks", false,
		config.Desc("Allow private addresses for user URLs", "Let webhooks, notification channels and OIDC issuers reach loopback, private (RFC 1918), link-local and CGNAT addresses. Leave off unless every user is trusted: on, a user can make the server call internal services."),
		config.IsDangerous())
	setAllowHosts = config.NewString("outbound.allowed_hosts", "",
		config.Desc("Private hosts allowed anyway", "Comma-separated host names or CIDR ranges that user URLs may reach even though they are private, e.g. smtp.lan,10.0.5.0/24."))
	setTimeout = config.NewDuration("outbound.timeout", 15*time.Second,
		config.Desc("Outbound request timeout", "How long one webhook, notification or OIDC request may take, connection included."),
		config.UnitOf("ms"), config.Range(1000, 300_000))
	setUserAgent = config.NewString("outbound.user_agent", "Kild-Webhooks/1",
		config.Desc("Outbound User-Agent", "The User-Agent header sent with webhooks and notifications."), config.IsAdvanced())
)

// ErrBlockedAddress: a user URL resolved to an address the server refuses to reach.
var ErrBlockedAddress = errors.New("address not allowed")

// BlockedError says which address was refused and how to allow it.
type BlockedError struct {
	Host string
	IP   netip.Addr
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%s resolves to %s, a private or reserved address that user URLs may not reach; "+
		"an admin can allow it with outbound.allowed_hosts=%s (or outbound.allow_private_networks=true)", e.Host, e.IP, e.Host)
}

func (e *BlockedError) Unwrap() error { return ErrBlockedAddress }

// reserved ranges beyond what netip's predicates cover.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),    // CGNAT (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),     // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),    // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),      // reserved
	netip.MustParsePrefix("64:ff9b::/96"),     // NAT64 can reach IPv4 private space
	netip.MustParsePrefix("64:ff9b:1::/48"),   // local-use NAT64
	netip.MustParsePrefix("168.63.129.16/32"), // looks public: Azure's host service, reached from its machines only
}

// Blocked reports whether ip is not a public unicast address.
func Blocked(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("") // no prefix contains an address with a zone
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

var nat64 = netip.MustParsePrefix("64:ff9b::/96") // RFC 6052: how an IPv6-only host reaches IPv4

// BlockedBehindNAT64 is Blocked for an address that DNS gave this machine: of a NAT64
// one it looks at the IPv4 address inside, since that is all an IPv6-only host gets.
func BlockedBehindNAT64(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	return Blocked(ip)
}

// Client returns an HTTP client for user-supplied URLs, configured from cfg.
func Client(cfg *config.Resolver) *http.Client {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	timeout := setTimeout.Get(cfg, config.Instance)
	allowAll := setAllowPrivate.Get(cfg, config.Instance)
	var hosts []string
	var nets []netip.Prefix
	for _, h := range strings.Split(setAllowHosts.Get(cfg, config.Instance), ",") {
		if h = strings.TrimSpace(strings.ToLower(h)); h == "" {
			continue
		}
		if p, err := netip.ParsePrefix(h); err == nil {
			nets = append(nets, p)
		} else if a, err := netip.ParseAddr(h); err == nil {
			nets = append(nets, netip.PrefixFrom(a, a.BitLen()))
		} else {
			hosts = append(hosts, h)
		}
	}
	allowed := func(host string, ip netip.Addr) bool {
		if allowAll || !Blocked(ip) {
			return true
		}
		for _, h := range hosts {
			if strings.EqualFold(host, h) {
				return true
			}
		}
		for _, p := range nets {
			if p.Contains(ip.Unmap()) {
				return true
			}
		}
		return false
	}
	return Guarded(timeout, setUserAgent.Get(cfg, config.Instance), func(host string, ip netip.Addr) error {
		if !allowed(host, ip) {
			return &BlockedError{Host: host, IP: ip}
		}
		return nil
	})
}

// Guarded returns an HTTP client that asks refuse about every address it connects to, after DNS.
// It follows no redirect and uses no proxy from the environment.
func Guarded(timeout time.Duration, agent string, refuse func(host string, ip netip.Addr) error) *http.Client {
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			d := *dialer
			d.Control = func(_, address string, _ syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil {
					return err
				}
				return refuse(host, ap.Addr())
			}
			return d.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: userAgent{tr, agent},
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // a redirect is the answer, never followed
		},
	}
}

type userAgent struct {
	next http.RoundTripper
	ua   string
}

func (u userAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("User-Agent", u.ua)
	}
	return u.next.RoundTrip(r)
}

// CheckURL validates a user-supplied URL before it is saved: http or https,
// a host, no credentials in it. https is required unless allowHTTP.
func CheckURL(raw string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	switch {
	case err != nil:
		return nil, fmt.Errorf("not a URL: %v", err)
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, fmt.Errorf("the URL must start with https:// (got %q)", u.Scheme)
	case u.Scheme == "http" && !allowHTTP:
		return nil, errors.New("plain http is refused; use https:// or turn on webhooks.allow_http")
	case u.Hostname() == "":
		return nil, errors.New("the URL has no host")
	case u.User != nil:
		return nil, errors.New("credentials in the URL are refused; put a token in a header or the path instead")
	}
	return u, nil
}

// Timeout is outbound.timeout: how long one outbound request may take.
func Timeout(cfg *config.Resolver) time.Duration {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	return setTimeout.Get(cfg, config.Instance)
}
