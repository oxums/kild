package link

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/net/http/httpproxy"
)

// The way in through the dashboard's own address (D425). A WebSocket carries the
// bytes a connection to the node port would: TLS 1.3 with the pinned root and
// the node's certificate runs inside it unchanged. Whatever stands in between
// (Cloudflare, a reverse proxy, a company's proxy) sees noise and can change
// nothing. All it can do is cut the connection.
const (
	// Path is where the API takes nodes in. A proxy that asks for a login has to let it through.
	Path = "/v1/node-link"

	subprotocol = "kild-node.v1"
	copySize    = 32 << 10
)

// Codes of the problems Kild itself answers on Path.
const (
	CodeClosed  = "node_link_closed"
	CodeOff     = "node_link_off"
	CodeUpgrade = "upgrade_required"
	CodeBrowser = "node_link_browser"
)

// HTTPS reports whether a complete address (Address) is dialled as the
// dashboard is, and not on the node port.
func HTTPS(addr string) bool { return strings.Contains(addr, "://") }

// The ways a machine connects by. A person picks one for it, and neither the
// machine nor the server changes that alone (D426).
const (
	ViaTCP       = "tcp"       // straight to the node port: faster
	ViaHTTP      = "http"      // through the dashboard's address: no open port needed
	ViaTailscale = "tailscale" // TCP to the server's address on the tailnet both are on (D463)
)

// Word is a way's name for people.
func Word(via string) string {
	if via == ViaTailscale {
		return "Tailscale"
	}
	return strings.ToUpper(via)
}

// Under is how a way's connections are made.
func Under(via string) string {
	if via == ViaTailscale {
		return ViaTCP
	}
	return via
}

// Tailnet: an IP address in the ranges Tailscale gives out. Providers use the one for
// IPv4 too, so it only says where to look: tailscaled knows.
func Tailnet(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && (tailnet4.Contains(a.Unmap()) || tailnet6.Contains(a))
}

var tailnet4, tailnet6 = netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")

// TailnetRule is what the access controls of a tailnet need under grants to let its
// machines reach the server.
func TailnetRule(host, port string) string {
	return `{"src": ["*"], "dst": ["` + host + `"], "ip": ["tcp:` + port + `"]}`
}

// Via is the way an address (Address) leads.
func Via(addr string) string {
	if HTTPS(addr) {
		return ViaHTTP
	}
	return ViaTCP
}

