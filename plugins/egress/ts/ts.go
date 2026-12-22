// Package ts is e/ts: egress through a tailnet (D89), using this host's own
// Tailscale (D109). Kild runs no Tailscale node of its own.
//
// It is an l7 path: the network component redirects a project's outbound
// TCP to this component's port for that project; the component reads the
// original destination (SO_ORIGINAL_DST) and dials it from the host, so the
// connection takes the host's Tailscale routes:
//
//   - tailnet destinations (100.64.0.0/10, fd7a:115c:a1e0::/48) are reached
//     directly over the host's tailscale0;
//   - with "Exit node" set, internet destinations leave through that exit
//     node, but only when this host already uses it. Kild sets the host's
//     exit node itself only with "Set the host's exit node" on (off by
//     default): an exit node carries all of the host's internet traffic
//     (SSH sessions, updates, other programs), not only Kild's projects,
//     so that is the owner's call (`tailscale set --exit-node=…`). Until the host uses it, or when it goes offline,
//     internet destinations are refused (fail closed) and Ensure says why
//     and how to fix it.
//
// UDP other than DNS is refused by the network component.
//
// The proxy and the Tailscale it uses are the server's own machine's, so
// workloads on other nodes are refused (Ensure with a node).
package ts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/tailscale"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/internal/reclaim"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "e/ts"

// defaultCmdSeconds is commandTimeoutSeconds' schema default, for a config without it.
const defaultCmdSeconds = 15

func init() { sdk.Register(ID, New) }

// origDst is a seam for tests.
var origDst = originalDst

// Config is the instance config.
type Config struct {
	ExitNode       string `json:"exitNode"`
	ManageExitNode bool   `json:"manageExitNode"`
	PublicAddress  string `json:"publicAddress"`
	ListenAddress  string `json:"listenAddress"`
	PortBase       int    `json:"portBase"`
	PortCount      int    `json:"portCount"`
	DialSeconds    int    `json:"dialTimeoutSeconds"`
	CLIPath        string `json:"cliPath"`
	Socket         string `json:"socket"`
	CmdSeconds     int    `json:"commandTimeoutSeconds"`
	RefreshSeconds int    `json:"refreshSeconds"`
}

