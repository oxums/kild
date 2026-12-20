// Package front is an exposure's origin front (D140): the one address its
// connector (cloudflared for n/cf, tailscaled for n/ts) sends requests to,
// a small reverse proxy in the exposure's own process that forwards them to
// the router.
//
// It exists because the router can't tell connectors apart: both reach its
// plain-HTTP port from loopback, so a tailnet member could send a Cloudflare
// name's Host through `tailscale serve` (skipping Cloudflare Access) with a
// forged CF-Connecting-IP. Neither connector can add a header of its own
// (cloudflared's origin parameters set only the Host; tailscale serve only its
// identity headers), so each exposure listens on its own port and, there:
//   - answers only connections from its sources (loopback by default) and only
//     the hosts it publishes;
//   - reads the visitor's address only from its own connector's header
//     (CF-Connecting-IP for n/cf, the X-Forwarded-For tailscaled sets for
//     n/ts) and drops the other connector's headers;
//   - sends the router X-Kild-Exposure with the exposure's token, which the
//     router's kild-exposure-only rule checks, and X-Kild-Client-Ip with the
//     visitor's address (X-Forwarded-For too, set to that address alone).
package front

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/router"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// Connector kinds: whose headers the front trusts.
const (
	Cloudflare = "cf"
	Tailscale  = "ts"
)

// DefaultRouter is where the router's plain-HTTP side is when routerUrl is empty.
const DefaultRouter = "http://127.0.0.1:80"

// DefaultSources are the addresses a connector on this host connects from.
var DefaultSources = []string{"127.0.0.1/32", "::1/128"}

// Keep-alive to the router when the instance sets none: cloudflared's own
// origin defaults (keepAliveConnections 100, keepAliveTimeout 90 s), so both
// hops keep the same pool.
const (
	DefaultKeepAliveConns = 100
	DefaultKeepAliveIdle  = 90 * time.Second
)

// portFile keeps the port picked for listen port 0, so the connector's
// target survives a restart.
const portFile = "origin-port"

// Front is one exposure's origin front.
type Front struct {
	kind     string
	stateDir string
	log      *slog.Logger

	mu      sync.RWMutex
	ln      net.Listener
	srv     *http.Server
	listen  string // the configured address the listener was opened for
	router  *url.URL
	sources []netip.Prefix
	hosts   map[string]bool
	token   string
	// Its own pool to the router: http.DefaultTransport keeps 2 idle
	// connections per host, and every request here goes to one host.
	transport *http.Transport
	pool      [2]int // the keep-alive connections and idle seconds transport was built for
	timing    bool   // answers carry Server-Timing kild-front
}

// New makes a front for a connector kind (Cloudflare, Tailscale); stateDir
// may be empty (the port then changes at each restart).
func New(kind, stateDir string, log *slog.Logger) *Front {
	if log == nil {
		log = slog.Default()
	}
	f := &Front{kind: kind, stateDir: stateDir, log: log, hosts: map[string]bool{}, timing: true}
	f.Tune(0, 0, true)
	return f
}

// Tune sets the keep-alive pool to the router (idle connections kept and how
// long one may idle; 0: DefaultKeepAliveConns, DefaultKeepAliveIdle) and
// whether answers carry a Server-Timing kild-front entry: the time from the
// request reaching the front to the router's response headers.
func (f *Front) Tune(conns int, idle time.Duration, serverTiming bool) {
	if conns <= 0 {
		conns = DefaultKeepAliveConns
	}
	if idle <= 0 {
		idle = DefaultKeepAliveIdle
	}
	pool := [2]int{conns, int(idle / time.Second)}
	f.mu.Lock()
	f.timing = serverTiming
	old := f.transport
	if old != nil && f.pool == pool {
		f.mu.Unlock()
		return
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil // the router is on this host or the LAN, never behind a proxy
	t.MaxIdleConns, t.MaxIdleConnsPerHost, t.IdleConnTimeout = conns, conns, idle
	f.transport, f.pool = t, pool
	f.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

// Configure sets where requests go (the router's URL) and who may connect
// (CIDRs or addresses; empty: DefaultSources). An error says what is wrong.
func (f *Front) Configure(routerURL string, sources []string) error {
	if strings.TrimSpace(routerURL) == "" {
		routerURL = DefaultRouter
	}
	u, err := url.Parse(strings.TrimSpace(routerURL))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("the router address %q is not a URL like http://127.0.0.1:80; fix routerUrl in the instance's settings", routerURL)
	}
	if len(sources) == 0 {
		sources = DefaultSources
	}
	var ps []netip.Prefix
	for _, s := range sources {
		p, err := ParseSource(s)
		if err != nil {
			return err
		}
		ps = append(ps, p)
	}
	f.mu.Lock()
	f.router, f.sources = u, ps
	f.mu.Unlock()
	return nil
}

// ParseSource reads one allowed source: a CIDR or a bare address.
func ParseSource(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), nil
	}
	return netip.Prefix{}, fmt.Errorf("%q in originSources is not an address or a CIDR like 127.0.0.1/32; fix it in the instance's settings", s)
}

