package tcphttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/oxums/kild/core/challenge"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/netx"
	"github.com/oxums/kild/core/router"
	"github.com/oxums/kild/core/router/edge"
	"github.com/oxums/kild/core/router/gate"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// PathPrefix is where the path form answers on Kild's own address.
const PathPrefix = "/tcp/"

// Refusals before the upgrade are problem documents with these codes.
const (
	codeSignIn   = "sign_in_required"
	codeDenied   = "access_denied"
	codeBrowser  = "browser"
	codeNotFound = "not_found"
	codeDisabled = "address_disabled"
	codeUpgrade  = "upgrade_required"
	codeTooMany  = "too_many_connections"
	codeFull     = "address_full" // UDP: kild-tcp can end a quiet connection and try again
	codeTarget   = "target_down"
)

// Visit is a request to an address, as the caller vouches for it.
type Visit struct {
	ID       string // the address
	Base     string // path form: /tcp/<id>; "" on a host of its own
	Path     string // after Base
	ClientIP string
	HTTPS    bool
	Ruled    bool // a router already ran the service's rules
}

// ServeRouter answers a request a router forwarded for an address's host
// (challenge.TCPAddress). The last X-Forwarded-For entry is the one the
// router wrote; what a client sent stands before it.
func (s *Service) ServeRouter(w http.ResponseWriter, r *http.Request) {
	s.Serve(w, r, Visit{ID: r.Header.Get(gate.HeaderTCPAddress), Path: r.URL.Path, ClientIP: LastForwarded(r), HTTPS: r.Header.Get(gate.HeaderProto) == "https", Ruled: true})
}

// LastForwarded is the address the nearest proxy saw: the last
// X-Forwarded-For entry, else the peer.
func LastForwarded(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		list := strings.Split(xff[len(xff)-1], ",")
		if ip := strings.TrimSpace(list[len(list)-1]); net.ParseIP(ip) != nil {
			return ip
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func refuse(w http.ResponseWriter, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": title, "status": status, "detail": detail, "code": code})
}

func (s *Service) refuseErr(w http.ResponseWriter, err error) {
	var p *Problem
	if errors.As(err, &p) {
		refuse(w, p.Status, p.Code, p.Title, p.Detail)
		return
	}
	s.log.Warn("TCP address refused: its state could not be read", "err", err) // strangers get no internals
	w.Header().Set("Retry-After", "5")
	refuse(w, http.StatusServiceUnavailable, "unavailable", "Kild could not read this address", "The address, its service or its access policy could not be read just now. Try again in a moment; if it lasts, the Kild server's log says why.")
}

// Serve answers one request to an address: the upgrade that carries a
// connection, the sign-in pages under the reserved path, the info document
// kild-tcp reads, or a page that says what the address is for.
func (s *Service) Serve(w http.ResponseWriter, r *http.Request, v Visit) {
	ctx := r.Context()
	a, err := get(ctx, s.st, v.ID)
	if err != nil {
		s.sayErr(w, r, err)
		return
	}
	chain := s.d.Chain(ctx, a.ProjectID, a.EnvironmentID)
	reserved := s.d.Reserved()
	// On Kild's own origin only the sign-in: the challenge page runs a widget
	// from elsewhere, and an address has no use for one.
	if v.Path == reserved || strings.HasPrefix(v.Path, reserved+"/") && (v.Base == "" || strings.HasPrefix(v.Path, reserved+"/access/")) {
		s.d.Pages(w, r, challenge.Visit{Project: a.ProjectID, Resource: a.ResourceID, ClientIP: v.ClientIP, Reserved: v.Base + reserved,
			Host: r.Host, HTTPS: v.HTTPS, CookiePath: v.Base, Chain: chain, Workspace: chainID(chain, config.ScopeWorkspace)})
		return
	}
	switch {
	case v.Path != "" && v.Path != "/":
		s.sayErr(w, r, problem(404, codeNotFound, "Nothing here", "An address has no pages under it. Use "+address(r, v)+" with kild-tcp."))
	case a.Disabled:
		s.sayErr(w, r, problem(http.StatusGone, codeDisabled, "This address is switched off", "Its owner switched it off. They can switch it on again in the service's Settings › Networking."))
	case !SetEnabled.Get(s.cfg, chain):
		s.sayErr(w, r, problem(http.StatusGone, codeDisabled, "HTTP addresses are off", "tcp_http.enabled is off for this environment. Its owner can turn it on in Settings › TCP and UDP over HTTPS."))
	case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		s.connect(w, r, a, v, chain)
	default:
		s.info(w, r, a, v, chain)
	}
}

func chainID(c config.Chain, scope config.Scope) string {
	for _, r := range c {
		if r.Scope == scope {
			return r.ID
		}
	}
	return ""
}

func address(r *http.Request, v Visit) string {
	proto := "http://"
	if v.HTTPS {
		proto = "https://"
	}
	return proto + r.Host + v.Base
}

// sayErr answers a browser with a page, a program with a problem document.
func (s *Service) sayErr(w http.ResponseWriter, r *http.Request, err error) {
	var p *Problem
	if !errors.As(err, &p) || !router.IsBrowser(r.UserAgent(), r.Header.Get("Accept")) || r.Header.Get("Upgrade") != "" {
		s.refuseErr(w, err)
		return
	}
	s.page(w, p.Status, p.Title, p.Detail, "", config.Instance)
}

func (s *Service) page(w http.ResponseWriter, status int, title, text, body string, chain config.Chain) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, router.KildPage("tcp", title, text, body, "kild-tcp", "Kild", edge.SetPagesAccent.Get(s.cfg, chain)))
}