// v1Keys are the tsnet-era settings version 2 dropped (D109).
var v1Keys = []string{"authKey", "controlUrl", "tags", "tagPerProject", "hostnamePrefix", "ephemeral", "upTimeoutSeconds"}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Tailscale egress",
  "properties": {
    "exitNode": {"type": "string", "default": "", "title": "Exit node",
      "description": "The tailnet machine internet traffic leaves from: its Tailscale IP (100.x.y.z) or name. This host must use it (sudo tailscale set --exit-node=<it> --exit-node-allow-lan-access=true), or turn on \"Set the host's exit node\". Empty: only tailnet machines are reachable.",
      "x-ui": {"group": "Tailnet", "order": 1, "placeholder": "100.101.102.103"}},
    "manageExitNode": {"type": "boolean", "default": false, "title": "Set the host's exit node",
      "description": "Kild runs tailscale set --exit-node=<Exit node> --exit-node-allow-lan-access=true whenever this host does not use it (and the exit node is online and offered). Warning: ALL of this host's internet traffic then leaves through the exit node (SSH sessions, updates, other programs), not only your projects'; LAN access stays on, so SSH from your network keeps working. Kild never clears it: turning this off leaves the host as it is (sudo tailscale set --exit-node= to stop). Needs Kild's user to be Tailscale's operator.",
      "x-ui": {"group": "Tailnet", "order": 2}},
    "publicAddress": {"type": "string", "default": "", "title": "Expected public address",
      "description": "The exit node's public address, if you know it; \"Check address\" compares against it.", "x-ui": {"group": "Tailnet", "order": 3, "advanced": true}},
    "listenAddress": {"type": "string", "default": "0.0.0.0", "title": "Proxy listen address",
      "description": "Where the redirected connections arrive on this host. Only redirected connections from private addresses are served.", "x-ui": {"group": "Proxy", "order": 10, "advanced": true}},
    "portBase": {"type": "integer", "default": 15100, "minimum": 1024, "maximum": 65000, "title": "First proxy port",
      "x-ui": {"group": "Proxy", "order": 11, "advanced": true}},
    "portCount": {"type": "integer", "default": 500, "minimum": 1, "maximum": 10000, "title": "Proxy ports",
      "description": "One port per project, from the first proxy port up.", "x-ui": {"group": "Proxy", "order": 12, "advanced": true}},
    "dialTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Connect timeout",
      "x-ui": {"group": "Proxy", "order": 13, "unit": "s", "advanced": true}},
    "cliPath": {"type": "string", "default": "tailscale", "title": "tailscale program",
      "description": "The tailscale CLI: a name on PATH or a full path.", "x-ui": {"group": "Host", "order": 20, "advanced": true}},
    "socket": {"type": "string", "default": "", "title": "tailscaled socket",
      "description": "Empty: the CLI's default (/var/run/tailscale/tailscaled.sock on Linux).", "x-ui": {"group": "Host", "order": 21, "advanced": true}},
    "commandTimeoutSeconds": {"type": "integer", "default": 15, "minimum": 1, "maximum": 600, "title": "Command timeout",
      "x-ui": {"group": "Host", "order": 22, "unit": "s", "advanced": true}},
    "refreshSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 3600, "title": "Check every",
      "description": "How often Kild rereads the host's Tailscale state. Internet traffic stops within this long after the host stops using the exit node.",
      "x-ui": {"group": "Host", "order": 23, "unit": "s", "advanced": true}}
  }
}`)

type persisted struct {
	Ports map[string]int `json:"ports"` // project → port offset
}

// view is the host's Tailscale as last read.
type view struct {
	read bool
	up   bool  // tailscaled is logged in and connected: tailnet destinations work
	exit bool  // internet destinations may leave (the configured exit node is in use and online)
	err  error // why not, with the fix
}

// proxy is one project's port.
type proxy struct {
	project string
	port    int
	ln      net.Listener
	cancel  context.CancelFunc
}

type egress struct {
	egressv1connect.UnimplementedEgressServiceHandler
	env  *sdk.Env
	cfg  sdk.Config[Config]
	file state.File

	mu      sync.Mutex
	st      persisted
	proxies map[string]*proxy
	v       view
	loop    bool
	stop    chan struct{}
	once    sync.Once
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	e := &egress{env: env, file: state.New(env.StateDir, "egress.json"), proxies: map[string]*proxy{}, stop: make(chan struct{})}
	if err := e.file.Load(&e.st); err != nil {
		return nil, err
	}
	if e.st.Ports == nil {
		e.st.Ports = map[string]int{}
	}
	closeFn := e.close
	if env.InstanceID != "" {
		release := reclaim.Take(ID+"/"+env.InstanceID, e.close)
		closeFn = func() { release(); e.close() }
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "egress", Version: "0.2.0", DisplayName: "Tailscale egress", Icon: "network",
			Description:    "Sends a project's outbound traffic through this host's Tailscale: to tailnet machines directly, and out through the exit node the host uses.",
			Contracts:      map[string][]string{"egress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 2, LiveReload: true,
			Provides: []string{"egress.l7", "egress.exit-node", "egress.private-destinations"},
		},
		Configure: e.configure,
		Migrate: func(_ context.Context, _ uint32, raw json.RawMessage) (json.RawMessage, []string, error) {
			return tailscale.DropKeys(raw, v1Keys...)
		},
		Health: func(context.Context) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.v.err
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(egressv1connect.NewEgressServiceHandler(e, opts...))
		},
		Close: closeFn,
	}, nil
}

func (e *egress) configure(_ context.Context, raw json.RawMessage) error {
	if _, err := e.cfg.Set(raw); err != nil {
		return err
	}
	e.mu.Lock()
	start := !e.loop
	e.loop = true
	// New ports or listen address: stop the proxies; the next Ensure (every
	// deploy, and the core's cache expiry) opens them again.
	for p, x := range e.proxies {
		x.stop()
		delete(e.proxies, p)
	}
	e.v = view{} // reread with the new settings; Ensure rereads itself until then
	e.mu.Unlock()
	go e.refresh(context.Background())
	if start {
		go e.refresher()
	}
	return nil
}

func (e *egress) refresher() {
	for {
		select {
		case <-e.stop:
			return
		case <-time.After(time.Duration(max(1, e.cfg.Get().RefreshSeconds)) * time.Second):
		}
		e.refresh(context.Background())
	}
}

func (e *egress) close() {
	e.once.Do(func() { close(e.stop) })
	e.mu.Lock()
	defer e.mu.Unlock()
	for p, x := range e.proxies {
		x.stop()
		delete(e.proxies, p)
	}
}

func (x *proxy) stop() {
	x.cancel()
	_ = x.ln.Close()
}

// refresh rereads the host's Tailscale.
func (e *egress) refresh(ctx context.Context) view {
	c := e.cfg.Get()
	cl := tailscale.Client{CLI: c.CLIPath, Socket: c.Socket, Timeout: time.Duration(cmp.Or(c.CmdSeconds, defaultCmdSeconds)) * time.Second}
	v := view{read: true}
	st, err := cl.Status(ctx)
	if err == nil {
		err = st.Up()
	}
	switch {
	case err != nil:
		v.err = err
	case c.ExitNode != "":
		v.up = true
		v.err = exitCheck(st, c.ExitNode)
		if v.err != nil && c.ManageExitNode && settable(st, c.ExitNode) {
			v.err = e.setExitNode(ctx, cl, c.ExitNode)
		}
		v.exit = v.err == nil
	default:
		v.up = true
	}
	e.mu.Lock()
	if v.err != nil && (e.v.err == nil || e.v.err.Error() != v.err.Error()) {
		e.env.Logger.Warn("e/ts: " + v.err.Error())
	}
	e.v = v
	e.mu.Unlock()
	return v
}

// settable reports whether `tailscale set --exit-node=want` can fix exitCheck:
// want is an online peer offering itself as an exit node that the host does not use.
func settable(st *tailscale.Status, want string) bool {
	for _, p := range st.Peer {
		if matches(p, want) {
			return p.Online && p.ExitNodeOption && !p.ExitNode
		}
	}
	return false
}

// setExitNode makes the host use want as its exit node ("Set the host's exit
// node" is on) and checks again.
func (e *egress) setExitNode(ctx context.Context, cl tailscale.Client, want string) error {
	if _, err := cl.Run(ctx, "set", "--exit-node="+want, "--exit-node-allow-lan-access=true"); err != nil {
		return err
	}
	st, err := cl.Status(ctx)
	if err != nil {
		return err
	}
	if err := exitCheck(st, want); err != nil {
		return err
	}
	e.env.Logger.Warn("e/ts: this host now sends all of its internet traffic through the exit node " + want + " (\"Set the host's exit node\" is on)")
	return nil
}

// matches reports whether the peer is the exit node named want (IP, name or MagicDNS name).
func matches(p *tailscale.Peer, want string) bool {
	want = strings.ToLower(strings.TrimSuffix(want, "."))
	for _, ip := range p.TailscaleIPs {
		if ip, _, _ := strings.Cut(ip, "/"); ip == want {
			return true
		}
	}
	dns := strings.ToLower(strings.TrimSuffix(p.DNSName, "."))
	first, _, _ := strings.Cut(dns, ".")
	return want == strings.ToLower(p.HostName) || want == dns || want == first
}

// exitCheck is nil when this host sends its internet traffic through want, online.
func exitCheck(st *tailscale.Status, want string) error {
	var using, named *tailscale.Peer
	for _, p := range st.Peer {
		if p.ExitNode {
			using = p
		}
		if matches(p, want) {
			named = p
		}
	}
	set := &tailscale.Problem{Code: "exit-node",
		Fix:     "Set it on the host yourself (LAN access stays on, so SSH from your network keeps working), turn on \"Set the host's exit node\" in the e/ts settings to let Kild do it, or clear \"Exit node\" to reach tailnet machines only",
		Command: "sudo tailscale set --exit-node=" + want + " --exit-node-allow-lan-access=true"}
	why := "e/ts sends internet traffic out through the exit node this host already uses. Kild changes it only with \"Set the host's exit node\" on, because an exit node carries all of this host's internet traffic (SSH sessions, updates, other programs), not only your projects'. Until then your projects reach tailnet machines only"
	switch {
	case named == nil:
		set.What, set.Why = "no machine on the tailnet is called "+want, "\"Exit node\" must be a machine's Tailscale IP or name, as tailscale status lists it"
		set.Fix, set.Command = "Pick an exit node from the list", "tailscale exit-node list"
	case using == nil:
		set.What, set.Why = "this host does not use "+want+" as its exit node", why
		if !named.ExitNodeOption {
			set.Why = want + " does not offer itself as an exit node: on it run `sudo tailscale set --advertise-exit-node` and approve it in the admin console › Machines › Edit route settings. Then: " + why
		}
	case !matches(using, want):
		set.What, set.Why = "this host uses "+strings.TrimSuffix(using.DNSName, ".")+" as its exit node, not "+want, why
	case !using.Online:
		return &tailscale.Problem{Code: "exit-node", What: "the exit node " + want + " is offline",
			Why: "internet traffic from your projects is refused until it is back (e/ts fails closed rather than leaving from this host's own address)",
			Fix: "Start Tailscale on " + want + ", or pick another exit node"}
	default:
		return nil
	}
	return set
}

var tailnetV4, tailnetV6 = netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")

func onTailnet(a netip.Addr) bool {
	a = a.Unmap()
	return tailnetV4.Contains(a) || tailnetV6.Contains(a)
}

func (e *egress) GetCapabilities(context.Context, *connect.Request[egressv1.GetCapabilitiesRequest]) (*connect.Response[egressv1.GetCapabilitiesResponse], error) {
	c := e.cfg.Get()
	return connect.NewResponse(&egressv1.GetCapabilitiesResponse{Capabilities: &egressv1.Capabilities{
		Kinds: []egressv1.PathKind{egressv1.PathKind_PATH_KIND_L7}, StableIp: c.PublicAddress != "", PrivateDest: true, ExitNode: c.ExitNode != ""}}), nil
}

// port allocates (or finds) a project's proxy port. Callers hold e.mu.
func (e *egress) port(project string) (int, error) {
	c := e.cfg.Get()
	if off, ok := e.st.Ports[project]; ok && off < c.PortCount {
		return c.PortBase + off, nil
	}
	used := map[int]bool{}
	for _, off := range e.st.Ports {
		used[off] = true
	}
	for off := 0; off < c.PortCount; off++ {
		if !used[off] {
			e.st.Ports[project] = off
			if err := e.file.Save(&e.st); err != nil {
				delete(e.st.Ports, project)
				return 0, err
			}
			return c.PortBase + off, nil
		}
	}
	return 0, fmt.Errorf("all %d proxy ports from %d are taken by projects: raise \"Proxy ports\" in the e/ts settings", c.PortCount, c.PortBase)
}

func (e *egress) Ensure(ctx context.Context, req *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	p := req.Msg.ProjectId
	if p == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/projectId: required"))
	}
	if n := req.Msg.NodeId; n != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("e/ts can't carry project %s's traffic from node %s: its proxy and the Tailscale it uses are on the server's own machine, and a node cannot reach them. "+
			"Run this on the server's own machine (node \"server\"; for new sandboxes the setting sandbox.node), or pick a WireGuard gateway (e/gateway) in Project → Egress: it works on every node", p, n))
	}
	e.mu.Lock()
	v := e.v
	e.mu.Unlock()
	if !v.read || v.err != nil {
		v = e.refresh(ctx) // the latest word before refusing
	}
	if v.err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("e/ts can't carry project %s's traffic: %w", p, v.err))
	}
	c := e.cfg.Get()
	e.mu.Lock()
	defer e.mu.Unlock()
	port, err := e.port(p)
	if err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	if _, ok := e.proxies[p]; !ok {
		x, err := e.start(p, port, c)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
		e.proxies[p] = x
	}
	return connect.NewResponse(&egressv1.EnsureResponse{Path: &networkv1.EgressPath{Id: "ts-" + p, RedirectTcpPort: uint32(port)}, PublicAddress: c.PublicAddress}), nil
}

// start opens the project's proxy port. Callers hold e.mu.
func (e *egress) start(project string, port int, c *Config) (*proxy, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(c.ListenAddress, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("open the proxy port %d for project %s: %w. Another program uses it: change \"First proxy port\" in the e/ts settings", port, project, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	x := &proxy{project: project, port: port, ln: ln, cancel: cancel}
	go e.serve(ctx, x)
	return x, nil
}

// serve proxies redirected connections from the host, after the tailnet check.
func (e *egress) serve(ctx context.Context, x *proxy) {
	for {
		conn, err := x.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			dst, err := origDst(conn)
			local, _ := netip.ParseAddrPort(conn.LocalAddr().String())
			remote, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
			src := remote.Addr().Unmap()
			switch {
			case err != nil:
				e.env.Logger.Debug("refused a connection with no original destination", "from", remote, "err", err)
				return
			case dst.Addr().Unmap() == local.Addr().Unmap() && dst.Port() == local.Port():
				return // not redirected: someone dialled the port directly
			case !src.IsPrivate() && !src.IsLoopback():
				return // only workloads (private addresses) are proxied
			}
			e.mu.Lock()
			v := e.v
			e.mu.Unlock()
			if onTailnet(dst.Addr()) && !v.up || !onTailnet(dst.Addr()) && !v.exit {
				e.env.Logger.Debug("refused: not reachable through the tailnet now", "project", x.project, "to", dst, "why", v.err)
				return
			}
			c := e.cfg.Get()
			d := net.Dialer{Timeout: time.Duration(max(1, c.DialSeconds)) * time.Second}
			up, err := d.DialContext(ctx, "tcp", dst.String())
			if err != nil {
				e.env.Logger.Debug("dial failed", "project", x.project, "to", dst, "err", err)
				return
			}
			defer func() { _ = up.Close() }()
			splice(conn, up)
		}()
	}
}

func splice(a, b net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	<-done
	<-done
}

func (e *egress) Release(_ context.Context, req *connect.Request[egressv1.ReleaseRequest]) (*connect.Response[egressv1.ReleaseResponse], error) {
	p := req.Msg.ProjectId
	e.mu.Lock()
	defer e.mu.Unlock()
	if x, ok := e.proxies[p]; ok {
		x.stop()
		delete(e.proxies, p)
	}
	if _, ok := e.st.Ports[p]; ok {
		delete(e.st.Ports, p)
		if err := e.file.Save(&e.st); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&egressv1.ReleaseResponse{}), nil
}

func (e *egress) GetStatus(context.Context, *connect.Request[egressv1.GetStatusRequest]) (*connect.Response[egressv1.GetStatusResponse], error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.cfg.Get()
	out := &egressv1.GetStatusResponse{}
	for p := range e.st.Ports {
		ps := &egressv1.PathStatus{ProjectId: p, PathId: "ts-" + p, PublicAddress: c.PublicAddress}
		switch {
		case e.proxies[p] == nil:
			ps.Message = "not running: it starts with the project's next deploy"
		case e.v.err != nil:
			ps.Message = e.v.err.Error()
		default:
			ps.Ready = true
		}
		out.Paths = append(out.Paths, ps)
	}
	sort.Slice(out.Paths, func(i, j int) bool { return out.Paths[i].ProjectId < out.Paths[j].ProjectId })
	return connect.NewResponse(out), nil
}
