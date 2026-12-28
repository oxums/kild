package peers

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/tokens"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// This file is every question this server asks another instance. The address was typed by a person
// and the answer may come from anything, so (OWASP's SSRF cheat sheet): the address is judged when
// connecting, after DNS; no redirect is followed; time and size are bounded; what comes back is
// cleaned before it is kept or shown; and a token goes only to the instance it was made on.

// Error explains itself (core/api maps it to a problem document).
type Error struct {
	Status        int
	Code          string
	Title, Detail string
}

func (e *Error) Error() string { return e.Title + ": " + e.Detail }

// CodeOf is the code of an error of this package, "unreachable" for any other.
func CodeOf(err error) string { return codeOf(err) }

// Problem is the API's self-explaining error hook.
func (e *Error) Problem() (int, string, string, string) { return e.Status, e.Code, e.Title, e.Detail }

func fail(status int, code, title, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Title: title, Detail: fmt.Sprintf(format, a...)}
}

// codeOf is an error's code, or "unreachable".
func codeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return "unreachable"
}

const signedOut = "signed_out"

// errEnded is for an access that ended before its time. Whoever else has one renews it, and that ends the owner's.
func errEnded(url string) *Error {
	return fail(409, signedOut, "Signed out over there",
		"%s stopped taking your access before its time was up. You or an admin may have revoked it there. If nobody did, somebody else may have used it: look at %s/tokens and %s/audit for what you do not know, and revoke it. Then choose Sign in again on its card, or run: kild peers login %s", url, url, url, url)
}

func errSignedOut(url string) *Error {
	return fail(409, signedOut, "Signed out over there",
		"%s no longer takes your access: it ran out, or somebody revoked it there. Choose Sign in again on its card, or run: kild peers login %s", url, url)
}

var (
	cgnat = netip.MustParsePrefix("100.64.0.0/10")
	// Cloud metadata services that answer inside ranges people use at home: AWS, Google and Oracle
	// over IPv6, and Alibaba. The others are what outbound.Blocked refuses anyway.
	metadata = []netip.Addr{netip.MustParseAddr("fd00:ec2::254"), netip.MustParseAddr("fd20:ce::254"), netip.MustParseAddr("fd00:c1::a9fe:a9fe"),
		netip.MustParseAddr("100.100.100.200")}
)

// addressError refuses an address when connecting.
type addressError struct{ private, plain bool }

func (e *addressError) Error() string { return "address refused" }

// judge decides about one address. plain: the connection is not encrypted.
func judge(ip netip.Addr, private, plain, loopback bool) error {
	ip = ip.Unmap().WithZone("")
	if loopback && ip.IsLoopback() { // tests
		return nil
	}
	for _, m := range metadata {
		if ip == m {
			return &addressError{}
		}
	}
	own := ip.IsPrivate() || cgnat.Contains(ip)
	switch {
	case own && !private:
		return &addressError{private: true}
	case own:
		return nil
	case outbound.Blocked(ip):
		return &addressError{}
	case plain:
		return &addressError{plain: true}
	}
	return nil
}

type clientKey struct {
	timeout        time.Duration
	private, plain bool
}

// client is kept between questions, so that connections are reused, and made anew when a setting changes.
func (s *Service) client(plain bool) *http.Client {
	k := clientKey{setTimeout.Get(s.cfg, config.Instance), setPrivate.Get(s.cfg, config.Instance), plain}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[k]; c != nil {
		return c
	}
	for old, c := range s.clients {
		if old.plain == plain {
			c.CloseIdleConnections()
			delete(s.clients, old)
		}
	}
	loopback := s.Loopback
	c := outbound.Guarded(k.timeout, "Kild-Peer/1", func(_ string, ip netip.Addr) error {
		return judge(ip, k.private, plain, loopback)
	})
	s.clients[k] = c
	return c
}

// Address is what someone typed, as scheme://host[:port]: https when they said nothing, and
// without the path, because people copy addresses from the browser.
func (s *Service) Address(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	base := ""
	if u, err := outbound.CheckURL(raw, true); err == nil {
		base = tokens.PeerOrigin(u.Scheme + "://" + strings.Replace(u.Host, u.Hostname(), strings.TrimSuffix(u.Hostname(), "."), 1))
	}
	if base == "" {
		return "", fail(422, "bad_address", "This is not an address", "Type the address you open the other Kild's dashboard at, like https://kild.example.com.")
	}
	if u, _ := url.Parse(base); u.Scheme == "http" && !s.Loopback && !setPrivate.Get(s.cfg, config.Instance) {
		return "", fail(422, "needs_https", "It needs https", "Over http anybody on the way could read your access to it. "+httpsHow+" For one in your own network an admin can turn on peers.private_addresses instead.")
	}
	return base, nil
}