// Info is what an address says about itself (kild-tcp's first request, the
// page a browser gets). It tells no more than the address does; how the service
// is, only to who may connect.
type Info struct {
	Protocol string `json:"protocol" doc:"The WebSocket subprotocol: kild-tcp.v1, or kild-udp.v1 for a UDP port."`
	ID       string `json:"id"`
	Name     string `json:"name" doc:"The service's name."`
	Port     int    `json:"port" doc:"The service's own port, the one to open locally."`
	SignIn   bool   `json:"signIn" doc:"The service's access policy asks clients to sign in."`
	Device   string `json:"device,omitempty" doc:"Where to start a sign-in, relative to the origin (RFC 8628 device authorization); absent when there is none to start."`
	Token    string `json:"token,omitempty" doc:"Where to ask for its result, relative to the origin."`
	State    string `json:"state,omitempty" doc:"How the service is: running, starting (its process runs, nothing listens on the port yet), not_listening (the same for too long, or it stopped listening), asleep (the next connection wakes it; UDP does not, and then it has a title), waking, deploying, no_replica, paused, failed, crashed or stopped; more may come. Absent when nobody can say, and when signIn is true and the request carries no accepted token."`
	Title    string `json:"title,omitempty" doc:"The state in one sentence, when a connection would fail now."`
	Detail   string `json:"detail,omitempty" doc:"Why, and what helps."`
}

func (s *Service) info(w http.ResponseWriter, r *http.Request, a *Address, v Visit, chain config.Chain) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET")
		refuse(w, http.StatusMethodNotAllowed, "method_not_allowed", "Only GET", "An address answers GET and WebSocket upgrades.")
		return
	}
	w.Header().Set("Vary", "Accept")
	if accept := r.Header.Get("Accept"); router.IsBrowser(r.UserAgent(), accept) {
		at := html.EscapeString(address(r, v))
		name, programs := "a TCP", "database clients"
		if a.Protocol == ProtoUDP {
			name, programs = "a UDP", "games and voice chat"
		}
		s.page(w, http.StatusOK, "This is "+name+" address", "It carries "+name+" port over HTTPS, for programs such as "+programs+". A browser can't open it: run kild-tcp on your machine, then connect your program to the port it opens.",
			`<pre style="user-select:all;overflow:auto">kild-tcp `+at+`</pre>`, chain)
		return
	} else if !strings.Contains(accept, "json") {
		w.Header().Set("Upgrade", "websocket")
		refuse(w, http.StatusUpgradeRequired, codeUpgrade, "A WebSocket upgrade is needed",
			"This address carries "+a.up()+" over a WebSocket. Open it with kild-tcp "+address(r, v)+". If kild-tcp shows this, a proxy between you and Kild removed the Upgrade header: allow WebSockets on it.")
		return
	}
	res, err := s.resource(r.Context(), a)
	if err != nil {
		s.refuseErr(w, err)
		return
	}
	out := Info{Protocol: a.subprotocol(), ID: a.ID, Port: a.Port}
	if res != nil {
		out.Name = res.Name
		if p := PortOf(res, a.Protocol, a.PublicPort); p != 0 {
			out.Port = p
		}
	}
	raw, ok := s.d.Access(r.Context(), s.meta(a), res)
	if out.SignIn = raw != nil || !ok; out.SignIn {
		out.Device, out.Token = v.Base+s.d.Reserved()+"/access/tcp/device", v.Base+s.d.Reserved()+"/access/tcp/token"
	}
	if !v.Ruled {
		err = s.rules(r.Context(), r, a, res, v.ClientIP, true)
	}
	if err == nil {
		_, err = s.allow(r.Context(), &s.d, s.gate, a, res, credentials(r), v.ClientIP)
	}
	if err == nil { // only who may connect hears how it is
		out.State = s.state(r.Context(), a)
		out.Title, out.Detail = words(out.State, a.Protocol, out.Port)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Service) meta(a *Address) deploy.RouteMeta {
	return deploy.RouteMeta{ProjectID: a.ProjectID, EnvironmentID: a.EnvironmentID, ResourceID: a.ResourceID}
}

