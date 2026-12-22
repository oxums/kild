package caddy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	caddyv2 "github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/caddyserver/caddy/v2/modules/caddytls"
	"github.com/caddyserver/certmagic"

	rules "github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Certificates of a router on another machine than the core (D356). One router
// asks the CA, and the others get what it got: a visitor or the CA may reach any
// of them, and each one asking for itself would spend the CA's rate limits.
//
//   - RouteSnapshot.certificates are kept in memory (certStore) and picked per
//     handshake by the tls.get_certificate.kild module. They never enter Caddy's
//     config, so a renewal reloads nothing and closes no connection.
//   - With RouteSnapshot.challenge_upstream every host is served that way, and
//     kild_challenge passes the CA's HTTP challenges on to the router that asks.
//     TLS-ALPN challenges cannot be passed on (TlsPolicy.no_tls_alpn).
//   - ExportCertificates hands out what this router has, for the others.
//
// Keys are in this memory and in routes.json (0600), the last table a router
// starts from when the core cannot be reached. Both hold only the last table.

func init() {
	caddyv2.RegisterModule(pushedManager{})
	caddyv2.RegisterModule(noIssuer{})
	caddyv2.RegisterModule(neverIssue{})
	caddyv2.RegisterModule(challengeHandler{})
}

func passesChallenges(s *ingressv1.RouteSnapshot) bool { return s.GetChallengeUpstream() != "" }

// pushedHost reports whether host h of rt is served with a certificate from
// the core: on a machine that asks for none, all but the hosts a certificate
// uploaded for the route covers.
func pushedHost(s *ingressv1.RouteSnapshot, rt *ingressv1.HttpRoute, h string) bool {
	t := rt.GetTls()
	if tlsOff(rt) {
		return false
	}
	if t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && t.GetCertificatePem() != "" && rules.Covers(certNames(t.GetCertificatePem()), h) {
		return false
	}
	return passesChallenges(s) || t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && t.GetCertificatePem() == ""
}

// ---- the store ----

// certStore is what one table's certificates come to, by host. It is replaced
// as a whole with the next table, so a key that table does not carry is gone.
type certStore struct {
	want  map[string]bool               // hosts served from here, lower case
	certs map[string][]*tls.Certificate // host of want → certificates for it, the longest valid first
	bad   map[string]string             // host of want → why the certificate sent for it cannot be used
}

// newCertStore indexes s. What is wrong with a certificate is said without
// quoting the parser, whose errors may repeat what they were given.
func newCertStore(s *ingressv1.RouteSnapshot) *certStore {
	st := &certStore{want: map[string]bool{}, certs: map[string][]*tls.Certificate{}, bad: map[string]string{}}
	for _, rt := range s.GetHttpRoutes() {
		for _, h := range rt.Hosts {
			if pushedHost(s, rt, h) {
				st.want[strings.ToLower(h)] = true
			}
		}
	}
	if passesChallenges(s) {
		for _, rt := range s.GetL4Routes() {
			if rt.TlsTerminate {
				st.want[strings.ToLower(rt.ServerName)] = true
			}
		}
	}
	names := map[string][]*tls.Certificate{} // by the names in the certificate itself
	for _, hc := range s.GetCertificates() {
		c, why := readCert(hc)
		var covers []string
		if c != nil {
			covers = c.Leaf.DNSNames
			for _, n := range covers {
				n = strings.ToLower(n)
				names[n] = append(names[n], c)
			}
		}
		for _, h := range hc.Hosts {
			if c != nil {
				if rules.Covers(covers, h) {
					continue
				}
				why = "the certificate the server sent for it is for other names (" + strings.Join(covers, ", ") + ")"
			}
			for w := range st.want {
				if rules.Covers([]string{h}, w) {
					st.bad[w] = why
				}
			}
		}
	}
	for h := range st.want {
		cs := slices.Clone(names[h])
		if w := wildcardOf(h); w != "" {
			cs = append(cs, names[w]...)
		}
		if len(cs) == 0 {
			continue
		}
		slices.SortStableFunc(cs, func(a, b *tls.Certificate) int { return b.Leaf.NotAfter.Compare(a.Leaf.NotAfter) })
		st.certs[h] = cs
		delete(st.bad, h) // another one serves it
	}
	return st
}

