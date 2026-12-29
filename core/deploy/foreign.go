package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// A backend that is a cluster of its own (c/kubernetes, D365) runs workloads on
// a network Kild does not make: there is no namespace to join and no address
// this machine could open. The names of an environment are the cluster's own
// DNS then, and Kild reaches a workload through the backend's PortForward: a
// listener on this machine's loopback for every workload and port in use,
// which is what the router, the database explorer and functions connect to.

var (
	setForwardBind = config.NewString("deploy.cluster.forward_bind", "127.0.0.1", config.IsAdvanced(), config.IsDangerous(),
		config.Desc("Cluster forward address", "Where Kild listens for traffic it carries into a cluster (c/kubernetes). It must be reachable from the router; the embedded one runs on this machine. "+
			"Any other address than the loopback opens your services to whoever can reach it."))
	setForwardConnect = config.NewDuration("deploy.cluster.connect_timeout", 10*time.Second, config.UnitOf("ms"), config.Range(100, 300_000), config.IsAdvanced(),
		config.Desc("Cluster connect timeout", "How long Kild waits for a connection to a service in a cluster before it gives the request up."))
	setForwardIdle = config.NewDuration("deploy.cluster.forward_idle", 10*time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Cluster forward idle time", "A listener for a service in a cluster closes after this long without a route or a connection that needs it."))
)

// OwnCluster: the backend is a cluster with its own network and its own volumes (claims).
func OwnCluster(c *containerv1.Capabilities) bool {
	return c.GetNetwork() == containerv1.NetworkAttachment_NETWORK_ATTACHMENT_FOREIGN && c.GetPortForward() && slices.Contains(c.GetVolumeKinds(), "claim")
}

// ownCluster asks what the component says of itself, which this server keeps, before it asks the instance: a
// cron job deploys while its backend is down, and must not wait for it only to hear that it is no cluster.
func (e *Engine) ownCluster(ctx context.Context, snap *Snapshot, id string) (is bool, err error) {
	if h, ok := e.comps.(interface {
		Provides(context.Context, string) ([]string, bool)
	}); ok {
		if p, ok := h.Provides(ctx, id); ok {
			return slices.Contains(p, "network.foreign") && slices.Contains(p, "volume.claim"), nil // docker has the first alone
		}
	}
	c, err := e.comps.Container(id)
	if err != nil {
		return false, err
	}
	err = retryUnavailable(ctx, e.retry(snap), func() error {
		res, err := c.GetCapabilities(ctx, connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
		is = err == nil && OwnCluster(res.Msg.GetCapabilities())
		return err
	})
	return is, err
}

// settleForeign notes on the snapshot that its backend is a cluster, before
// anything starts there. refused: what the service asks for cannot be kept there.
func (e *Engine) settleForeign(ctx context.Context, d *domain.Deployment, snap *Snapshot) (refused string, err error) {
	id := snap.Bindings[KindContainer]
	if id == "" || OnAgent(id) {
		return "", nil
	}
	if is, err := e.ownCluster(ctx, snap, id); err != nil || !is {
		return "", err
	}
	if refused, err := ClusterRefuses(ctx, snap.ProjectID, d.EnvironmentID, snap.Resource); err != nil || refused != "" {
		return refused, err
	}
	for _, w := range clusterLimits(specOf(snap.Resource).Config) {
		e.logs(d.ResourceID, d.ID, "system", "Warning: "+w)
	}
	if snap.Foreign && snap.Bindings[KindNetwork] == "" {
		return "", nil
	}
	snap.Foreign = true
	delete(snap.Bindings, KindNetwork)
	raw, err := json.Marshal(snap)
	if err != nil {
		return "", err
	}
	return "", e.st.Tx(ctx, func(tx store.Tx) error { return tx.SetDeploymentSnapshot(ctx, d.ID, raw) })
}

// ClusterRefuses says why a service cannot run in a cluster of its own at all,
// "" when it can: before a deployment, and to who picks a backend.
func ClusterRefuses(ctx context.Context, projectID, envID string, r *domain.Resource) (string, error) {
	if EgressPolicy == nil {
		return "", nil
	}
	p, err := EgressPolicy(ctx, projectID, envID, r)
	if err != nil || p == nil {
		return "", err
	}
	// An allow-list or a way out that nobody enforces is worse than no deployment.
	return fmt.Sprintf("%s cannot run in a cluster: its project limits or redirects outgoing traffic, and Kild does not control the network of a cluster, so the rule would not hold there. "+
		"Turn the project's egress rules off for this environment (Project settings → Network), or run %s on Kild's own machines.", r.Name, r.Name), nil
}

// ClusterLimits are the settings of a service that do nothing in a cluster of its own, for who picks one.
func ClusterLimits(r *domain.Resource) []string { return clusterLimits(specOf(r).Config) }

func clusterLimits(cfg settings) (out []string) {
	if cfg.SleepWhenIdle {
		out = append(out, "Sleep when idle does nothing here: Kild cannot see the traffic between services in a cluster, so the service stays awake.")
	}
	if cfg.IngressLimit > 0 || cfg.EgressLimit > 0 {
		out = append(out, "The network speed limits do nothing here: the cluster's network belongs to the cluster.")
	}
	for _, dm := range cfg.Domains {
		if dm.Kind == "udp" {
			out = append(out, fmt.Sprintf("Public UDP port %d does not work here: Kubernetes forwards TCP only. For it, give the service a Service of type LoadBalancer in the cluster, and a NetworkPolicy that lets its traffic in.", dm.PublicPort))
		}
	}
	return out
}

// Kubectl is the command that opens a shell in what d runs in a cluster, with
// the cluster's own tool and the reader's own rights there. "" when nothing runs.
func (e *Engine) Kubectl(ctx context.Context, d *domain.Deployment, snap *Snapshot) string {
	if !snap.Foreign {
		return ""
	}
	c, err := e.comps.Container(snap.Bindings[KindContainer])
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, setForwardConnect.Get(e.cfg, config.Instance))
	defer cancel()
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: d.ID}}))
	if err != nil {
		return "" // the card says that the cluster does not answer
	}
	for _, w := range res.Msg.Workloads {
		ns, job, ok := strings.Cut(w.Handle, ".") // the handle c/kubernetes gives: <namespace>.<job>
		if ok && w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && w.Spec.GetLabels()[LabelCron] == "" {
			return fmt.Sprintf("kubectl -n %s exec -it job/%s -- sh", ns, job)
		}
	}
	return ""
}

