package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	kconnect "github.com/lu2000luk/kild/core/connect"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sshgw"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// kild connect (D211, D263 to D266): a laptop joins an environment's
// network. Ports mode: POST sessions answers the SSH gateway, a short token
// scoped to this environment and the services to forward; the CLI listens
// on 127.0.0.1 and dials each by its .internal name through the gateway.
// Tunnel mode: POST peers records the laptop's WireGuard public key and
// answers its address, the node's key and endpoint. HTTP mode (D312) is
// ports mode with the SSH connection carried in a WebSocket on this origin
// (GET /v1/connect/peers/{id}/stream, ops_connect_stream.go), for networks
// that only let the web through. Edit rights on the
// environment (a protected one needs its grant); everything is audited.
// Live: connect.updated on env.<id>.

// ConnectForward is one service the CLI listens for.
type ConnectForward struct {
	ResourceID string `json:"resourceId,omitempty"`
	Service    string `json:"service" doc:"The service's name, or the destination asked for."`
	Host       string `json:"host" doc:"The name dialled inside the environment: <hostname>.internal."`
	Port       int    `json:"port"`
	LocalPort  int    `json:"localPort" doc:"The suggested local port: the same, moved up by 10000 below 1024. The CLI takes the next free one when it is taken."`
	Scheme     string `json:"scheme,omitempty" doc:"For the line to copy: postgres, mysql, redis, mongodb or http."`
	State      string `json:"state" enum:"running,asleep,stopped" doc:"running: answers now. asleep: wake it with --wake. stopped: not deployed or stopped by hand."`
}

// ConnectUnavailable is a resource that cannot be forwarded, and why.
type ConnectUnavailable struct {
	ResourceID string `json:"resourceId"`
	Service    string `json:"service"`
	Reason     string `json:"reason"`
}

// ConnectGateway is how the CLI reaches the SSH gateway.
type ConnectGateway struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user" doc:"The SSH user: the workload connections are dialled from (any running one in the environment)."`
	HostKey string `json:"hostKey" doc:"The gateway's host key (authorized_keys form); the CLI accepts no other."`
}

// ConnectSession is a ports-mode session.
type ConnectSession struct {
	Peer        ConnectPeerView      `json:"peer"`
	Token       string               `json:"token" doc:"The SSH password: a token for this environment only, ending at expiresAt. Shown once."`
	ExpiresAt   time.Time            `json:"expiresAt"`
	Gateway     ConnectGateway       `json:"gateway"`
	Forwards    []ConnectForward     `json:"forwards"`
	Unavailable []ConnectUnavailable `json:"unavailable"`
	Stream      string               `json:"stream,omitempty" doc:"HTTP mode: the WebSocket path that carries the SSH connection, on this server's own address (send the token as Authorization: Bearer). Empty in ports mode."`
	ConnectClient
}

// ConnectClient is the CLI's behaviour, from the environment's settings.
type ConnectClient struct {
	Bind             string `json:"bind" doc:"connect.local.bind"`
	HeartbeatSeconds int    `json:"heartbeatSeconds" doc:"connect.heartbeat.interval"`
	MaxBackoffSecs   int    `json:"maxBackoffSeconds" doc:"connect.reconnect.max_backoff"`
	HandshakeSeconds int    `json:"handshakeSeconds" doc:"connect.handshake.timeout"`
	KeepaliveSeconds int    `json:"keepaliveSeconds" doc:"connect.http.keepalive"`
	ProxyPort        int    `json:"proxyPort" doc:"connect.http.proxy_port (0: no local proxy)"`
}

// ConnectTunnel is a tunnel-mode device's configuration.
type ConnectTunnel struct {
	Peer       ConnectPeerView `json:"peer"`
	Address    string          `json:"address" doc:"The device's tunnel address, 10.249.3.7/32."`
	PublicKey  string          `json:"publicKey" doc:"The node's WireGuard public key."`
	Endpoint   string          `json:"endpoint" doc:"host:port the device sends WireGuard packets to."`
	AllowedIPs []string        `json:"allowedIps" doc:"What the tunnel routes: the environment's networks, on every node it runs on now, and the server's tunnel address. Nothing else."`
	DNS        string          `json:"dns,omitempty" doc:"The environment's resolver, for .internal names only (split DNS)."`
	Domain     string          `json:"domain" doc:"The suffix the resolver answers: internal."`
	ConnectClient
}

// ConnectPeerView is a connected device as the API shows it.
type ConnectPeerView struct {
	*kconnect.Peer
	Mine bool `json:"mine" doc:"It is one of your own devices."`
}

