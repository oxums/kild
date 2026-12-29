package functions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/workflows"
)

// The function gateway serves isolate functions' domains. An isolate function
// has no container and no port, so routers can't reach it the way they reach
// a service; instead the deploy engine routes its domains to this loopback
// listener (deploy.FunctionEndpoint) and names the function in a request
// header the router sets (deploy.FunctionHeader), the way core/activator
// stands in for sleeping services: it works behind every router with no
// plugin of its own. The gateway answers only for hosts that are the named
// function's domains, so a local process that forges the header still can't
// call a private function through it.
//
// Requests go through Invoke as whole messages, or stream when the runner can
// (stream.go); WebSocket upgrades go through ServeSocket (socket.go). The
// domain is the function's own origin: unlike /fn/, its cookies and
// Set-Cookie pass and no CSP sandbox is added.

var (
	SetGatewayBind = config.NewString("functions.gateway.bind", "127.0.0.1", config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Function gateway address", "Address the function gateway listens on (on a free port); routers send isolate functions' domains here. "+
			"Change it only when the router runs on another machine: it must be reachable from every router."))
	SetGatewayHeaderTimeout = config.NewDuration("functions.gateway.read_header_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000),
		config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Function gateway header timeout", "How long a router may take to send a request's headers to the function gateway."))
)

// gateway is the listener; it opens on first use and moves when
// functions.gateway.bind changes (the next route sync picks the new address).
type gateway struct {
	mu   sync.Mutex
	host string
	ln   net.Listener
	srv  *http.Server
}

// endpoint is the gateway's address, opening it first if need be.
func (s *Service) gatewayEndpoint() string {
	host := SetGatewayBind.Get(s.Config, config.Instance)
	if host == "" {
		host = "127.0.0.1"
	}
	g := &s.gw
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ln != nil && g.host == host {
		return g.ln.Addr().String()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		s.Log.Warn("function gateway: can't listen, so isolate functions' domains have nowhere to go; fix functions.gateway.bind (kild config set functions.gateway.bind 127.0.0.1)",
			"addr", host, "err", err)
		if g.ln != nil {
			return g.ln.Addr().String() // keep serving on the old address
		}
		return ""
	}
	if g.srv != nil {
		go closeGracefully(g.srv)
	}
	srv := &http.Server{Handler: gatewayHandler(s.servingHosts, s.ServeTrigger),
		ReadHeaderTimeout: SetGatewayHeaderTimeout.Get(s.Config, config.Instance)}
	g.host, g.ln, g.srv = host, ln, srv
	go func() { _ = srv.Serve(ln) }()
	s.Log.Debug("function gateway listening", "addr", ln.Addr().String())
	return ln.Addr().String()
}

func (s *Service) closeGateway() {
	s.gw.mu.Lock()
	defer s.gw.mu.Unlock()
	if s.gw.srv != nil {
		closeGracefully(s.gw.srv)
		s.gw.srv, s.gw.ln = nil, nil
	}
}