// ---- how this machine reaches a workload ----

type forwardKey struct {
	backend, workload string
	port              int
}

type forwards struct {
	mu      sync.Mutex
	lis     map[forwardKey]*forward
	handles map[string]string // workload id → the backend's handle, asked once
}

type forward struct {
	ln   net.Listener
	used time.Time // when an address was last asked for (under forwards.mu)
	open atomic.Int64
}

// address is where this machine reaches a workload's port, "" when it cannot.
// addrs are the attachments of the network the deployment is bound to.
func (e *Engine) address(snap *Snapshot, addrs map[string]string, wid string, port int) string {
	if !snap.Foreign {
		if addrs[wid] == "" {
			return "" // not attached (yet, or any more)
		}
		return net.JoinHostPort(addrs[wid], strconv.Itoa(port))
	}
	addr, err := e.forward(forwardKey{snap.Bindings[KindContainer], wid, port})
	if err != nil {
		e.log.Warn("forward into a cluster", "workload", wid, "err", err)
	}
	return addr
}

func (e *Engine) forward(k forwardKey) (string, error) {
	f := &e.forwards
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.lis[k]
	if l == nil {
		host := setForwardBind.Get(e.cfg, config.Instance)
		ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return "", fmt.Errorf("listen on %s (deploy.cluster.forward_bind): %w", host, err)
		}
		if f.lis == nil {
			f.lis = map[forwardKey]*forward{}
		}
		l = &forward{ln: ln}
		f.lis[k] = l
		go e.serveForward(k, l)
	}
	l.used = time.Now()
	return l.ln.Addr().String(), nil
}

// idleForwards closes the listeners nobody asked for in a while.
func (e *Engine) idleForwards(idle time.Duration) {
	f := &e.forwards
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := map[string]bool{}
	for k, l := range f.lis {
		if time.Since(l.used) >= idle && l.open.Load() == 0 {
			_ = l.ln.Close()
			delete(f.lis, k)
			continue
		}
		kept[k.workload] = true
	}
	for wid := range f.handles {
		if !kept[wid] {
			delete(f.handles, wid)
		}
	}
}

func (e *Engine) serveForward(k forwardKey, l *forward) {
	for {
		c, err := l.ln.Accept()
		if err != nil { // closed, or broken: the next one who asks gets a new one
			f := &e.forwards
			f.mu.Lock()
			if f.lis[k] == l {
				delete(f.lis, k)
			}
			f.mu.Unlock()
			_ = l.ln.Close()
			return
		}
		l.open.Add(1)
		go func() {
			defer l.open.Add(-1)
			if err := e.carry(k, c); err != nil {
				e.log.Debug("connection into a cluster", "workload", k.workload, "port", k.port, "err", err)
			}
		}()
	}
}

// carry takes one connection into the workload. An error closes it, so the
// router tries another replica or answers 502.
func (e *Engine) carry(k forwardKey, conn net.Conn) error {
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), setForwardConnect.Get(e.cfg, config.Instance))
	defer cancel()
	st, reset, err := e.openForward(ctx, k)
	if err != nil {
		return err
	}
	return pump(conn, st, reset)
}