// ConnectInfo is an environment's connect state, for its settings page.
type ConnectInfo struct {
	Available bool              `json:"available" doc:"The flag is on (flags.connect)."`
	Enabled   bool              `json:"enabled" doc:"connect.environment.enabled for this environment."`
	Modes     string            `json:"modes" enum:"ports+http,ports,http,tunnel,tunnel+http,both,all" doc:"connect.environment.modes: modes joined with +; both is ports+tunnel, all every mode."`
	Gateway   string            `json:"gateway,omitempty" doc:"Why ports mode cannot work now, with the fix; empty when it can."`
	Tunnel    string            `json:"tunnel,omitempty" doc:"The environment's WireGuard endpoint once a device used tunnel mode."`
	Command   string            `json:"command" doc:"The command to copy."`
	CanManage bool              `json:"canManage" doc:"You may revoke anyone's device here."`
	Devices   []ConnectPeerView `json:"devices" doc:"Live devices, newest first."`
}

func (s *Server) connectView(p *kconnect.Peer, me string) ConnectPeerView {
	c := *p
	return ConnectPeerView{Peer: &c, Mine: p.UserID == me}
}

func (s *Server) connectChanged(ctx context.Context, envID, id string) {
	s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), "connect.updated", id, nil))
}

func (s *Server) connectClient(chain config.Chain) ConnectClient {
	return ConnectClient{Bind: kconnect.SetLocalBind.Get(s.cfg, chain), HeartbeatSeconds: int(kconnect.SetHeartbeat.Get(s.cfg, chain) / time.Second),
		MaxBackoffSecs: int(kconnect.SetMaxBackoff.Get(s.cfg, chain) / time.Second), HandshakeSeconds: int(kconnect.SetHandshake.Get(s.cfg, chain) / time.Second),
		KeepaliveSeconds: int(kconnect.SetHTTPKeepalive.Get(s.cfg, chain) / time.Second), ProxyPort: kconnect.SetHTTPProxyPort.Get(s.cfg, chain)}
}

// connectAllowed checks the flag, the environment's switch and the mode.
func (s *Server) connectAllowed(e *domain.Environment, chain config.Chain, mode string) error {
	if !kconnect.Flag.OnFor(s.cfg, e.ProjectID) {
		return problem(http.StatusForbidden, "connect_disabled", "kild connect is off", "An admin turned flags.connect off. Turn it on: kild config set flags.connect true.")
	}
	if !kconnect.SetEnvEnabled.Get(s.cfg, chain) {
		return problem(http.StatusConflict, "connect_off", "kild connect is off for "+e.Name,
			"Each environment is off until someone turns it on: Environment settings › kild connect, or kild config set connect.environment.enabled true --scope environment --id "+e.ID+".")
	}
	if m := kconnect.SetModes.Get(s.cfg, chain); !kconnect.Allows(m, mode) {
		use := "Allow it"
		for _, o := range []string{kconnect.ModePorts, kconnect.ModeHTTP, kconnect.ModeTunnel} {
			if o != mode && kconnect.Allows(m, o) {
				use = "Use --mode " + o + ", or allow it"
				break
			}
		}
		return problem(http.StatusConflict, "mode_off", mode+" mode is off for "+e.Name,
			fmt.Sprintf("connect.environment.modes is %s here. %s: kild config set connect.environment.modes %s --scope environment --id %s.", m, use, withMode(m, mode), e.ID))
	}
	return nil
}

// withMode is the modes value that adds mode to m, for the fix in mode_off.
func withMode(m, mode string) string {
	var set []string
	for _, o := range []string{kconnect.ModePorts, kconnect.ModeTunnel, kconnect.ModeHTTP} {
		if o == mode || kconnect.Allows(m, o) {
			set = append(set, o)
		}
	}
	switch v := strings.Join(set, "+"); {
	case len(set) == 3:
		return "all"
	case v == "ports+tunnel":
		return "both"
	default:
		return v
	}
}

func (s *Server) connectService() *kconnect.Service {
	if s.conn == nil {
		s.conn = kconnect.New(s.st, s.cfg, s.log)
	}
	return s.conn
}

func (s *Server) startConnect(ctx context.Context) {
	svc := s.connectService()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		svc.Run(ctx, s.connectHooks())
	}()
}

func (s *Server) connectHooks() kconnect.Hooks {
	return kconnect.Hooks{
		Apply: s.connectApply,
		Allowed: func(ctx context.Context, envID, mode string) bool {
			e, err := s.st.GetEnvironment(ctx, envID)
			if err != nil {
				return !errors.Is(err, store.ErrNotFound)
			}
			return s.connectAllowed(e, s.envChain(ctx, e), mode) == nil
		},
		Ended: func(ctx context.Context, peers []*kconnect.Peer) {
			for _, p := range peers {
				s.connectEnded(ctx, p)
			}
		},
	}
}

