package api

// kild connect http mode (D312): the CLI's SSH connection to the gateway,
// carried in one WebSocket on the dashboard's own HTTPS address, so it works
// where only the web gets out (port 443, corporate proxies) and needs no
// gateway port, no UDP and no root. The design is chisel's and Dev Tunnels':
// SSH over a WebSocket. SSH already multiplexes the forwarded connections
// with a flow-control window per channel, half-close and per-channel
// refusals, and the gateway already checks the token, the environment, the
// destination (sshgw.forward.*), dials from inside a workload and audits.
// This handler only checks the device before upgrading, so refusals come
// back as explained HTTP problems, and closes the socket at once when the
// device is revoked.

import (
	"context"
	"net"
	"net/http"
	"sync"

	"github.com/coder/websocket"
	"github.com/danielgtaylor/huma/v2"

	kconnect "github.com/lu2000luk/kild/core/connect"
)

// connectStreams holds the open http-mode WebSockets of each device.
type connectStreams struct {
	mu sync.Mutex
	m  map[string]map[*context.CancelFunc]struct{}
}

// add records a stream's cancel; the returned func forgets it.
func (c *connectStreams) add(peerID string, cancel context.CancelFunc) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]map[*context.CancelFunc]struct{}{}
	}
	if c.m[peerID] == nil {
		c.m[peerID] = map[*context.CancelFunc]struct{}{}
	}
	k := &cancel
	c.m[peerID][k] = struct{}{}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.m[peerID], k)
		if len(c.m[peerID]) == 0 {
			delete(c.m, peerID)
		}
	}
}

// end closes every stream of a device.
func (c *connectStreams) end(peerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m[peerID] {
		(*k)()
	}
}

func (s *Server) registerConnectStream() {
	s.mux.HandleFunc("GET /v1/connect/peers/{id}/stream", s.serveConnectStream)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "connect-stream", Method: http.MethodGet, Path: "/v1/connect/peers/{id}/stream", Tags: []string{"kild connect"},
		Summary: "Carry an http-mode device's SSH connection (WebSocket)",
		Description: "Upgrades to a WebSocket whose binary messages are an SSH connection to the gateway, exactly as ports mode dials it on its TCP port: sign in with the session's " +
			"gateway user and token as the password, check the host key, then open direct-tcpip channels to the forwards. Send the session's token as Authorization: Bearer; " +
			"the device must be your own, live and in http mode, and the environment must still allow http mode (connect.environment.modes). Refusals before the upgrade are " +
			"problems: 410 peer_revoked, peer_replaced or peer_expired, 409 mode_off or forwarding_off, 403 when another token is sent. The socket closes at once when the device " +
			"is revoked, and when the session ends (connect.peer.ttl).",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Description: "Device id (the session's peer.id).", Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"101": {Description: "Switching to the WebSocket protocol."}},
	})
}

func (s *Server) serveConnectStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in",
			"Send the session's token as Authorization: Bearer (POST /v1/environments/{id}/connect/sessions with mode http answers it). kild connect --mode http does this.")
		return
	}
	svc := s.connectService()
	d, err := svc.Get(ctx, r.PathValue("id"))
	if err != nil || d.UserID != p.User.ID {
		writeProblem(w, http.StatusGone, "peer_expired", "Session ended", "This device's session expired and was cleaned up. Connect again: kild connect --mode http.")
		return
	}
	if g := svc.Gone(d); g != nil {
		writeErr(w, s.fail(g))
		return
	}
	if d.Mode != kconnect.ModeHTTP {
		writeProblem(w, http.StatusConflict, "wrong_mode", "Not an http-mode device",
			d.Device+" connected in "+d.Mode+" mode, which does not use this stream. Connect again with: kild connect --mode http.")
		return
	}
	if p.Token == nil || p.Token.ID != d.TokenID { // a cookie or another token: never (a web page must not open this)
		writeProblem(w, http.StatusForbidden, "wrong_token", "Not this device's token",
			"Only the token its session answered opens a device's stream. kild connect --mode http sends it.")
		return
	}
	e, err := s.st.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	chain := s.envChain(ctx, e)
	if err := s.connectAllowed(e, chain, kconnect.ModeHTTP); err != nil {
		writeErr(w, s.fail(err))
		return
	}
	if err := s.connectGatewayOK(chain, kconnect.ModeHTTP); err != nil {
		writeErr(w, s.fail(err))
		return
	}
	gw := s.sshGateway()
	ws, err := websocket.Accept(w, r, nil) // no Origin from the CLI; a browser's cross-site Origin is refused by default
	if err != nil {
		return // Accept answered
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	forget := s.connStreams.add(d.ID, cancel)
	defer forget()
	nc := websocket.NetConn(sctx, ws, websocket.MessageBinary)
	remote := &net.TCPAddr{IP: net.ParseIP(s.clientIP(r))}
	if err := gw.ServeConn(sctx, remoteConn{nc, remote}); err != nil {
		_ = ws.Close(websocket.StatusTryAgainLater, "kild: "+err.Error())
		return
	}
	_ = ws.Close(websocket.StatusNormalClosure, "")
}

// remoteConn reports the client's address (a WebSocket has none of its own)
// for the gateway's audit entries.
type remoteConn struct {
	net.Conn
	remote net.Addr
}

func (c remoteConn) RemoteAddr() net.Addr { return c.remote }