// wildcardOf is the wildcard name that covers h, "" when none can.
func wildcardOf(h string) string {
	if _, rest, ok := strings.Cut(h, "."); ok && !strings.HasPrefix(h, "*.") {
		return "*." + rest
	}
	return ""
}

func readCert(hc *ingressv1.HostCertificate) (*tls.Certificate, string) {
	b, _ := pem.Decode([]byte(hc.CertificatePem))
	if b == nil {
		return nil, "the certificate the server sent for it is not PEM text"
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, "the certificate the server sent for it cannot be read"
	}
	c, err := tls.X509KeyPair([]byte(hc.CertificatePem), []byte(hc.PrivateKeyPem))
	if err != nil {
		return nil, "the private key the server sent with its certificate does not belong to it, or is damaged"
	}
	c.Leaf = leaf
	return &c, ""
}

func (s *certStore) wants(host string) bool { return s != nil && s.want[strings.ToLower(host)] }

// pick finds the certificate for a handshake: only for the table's own hosts.
func (s *certStore) pick(hello *tls.ClientHelloInfo) *tls.Certificate {
	if s == nil {
		return nil
	}
	name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	cs := s.certs[name]
	if len(cs) == 0 {
		cs = s.certs[wildcardOf(name)] // a route for *.example.com
	}
	for _, c := range cs {
		if hello.SupportsCertificate(c) == nil {
			return c
		}
	}
	if len(cs) > 0 {
		return cs[0]
	}
	return nil
}

// state says whether host has a certificate to serve, else why not; broken
// tells one that will not come right by waiting.
func (s *certStore) state(host string, now time.Time) (ready, broken bool, msg string) {
	h := strings.ToLower(host)
	if why := s.bad[h]; why != "" {
		return false, true, why + ". On the server, open the domain and renew or upload its certificate; it is sent here by itself"
	}
	cs := s.certs[h]
	switch {
	case len(cs) == 0:
		return false, false, "waiting for its certificate from the server; plain HTTP redirects to HTTPS, which works once it is here"
	case now.After(cs[0].Leaf.NotAfter):
		return false, false, "its certificate expired on " + cs[0].Leaf.NotAfter.UTC().Format(time.DateOnly) + " and the server has sent no newer one: look at the domain on the server, and whether this machine is connected"
	case now.Before(cs[0].Leaf.NotBefore):
		return false, false, "its certificate is valid only from " + cs[0].Leaf.NotBefore.UTC().Format(time.RFC3339) + ": check this machine's clock"
	}
	return true, false, ""
}

// ---- Caddy's side ----

// pushedPolicy is the automation policy for hosts (nil: every name) whose
// certificates only ever come from the store.
func pushedPolicy(hosts []string) obj {
	p := obj{"get_certificate": []any{obj{"via": "kild"}}, "issuers": []any{obj{"module": "kild_none"}}}
	if len(hosts) > 0 {
		p["subjects"] = hosts
	}
	return p
}

// pushedManager is tls.get_certificate.kild.
type pushedManager struct{}

func (pushedManager) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "tls.get_certificate.kild", New: func() caddyv2.Module { return new(pushedManager) }}
}

func (pushedManager) GetCertificate(_ context.Context, hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if r := active.Load(); r != nil {
		return r.pushed.Load().pick(hello), nil
	}
	return nil, nil
}

// noIssuer is tls.issuance.kild_none, and neverIssue tls.permission.kild_never:
// a policy that names a manager has on-demand issuance on as well, and without
// an issuer of its own it would ask Let's Encrypt.
type noIssuer struct{}

func (noIssuer) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "tls.issuance.kild_none", New: func() caddyv2.Module { return new(noIssuer) }}
}

func (noIssuer) IssuerKey() string { return "kild-none" }

func (noIssuer) Issue(context.Context, *x509.CertificateRequest) (*certmagic.IssuedCertificate, error) {
	return nil, errors.New("certificates for this host come from the server, so this router asks for none")
}

type neverIssue struct{}

func (neverIssue) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "tls.permission.kild_never", New: func() caddyv2.Module { return new(neverIssue) }}
}

func (neverIssue) CertificateAllowed(_ context.Context, name string) error {
	return fmt.Errorf("%w: certificates here come from the server or are asked for by name, never for %s on demand", caddytls.ErrPermissionDenied, name)
}