func closeGracefully(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// servingHosts is the serving deployment's domains (lower-case), and the
// hosts whose router rules route to it (D126): those requests carry the
// service's Host, and only the router sets the function header on them.
func (s *Service) servingHosts(ctx context.Context, envID, resID string) (string, []string, error) {
	_, snap, err := s.Serving(ctx, envID, resID)
	if err != nil {
		return "", nil, err
	}
	hosts := deploy.FunctionHosts(snap)
	if s.Engine != nil {
		hosts = append(hosts, s.Engine.RuleHosts(resID)...)
	}
	return snap.Resource.Name, hosts, nil
}

// gatewayHandler checks that a request is for one of the named function's
// domains and hands it to serve.
func gatewayHandler(hosts func(ctx context.Context, envID, resID string) (string, []string, error),
	serve func(w http.ResponseWriter, r *http.Request, envID, resID string, c HTTPCall)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envID, resID, ok := strings.Cut(r.Header.Get(deploy.FunctionHeader), "/")
		if !ok || envID == "" || resID == "" {
			WriteProblem(w, http.StatusNotFound, "no_function", "Not a function route",
				"This is Kild's function gateway: routers send isolate functions' domains here and name the function in "+deploy.FunctionHeader+". "+
					"Open the function at one of its domains (its Settings → Networking), call /v1/functions/{id}/invoke/ with an API token, "+
					"or send a service's paths to it with a router rule (Route to: the function).")
			return
		}
		name, list, err := hosts(r.Context(), envID, resID)
		if err != nil {
			WriteProblem(w, http.StatusServiceUnavailable, "not_deployed", "Not deployed", err.Error())
			return
		}
		host := matchHost(r, list)
		if host == "" {
			WriteProblem(w, http.StatusNotFound, "unknown_host", "Not a domain of this function",
				fmt.Sprintf("%s is not one of %s's domains, so the gateway won't run it. Add it in the function's Settings → Networking and deploy, or use one of its domains: %s.",
					requestHost(r.Host), name, strings.Join(list, ", ")))
			return
		}
		serve(w, r, envID, resID, HTTPCall{Path: r.URL.Path, OwnOrigin: true})
	})
}

// requestHost is a Host header without its port, lower-case.
func requestHost(h string) string {
	h = strings.TrimSpace(h)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
}

// matchHost is the request's host when it is one of hosts (a wildcard
// *.example.com covers one label), trying Host, then X-Forwarded-Host;
// "" when none is.
func matchHost(r *http.Request, hosts []string) string {
	xfh, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Host"), ",")
	for _, h := range []string{r.Host, xfh} {
		h = requestHost(h)
		if h == "" {
			continue
		}
		for _, d := range hosts {
			if d == h || strings.HasPrefix(d, "*.") && strings.HasSuffix(h, d[1:]) && !strings.Contains(strings.TrimSuffix(h, d[1:]), ".") {
				return h
			}
		}
	}
	return ""
}

// HTTPCall says how ServeTrigger passes a request on.
type HTTPCall struct {
	Path      string // the function's path, starting with /
	ClientIP  string // sets X-Forwarded-For when not empty (else the router's stays)
	StripAuth bool   // drop Authorization: it carried the caller's Kild credentials
	// OwnOrigin: the request came to the function's own domain, so its
	// cookies are the function's. Else it is on Kild's origin (/fn/): Cookie
	// and Set-Cookie are dropped and the answer is sandboxed (CSP).
	OwnOrigin bool
	// Origins: a WebSocket's Origin must be one of these hosts (or the
	// request's own) because the caller's credentials (a session cookie)
	// authorised it; nil lets any origin connect (the function sees Origin).
	Origins []string
}

// hop-by-hop headers are not passed on (RFC 9110 §7.6.1).
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length"}

// ServeTrigger is an HTTP trigger once the caller is allowed: it reads the
// body (up to functions.http.max_body), removes the headers only Kild may
// send, invokes the function and writes its answer; or passes both on as they
// come (stream.go). Shared by /fn/, /v1/functions/{id}/invoke/ (core/api) and
// the gateway.
func (s *Service) ServeTrigger(w http.ResponseWriter, r *http.Request, envID, id string, c HTTPCall) {
	if workflows.IsPath(c.path()) { // only Kild itself asks there, and it does not come this way
		WriteProblem(w, http.StatusNotFound, "not_found", "Not found", "There is nothing here.")
		return
	}
	if IsWebSocket(r) {
		s.ServeSocket(w, r, envID, id, c)
		return
	}
	if d, snap, err := s.Serving(r.Context(), envID, id); err == nil { // else Invoke says why
		sp := Of(snap.Resource)
		if runner := s.streamRunner(r.Context(), sp, snap.Resource); runner != "" {
			s.serveStream(w, r, runner, d, snap, sp, c)
			return
		}
	}
	serveTrigger(w, r, envID, id, c, SetMaxBody.Get(s.Config, config.Instance), s.Invoke)
}