// connectEnded revokes a ports or http device's token, so the gateway drops
// it, and closes its http-mode WebSockets at once.
func (s *Server) connectEnded(ctx context.Context, p *kconnect.Peer) {
	s.connStreams.end(p.ID)
	if p.TokenID != "" {
		if err := s.st.RevokeToken(ctx, p.TokenID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Warn("connect: revoke the device's token", "peer", p.ID, "err", err)
		}
	}
	s.connectChanged(ctx, p.EnvironmentID, p.ID)
}

// connectNet reaches the environment's network component and its network.
func (s *Server) connectNet(ctx context.Context, e *domain.Environment, ensure bool) (networkv1connect.NetworkServiceClient, *networkv1.Network, error) {
	head, err := s.st.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, nil, err
	}
	id, _, err := s.deploy.Binding(ctx, e, head.Document, nil, deploy.KindNetwork)
	if err != nil {
		return nil, nil, err
	}
	if id == "" {
		return nil, nil, problem(http.StatusConflict, "no_network", "No network component",
			"Tunnel mode joins the environment's network, and none is set up. Add net/bridge in Settings › Components, or use ports mode: kild connect --mode ports.")
	}
	cl, err := s.deploy.Components().Network(id)
	if err != nil {
		return nil, nil, err
	}
	caps, err := cl.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, nil, err
	}
	if !caps.Msg.GetCapabilities().GetConnect() {
		return nil, nil, problem(http.StatusConflict, "no_tunnels", "This network cannot run tunnels",
			"The network component "+id+" has no WireGuard tunnels (net/bridge has). Use ports mode: kild connect --mode ports.")
	}
	if !ensure {
		return cl, nil, nil
	}
	ens, err := cl.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{
		Id: e.ID, ProjectId: e.ProjectID, EnvironmentId: e.ID, Ipv4: true}}))
	if err != nil {
		return nil, nil, err
	}
	return cl, ens.Msg.GetNetwork(), nil
}

// connectApply is the sweep's Apply: the tunnel to exactly peers.
func (s *Server) connectApply(ctx context.Context, t *kconnect.Tunnel, peers []*kconnect.Peer) ([]kconnect.Status, error) {
	e, err := s.st.GetEnvironment(ctx, t.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, kconnect.ErrEnvironmentGone
	}
	if err != nil {
		return nil, err
	}
	cl, _, err := s.connectNet(ctx, e, len(peers) > 0)
	if err != nil {
		if len(peers) == 0 {
			return nil, nil // nothing to remove where there is no tunnel network
		}
		return nil, err
	}
	req := &networkv1.SetConnectRequest{NetworkId: e.ID}
	if len(peers) > 0 {
		svc := s.connectService()
		key, err := svc.PrivateKey(ctx, t)
		if err != nil {
			return nil, err
		}
		pool, err := svc.Pool(t.Index)
		if err != nil {
			return nil, err
		}
		req.PrivateKey, req.Address, req.ListenPort = key, netip.PrefixFrom(pool.Gateway, pool.Prefix.Bits()).String(), uint32(svc.Port(t.Index))
		for _, p := range peers {
			req.Peers = append(req.Peers, &networkv1.ConnectPeer{PublicKey: p.PublicKey, Address: p.Address})
		}
	}
	res, err := cl.SetConnect(ctx, connect.NewRequest(req))
	if err != nil {
		if len(peers) == 0 && connect.CodeOf(err) == connect.CodeNotFound {
			return nil, nil
		}
		return nil, err
	}
	var out []kconnect.Status
	for _, x := range res.Msg.GetPeers() {
		st := kconnect.Status{PublicKey: x.GetPublicKey(), Rx: x.GetRxBytes(), Tx: x.GetTxBytes()}
		if h := x.GetLastHandshakeUnix(); h > 0 {
			st.LastHandshake = time.Unix(h, 0)
		}
		out = append(out, st)
	}
	return out, nil
}

// connectHost is the host the CLI reached the API at, without a port.
func connectHost(ctx context.Context) string {
	h := requestFrom(ctx).Host
	if x, _, err := net.SplitHostPort(h); err == nil {
		h = x
	}
	return h
}