// httpsRedirect is Caddy's own redirect to HTTPS, as a route.
func httpsRedirect(hosts []string) obj {
	return obj{"match": []any{obj{"host": hosts}}, "terminal": true, "handle": []any{obj{"handler": "static_response", "status_code": 308, "close": true,
		"headers": obj{"Location": []string{"https://{http.request.host}{http.request.uri}"}}}}}
}

// ---- challenges ----

const (
	challengePath = "/.well-known/acme-challenge/"
	// challengeMark is on a challenge passed on, so two routers that name each other do not pass it back and forth.
	challengeMark = "X-Kild-Challenge"
)

// challengeToken is what RFC 8555 (8.3) allows as a token: base64url.
var challengeToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

func (c *Config) challengeRoute(hosts []string, upstream string) obj {
	ms, size := c.ChallengeTimeoutMillis, c.ChallengeMaxBytes
	if ms <= 0 { // an instance saved before the setting: its schema default
		ms = 10_000
	}
	if size <= 0 {
		size = 16_384
	}
	return obj{"match": []any{obj{"host": hosts, "path": []string{challengePath + "*"}, "method": []string{http.MethodGet}}}, "terminal": true,
		"handle": []any{obj{"handler": "kild_challenge", "upstream": upstream, "timeout": dur(ms), "max_bytes": size}}}
}

var challengeWarned atomic.Int64 // when the last failure was logged

// challengeHandler is http.handlers.kild_challenge. It asks the router that
// asked the CA for the answer, with the visitor's Host, and passes back the
// status, the type, a redirect and a short body: nothing else of the request
// goes out and nothing else of the answer comes in.
type challengeHandler struct {
	Upstream string           `json:"upstream"`
	Timeout  caddyv2.Duration `json:"timeout"`
	MaxBytes int64            `json:"max_bytes"`

	client *http.Client
}

func (challengeHandler) CaddyModule() caddyv2.ModuleInfo {
	return caddyv2.ModuleInfo{ID: "http.handlers.kild_challenge", New: func() caddyv2.Module { return new(challengeHandler) }}
}