// ValidateConfig checks originListen and originSources for an instance's Validate.
func ValidateConfig(listen string, sources []string) []*componentv1.FieldError {
	var errs []*componentv1.FieldError
	if l := strings.TrimSpace(listen); l != "" {
		if _, port, err := net.SplitHostPort(l); err != nil {
			errs = append(errs, &componentv1.FieldError{Path: "/originListen", Code: "format", Message: fmt.Sprintf("%q is not host:port: use 127.0.0.1:0 (any free port on this host) or an address and port like 10.0.0.2:8443", l)})
		} else if p, err := strconv.Atoi(port); err != nil || p < 0 || p > 65535 {
			errs = append(errs, &componentv1.FieldError{Path: "/originListen", Code: "format", Message: fmt.Sprintf("%q has no valid port: use 0 (any free port) or 1–65535", l)})
		}
	}
	for i, s := range sources {
		if _, err := ParseSource(s); err != nil {
			errs = append(errs, &componentv1.FieldError{Path: fmt.Sprintf("/originSources/%d", i), Code: "format", Message: fmt.Sprintf("%q is not an address or a CIDR like 127.0.0.1/32", s)})
		}
	}
	return errs
}

// Set is what the last route snapshot said: the hosts the exposure publishes
// and the token the router expects from it.
func (f *Front) Set(hosts []string, token string) {
	m := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		m[strings.ToLower(strings.TrimSuffix(h, "."))] = true
	}
	f.mu.Lock()
	f.hosts, f.token = m, token
	f.mu.Unlock()
}

// Listen opens the listener on listen (host:port), or keeps it when that is
// unchanged; headerTimeout bounds reading a request's headers. Port 0 reuses the port picked last time (kept in the state
// directory) when it is free, else picks a free one and keeps it.
func (f *Front) Listen(listen string, headerTimeout time.Duration) error {
	listen = strings.TrimSpace(listen)
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ln != nil && f.listen == listen {
		return nil
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("originListen %q is not host:port (like 127.0.0.1:0); fix it in the instance's settings", listen)
	}
	var ln net.Listener
	if port == "0" && f.stateDir != "" {
		if b, err := os.ReadFile(filepath.Join(f.stateDir, portFile)); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				ln, _ = net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p))) // taken since: pick another below
			}
		}
	}
	if ln == nil {
		if ln, err = net.Listen("tcp", net.JoinHostPort(host, port)); err != nil {
			return fmt.Errorf("the origin front can't listen on %s (%v), so the connector has nowhere to send requests. "+
				"Set originListen to a free address of this machine, like 127.0.0.1:0 (any free port)", listen, err)
		}
	}
	if port == "0" && f.stateDir != "" {
		_, p, _ := net.SplitHostPort(ln.Addr().String())
		if err := os.WriteFile(filepath.Join(f.stateDir, portFile), []byte(p+"\n"), 0o600); err != nil {
			f.log.Warn("origin front: can't keep the port for the next start; the connector's target changes then", "err", err)
		}
	}
	old := f.srv
	f.ln, f.listen = ln, listen
	f.srv = &http.Server{Handler: f, ReadHeaderTimeout: headerTimeout}
	go func(srv *http.Server) { _ = srv.Serve(ln) }(f.srv) // ends with ErrServerClosed at Close
	if old != nil {
		go shutdown(old)
	}
	return nil
}

func shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// URL is what the connector targets: http://<listener address>, with a
// wildcard listen address (0.0.0.0, ::) replaced by loopback. "" before Listen.
func (f *Front) URL() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.ln == nil {
		return ""
	}
	ap, err := netip.ParseAddrPort(f.ln.Addr().String())
	if err != nil {
		return "http://" + f.ln.Addr().String()
	}
	a := ap.Addr()
	if a.IsUnspecified() {
		a = netip.MustParseAddr("127.0.0.1")
	}
	return "http://" + netip.AddrPortFrom(a, ap.Port()).String()
}