// Only are the addresses that lead one way, each once.
func Only(via string, addrs []string) []string {
	var out []string
	for _, a := range addrs {
		if Via(a) == Under(via) && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// carried is a connection inside a WebSocket.
type carried struct {
	net.Conn
	far   net.Addr
	grace time.Duration
	cut   func()
}

func (c *carried) RemoteAddr() net.Addr { return c.far }

// Close lets what was written arrive, for no longer than grace: a far end that
// reads nothing would keep the WebSocket for ever.
func (c *carried) Close() error {
	time.AfterFunc(c.grace, c.cut)
	return c.Conn.Close()
}

// addr is an address that is only shown.
type addr string

func (addr) Network() string  { return "https" }
func (a addr) String() string { return string(a) }

// carry makes ws a plain connection. Not websocket.NetConn: that one closes when
// a deadline passes during a read, which is how net/http takes a connection over.
func carry(ws *websocket.Conn, far net.Addr, grace time.Duration) net.Conn {
	near, inner := net.Pipe()
	ws.SetReadLimit(-1) // copied through a fixed buffer, whatever a proxy makes of the messages
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer func() { _ = inner.Close(); cancel() }()
		buf := make([]byte, copySize)
		for {
			kind, r, err := ws.Reader(ctx)
			if err != nil || kind != websocket.MessageBinary {
				_ = ws.CloseNow()
				return
			}
			if _, err := io.CopyBuffer(inner, r, buf); err != nil {
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, copySize)
		for {
			n, err := inner.Read(buf)
			if n > 0 && err == nil {
				err = ws.Write(ctx, websocket.MessageBinary, buf[:n])
			}
			if err != nil {
				_ = inner.Close()                               // ends the copy above
				_ = ws.Close(websocket.StatusNormalClosure, "") // what was written still arrives
				return
			}
		}
	}()
	return &carried{near, far, grace, cancel}
}

// Upgrades reports whether a request asks for a WebSocket, and whether it did
// before a proxy dropped the headers that say so (nginx unless told otherwise).
func Upgrades(r *http.Request) (asks, dropped bool) {
	asks = strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	return asks, !asks && r.Header.Get("Sec-WebSocket-Key") != ""
}

// AcceptHTTPS turns a request on Path into the connection it carries; far is who
// the proxies say sent it, and grace how long the last bytes may take once the
// connection is closed. A request that is refused has its answer already.
func AcceptHTTPS(w http.ResponseWriter, r *http.Request, far net.Addr, grace time.Duration) (net.Conn, error) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{subprotocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, err
	}
	return carry(ws, far, grace), nil
}

// ProxyFromEnvironment is what HTTPS_PROXY and NO_PROXY say to this process.
func ProxyFromEnvironment() (proxy, none string) {
	c := httpproxy.FromEnvironment()
	return c.HTTPSProxy, c.NoProxy
}

// proxyFor is the proxy of a company that this machine gets out through, if any.
func proxyFor(r *http.Request) (*url.URL, error) {
	c := httpproxy.FromEnvironment()
	bad := c.HTTPSProxy != "" && !readable(c.HTTPSProxy)
	if bad {
		c.HTTPSProxy = "http://proxy" // NO_PROXY may still leave it out
	}
	u, err := c.ProxyFunc()(r.URL)
	if u != nil && bad {
		return nil, says(r.URL.Scheme+"://"+r.URL.Host, "proxy", "HTTPS_PROXY on this machine cannot be read as an address. It looks like http://user:password@proxy.example.com:3128. "+
			"In the password write a space as %%20, / as %%2F, # as %%23, ? as %%3F and %% as %%25")
	}
	return u, err
}

// readable: from an address that is not, Go goes on without a word, or takes a piece of it.
func readable(proxy string) bool {
	if !strings.Contains(proxy, "://") {
		proxy = "http://" + proxy
	}
	u, err := url.Parse(proxy)
	return err == nil && u.Host != "" && u.RawQuery+u.Fragment+strings.Trim(u.Path, "/") == ""
}

// https opens the outer half: HTTPS as any program speaks it, with this
// machine's own list of authorities and its HTTPS_PROXY, then a WebSocket.
func (d *Dialer) https(ctx context.Context, base string) (net.Conn, error) {
	tr := &http.Transport{Proxy: proxyFor, DialContext: dialOutside, TLSClientConfig: d.Outer.Clone(), DisableKeepAlives: true,
		OnProxyConnectResponse: func(_ context.Context, proxy *url.URL, _ *http.Request, res *http.Response) error {
			switch res.StatusCode {
			case http.StatusOK:
				return nil
			case http.StatusProxyAuthRequired:
				return says(base, "proxy", "the HTTP proxy %s of this machine (HTTPS_PROXY) wants a name and a password, or did not take the ones it got. Write them into its address: HTTPS_PROXY=http://user:password@%s. Or leave the proxy out for this name: NO_PROXY=%s",
					proxy.Host, proxy.Host, hostOf(base))
			}
			return says(base, "proxy", "the HTTP proxy %s of this machine (HTTPS_PROXY) answered %s instead of connecting to %s. Let it pass there, or leave the proxy out for this name: NO_PROXY=%s",
				proxy.Host, status(res), base, hostOf(base))
		}}
	hc := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Path == Path && len(via) < 4 && (req.URL.Scheme == "https" || req.URL.Host == via[0].URL.Host) { // from http to https, or to the name it moved to
			return nil
		}
		return http.ErrUseLastResponse // a login page, or a machine in this one's network that is nobody's business
	}}
	ws, res, err := websocket.Dial(ctx, base+Path, &websocket.DialOptions{HTTPClient: hc, HTTPHeader: http.Header{"User-Agent": {"kild-agent"}},
		Subprotocols: []string{subprotocol}, CompressionMode: websocket.CompressionDisabled})
	var refused *DialError
	switch {
	case err == nil:
		return carry(ws, addr(base), d.limit()), nil
	case errors.As(err, &refused):
		return nil, refused
	case res != nil:
		return nil, answered(base, res)
	}
	return nil, dialError(base, err)
}

func hostOf(base string) string {
	if u, err := url.Parse(base); err == nil {
		return u.Hostname()
	}
	return base
}