func (h *challengeHandler) Provision(caddyv2.Context) error {
	h.client = &http.Client{Timeout: time.Duration(h.Timeout), Transport: &http.Transport{DisableKeepAlives: true}, // no Proxy: the machine's own settings are for other traffic
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return nil
}

func (h *challengeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, _ caddyhttp.Handler) error {
	say := func(status int, text string) error {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_, err := io.WriteString(w, "Kild: "+text+"\n")
		return err
	}
	token := strings.TrimPrefix(r.URL.Path, challengePath)
	if !challengeToken.MatchString(token) {
		return say(http.StatusNotFound, "this is not a certificate challenge.")
	}
	if r.Header.Get(challengeMark) != "" {
		return say(http.StatusLoopDetected, "this certificate challenge was passed on once already: the router it was sent to passes challenges on as well.")
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+h.Upstream+challengePath+token, nil)
	if err != nil {
		return caddyhttp.Error(http.StatusBadGateway, fmt.Errorf("pass on a certificate challenge to %q: %w", h.Upstream, err))
	}
	req.Host = r.Host
	req.Header.Set("User-Agent", r.UserAgent())
	req.Header.Set(challengeMark, "1")
	res, err := h.client.Do(req)
	if err == nil {
		defer func() { _ = res.Body.Close() }()
		var body []byte
		if body, err = io.ReadAll(io.LimitReader(res.Body, h.MaxBytes+1)); err == nil && int64(len(body)) > h.MaxBytes {
			err = fmt.Errorf("the answer is longer than %d bytes (challengeMaxBytes)", h.MaxBytes)
		}
		if err == nil {
			for _, k := range []string{"Content-Type", "Location"} {
				if v := res.Header.Get(k); v != "" {
					w.Header().Set(k, v)
				}
			}
			w.WriteHeader(res.StatusCode)
			_, err = w.Write(body)
			return err
		}
	}
	if r.Context().Err() != nil {
		return nil // whoever asked is gone
	}
	// One line per timeout: anyone can send these requests.
	now, last := time.Now(), challengeWarned.Load()
	if a := active.Load(); a != nil && now.UnixNano()-last > int64(h.Timeout) && challengeWarned.CompareAndSwap(last, now.UnixNano()) {
		a.env.Logger.Warn("a certificate challenge did not reach the router that asked for the certificate, so its issue or renewal fails until it does. Check that this machine reaches that address",
			"host", r.Host, "router", h.Upstream, "err", err)
	}
	return say(http.StatusBadGateway, "the certificate challenge for this host could not be passed on. The router's log says why.")
}

// ---- handing them out ----

func (r *router) ExportCertificates(_ context.Context, req *connect.Request[ingressv1.ExportCertificatesRequest]) (*connect.Response[ingressv1.ExportCertificatesResponse], error) {
	r.mu.Lock()
	snap, storage := r.snapshot, r.storage()
	r.mu.Unlock()
	inTable := map[string]bool{}
	uploaded := map[string][]*ingressv1.TlsPolicy{} // host → the certificates uploaded for its routes
	for _, rt := range snap.HttpRoutes {
		if tlsOff(rt) {
			continue
		}
		t := rt.GetTls()
		for _, h := range rt.Hosts {
			h = strings.ToLower(h)
			inTable[h] = true
			if t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && t.GetCertificatePem() != "" {
				uploaded[h] = append(uploaded[h], t)
			}
		}
	}
	for _, rt := range snap.L4Routes {
		if rt.TlsTerminate {
			inTable[strings.ToLower(rt.ServerName)] = true
		}
	}
	res := &ingressv1.ExportCertificatesResponse{}
	seen := map[string]bool{}
	now := time.Now()
	for _, h := range req.Msg.Hosts {
		if h = strings.ToLower(h); !inTable[h] {
			continue
		}
		var best *ingressv1.HostCertificate
		for _, t := range uploaded[h] {
			if hc, leaf := exported(t.CertificatePem, t.PrivateKeyPem); hc != nil && rules.Covers(leaf.DNSNames, h) {
				best = hc
				break
			}
		}
		if best == nil {
			best = storedCert(storage, h, now)
		}
		if best != nil && !seen[best.CertificatePem] {
			seen[best.CertificatePem] = true
			res.Certificates = append(res.Certificates, best)
		}
	}
	return connect.NewResponse(res), nil
}

// exported is a chain and key as the core gets them; nil when they do not
// belong together.
func exported(chain, key string) (*ingressv1.HostCertificate, *x509.Certificate) {
	c, _ := readCert(&ingressv1.HostCertificate{CertificatePem: chain, PrivateKeyPem: key})
	if c == nil {
		return nil, nil
	}
	return &ingressv1.HostCertificate{Hosts: c.Leaf.DNSNames, CertificatePem: chain, PrivateKeyPem: key, NotAfterMs: c.Leaf.NotAfter.UnixMilli()}, c.Leaf
}

// storedCert is the newest valid certificate for host in Caddy's storage,
// whichever CA it is from: after a change of CA the old one's directory stays.
// The files of a renewal are replaced one by one, so a chain may be read with
// the key of the one before: such a pair is left out, and there again next time.
func storedCert(storage, host string, now time.Time) *ingressv1.HostCertificate {
	var best *ingressv1.HostCertificate
	var since time.Time
	for _, name := range []string{host, wildcardOf(host)} {
		if name == "" {
			continue
		}
		for _, crt := range certFile(storage, name) {
			chain, err := os.ReadFile(crt)
			if err != nil {
				continue
			}
			key, err := os.ReadFile(strings.TrimSuffix(crt, filepath.Ext(crt)) + ".key")
			if err != nil {
				continue
			}
			hc, leaf := exported(string(chain), string(key))
			if hc == nil || now.After(leaf.NotAfter) || !rules.Covers(leaf.DNSNames, host) || best != nil && !leaf.NotBefore.After(since) {
				continue
			}
			best, since = hc, leaf.NotBefore
		}
	}
	return best
}

var (
	_ certmagic.Manager           = pushedManager{}
	_ certmagic.Issuer            = noIssuer{}
	_ caddytls.OnDemandPermission = neverIssue{}
	_ caddyv2.Provisioner         = (*challengeHandler)(nil)
	_ caddyhttp.MiddlewareHandler = (*challengeHandler)(nil)
)