func (s *Service) resource(ctx context.Context, a *Address) (*domain.Resource, error) {
	rev, err := s.st.GetRevision(ctx, a.EnvironmentID, 0)
	if err != nil {
		return nil, err
	}
	return rev.Document.Resources[a.ResourceID], nil
}

// ---- access ----

// who is a client the access check let in.
type who struct{ name, user, method string }

// credentials turns the bearer token into what the access check reads: a
// machine token stays one, anything else is a session from the sign-in
// (core/access tcp.go), which routers read from a cookie. Nothing else the
// client sent is looked at.
func credentials(r *http.Request) http.Header {
	h := http.Header{}
	kind, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	tok = strings.TrimSpace(tok)
	switch {
	case !strings.EqualFold(kind, "bearer") || tok == "":
	case strings.HasPrefix(tok, "kat_"):
		h.Set("Authorization", "Bearer "+tok)
	case !strings.ContainsAny(tok, "; ,\""):
		h.Set("Cookie", gate.AccessCookie+"="+tok)
	}
	return h
}

// allow runs the service's access policy on a client. A *Problem refuses it;
// any other error means the policy could not be read. d answers its questions.
func (s *Service) allow(ctx context.Context, d *Deps, g *gate.Gate, a *Address, res *domain.Resource, h http.Header, ip string) (who, error) {
	if res == nil { // without a service there is no policy, which must not read as public
		return who{}, problem(http.StatusServiceUnavailable, codeTarget, "The service was deleted", "This address led to a service that is no longer there. Ask its owner for another one.")
	}
	raw, ok := d.Access(ctx, s.meta(a), res)
	if !ok {
		return who{}, errors.New("the service's access policy could not be read")
	}
	if raw == nil {
		return who{name: ip}, nil
	}
	keys, err := d.Keys(ctx, []string{a.ProjectID})
	if err != nil {
		return who{}, fmt.Errorf("the signing keys could not be read (%w)", err)
	}
	cfg, _ := json.Marshal(gate.Config{Version: 1, Resource: a.ResourceID, Project: a.ProjectID, Keys: keys[a.ProjectID], Reserved: s.d.Reserved(), Checks: map[string]json.RawMessage{gate.AccessCheck: raw}})
	ans := g.Checks(RoutePrefix+a.ID, string(cfg), router.GateRequest{Method: http.MethodGet, Path: "/", IP: ip, Header: h}, "")
	if ans == nil {
		return who{}, errors.New("the service's access policy did not run")
	}
	if ans.Status != 0 {
		if h.Get("Authorization") != "" {
			return who{}, problem(http.StatusUnauthorized, codeSignIn, "The machine token was not accepted", "It was deleted, belongs to another service, or the policy takes no machine tokens. Make one in the service's Access › Machine tokens.")
		}
		return who{}, problem(http.StatusUnauthorized, codeSignIn, "Sign in first", "This service lets in only people its access policy names. Sign in (kild-tcp login "+a.ID+"), or set KILD_TCP_TOKEN to a machine token.")
	}
	out := who{name: ans.Request[gate.HeaderEmail], user: ans.Request[gate.HeaderUser], method: strings.TrimPrefix(ans.Tag, "access:")}
	if out.name == "" {
		out.name = strings.TrimPrefix(strings.TrimPrefix(out.user, "token:"), "address:")
	}
	if out.method == "kild" || out.method == "sso" {
		ok, err := d.Member(ctx, a.EnvironmentID, out.user, out.method)
		if err != nil {
			return who{}, fmt.Errorf("the account could not be checked (%w)", err)
		}
		if !ok {
			return who{}, problem(http.StatusForbidden, codeDenied, "No longer allowed", out.name+" may not open this service any more: the account left the project or was removed. Ask a project owner to add it again.")
		}
	}
	return out, nil
}