func (e *Engine) openForward(ctx context.Context, k forwardKey) (*portfwd.Stream, func(), error) {
	c, err := e.comps.Container(k.backend)
	if err != nil {
		return nil, nil, err
	}
	open := func() (*portfwd.Stream, func(), error) {
		h, err := e.handleOf(ctx, c, k.workload)
		if err != nil {
			return nil, nil, err
		}
		return portfwd.Open(ctx, c, h, uint32(k.port)) //nolint:gosec // a port of a route
	}
	st, reset, err := open()
	if connect.CodeOf(err) == connect.CodeNotFound { // it was started again under another handle
		e.forwards.mu.Lock()
		delete(e.forwards.handles, k.workload)
		e.forwards.mu.Unlock()
		st, reset, err = open()
	}
	return st, reset, err
}

// ErrRefused: the workload runs, and nothing in it listens on the port.
var ErrRefused = errors.New("nothing listens on the port")

// pump copies until either side ends. ErrRefused: a cluster connects first and finds out afterwards.
func pump(conn net.Conn, st *portfwd.Stream, reset func()) error {
	defer reset()
	go func() { // to the workload
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 && st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_Data{Data: buf[:n]}}) != nil {
				return
			}
			if err != nil {
				if errors.Is(err, io.EOF) { // the client is done sending, and may still read
					_ = st.Send(&containerv1.PortForwardRequest{Msg: &containerv1.PortForwardRequest_CloseWrite{CloseWrite: true}})
				} else {
					reset()
				}
				return
			}
		}
	}()
	for {
		m, err := st.Receive()
		if connect.CodeOf(err) == connect.CodeUnavailable && connect.IsWireError(err) { // said by the backend, and not that it is gone
			return fmt.Errorf("%w (%v)", ErrRefused, err)
		}
		if err != nil {
			return nil //nolint:nilerr // either side closed it
		}
		if _, err := conn.Write(m.GetData()); err != nil {
			return nil //nolint:nilerr // the client is gone
		}
	}
}

// Dial connects to an address that AddressOf gave. Into a cluster that is a
// connection to the workload itself, and not to the listener on this machine,
// which takes every connection before it knows whether there is anybody.
func (e *Engine) Dial(ctx context.Context, addr string) (net.Conn, error) {
	f := &e.forwards
	f.mu.Lock()
	var into *forwardKey
	for k, l := range f.lis {
		if l.ln.Addr().String() == addr {
			into = &k
		}
	}
	f.mu.Unlock()
	if into == nil {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	st, reset, err := e.openForward(ctx, *into)
	if err != nil {
		return nil, err
	}
	near, far := net.Pipe()
	c := &carried{Conn: near, end: reset}
	go func() {
		err := pump(far, st, reset)
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		_ = far.Close()
	}()
	return c, nil
}

// carried is a connection into a cluster. At its end it knows whether there was anybody.
type carried struct {
	net.Conn
	end func()
	mu  sync.Mutex
	err error
}

func (c *carried) Close() error {
	defer c.end() // the workload need not notice by itself
	return c.Conn.Close()
}

func (c *carried) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.err != nil {
			err = c.err
		}
	}
	return n, err
}

func (e *Engine) handleOf(ctx context.Context, c containerv1connect.ContainerServiceClient, wid string) (string, error) {
	f := &e.forwards
	f.mu.Lock()
	h := f.handles[wid]
	f.mu.Unlock()
	if h != "" {
		return h, nil
	}
	dep := wid[:max(0, strings.LastIndex(wid, "-"))]
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{LabelDeployment: dep}}))
	if err != nil {
		return "", err
	}
	for _, w := range res.Msg.Workloads {
		if w.WorkloadId == wid {
			f.mu.Lock()
			if f.handles == nil {
				f.handles = map[string]string{}
			}
			f.handles[wid] = w.Handle
			f.mu.Unlock()
			return w.Handle, nil
		}
	}
	return "", fmt.Errorf("%s is not running", wid)
}

// noAddress stands for the address of a workload in a cluster: nothing here
// can open it, so a caller that forgets Reach fails instead of asking its own machine.
const noAddress = "in-a-cluster.invalid"

// Reach is u with an address this machine can open: u itself, unless the
// deployment runs in a cluster.
func (ep *Endpoint) Reach(u string) (string, error) {
	if ep.reach == nil {
		return u, nil
	}
	p, err := url.Parse(u)
	if err != nil {
		return "", errors.New("not a valid address") // the parse error could echo a password
	}
	port, err := strconv.Atoi(p.Port())
	if err != nil {
		return "", errors.New("the address has no port")
	}
	if p.Host, err = ep.reach(port); err != nil {
		return "", err
	}
	return p.String(), nil
}