// Close stops the listener.
func (f *Front) Close() {
	f.mu.Lock()
	srv := f.srv
	f.srv, f.ln, f.listen = nil, nil, ""
	f.mu.Unlock()
	if srv != nil {
		shutdown(srv)
	}
}

// Visitor is the visitor's address as kind's connector reports it ("" when
// it doesn't): Cloudflare's CF-Connecting-IP, which its edge sets on every
// request, or the X-Forwarded-For tailscaled sets to the tailnet address
// (it replaces what the client sent; the last entry, should it ever append).
func Visitor(kind string, h http.Header) string {
	var v string
	switch kind {
	case Cloudflare:
		v = h.Get("CF-Connecting-IP")
	case Tailscale:
		parts := strings.Split(strings.Join(h.Values("X-Forwarded-For"), ","), ",")
		v = parts[len(parts)-1]
	}
	if a, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil {
		return a.Unmap().String()
	}
	return ""
}

// otherHeaders are client-address headers no connector of that kind sets:
// a visitor could send them to forge an address downstream.
var otherHeaders = map[string][]string{
	Cloudflare: {"X-Real-Ip", "True-Client-Ip", "Tailscale-User-Login", "Tailscale-User-Name", "Tailscale-User-Profile-Pic"}, // a Cloudflare visitor never has a tailnet identity (D199)
	Tailscale:  {"CF-Connecting-IP", "CF-Connecting-IPv6", "Cf-Pseudo-IPv4", "True-Client-Ip", "X-Real-Ip"},
}

func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	f.mu.RLock()
	target, sources, token, transport, timing := f.router, f.sources, f.token, f.transport, f.timing
	host := strings.ToLower(strings.TrimSuffix(r.Host, "."))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	known := f.hosts[host] || f.hosts["*."+afterFirstLabel(host)]
	f.mu.RUnlock()
	peer, _ := netip.ParseAddrPort(r.RemoteAddr)
	switch {
	case !allowed(sources, peer.Addr().Unmap()):
		http.Error(w, fmt.Sprintf("Kild: this is the %s tunnel's origin, and %s is not where its connector connects from. "+
			"If the connector runs on another machine, add its address to originSources in the instance's settings.", f.kindName(), peer.Addr()), http.StatusForbidden)
		return
	case target == nil:
		http.Error(w, "Kild: this tunnel is starting and doesn't know its router yet. Try again in a moment.", http.StatusServiceUnavailable)
		return
	case !known:
		http.Error(w, fmt.Sprintf("Kild: %s is not published through this %s tunnel. Publish it through this tunnel in Kild, or open it at the address it is published at.", host, f.kindName()), http.StatusMisdirectedRequest)
		return
	}
	visitor := Visitor(f.kind, r.Header)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host // the router picks the route by Host
			for _, k := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
				if v := pr.In.Header.Get(k); v != "" {
					pr.Out.Header.Set(k, v)
				}
			}
			for _, k := range otherHeaders[f.kind] {
				pr.Out.Header.Del(k)
			}
			pr.Out.Header.Del(router.ExposureHeader)
			pr.Out.Header.Del(router.ClientIPHeader)
			if token != "" {
				pr.Out.Header.Set(router.ExposureHeader, token)
			}
			if visitor != "" {
				pr.Out.Header.Set(router.ClientIPHeader, visitor)
				pr.Out.Header.Set("X-Forwarded-For", visitor)
			}
		},
		Transport:     transport,
		FlushInterval: -1, // log streams and server-sent events go out as written
		ModifyResponse: func(res *http.Response) error {
			if timing { // Add, not Set: the router's and the function's entries stay
				res.Header.Add(router.ServerTimingHeader, router.ServerTiming("kild-front", time.Since(start)))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			f.log.Warn("origin front: the router did not answer", "router", target.String(), "err", err)
			http.Error(w, fmt.Sprintf("Kild: the router at %s did not answer (%v). Check that a router is enabled in Settings › Components and that routerUrl points at its plain-HTTP port.", target, err), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

func (f *Front) kindName() string {
	return map[string]string{Cloudflare: "Cloudflare", Tailscale: "Tailscale"}[f.kind]
}

func afterFirstLabel(h string) string {
	_, rest, _ := strings.Cut(h, ".")
	return rest
}

func allowed(ps []netip.Prefix, a netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