// rules runs the service's own rules on a request no router checked. peek: its rate limits count nothing.
func (s *Service) rules(ctx context.Context, r *http.Request, a *Address, res *domain.Resource, ip string, peek bool) error {
	id := RoutePrefix + a.ID
	rs, cfg := s.d.Rules(ctx, id, s.meta(a), res)
	if len(rs) == 0 {
		return nil
	}
	h := map[string]string{}
	for k := range r.Header {
		if k != "Authorization" {
			h[k] = strings.Join(r.Header.Values(k), ",")
		}
	}
	out, err := router.EvaluateGate(rs, router.Request{Method: r.Method, URL: "/", IP: ip, Country: s.gate.Country(cfg, ip), Headers: h}, s.gate.Func(id, cfg, peek))
	if err != nil {
		return err
	}
	switch out.Outcome {
	case "service":
		return nil
	case "rate_limit":
		return problem(http.StatusTooManyRequests, codeTooMany, "Too many connections in a short time", "The service's rate limit refused this one. Wait "+cmpOr(out.ResponseHeaders["Retry-After"], "a few")+" seconds and connect again.")
	case "challenge":
		return problem(http.StatusForbidden, codeDenied, "A browser check stands in the way", "One of the service's rules asks visitors to pass a challenge, which a program can't. Its owner can narrow the rule (Settings › Router) so it leaves out the header Sec-WebSocket-Protocol: "+a.subprotocol()+".")
	}
	return problem(http.StatusForbidden, codeDenied, "Refused by a rule", "One of the service's router rules blocks this client ("+ip+"). Its owner can change it in Settings › Router.")
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- connections ----

// conn is an open connection.
type conn struct {
	addr   *Address
	who    string
	ip     string
	since  time.Time
	header http.Header // its credentials, to check again
	n      counters
	cancel context.CancelCauseFunc

	savedIn, savedOut, savedDropped int64 // already in usage; the service's mu

	ep string // UDP: the endpoint its datagrams go to; the service's mu
}

func (c *conn) view() Conn {
	return Conn{Who: c.who, IP: c.ip, Since: c.since, BytesIn: c.n.in.Load(), BytesOut: c.n.out.Load(), Dropped: c.n.dropped.Load()}
}

func (s *Service) connect(w http.ResponseWriter, r *http.Request, a *Address, v Visit, chain config.Chain) {
	ctx := r.Context()
	if r.Header.Get("Origin") != "" {
		refuse(w, http.StatusForbidden, codeBrowser, "Not from a web page", "Pages may not open connections with a visitor's sign-in. Use kild-tcp.")
		return
	}
	if !slices.ContainsFunc(r.Header.Values("Sec-WebSocket-Protocol"), func(h string) bool { return strings.Contains(h, a.subprotocol()) }) {
		w.Header().Set("Upgrade", "websocket")
		refuse(w, http.StatusUpgradeRequired, codeUpgrade, "Another protocol is needed", "This address carries "+a.up()+" ("+a.subprotocol()+"), which this kild-tcp does not speak. Update kild-tcp: its download is next to the address in Kild.")
		return
	}
	res, err := s.resource(ctx, a)
	if err == nil && !v.Ruled {
		err = s.rules(ctx, r, a, res, v.ClientIP, false)
	}
	if err != nil {
		s.refuseErr(w, err)
		return
	}
	header := credentials(r)
	client, err := s.allow(ctx, &s.d, s.gate, a, res, header, v.ClientIP)
	if err != nil {
		var p *Problem
		if errors.As(err, &p) && p.Status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kild-tcp"`)
		}
		s.refuseErr(w, err)
		return
	}

	cctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	c := &conn{addr: a, who: client.name, ip: v.ClientIP, since: s.Now(), header: header, cancel: cancel}
	t, err := s.enter(c, SetMaxConnections.Get(s.cfg, chain))
	if err != nil {
		w.Header().Set("Retry-After", "5")
		var p *Problem
		if errors.As(err, &p) && p == errNotServed {
			err = s.notServed(ctx, a, res)
		}
		s.refuseErr(w, err)
		return
	}
	// The address or its policy may have changed between the reads above and
	// enter, by someone who found no connection to end.
	now, err := get(ctx, s.st, a.ID)
	if err == nil && now.Disabled {
		err = problem(http.StatusGone, codeDisabled, "This address is switched off", "Its owner switched it off just now.")
	}
	if err == nil {
		res, err = s.resource(ctx, a)
	}
	if err == nil {
		_, err = s.allow(ctx, &s.d, s.gate, a, res, header, v.ClientIP)
	}
	if err != nil {
		s.leave(c)
		s.refuseErr(w, err)
		return
	}
	code := websocket.StatusInternalError
	deployment := ""
	defer func() {
		s.leave(c)
		if s.d.Used != nil {
			s.d.Used(a, deployment, c.view(), s.Now().Sub(c.since), int(code), r.UserAgent())
		}
	}()
	// The client is upgraded before the service is dialed, so waking a
	// sleeping one (up to a minute) is not cut short by a proxy's timeout.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{a.subprotocol()}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // it answered
	}
	defer func() { _ = ws.CloseNow() }()
	up, ep, err := s.dial(cctx, t, v.ClientIP)
	if err != nil {
		reason := err.Error()
		if s.state(cctx, a) == StateStarting {
			reason = "The service is starting: nothing listens on its port yet. It answers by itself once it is done."
		}
		why := &stop{CloseTarget, reason}
		_ = errors.As(context.Cause(cctx), &why) // switched off, or Kild stopped, while it was dialing
		code = why.code
		_ = ws.Close(code, closeReason(why.reason))
		return
	}
	deployment = ep.DeploymentId
	if a.Protocol == ProtoUDP {
		s.mu.Lock()
		c.ep = ep.Address
		s.stays(c) // a route table may have come meanwhile
		s.mu.Unlock()
		late := SetUDPDelay.Get(s.cfg, chain)
		f := &flow{ws: ws, up: up, c: &c.n, t: t, idle: SetUDPIdle.Get(s.cfg, chain), ping: SetPing.Get(s.cfg, config.Instance),
			q: newQueue(SetUDPQueue.Get(s.cfg, chain), late, &c.n.dropped), p: newPace(late)}
		code = f.run(cctx).code
		return
	}
	sp := &splice{ws: ws, up: up, c: &c.n, maxFrame: SetMaxFrame.Get(s.cfg, config.Instance), idle: SetIdle.Get(s.cfg, chain), ping: SetPing.Get(s.cfg, config.Instance)}
	if ep.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR {
		sp.empty = "The service is asleep and did not wake up. Its logs in Kild say why."
	}
	code = sp.run(cctx).code
}