func serveTrigger(w http.ResponseWriter, r *http.Request, envID, id string, c HTTPCall, limit int,
	invoke func(ctx context.Context, envID, resID string, req Request) (*Response, error)) {
	start := time.Now()
	body, err := readAllLimited(r, limit)
	if err != nil {
		WriteProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large",
			fmt.Sprintf("Function requests are limited to %d bytes. An admin can raise it: kild config set functions.http.max_body %d", limit, limit*2))
		return
	}
	res, err := invoke(r.Context(), envID, id, Request{Trigger: TriggerHTTP, Method: r.Method, Path: c.path(), Query: r.URL.RawQuery, Header: triggerHeader(r, c), Body: body})
	if err != nil {
		WriteProblem(w, http.StatusServiceUnavailable, "not_deployed", "Not deployed", err.Error())
		return
	}
	writeResponse(w, r, res, c, time.Since(start))
}

func (c HTTPCall) path() string {
	if c.Path == "" || c.Path[0] != '/' {
		return "/" + c.Path
	}
	return c.Path
}

// triggerHeader is what the function gets of r's headers.
func triggerHeader(r *http.Request, c HTTPCall) http.Header {
	h := r.Header.Clone()
	StripTriggerHeaders(h)
	for _, k := range hopHeaders {
		h.Del(k)
	}
	if !c.OwnOrigin {
		h.Del("Cookie") // on Kild's origin its cookies are Kild's (the session), never the function's
	}
	if c.StripAuth {
		h.Del("Authorization")
	}
	h.Set("X-Forwarded-Host", r.Host)
	if c.ClientIP != "" {
		h.Set("X-Forwarded-For", c.ClientIP)
	}
	return h
}

// writeResponse writes what the function answered; gw is the time the
// gateway took (D168, Server-Timing kild-gw; negative: not timed).
func writeResponse(w http.ResponseWriter, r *http.Request, res *Response, c HTTPCall, gw time.Duration) {
	if res.Status == 0 {
		WriteProblem(w, http.StatusBadGateway, "function_failed", "The function did not answer", res.Error)
		return
	}
	writeHead(w, res, c, gw)
	w.WriteHeader(res.Status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(res.Body)
	}
}

// writeHead sets the answer's headers.
func writeHead(w http.ResponseWriter, res *Response, c HTTPCall, gw time.Duration) {
	copyHeader(w.Header(), res.Header, c)
	if res.serverTiming { // after the function's own entries, which copyHeader keeps
		w.Header().Add(router.ServerTimingHeader, router.ServerTiming("kild-fn", time.Duration(res.DurationMs)*time.Millisecond))
		if gw >= 0 {
			w.Header().Add(router.ServerTimingHeader, router.ServerTiming("kild-gw", gw))
		}
	}
	if !c.OwnOrigin {
		// What a function answers is user content on the dashboard's origin: a sandboxed, opaque origin
		// keeps its scripts away from the dashboard's storage and API (CSP sandbox).
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-downloads")
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
}

// copyHeader copies a function's response headers that may reach the client.
func copyHeader(dst, src http.Header, c HTTPCall) {
	for k, vs := range src {
		if containsFold(hopHeaders, k) || !c.OwnOrigin && strings.EqualFold(k, "Set-Cookie") || strings.HasPrefix(strings.ToLower(k), "sec-websocket-") {
			continue
		}
		dst[http.CanonicalHeaderKey(k)] = vs
	}
}

// WriteProblem writes an RFC 9457 problem, the API's error shape.
func WriteProblem(w http.ResponseWriter, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"type":%q,"title":%q,"status":%d,"detail":%q,"code":%q}`, "urn:kild:problem:"+code, title, status, detail, code)
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func readAllLimited(r *http.Request, limit int) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err == nil && len(b) > limit {
		err = errors.New("too large")
	}
	return b, err
}