// connectTargets lists what an environment's head document can forward
// (one entry per TCP port) and what it cannot, with why. Pure.
func connectTargets(doc *domain.Document, serving map[string]*domain.Deployment, defPort int, engineOf func(*domain.Resource) string) ([]ConnectForward, []ConnectUnavailable) {
	hosts := domain.EffectiveHostnames(doc)
	var fw []ConnectForward
	var un []ConnectUnavailable
	ids := make([]string, 0, len(doc.Resources))
	for id := range doc.Resources {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(doc.Resources[a].Name, doc.Resources[b].Name) })
	for _, id := range ids {
		r := doc.Resources[id]
		if r.InHA(domain.HAVoter, domain.HAProxy) { // the database's own name is how its proxy is reached
			continue
		}
		if r.Kind != domain.KindService && r.Kind != domain.KindDatabase {
			why := map[domain.ResourceKind]string{domain.KindCron: "a cron job only runs on its schedule", domain.KindFunction: "a function answers HTTP on its trigger URL, not a TCP port",
				domain.KindSandbox: "reach a sandbox with kild sandbox ssh",
				domain.KindVM:      "reach a virtual machine by its name from the services beside it, on its console (kild vm console), or over SSH through a TCP port in its Networking settings"}[r.Kind]
			if why == "" {
				why = "a " + string(r.Kind) + " has no TCP port"
			}
			if r.Kind != domain.KindVolume { // volumes belong to their service
				un = append(un, ConnectUnavailable{ResourceID: id, Service: r.Name, Reason: why})
			}
			continue
		}
		state := "stopped"
		if d := serving[domain.HAFront(doc, id)]; d != nil {
			state = map[domain.DeploymentState]string{domain.DeployActive: "running", domain.DeploySleeping: "asleep"}[d.State]
			if state == "" {
				state = "stopped"
			}
		}
		scheme := ""
		var ports []int
		if r.InHA(domain.HAReader) {
			ports, scheme = []int{5432}, "postgres"
		} else if eng := engineOf(r); eng != "" {
			if p, err := strconv.Atoi(dbx.DefaultPort(dbx.Engine(eng))); err == nil {
				ports, scheme = append(ports, p), map[string]string{"postgres": "postgres", "mysql": "mysql", "redis": "redis", "mongo": "mongodb"}[eng]
			}
		}
		if p := vars.HTTPPort(r, defPort); p > 0 && !r.InHA() && !slices.Contains(ports, p) && (r.Kind == domain.KindService || len(ports) == 0) {
			ports = append(ports, p)
			if scheme == "" {
				scheme = "http"
			}
		}
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			if k, _ := m["kind"].(string); k == "tcp" {
				if p := int(cfgNum(m, "port")); p > 0 && !slices.Contains(ports, p) {
					ports = append(ports, p)
				}
			}
		}
		if len(ports) == 0 {
			un = append(un, ConnectUnavailable{ResourceID: id, Service: r.Name, Reason: "it listens on no TCP port (set PORT, or a TCP port in Networking)"})
			continue
		}
		for i, p := range ports {
			sc := scheme
			if i > 0 {
				sc = ""
			}
			fw = append(fw, ConnectForward{ResourceID: id, Service: r.Name, Host: hosts[id] + ".internal", Port: p, LocalPort: suggestLocal(p), Scheme: sc, State: state})
		}
	}
	return fw, un
}

// suggestLocal keeps the port, moved up by 10000 below 1024 (no privileges needed).
func suggestLocal(p int) int {
	if p < 1024 {
		return p + 10000
	}
	return p
}

// pickForwards keeps the forwards want names ("name", "name:port"), or all
// of them. Unknown names are an error naming what exists.
func pickForwards(all []ConnectForward, un []ConnectUnavailable, want []string) ([]ConnectForward, error) {
	if len(want) == 0 {
		return all, nil
	}
	var out []ConnectForward
	for _, w := range want {
		name, port, _ := strings.Cut(w, ":")
		n, _ := strconv.Atoi(port)
		found := false
		for _, f := range all {
			if (strings.EqualFold(f.Service, name) || f.ResourceID == name || strings.EqualFold(strings.TrimSuffix(f.Host, ".internal"), name)) && (n == 0 || f.Port == n) {
				out, found = append(out, f), true
			}
		}
		if found {
			continue
		}
		for _, u := range un {
			if strings.EqualFold(u.Service, name) || u.ResourceID == name {
				return nil, problem(http.StatusConflict, "unavailable", u.Service+" cannot be forwarded", u.Reason+".")
			}
		}
		if n > 0 { // a service's other port: allowed, it is inside the environment
			for _, f := range all {
				if strings.EqualFold(f.Service, name) || f.ResourceID == name {
					f.Port, f.LocalPort, f.Scheme = n, suggestLocal(n), ""
					out, found = append(out, f), true
					break
				}
			}
		}
		if !found {
			var names []string
			for _, f := range all {
				if !slices.Contains(names, f.Service) {
					names = append(names, f.Service)
				}
			}
			return nil, problem(http.StatusNotFound, "not_found", "No service "+name, "This environment has: "+strings.Join(names, ", ")+".")
		}
	}
	return out, nil
}