// errNotServed is enter's: no replica is behind the port. notServed says why.
var errNotServed = problem(http.StatusServiceUnavailable, codeTarget, "The service is not running", "")

func (s *Service) notServed(ctx context.Context, a *Address, res *domain.Resource) error {
	port := a.Port
	if p := PortOf(res, a.Protocol, a.PublicPort); p != 0 {
		port = p
	}
	title, detail := words(s.state(ctx, a), a.Protocol, port)
	if title == "" {
		title, detail = errNotServed.Title, fmt.Sprintf("Nothing serves its %s port %d right now: it is not deployed, paused, or the port was removed. Its owner can check the service in Kild.", a.up(), a.PublicPort)
	}
	return problem(http.StatusServiceUnavailable, codeTarget, title, detail)
}

// enter counts a connection in, or says why it can't be.
func (s *Service) enter(c *conn, limit int) (*target, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.targets[c.addr.key()]
	switch {
	case s.closing || !s.built:
		return nil, problem(http.StatusServiceUnavailable, codeTarget, "Kild is starting", "Its routes are not known yet. Try again in a few seconds.")
	case t == nil || len(live(t.l4)) == 0:
		return nil, errNotServed
	case len(s.open[c.addr.ID]) >= limit && c.addr.Protocol == ProtoUDP:
		return nil, problem(http.StatusTooManyRequests, codeFull, "Too many connections", fmt.Sprintf("This address already carries %d connections, the most tcp_http.max_connections allows; every socket that sends to the port is one until tcp_http.udp_idle_timeout passes without a datagram. Close some programs, or ask the owner to raise the setting.", limit))
	case len(s.open[c.addr.ID]) >= limit:
		return nil, problem(http.StatusTooManyRequests, codeTooMany, "Too many connections", fmt.Sprintf("This address already carries %d connections, the most tcp_http.max_connections allows. Close some (a smaller pool in your client), or ask the owner to raise the setting.", limit))
	}
	if s.open[c.addr.ID] == nil {
		s.open[c.addr.ID] = map[*conn]bool{}
	}
	s.open[c.addr.ID][c] = true
	u := s.use(c.addr.ID)
	u.conns++
	u.at, u.by = s.Now().UTC(), c.who
	c.n.last.Store(s.Now().UnixNano())
	s.tell(c.addr)
	return t, nil
}

