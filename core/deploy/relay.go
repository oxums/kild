package deploy

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/router"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The relay (D439). A node that has a public port open sends its visitors to the
// containers itself. Two things only the server reaches: the activator, which
// wakes a sleeping service, and what runs in a cluster (foreign.go). For these the
// node's router connects to the server instead (router.Node.Front), and the PROXY
// protocol header it starts with says who the visitor is and which public port they
// came to. On one node that number is one service's, so it is all the server has to know.
//
// WireGuard vouches for the node (core/api tells which one it is), and it gets the
// ports that are open on it, no others: relayPorts makes the list from the same tables
// the nodes get. A number is only ever looked up together with its node: two services
// can have the same one on two nodes, while an old version of one still serves. The
// visitor's address is the node's word, as that of every request its router passes on.
//
// The relay does not know what sleeps, and wakes nothing: it connects to the
// endpoints the server's own router would use, and one of them may be the activator.
// It keeps every TCP port of the nodes, also those they reach by themselves, so a
// node with an older table still gets to a service that woke up meanwhile.

var (
	setRelayMax = config.NewInt("net.ports.via.relay_max", 1024, config.GroupOf("Networking"), config.IsAdvanced(), config.Range(1, 100_000),
		config.Desc("Relayed connections for each port", "How many connections of one public port this server passes on at once for another server. It does that for a sleeping service and for one in a cluster, which only this server reaches; all others go straight to the service. More are closed at once."))
	setRelayServer = config.NewInt("net.ports.via.relay_max_server", 2048, config.GroupOf("Networking"), config.IsAdvanced(), config.Range(1, 1_000_000),
		config.Desc("Relayed connections for each server", "The same for all ports of one other server together, so that it cannot use up what this server has for everybody. A connection to a sleeping service can take twelve open files, and Kild's own service may have 65,536 (LimitNOFILE)."))
	setRelayLinger = config.NewDuration("net.ports.via.relay_linger", time.Minute, config.GroupOf("Networking"), config.IsAdvanced(), config.UnitOf("ms"), config.Range(1000, 86_400_000),
		config.Desc("Silent visitors of a closed service", "How long a relayed connection stays once the service has closed its side and the visitor neither says anything nor hangs up. It ends after once to twice this time."))
)

type relay struct {
	mu    sync.Mutex
	ports map[relayKey]relayPort
	conns map[*relayed]bool
	open  map[relayKey]int // how many of them each port has
	node  map[string]int   // and each node
	said  time.Time        // when the log last heard of a full one
}

// relayKey is a public TCP port that a node has open.
type relayKey struct {
	node string
	port uint16
}

type relayPort struct {
	route string   // "": two services have it there, so nobody knows whose visitor it is
	to    []string // where the server's own router would connect to
	proxy bool     // the app wants the header
}

// relayed is a connection that is passed on.
type relayed struct {
	relayKey
	p   relayPort
	end context.CancelFunc
}

// relayPorts are the TCP ports each node of list has open: those it carries, and with public traffic
// all that open everywhere.
func relayPorts(list []RouterNode, own *ingressv1.RouteSnapshot, ports map[string][]*ingressv1.L4Route) map[relayKey]relayPort {
	out := map[relayKey]relayPort{}
	add := func(node string, routes []*ingressv1.L4Route) {
		for _, r := range routes {
			if r.Protocol != "tcp" || r.ServerName != "" {
				continue
			}
			k := relayKey{node, uint16(r.Port)} //nolint:gosec // a port
			if _, twice := out[k]; twice {
				out[k] = relayPort{}
				continue
			}
			p := relayPort{route: r.Id, proxy: r.ProxyProtocol}
			for _, ep := range r.Endpoints {
				if ep.State != ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
					p.to = append(p.to, ep.Address)
				}
			}
			out[k] = p
		}
	}
	for _, n := range list {
		add(n.ID, ports[n.ID])
		if n.Public {
			add(n.ID, own.L4Routes)
		}
	}
	return out
}

// set replaces what may be passed on, and ends the connections that may not be any more.
func (r *relay) set(ports map[relayKey]relayPort) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ports = ports
	for c := range r.conns {
		if ports[c.relayKey].route != c.p.route {
			c.end()
		}
	}
}