// connectJump picks the workload connections are dialled from: a running
// service, else a running database, by name.
func connectJump(doc *domain.Document, fw []ConnectForward) string {
	for _, k := range []domain.ResourceKind{domain.KindService, domain.KindDatabase} {
		for _, f := range fw {
			if f.State == "running" && f.ResourceID != "" && doc.Resources[f.ResourceID].Kind == k {
				return f.ResourceID
			}
		}
	}
	return ""
}

func (s *Server) registerConnect() {
	tags := []string{"kild connect"}
	svc := s.connectService()
	s.registerConnectStream()

	type infoIn struct {
		ID string `path:"id" doc:"Environment id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-connect", Method: http.MethodGet, Path: "/v1/environments/{id}/connect", Tags: tags,
		Summary: "An environment's kild connect state", Description: "Whether it is on, its modes, why ports mode cannot work now, and the live devices. Read rights."},
		func(ctx context.Context, in *infoIn) (*struct{ Body ConnectInfo }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := accessChain(e, pr)
			out := ConnectInfo{Available: kconnect.Flag.OnFor(s.cfg, e.ProjectID), Enabled: kconnect.SetEnvEnabled.Get(s.cfg, chain), Modes: kconnect.SetModes.Get(s.cfg, chain),
				Command: "kild connect " + domain.Slugify(e.Name) + " --project " + domain.Slugify(pr.Name), Devices: []ConnectPeerView{}}
			out.CanManage = s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindEnvironment, ID: e.ID, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Env: e}) == nil
			if err := s.connectGatewayOK(chain, kconnect.ModePorts); err != nil {
				var pe *Problem
				if errors.As(err, &pe) {
					out.Gateway = pe.Detail
				}
			}
			if t, err := svc.TunnelOf(ctx, e.ID); err == nil && t != nil {
				out.Tunnel = s.connectEndpoint(ctx, t)
			}
			list, err := svc.List(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, d := range list {
				out.Devices = append(out.Devices, s.connectView(d, p.User.ID))
			}
			return &struct{ Body ConnectInfo }{out}, nil
		})

	type sessionIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body struct {
			Device       string   `json:"device" minLength:"1" maxLength:"64" doc:"The device's name; the CLI sends its host name."`
			System       string   `json:"system,omitempty" maxLength:"64" doc:"e.g. darwin/arm64."`
			Mode         string   `json:"mode,omitempty" enum:"ports,http" doc:"ports (default): the CLI dials the SSH gateway. http: it carries the same SSH connection in a WebSocket on this server's address (the answer's stream), for networks that only allow the web."`
			Services     []string `json:"services,omitempty" maxItems:"100" doc:"Only these: a service's name, or name:port for one port (also one it does not declare). Empty: every service and database."`
			Destinations []string `json:"destinations,omitempty" maxItems:"20" doc:"Extra host:port destinations inside the environment (a private address); the gateway's forwarding rule applies."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-connect-session", Method: http.MethodPost, Path: "/v1/environments/{id}/connect/sessions", Tags: tags,
		Summary: "Start a ports-mode or http-mode session",
		Description: "Records the device (replacing the same device's earlier session), makes a token for this environment only that ends after connect.peer.ttl, " +
			"and answers the SSH gateway with its host key and the forwards. In http mode the answer's stream is the WebSocket that carries the SSH connection. Edit rights; audited."},
		func(ctx context.Context, in *sessionIn) (*struct{ Body ConnectSession }, error) {
			mode := kconnect.ModePorts
			if in.Body.Mode == kconnect.ModeHTTP {
				mode = kconnect.ModeHTTP
			}
			p, e, pr, chain, err := s.connectCaller(ctx, in.ID, mode)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.connectGatewayOK(chain, mode); err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			serving, err := s.st.ServingDeployments(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			all, un := connectTargets(head.Document, serving, deploy.DefaultPort(s.cfg, e.ProjectID, e.ID), s.engineOf)
			fw, err := pickForwards(all, un, in.Body.Services)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, d := range in.Body.Destinations {
				h, port, err := net.SplitHostPort(d)
				n, _ := strconv.Atoi(port)
				if err != nil || n < 1 || n > 65535 {
					return nil, s.fail(problem(http.StatusUnprocessableEntity, "invalid", "Not host:port", strconv.Quote(d)+" is not host:port, e.g. 10.89.0.7:5432."))
				}
				if err := sshgw.ForwardAllowed(h, sshgw.SetForwardPublic.Get(s.cfg, chain)); err != nil {
					return nil, s.fail(problem(http.StatusForbidden, "forward_refused", "Destination refused", err.Error()))
				}
				fw = append(fw, ConnectForward{Service: d, Host: h, Port: n, LocalPort: suggestLocal(n), State: "running"})
			}
			jump := connectJump(head.Document, all)
			if jump == "" {
				for _, f := range all {
					if f.State == "asleep" {
						return nil, s.fail(problem(http.StatusConflict, "environment_asleep", e.Name+" is asleep",
							"Nothing in it runs now, so there is nothing to connect through. Wake it and connect: kild connect "+domain.Slugify(e.Name)+" --wake"))
					}
				}
				return nil, s.fail(problem(http.StatusConflict, "nothing_running", "Nothing runs in "+e.Name,
					"Ports mode connects through a running service, and none runs here. Deploy one first (kild up), then connect again."))
			}
			ttl := kconnect.SetPeerTTL.Get(s.cfg, chain)
			tok, secret, err := s.Auth.CreateToken(ctx, p.User.ID, auth.TokenInput{Type: domain.TokenFederated, Name: "kild connect · " + strings.TrimSpace(in.Body.Device), Device: p.Marked(nil),
				ProjectID: e.ProjectID, EnvironmentID: e.ID, Scopes: []string{"environment:edit"}, ExpiresAt: time.Now().Add(ttl), Source: "connect"})
			if err != nil {
				return nil, s.fail(err)
			}
			peer, _, replaced, err := svc.Upsert(ctx, kconnect.Input{ProjectID: e.ProjectID, EnvironmentID: e.ID, UserID: p.User.ID, UserName: p.User.Name,
				Device: in.Body.Device, System: in.Body.System, Mode: mode, TokenID: tok.ID, ThroughMain: p.ThroughMain(), Chain: chain})
			if err != nil {
				_ = s.st.RevokeToken(ctx, tok.ID)
				return nil, s.fail(err)
			}
			for _, id := range replaced {
				_ = s.st.RevokeToken(ctx, id)
			}
			info := s.sshGateway().Info()
			host := info.Host
			if host == "" {
				host = connectHost(ctx)
			}
			out := ConnectSession{Peer: s.connectView(peer, p.User.ID), Token: secret, ExpiresAt: tok.ExpiresAt, Forwards: fw, Unavailable: un, ConnectClient: s.connectClient(chain),
				Gateway: ConnectGateway{Host: host, Port: info.Port, User: jump + "." + e.ID + "." + e.ProjectID, HostKey: info.PublicKey}}
			if mode == kconnect.ModeHTTP {
				out.Stream = "/v1/connect/peers/" + peer.ID + "/stream"
			}
			if out.Forwards == nil {
				out.Forwards = []ConnectForward{}
			}
			if out.Unavailable == nil {
				out.Unavailable = []ConnectUnavailable{}
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "connect.session", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				After: map[string]any{"peer": peer.ID, "device": peer.Device, "system": peer.System, "mode": peer.Mode, "forwards": len(fw), "expiresAt": peer.ExpiresAt}})
			s.connectChanged(ctx, e.ID, peer.ID)
			return &struct{ Body ConnectSession }{out}, nil
		})

	type peerIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body struct {
			Device    string `json:"device" minLength:"1" maxLength:"64" doc:"The device's name; the CLI sends its host name."`
			System    string `json:"system,omitempty" maxLength:"64" doc:"e.g. darwin/arm64."`
			PublicKey string `json:"publicKey" minLength:"44" maxLength:"44" doc:"The device's WireGuard public key (base64). The private key never leaves the device."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-connect-peer", Method: http.MethodPost, Path: "/v1/environments/{id}/connect/peers", Tags: tags,
		Summary: "Join the environment's WireGuard tunnel",
		Description: "Records the device's public key with an address from the environment's block (replacing the same device's earlier key), brings the node's interface " +
			"to the new peer set, and answers the tunnel's configuration. The peer reaches this environment's network and its resolver, nothing else. Edit rights; audited."},
		func(ctx context.Context, in *peerIn) (*struct{ Body ConnectTunnel }, error) {
			p, e, pr, chain, err := s.connectCaller(ctx, in.ID, kconnect.ModeTunnel)
			if err != nil {
				return nil, s.fail(err)
			}
			_, nw, err := s.connectNet(ctx, e, true)
			if err != nil {
				return nil, s.fail(err)
			}
			peer, t, _, err := svc.Upsert(ctx, kconnect.Input{ProjectID: e.ProjectID, EnvironmentID: e.ID, UserID: p.User.ID, UserName: p.User.Name,
				Device: in.Body.Device, System: in.Body.System, Mode: kconnect.ModeTunnel, PublicKey: in.Body.PublicKey, ThroughMain: p.ThroughMain(), Chain: chain})
			if err != nil {
				return nil, s.fail(err)
			}
			// Apply now, so a node that cannot run the tunnel says why here, not in a log.
			live, err := svc.List(ctx, e.ID)
			if err == nil {
				live = slices.DeleteFunc(live, func(x *kconnect.Peer) bool { return x.Mode != kconnect.ModeTunnel })
				_, err = s.connectApply(ctx, t, live)
			}
			if err != nil {
				_, _ = svc.Revoke(ctx, peer.ID, "Kild (the tunnel could not start)")
				return nil, s.fail(err)
			}
			pool, err := svc.Pool(t.Index)
			if err != nil {
				return nil, s.fail(err)
			}
			out := ConnectTunnel{Peer: s.connectView(peer, p.User.ID), Address: peer.Address, PublicKey: t.PublicKey, Endpoint: s.connectEndpoint(ctx, t),
				AllowedIPs: []string{netip.PrefixFrom(pool.Gateway, 32).String()}, DNS: nw.GetDns(), Domain: "internal", ConnectClient: s.connectClient(chain)}
			if c := nw.GetIpv4Cidr(); c != "" {
				out.AllowedIPs = append([]string{c}, out.AllowedIPs...)
			}
			for _, r := range s.mesh.Ranges(e.ID) { // its replicas on other nodes (D356); a node it gets later needs a new session
				out.AllowedIPs = append(out.AllowedIPs, r.String())
			}
			if h, _, err := net.SplitHostPort(out.DNS); err == nil {
				out.DNS = h
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "connect.tunnel", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				After: map[string]any{"peer": peer.ID, "device": peer.Device, "system": peer.System, "address": peer.Address, "publicKey": peer.PublicKey, "expiresAt": peer.ExpiresAt}})
			s.connectChanged(ctx, e.ID, peer.ID)
			return &struct{ Body ConnectTunnel }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-connect-peers", Method: http.MethodGet, Path: "/v1/environments/{id}/connect/peers", Tags: tags,
		Summary: "An environment's connected devices", Description: "Live devices of both modes, newest first, with last seen and traffic. Read rights."},
		func(ctx context.Context, in *infoIn) (*struct{ Body []ConnectPeerView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := svc.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := []ConnectPeerView{}
			for _, d := range list {
				out = append(out, s.connectView(d, p.User.ID))
			}
			return &struct{ Body []ConnectPeerView }{out}, nil
		})

	type beatIn struct {
		ID   string `path:"id" doc:"Device id."`
		Body struct {
			RxBytes uint64 `json:"rxBytes,omitempty" doc:"Ports mode: bytes from the device into the environment since it connected."`
			TxBytes uint64 `json:"txBytes,omitempty" doc:"Ports mode: bytes back to the device."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "connect-heartbeat", Method: http.MethodPost, Path: "/v1/connect/peers/{id}/heartbeat", Tags: tags,
		Summary:     "Report a connected device alive",
		Description: "The CLI calls it every connect.heartbeat.interval. 410 with peer_revoked, peer_replaced or peer_expired tells it to stop, and why. Your own devices only."},
		func(ctx context.Context, in *beatIn) (*struct{ Body ConnectPeerView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			cur, err := svc.Get(ctx, in.ID)
			if err != nil || cur.UserID != p.User.ID {
				return nil, s.fail(problem(http.StatusGone, "peer_expired", "Session ended", "This device's session expired and was cleaned up. Connect again: kild connect."))
			}
			d, err := svc.Heartbeat(ctx, in.ID, in.Body.RxBytes, in.Body.TxBytes)
			if err != nil {
				return nil, s.fail(err)
			}
			s.connectChanged(ctx, d.EnvironmentID, d.ID)
			return &struct{ Body ConnectPeerView }{s.connectView(d, p.User.ID)}, nil
		})

	type revokeIn struct {
		ID      string `path:"id" doc:"Device id."`
		Confirm bool   `query:"confirm" doc:"Required: the device is cut off at once."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-connect-peer", Method: http.MethodDelete, Path: "/v1/connect/peers/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Disconnect or revoke a device",
		Description: "Your own device (the CLI calls it when you press Ctrl-C), or anyone's with manage rights on the environment. Its token goes and its tunnel peer " +
			"is dropped within one sweep; a running CLI says who revoked it. Needs confirm=true; audited."},
		func(ctx context.Context, in *revokeIn) (*empty, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Disconnecting the device", "?confirm=true"))
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := svc.Get(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			act := authz.Read
			if d.UserID != p.User.ID {
				act = authz.Manage
			}
			e, pr, err := s.Authz.Env(ctx, p, act, d.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := svc.Revoke(ctx, d.ID, p.User.Name); err != nil {
				return nil, s.fail(err)
			}
			s.connectEnded(ctx, d)
			action := "connect.revoke"
			if d.UserID == p.User.ID {
				action = "connect.disconnect"
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "environment", TargetID: e.ID, TargetName: e.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Before: map[string]any{"peer": d.ID, "device": d.Device, "user": d.UserName, "mode": d.Mode, "rxBytes": d.RxBytes, "txBytes": d.TxBytes}})
			return nil, nil
		})
}

// connectCaller checks the caller may connect to the environment in mode:
// edit rights (a protected environment's grant included), the flag, the switch.
func (s *Server) connectCaller(ctx context.Context, envID, mode string) (*auth.Principal, *domain.Environment, *domain.Project, config.Chain, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	e, pr, err := s.Authz.Env(ctx, p, authz.Edit, envID)
	if err != nil {
		var pe *Problem
		if errors.As(s.fail(err), &pe) && pe.Status == http.StatusForbidden {
			return nil, nil, nil, nil, problem(http.StatusForbidden, "forbidden", "You may not connect to this environment",
				"kild connect needs edit rights on the environment; a protected environment also needs its explicit grant (Environment settings › Protection). Ask a project owner.")
		}
		return nil, nil, nil, nil, err
	}
	chain := accessChain(e, pr)
	if err := s.connectAllowed(e, chain, mode); err != nil {
		return nil, nil, nil, nil, err
	}
	return p, e, pr, chain, nil
}

// connectGatewayOK explains why ports or http mode cannot work now, naming
// the setting. HTTP mode needs the gateway but not its TCP listener.
func (s *Server) connectGatewayOK(chain config.Chain, mode string) error {
	gw := s.sshGateway()
	switch {
	case mode == kconnect.ModeHTTP && gw == nil:
		return problem(http.StatusConflict, "gateway_off", "The SSH gateway is not running", "HTTP mode carries its connection in a WebSocket, and the gateway serves it. It starts with kild server and kild dev; check the server log for why it did not start.")
	case mode == kconnect.ModeHTTP: // no TCP listener needed; forwarding is checked below
		if !sshgw.SetForward.Get(s.cfg, chain) {
			return problem(http.StatusConflict, "forwarding_off", "Port forwarding is off", "HTTP mode forwards through the SSH gateway's rules, and sshgw.forward.enabled is off for this environment. Turn it on: kild config set sshgw.forward.enabled true.")
		}
	case !sshgw.SetEnabled.Get(s.cfg, config.Instance):
		return problem(http.StatusConflict, "gateway_off", "The SSH gateway is off", "Ports mode runs through its port. An admin turns it on with kild config set sshgw.enabled true (then restart Kild), or use --mode http (the dashboard's own address) or --mode tunnel.")
	case gw == nil:
		return problem(http.StatusConflict, "gateway_off", "The SSH gateway is not running", "It starts with kild server and kild dev; check the server log for why it did not start.")
	case !gw.Info().Listening:
		return problem(http.StatusConflict, "gateway_off", "The SSH gateway is not listening", gw.Info().Error+" Or use --mode http, which needs no gateway port.")
	case !sshgw.SetForward.Get(s.cfg, chain):
		return problem(http.StatusConflict, "forwarding_off", "Port forwarding is off", "Ports mode forwards through the SSH gateway, and sshgw.forward.enabled is off for this environment. Turn it on: kild config set sshgw.forward.enabled true.")
	}
	return nil
}

// connectEndpoint is host:port of an environment's WireGuard interface.
func (s *Server) connectEndpoint(ctx context.Context, t *kconnect.Tunnel) string {
	host := kconnect.SetWGHost.Get(s.cfg, config.Instance)
	if host == "" {
		host = connectHost(ctx)
	}
	return net.JoinHostPort(host, strconv.Itoa(s.connectService().Port(t.Index)))
}