// tell lets open dashboards know soon that an address's connections changed.
// The caller holds mu.
func (s *Service) tell(a *Address) {
	if s.d.Changed == nil || s.telling[a.ID] {
		return
	}
	s.telling[a.ID] = true
	time.AfterFunc(SetLive.Get(s.cfg, config.Instance), func() {
		s.mu.Lock()
		delete(s.telling, a.ID)
		s.mu.Unlock()
		s.d.Changed(a.EnvironmentID, a.ID)
	})
}

func (s *Service) leave(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open[c.addr.ID], c)
	if len(s.open[c.addr.ID]) == 0 {
		delete(s.open, c.addr.ID)
	}
	u := s.use(c.addr.ID)
	u.in += c.n.in.Load() - c.savedIn
	u.out += c.n.out.Load() - c.savedOut
	u.dropped += c.n.dropped.Load() - c.savedDropped
	if at := time.Unix(0, c.n.last.Load()).UTC(); at.After(u.at) {
		u.at, u.by = at, c.who
	}
	s.tell(c.addr)
}

// end closes an address's connections.
func (s *Service) end(id string, why *stop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.open[id] {
		c.cancel(why)
	}
}

// stays ends a UDP connection whose endpoint left the route: nothing says so in
// UDP, and the client, told to connect again, gets one that is there. Callers
// hold mu.
func (s *Service) stays(c *conn) {
	if c.ep == "" {
		return
	}
	t := s.targets[c.addr.key()]
	if t == nil || !slices.ContainsFunc(live(t.l4), func(e *ingressv1.Endpoint) bool { return e.Address == c.ep }) {
		c.cancel(&stop{CloseRestarting, "The service moved or was deployed again. Connect again."})
	}
}

func live(r *ingressv1.L4Route) []*ingressv1.Endpoint {
	var out []*ingressv1.Endpoint
	for _, e := range r.Endpoints {
		if e.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
			out = append(out, e)
		}
	}
	return out
}

// dial opens the service's side: each endpoint once, starting with the next
// in turn, as the routers do for the public port.
func (s *Service) dial(ctx context.Context, t *target, clientIP string) (net.Conn, *ingressv1.Endpoint, error) {
	eps := live(t.l4)
	start := t.next.Add(1)
	d := net.Dialer{Timeout: SetDialTimeout.Get(s.cfg, config.Instance), KeepAlive: 30 * time.Second}
	var last error
	var refused []int // the ports nothing listens on
	for i := range eps {
		ep := eps[(start+uint64(i))%uint64(len(eps))] //nolint:gosec // an index is not negative
		c, err := d.DialContext(ctx, t.l4.Protocol, ep.Address)
		if err != nil {
			last = err
			if _, p, _ := net.SplitHostPort(ep.Address); s.d.Refused != nil && ep.State == ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE && deploy.ConnRefused(err) {
				port, _ := strconv.Atoi(p)
				refused = append(refused, port)
			}
			continue
		}
		if t.l4.ProxyProtocol {
			if _, err := c.Write(netx.ProxyHeader(&net.TCPAddr{IP: net.ParseIP(clientIP)}, c.RemoteAddr())); err != nil {
				_ = c.Close()
				last = err
				continue
			}
		}
		return c, ep, nil
	}
	if len(refused) > 0 && len(refused) == len(eps) {
		s.d.Refused(t.l4.ResourceId, refused[0])
	}
	s.log.Warn("TCP address: the service does not answer", "resource", t.l4.ResourceId, "port", t.l4.Port, "err", last)
	return nil, nil, errors.New("The service does not answer on its port. Check that it runs and listens there.") //nolint:staticcheck // shown to people as a close reason
}