// enter lets one connection of a node in, until leave is called. full names the setting that keeps it out;
// without that and without c the node does not have the port open.
func (r *relay) enter(k relayKey, most, mostOfNode int) (ctx context.Context, c *relayed, full string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.ports[k]
	switch {
	case p.route == "":
		return nil, nil, ""
	case r.open[k] >= most:
		return nil, nil, "net.ports.via.relay_max"
	case r.node[k.node] >= mostOfNode:
		return nil, nil, "net.ports.via.relay_max_server"
	}
	c = &relayed{relayKey: k, p: p}
	ctx, cancel := context.WithCancel(context.Background())
	c.end = cancel
	if r.conns == nil {
		r.conns, r.open, r.node = map[*relayed]bool{}, map[relayKey]int{}, map[string]int{}
	}
	r.conns[c] = true
	r.open[k]++
	r.node[k.node]++
	return ctx, c, ""
}

func (r *relay) leave(c *relayed) {
	c.end()
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, c)
	if r.open[c.relayKey]--; r.open[c.relayKey] == 0 {
		delete(r.open, c.relayKey)
	}
	if r.node[c.node]--; r.node[c.node] == 0 {
		delete(r.node, c.node)
	}
}

// loud reports whether the log has to hear that there is no place: once a minute.
func (r *relay) loud() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.said) < time.Minute {
		return false
	}
	r.said = time.Now()
	return true
}

// Relay passes on a connection that a node's router opened for a visitor of a public
// port, and returns when it is over. Its PROXY protocol header is still to be read, and
// there is a time limit on that. The caller knows which node it is.
func (e *Engine) Relay(node string, c net.Conn) {
	defer func() { _ = c.Close() }()
	r := &e.nodeRoutes.relay
	visitor, at, err := netx.ReadProxyHeader(c)
	if err != nil || !visitor.IsValid() {
		e.log.Debug("a node's connection does not say whose it is", "node", node, "err", err)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	ctx, in, full := r.enter(relayKey{node, at.Port()}, setRelayMax.Get(e.cfg, config.Instance), setRelayServer.Get(e.cfg, config.Instance))
	if in == nil {
		if full != "" && r.loud() {
			e.log.Warn("closed connections to a public port: this server passes on as many for another one as it may. If these are real visitors, raise "+full, "port", at.Port(), "node", node)
		}
		e.log.Debug("not passed on", "node", node, "port", at.Port(), "full", full)
		return
	}
	defer r.leave(in)
	up, err := dialAny(ctx, in.p.to, setFailDial.Get(e.cfg, config.Instance))
	if up == nil {
		e.log.Debug("nothing answers for a port a node passed on", "node", node, "port", at.Port(), "err", err)
		return
	}
	defer func() { _ = up.Close() }()
	defer context.AfterFunc(ctx, func() { _, _ = c.Close(), up.Close() })()
	if in.p.proxy {
		if _, err := up.Write(netx.ProxyHeader(net.TCPAddrFromAddrPort(visitor), net.TCPAddrFromAddrPort(at))); err != nil {
			return
		}
	}
	linger := setRelayLinger.Get(e.cfg, config.Instance)
	ended := func(dst net.Conn) {
		if w, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = w.CloseWrite() // one side is done sending, and may still read
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			n, err := io.Copy(up, c)
			if n == 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			_ = c.SetReadDeadline(time.Now().Add(linger)) // it still says something
		}
		ended(up)
	}()
	_, _ = io.Copy(c, up)
	ended(c)
	// shortcut: a visitor who stops reading keeps the place, also when the service has closed: its last words are still
	// waiting. A time limit on writing would need a copy loop of our own instead of the kernel's.
	_ = c.SetReadDeadline(time.Now().Add(linger))
	<-done
}

// dialAny connects to one of several addresses, starting anywhere.
func dialAny(ctx context.Context, to []string, timeout time.Duration) (c net.Conn, err error) {
	d := net.Dialer{Timeout: timeout}
	for i, start := 0, rand.Int(); i < len(to); i++ { //nolint:gosec // any of them
		if c, err = d.DialContext(ctx, "tcp", to[(start%len(to)+i)%len(to)]); err == nil {
			return c, nil
		}
	}
	return nil, err
}

// nodesReach reports the endpoints that routers on nodes connect to by themselves: containers,
// wherever they run, and no listener of this process, whatever address that one has.
func (e *Engine) nodesReach() func(*ingressv1.Endpoint) bool {
	own := map[string]bool{}
	e.forwards.mu.Lock()
	for _, l := range e.forwards.lis {
		own[l.ln.Addr().String()] = true
	}
	e.forwards.mu.Unlock()
	return func(ep *ingressv1.Endpoint) bool {
		return ep.DeploymentId != "" && ep.State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR && !own[ep.Address] && !router.Loopback(ep.Address)
	}
}