// clean makes another instance's words safe to keep and show: one line, no control or direction characters.
func clean(v string, n int) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(v, ""))
	r := []rune(strings.Join(strings.Fields(v), " "))
	if len(r) > n {
		r = append(r[:n-1], '…')
	}
	return string(r)
}

var reTags = regexp.MustCompile(`(?s)<(script|style|head)\b.*?</(script|style|head)>|<[^>]*>`)

// firstWords is the beginning of what something that is no Kild said.
func firstWords(b []byte) string {
	if len(b) > 16<<10 {
		b = b[:16<<10]
	}
	if m := regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`).FindSubmatch(b); m != nil {
		if t := clean(string(m[1]), 80); t != "" {
			return t
		}
	}
	return clean(reTags.ReplaceAllString(string(b), " "), 80)
}

type question struct {
	method, path string
	header       map[string]string
	in, out      any
}

// ask sends one question to the instance at base and reads the answer into q.out.
func (s *Service) ask(ctx context.Context, base string, q question) error {
	var body io.Reader
	if q.in != nil {
		b, err := json.Marshal(q.in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, q.method, base+q.path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range q.header {
		req.Header.Set(k, v)
	}
	res, err := s.client(strings.HasPrefix(base, "http://")).Do(req)
	if err != nil {
		return s.unreachable(ctx, base, err)
	}
	defer func() { _ = res.Body.Close() }()
	most := int64(setMaxAnswer.Get(s.cfg, config.Instance))
	b, err := io.ReadAll(io.LimitReader(res.Body, most+1))
	if err != nil {
		return s.unreachable(ctx, base, err)
	}
	if int64(len(b)) > most {
		return fail(502, "too_big", "The answer is too long", "%s sent more than %d bytes, so this server stopped reading (peers.max_answer_bytes). A Kild never does that here: check that the address is right.", base, most)
	}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		to := "somewhere else"
		if u, err := url.Parse(res.Header.Get("Location")); err == nil && u.Host != "" {
			to = clean(u.Scheme+"://"+u.Host, 120)
		}
		return fail(502, "redirect", "It sends visitors elsewhere", "%s answers with a redirect to %s. Kild does not follow it, because your access would go along. If that is where your Kild lives, use that address; if it is a login page in front of Kild (Cloudflare Access, oauth2-proxy), let /v1/ through it.", base, to)
	}
	if res.StatusCode < 300 {
		if q.out == nil {
			return nil
		}
		if json.Unmarshal(b, q.out) != nil {
			return notKild(base, res.Status, b)
		}
		return nil
	}
	var p struct{ Title, Detail, Code, Error, Kild_what, Kild_why, Kild_fix string } //nolint:revive // JSON names
	if json.Unmarshal(b, &p) != nil || p.Code == "" && p.Error == "" {
		return notKild(base, res.Status, b)
	}
	if p.Error != "" { // RFC 6749 5.2, with Kild's own words
		return fail(502, clean(p.Error, 60), "The other instance refused", "%s: %s. %s Fix: %s", base, clean(p.Kild_what, 200), clean(p.Kild_why, 300), clean(p.Kild_fix, 300))
	}
	if res.StatusCode == http.StatusUnauthorized {
		return errSignedOut(base)
	}
	code := "refused"
	if res.StatusCode == http.StatusNotFound {
		code = "no_route" // a Kild of another version, more often than not
	}
	return fail(502, code, "The other instance refused", "%s answered: %s. %s", base, clean(p.Title, 200), clean(p.Detail, 400))
}

// Ask sends one question to the Kild at base. Signing people in across instances (core/sso, core/peerauth)
// goes through it too, so that there is one set of rules for talking to another one.
func (s *Service) Ask(ctx context.Context, method, base, path string, in, out any) error {
	return s.ask(ctx, base, question{method: method, path: path, in: in, out: out})
}

// Client is for what speaks HTTP to the Kild at base itself, like a token request. The same rules hold.
func (s *Service) Client(base string) *http.Client {
	return s.client(strings.HasPrefix(base, "http://"))
}

// Clean is another machine's words, safe to keep and show.
func Clean(v string, n int) string { return clean(v, n) }

// IsInstance says whether v is the id of an instance.
func IsInstance(v string) bool { return reInstance.MatchString(v) }

func notKild(base, status string, b []byte) error {
	said := firstWords(b)
	if said == "" {
		said = "nothing readable"
	}
	return fail(502, "not_kild", "Something else answers there", "%s answered %s, but not as Kild: “%s”. Check the address. If a login page or a proxy stands in front of Kild, let /v1/ through it.", base, clean(status, 40), said)
}

// httpsHow: a domain that points at the server gets a certificate for the app that has it. The dashboard's port speaks plain http.
const httpsHow = "Serve that Kild at an https address: through Cloudflare Tunnel or Tailscale (there: Settings › Networking › Publishing, or kild publish kild), or behind a web server of yours that has a certificate."

// reNoCert is what a server says that has no certificate for the name it is asked for: Caddy the first, Cloudflare the last.
var reNoCert = regexp.MustCompile(`remote error: tls: (internal error|unrecognized name|handshake failure)`)

// unreachable says in words why no answer came.
func (s *Service) unreachable(ctx context.Context, base string, err error) error {
	u, _ := url.Parse(base)
	host := u.Hostname()
	var ae *addressError
	var dns *net.DNSError
	var ne net.Error
	var ce *tls.CertificateVerificationError
	var rh tls.RecordHeaderError
	switch {
	case ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
		return ctx.Err()
	case errors.As(err, &ae) && ae.private:
		return fail(422, "private_address", "It is in a private network", "%s is a private address, and this server does not ask those unless an admin allows it: turn on peers.private_addresses in Settings, or run: kild config set peers.private_addresses true", host)
	case errors.As(err, &ae) && ae.plain:
		return fail(422, "needs_https", "It needs https", "%s is on the internet, and over http anybody on the way could read your access to it. "+httpsHow, host)
	case errors.As(err, &ae):
		return fail(422, "address_refused", "This server does not ask that address", "%s leads to this machine itself or to a reserved address (loopback, link-local, a cloud's metadata service). Use the address other machines reach that Kild at.", host)
	case errors.As(err, &ce):
		return fail(502, "bad_certificate", "Its certificate is not trusted", "%s: %s. "+httpsHow+" If you use your own authority, add it to the ones this server trusts.", host, clean(ce.Err.Error(), 200))
	case errors.As(err, &rh) || errors.Is(err, http.ErrSchemeMismatch):
		return fail(502, "not_tls", "It does not speak https", "%s answers on this port without encryption, as Kild's own port does. "+httpsHow, host)
	case reNoCert.MatchString(err.Error()):
		return fail(502, "no_certificate", "It has no certificate for this name", "%s answers, but has no certificate for this name (%s). Those that Kild gets by itself are for your apps, not for its dashboard. "+httpsHow, host, reNoCert.FindString(err.Error()))
	case errors.As(err, &dns) && dns.IsNotFound:
		return fail(502, "no_such_name", "There is no such name", "DNS knows no %s. Check the spelling, and that its domain still points at it.", host)
	case errors.As(err, &ne) && ne.Timeout():
		return fail(502, "timeout", "No answer in time", "%s did not answer this server within %s (peers.timeout). It may be down, or a firewall drops the packets. On that server: sudo systemctl status kild", host, setTimeout.Get(s.cfg, config.Instance))
	case errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(strings.ToLower(err.Error()), "refused"):
		return fail(502, "connection_refused", "Nothing listens there", "%s refuses the connection: Kild is not running, or it listens on another port. On that server: sudo systemctl status kild", host)
	}
	return fail(502, "unreachable", "It cannot be reached", "This server could not talk to %s: %s. On that server: sudo systemctl status kild", host, clean(err.Error(), 200))
}

// Health is what every Kild says to anybody.
type Health struct {
	Status   string `json:"status"`
	Version  string `json:"version"`
	Instance string `json:"instance"`
}

var reInstance = regexp.MustCompile(`^ins_[a-z0-9]{26}$`)

// health asks who is at base. No token is sent.
func (s *Service) health(ctx context.Context, base string) (*Health, error) {
	var h Health
	if err := s.ask(ctx, base, question{method: http.MethodGet, path: "/v1/health", out: &h}); err != nil {
		return nil, err
	}
	h.Version = clean(h.Version, 64)
	if h.Status != "ok" || h.Version == "" {
		return nil, notKild(base, "200 OK", nil)
	}
	if h.Instance != "" && !reInstance.MatchString(h.Instance) {
		return nil, notKild(base, "200 OK", []byte(h.Instance))
	}
	return &h, nil
}

// is asks who is at base and refuses anybody but instance. Every token waits for it.
func (s *Service) is(ctx context.Context, base, instance string) (*Health, error) {
	h, err := s.health(ctx, base)
	if err != nil {
		return nil, err
	}
	if h.Instance == "" {
		return h, fail(502, "too_old", "It is too old for this", "%s runs Kild %s, which knows nothing of Instances pages. Update it there: sudo kild update", base, h.Version)
	}
	if h.Instance != instance {
		return h, fail(502, "changed", "Another Kild answers there", "%s is not the instance that was added: it was installed anew, or the address belongs to another machine now. Nothing of yours was sent to it. If that is right, remove this one and add it again.", base)
	}
	return h, nil
}