// recheck closes the connections whose address, port or sign-in no longer
// holds. A session's age ends no connection: a sign-in is judged as of when
// the connection opened, so a dump is not cut because its session ran out.
// What can't be read now is left for the next route table.
func (s *Service) recheck(ctx context.Context, list map[string]*Address) {
	s.mu.Lock()
	var conns []*conn
	for _, m := range s.open {
		conns = slices.AppendSeq(conns, maps.Keys(m))
	}
	targets := s.targets
	s.mu.Unlock()
	docs := map[string]*domain.Document{}
	at := s.Now()
	g := gate.New()
	g.Now = func() time.Time { return at }
	d := s.once()
	for _, c := range conns {
		a := list[c.addr.ID]
		if a == nil || a.Disabled {
			c.cancel(&stop{CloseDisabled, "This address was switched off or revoked."})
			continue
		}
		if !SetEnabled.Get(s.cfg, s.d.Chain(ctx, a.ProjectID, a.EnvironmentID)) {
			c.cancel(&stop{CloseDisabled, "HTTP addresses were switched off (tcp_http.enabled)."})
			continue
		}
		doc, read := docs[a.EnvironmentID]
		if !read {
			if rev, err := s.st.GetRevision(ctx, a.EnvironmentID, 0); err == nil {
				doc = rev.Document
			} else {
				s.log.Warn("TCP addresses: read environment; open connections stay", "environment", a.EnvironmentID, "err", err)
			}
			docs[a.EnvironmentID] = doc
		}
		if doc == nil {
			continue
		}
		if doc.Resources[a.ResourceID] == nil || targets[a.key()] == nil && PortOf(doc.Resources[a.ResourceID], a.Protocol, a.PublicPort) == 0 {
			c.cancel(&stop{CloseTarget, "The service no longer has this " + a.up() + " port."})
			continue
		}
		at = c.since
		_, err := s.allow(ctx, d, g, a, doc.Resources[a.ResourceID], c.header, c.ip)
		var p *Problem
		if errors.As(err, &p) {
			c.cancel(&stop{CloseAccess, p.Title + ". Sign in again."})
		}
	}
}

// once is Deps whose answers are asked for once each: a pass over a hundred
// connections of one service reads its keys and its people a single time.
func (s *Service) once() *Deps {
	d := s.d
	type access struct {
		raw json.RawMessage
		ok  bool
	}
	policies, keys, members := map[string]access{}, map[string]map[string][]gate.Key{}, map[[3]string]bool{}
	d.Access = func(ctx context.Context, m deploy.RouteMeta, res *domain.Resource) (json.RawMessage, bool) {
		p, ok := policies[m.ResourceID]
		if !ok {
			p.raw, p.ok = s.d.Access(ctx, m, res)
			policies[m.ResourceID] = p
		}
		return p.raw, p.ok
	}
	d.Keys = func(ctx context.Context, pids []string) (map[string][]gate.Key, error) {
		id := strings.Join(pids, ",")
		if k, ok := keys[id]; ok {
			return k, nil
		}
		k, err := s.d.Keys(ctx, pids)
		if err == nil {
			keys[id] = k
		}
		return k, err
	}
	d.Member = func(ctx context.Context, envID, userID, method string) (bool, error) {
		id := [3]string{envID, userID, method}
		if in, ok := members[id]; ok {
			return in, nil
		}
		in, err := s.d.Member(ctx, envID, userID, method)
		if err == nil {
			members[id] = in
		}
		return in, err
	}
	return &d
}

// URL is an address as people type it; base is Kild's own address.
func (a *Address) URL(base string) string {
	if a.Form == FormHost {
		return "https://" + a.Host
	}
	return strings.TrimRight(base, "/") + PathPrefix + url.PathEscape(a.ID)
}