func says(addr, kind, format string, a ...any) *DialError {
	return &DialError{Addr: addr, Kind: kind, Err: fmt.Errorf(format, a...), whole: true}
}

// cfCode finds Cloudflare's own error number in its page.
var cfCode = regexp.MustCompile(`(?i)error(?: code)?:?\s*(1\d{3})\b`)

const onlyPath = "Only that path opens, and Kild proves every machine there with its own certificates"

// answered explains an answer that is no WebSocket: something in front of Kild
// wants a login, checks for browsers or is broken, or Kild itself says no.
func answered(base string, res *http.Response) *DialError {
	body, _ := io.ReadAll(res.Body)
	var problem struct{ Code, Detail string }
	if strings.Contains(res.Header.Get("Content-Type"), "problem+json") && json.Unmarshal(body, &problem) == nil {
		switch problem.Code {
		case CodeUpgrade:
			return says(base, "upgrade", "the proxy in front of %s does not pass WebSockets on, which the dashboard's live updates need too. "+
				`nginx: add proxy_http_version 1.1; proxy_set_header Upgrade $http_upgrade; proxy_set_header Connection "upgrade"; to its location. Cloudflare: turn WebSockets on under Network`, base)
		case CodeClosed:
			return says(base, "closed", "Kild at %s takes in no machine right now: it has no node, and no join command that still works. Get a new command on the server from Settings, Nodes, Add a node (or: kild nodes add)", base)
		case CodeOff:
			return says(base, "off", "Kild at %s takes in nodes over TCP only. Use --via tcp with the server's direct address, or turn HTTP on there: kild config set cluster.https.enabled true", base)
		case "not_found":
			return says(base, "old", "Kild at %s is too old to take in nodes over HTTP. Update the server first: sudo kild update", base)
		}
	}
	to, _ := res.Location()
	number := cfCode.FindStringSubmatch(string(body))
	cloudflare := strings.EqualFold(res.Header.Get("Server"), "cloudflare")
	code := ""
	if cloudflare && number != nil {
		code = " (error " + number[1] + ")"
	}
	switch s := res.StatusCode; {
	case to != nil && to.Path == Path:
		return says(base, "notkild", "%s only sends machines on, to %s://%s. If this Kild is there now, use that address. Otherwise look at the redirects of the proxy in front of it", base, to.Scheme, to.Host)
	case to != nil && (strings.HasSuffix(to.Hostname(), ".cloudflareaccess.com") || strings.HasPrefix(to.Path, "/cdn-cgi/access/")),
		strings.Contains(strings.ToLower(res.Header.Get("Www-Authenticate")), "cloudflare-access"):
		return says(base, "access", "Cloudflare Access asks for a sign-in at %s, which a machine cannot do. In Cloudflare open Zero Trust, Access controls, Applications, edit the one for %s and add the public path %s. "+onlyPath, base, hostOf(base), Path)
	case res.Header.Get("Cf-Mitigated") == "challenge":
		return says(base, "challenge", "Cloudflare answers %s with a check for browsers, which a machine cannot pass. In Cloudflare open Security, Security rules, and skip the checks for the path %s. "+
			"Bot Fight Mode knows no exceptions: turn it off in Security, Settings", base, Path)
	case cloudflare && s == http.StatusForbidden:
		return says(base, "blocked", "Cloudflare's firewall turned this machine away at %s%s. In Cloudflare, Security, Analytics, Events names the rule. Skip it for the path %s", base, code, Path)
	case s == http.StatusTooManyRequests:
		return says(base, "limited", "%s answered that too many requests came%s. Wait a minute. If it stays, leave the path %s out of the rate limit in front of Kild", base, code, Path)
	case to != nil, s == http.StatusUnauthorized:
		where := ""
		if to != nil {
			where = " at " + to.Host
		}
		return says(base, "login", "%s asks for a login%s first, which a machine cannot do. Let the path %s through without one in the proxy in front of Kild. "+onlyPath, base, where, Path)
	case s == 530:
		return says(base, "down", "Cloudflare has no connection to the server behind %s%s. On the server check that its tunnel runs: kild doctor", base, code)
	case s >= 500:
		return says(base, "down", "%s answers, but what stands in front cannot reach Kild (%s). On the server check that Kild and its proxy run: kild doctor", base, status(res))
	}
	return says(base, "notkild", "%s answered %s, and not as Kild does. Use the address you open the dashboard with", base, status(res))
}

// status leaves out the words behind the number: they are the other side's, of
// any length.
func status(res *http.Response) string {
	return strings.TrimSpace(fmt.Sprint(res.StatusCode, " ", http.StatusText(res.StatusCode)))
}

// notReached explains a dashboard's address nobody answered at.
func notReached(e *DialError) string {
	host, s := hostOf(e.Addr), e.Err.Error()
	var cert x509.CertificateInvalidError
	switch {
	case e.Kind == "pin": // the way there was fine
		return ""
	case strings.Contains(s, "proxyconnect"):
		return fmt.Sprintf("this machine's HTTP proxy (HTTPS_PROXY) cannot be reached on the way to %s (%v). Check its address, or leave the proxy out for this name: NO_PROXY=%s", e.Addr, e.Err, host)
	case e.Kind == "refused":
		return fmt.Sprintf("%s refused the connection: nothing takes web requests there. Use the address you open the dashboard with", e.Addr)
	case e.Kind == "timeout":
		return fmt.Sprintf("%s did not answer. Check that it opens in a browser on another machine. If this machine gets out through a proxy only, set HTTPS_PROXY for this command", e.Addr)
	case e.Kind == "dns":
		return fmt.Sprintf("the name in %s does not resolve on this machine (%v). Check the address, and this machine's DNS", e.Addr, e.Err)
	case errors.As(e.Err, &cert) && cert.Reason == x509.Expired:
		return fmt.Sprintf("the certificate of %s is not valid at this machine's time (%v). Check the clock here first: sudo timedatectl set-ntp true. If it is right, renew that certificate. Nothing secret was sent", e.Addr, cert)
	case strings.Contains(s, "x509:"):
		return fmt.Sprintf("this machine does not trust the certificate of %s (%s). Give the proxy in front of Kild one of a public authority, or add yours here: copy it to /usr/local/share/ca-certificates/%s.crt and run sudo update-ca-certificates. Nothing secret was sent",
			e.Addr, Clean(s[strings.Index(s, "x509:"):], 300), host) // it may list a hundred names
	case e.Kind == "tls", strings.Contains(s, "HTTP response to HTTPS client"):
		return fmt.Sprintf("%s does not speak HTTPS there. If the dashboard opens with http://, write the address that way: what nodes send is encrypted either way", e.Addr)
	}
	return ""
}

// inside explains what went wrong within an open WebSocket.
func inside(base string, err error, waited time.Duration) error {
	e := dialError(base, err).(*DialError)
	switch {
	case e.Kind == "pin", strings.Contains(err.Error(), "x509:"): // nobody but the server answers in here
		e.Kind = "pin"
		return e
	case e.Kind == "timeout":
		return says(base, "held", "%s opened the connection, and then nothing came through it for %s. Something in between holds the data back: turn buffering off for the path %s in the proxy in front of Kild", base, waited, Path)
	}
	return says(base, "cut", "the connection through %s ended before Kild had answered (%w). A proxy in between cut it, or Kild is restarting. It is tried again", base, err)
}

// dialOutside is net.Dialer's DialContext, except that it never uses the network
// between nodes: that one may itself travel through the connection being made.
func dialOutside(ctx context.Context, network, address string) (net.Conn, error) {
	var nd net.Dialer
	c, err := nd.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if name := interfaceOf(c.LocalAddr()); strings.HasPrefix(name, "kild") && strings.HasSuffix(name, "m0") { // net/bridge's name for it
		_ = c.Close()
		return nil, &loopError{address, name}
	}
	return c, nil
}

type loopError struct{ addr, dev string }

func (e *loopError) Error() string {
	return fmt.Sprintf("%s leads into Kild's own network on this machine (%s), so the connection would have to travel through itself. Give the server's name its real address here, in this machine's DNS or in /etc/hosts", e.addr, e.dev)
}

// interfaceOf names the interface that has an address, "" for none.
func interfaceOf(a net.Addr) string {
	t, ok := a.(*net.TCPAddr)
	if !ok || t.IP.IsLoopback() {
		return ""
	}
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		as, _ := i.Addrs()
		for _, x := range as {
			if n, ok := x.(*net.IPNet); ok && n.IP.Equal(t.IP) {
				return i.Name
			}
		}
	}
	return ""
}
