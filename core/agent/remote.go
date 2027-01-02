package agent

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/hostmem"
	"github.com/oxums/kild/core/nodes/link"
	"github.com/oxums/kild/core/telemetry"
	"github.com/oxums/kild/core/update"
	agentv1 "github.com/oxums/kild/gen/kild/agent/v1"
	nodev1 "github.com/oxums/kild/gen/kild/node/v1"
	"github.com/oxums/kild/gen/kild/node/v1/nodev1connect"
	"github.com/oxums/kild/sdk/go/require"
)

// A node's side of the connection to the server it joined (D350). The agent
// dials, shows its certificate, and then answers calls on that same connection:
// the machine needs no open port. Calls arriving there carry no local token,
// because only the holder of the root pinned at the join can be on the other
// end; the unix socket keeps its token.

// remote keeps this machine connected while it is a node.
type remote struct {
	cfg     *config.Resolver
	log     *slog.Logger
	path    string // the identity file
	handler http.Handler
	boot    string
	exe     string
	certs   func(context.Context) []string        // where containerd reads its hosts.toml (registry.go)
	leave   func(context.Context) bool            // takes back what a server set up here (registry.go); false: not yet
	removed func(context.Context)                 // the server removed this machine: its router and certificates go (router.go), and what it built
	outside func(context.Context, *link.Identity) // this machine is another node, or none (remote_https.go, useProxy)

	mu        sync.Mutex
	id        *link.Identity
	state     agentv1.NodeLink
	welcome   *nodev1.TunnelWelcome
	up        int       // open connections
	down      time.Time // when the last one ended that had held (lasting)
	why       error     // what is in the way of the first one
	updateErr string
	renewed   chan struct{} // closed and replaced after each renewal, and when it goes over to another way: every connection is made anew
	asked     chan struct{} // the server wants a new certificate now

	own    ownRequests // to the server, beside its calls (remote_https.go)
	pulls  pullProxy
	builds *nodeBuilds // what it builds for the server (node_builds.go)
}

func newRemote(cfg *config.Resolver, a *Agent, handler http.Handler) *remote {
	var b [16]byte
	_, _ = crand.Read(b[:])
	r := &remote{cfg: cfg, log: a.log, path: link.IdentityPath(StateDir(cfg)), boot: hex.EncodeToString(b[:]), exe: a.o.Exe, certs: a.certsDirs, leave: a.leaveServer, outside: a.useProxy, renewed: make(chan struct{}), asked: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	mux.Handle(nodev1connect.NewNodeAgentServiceHandler(&nodeService{r: r}, connect.WithReadMaxBytes(1<<20)))
	mux.Handle("/", handler)
	r.handler = mux
	r.own.r = r
	r.builds = newNodeBuilds(cfg, a, &r.own)
	r.builds.Mount(mux)
	r.removed = func(ctx context.Context) { r.builds.Forget(); a.dropRouters(ctx) }
	r.updateErr = updateOutcome(r.updateFile())
	return r
}

func get[T any](cfg *config.Resolver, s interface {
	Get(*config.Resolver, config.Chain) T
}) T {
	return s.Get(cfg, config.Instance)
}

// run follows the identity file: `kild agent join` and `leave` change it while
// the agent runs.
func (r *remote) run(ctx context.Context) {
	var stop context.CancelFunc
	var done chan struct{}
	last, lastErr := "", ""
	owed := false // what a server set up here is still to be taken back
	for {
		if _, err := os.Stat(r.path + leftMark); err == nil {
			owed = true
		}
		id, err := link.LoadIdentity(r.path)
		if err != nil && err.Error() != lastErr {
			lastErr = err.Error()
			r.log.Error("this machine's node identity", "err", err)
		}
		key := ""
		if id != nil {
			key = id.NodeID + "/" + id.JoinedAt.String() // not its servers or certificate: this agent writes those itself (adopt, renew)
		}
		if err == nil && key != last {
			owed = owed || last != ""
			last = key
			if stop != nil {
				stop()
				<-done
				stop = nil
			}
			r.mu.Lock()
			r.id, r.welcome, r.state, r.why, r.down = id, nil, agentv1.NodeLink{}, nil, time.Now()
			r.mu.Unlock()
			r.outside(ctx, id)
			if id != nil {
				if owed { // tried once: the new server replaces what is left
					r.takeBack(ctx)
					_ = os.Remove(r.path + leftMark)
					owed = false
				}
				r.repoint(ctx)
				r.builds.Open()
				var cctx context.Context
				cctx, stop = context.WithCancel(ctx)
				done = make(chan struct{})
				go func() { defer close(done); r.serve(cctx) }()
			}
		}
		if owed && id == nil && err == nil && r.takeBack(ctx) {
			_ = os.Remove(r.path + leftMark)
			owed = false
		}
		select {
		case <-ctx.Done():
			if stop != nil {
				stop()
				<-done
			}
			return
		case <-time.After(get(r.cfg, link.SetIdentityPoll)):
		}
	}
}

// leftMark next to the identity's name says that this machine left a server and
// still has what that one set up: leaving works while the agent is stopped too.
const leftMark = ".left"

func (r *remote) takeBack(ctx context.Context) bool {
	r.builds.Forget()
	return r.leave == nil || r.leave(ctx)
}

// serve keeps the connections of one identity open until ctx ends or the server
// says this machine is no node any more.
func (r *remote) serve(ctx context.Context) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	r.set("connecting", "")
	var wg sync.WaitGroup
	want := func() int {
		if w := r.greeting(); w != nil && w.Connections > 0 {
			return int(min(w.Connections, 8))
		}
		return 1 // the first welcome says how many
	}
	var mu sync.Mutex
	open := map[int]bool{} // by number; the server may ask for fewer connections and later for more again
	tick := time.NewTicker(get(r.cfg, link.SetIdentityPoll))
	defer tick.Stop()
	wg.Go(func() { r.renewLoop(ctx) })
	wg.Go(func() {
		if r.reportBlocked(ctx) {
			stop()
			r.removed(context.WithoutCancel(ctx))
		}
	})
	wg.Go(func() { r.carry(ctx) })
	for {
		for index := range want() {
			mu.Lock()
			busy := open[index]
			open[index] = true
			mu.Unlock()
			if busy {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { mu.Lock(); delete(open, index); mu.Unlock() }()
				if r.keep(ctx, index, func() bool { return index < want() }) {
					stop() // removed: every connection ends, and nobody asks again
					r.removed(context.WithoutCancel(ctx))
				}
			}()
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-tick.C:
		}
	}
}

func (r *remote) greeting() *nodev1.TunnelWelcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.welcome
}

func (r *remote) identity() *link.Identity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.id
}

func (r *remote) set(state, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state.State != state || r.state.Detail != detail {
		r.state.State, r.state.Detail, r.state.SinceMs = state, detail, time.Now().UnixMilli()
	}
}

// servers are the addresses to dial: those of the way somebody picked for this
// machine, and never one of the other (D426).
func (r *remote) servers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id == nil { // it left while an image was being pulled
		return nil
	}
	return r.known(r.id.Way())
}

// known are the server's addresses that lead one way: what the server last told
// (adopt), then where this machine joined, so a wrong cluster.advertise cannot lock
// it out. Callers hold r.mu.
func (r *remote) known(via string) []string { return link.Only(via, r.id.Servers) }

func (r *remote) silence() time.Duration {
	if w := r.greeting(); w != nil && w.HeartbeatTimeoutMs > 0 {
		return time.Duration(w.HeartbeatTimeoutMs) * time.Millisecond
	}
	return get(r.cfg, link.SetHeartbeatTimeout)
}

// keep holds one connection open, trying again with growing, jittered waits. It
// reports whether the server said that this machine was removed.
func (r *remote) keep(ctx context.Context, index int, wanted func() bool) (removed bool) {
	const first = 250 * time.Millisecond
	wait, lastWhy, falls := first, "", 0
	for ctx.Err() == nil && wanted() {
		r.mu.Lock()
		renewed := r.renewed
		r.mu.Unlock()
		opened := time.Now()
		err := r.once(ctx, index)
		if ctx.Err() != nil || !wanted() {
			return false
		}
		if err == nil {
			// It was open: start over with short waits, unless it fell at once.
			err = errors.New("the connection to the server ended")
			if falls++; time.Since(opened) > r.lasting() {
				wait, falls = first, 0
			}
			if falls > 2 { // one or two can be a server that restarts
				err = cut(r.link().GetServer(), err)
			}
		}
		if ref, ok := link.RefusalOf(err); ok {
			switch ref.Code {
			case "removed":
				r.gone(err)
				return true
			case "certificate_expired":
				if rerr := r.renew(ctx); rerr == nil {
					continue
				} else {
					err = rerr
				}
			case "duplicate", "certificate_replaced", "certificate_invalid", "unknown_node":
				wait = max(wait, r.longest()) // asking faster changes nothing
			}
		}
		if index == 0 {
			r.set("connecting", err.Error())
			r.mu.Lock()
			r.why = err
			r.mu.Unlock()
		}
		if err.Error() != lastWhy { // the same reason is logged once
			lastWhy = err.Error()
			r.log.Warn("not connected to the server; trying again", "connection", index, "err", err)
		}
		// Between half the wait and all of it, so a hundred nodes do not come back at once.
		sleep := wait/2 + rand.N(wait/2+1)
		select {
		case <-ctx.Done():
		case <-renewed: // another way, or a new certificate: worth a try at once
			wait = first
			continue
		case <-time.After(sleep):
		}
		wait = min(2*wait, max(first, r.longest()))
	}
	return false
}

// gone: the server removed this machine.
func (r *remote) gone(err error) {
	r.set("refused", err.Error())
	r.log.Warn("the server removed this machine, so the agent stops asking. Its router and certificates here are deleted, other workloads are left alone; clean up with: sudo kild agent leave")
}

func (r *remote) longest() time.Duration {
	if w := r.greeting(); w != nil && w.MaxBackoffMs > 0 {
		return time.Duration(w.MaxBackoffMs) * time.Millisecond
	}
	return get(r.cfg, link.SetMaxBackoff)
}

func (r *remote) dialer(id *link.Identity) (*link.Dialer, error) {
	cert, err := id.TLS()
	if err != nil {
		return nil, err
	}
	return &link.Dialer{RootHash: link.Hash(id.Root), Cert: cert, Timeout: get(r.cfg, link.SetDialTimeout), Stagger: get(r.cfg, link.SetDialStagger)}, nil
}

// once opens connection number index and serves it until it ends. After a
// renewal, or when this machine goes over to another way, it opens the next one
// first, so there is never a gap; the server closes the old one when its last call
// has ended.
func (r *remote) once(ctx context.Context, index int) error {
	for {
		r.mu.Lock()
		renewed := r.renewed
		r.mu.Unlock()
		id := r.identity()
		d, err := r.dialer(id)
		if err != nil {
			return err
		}
		conn, err := d.Dial(ctx, r.servers())
		if err != nil {
			return err
		}
		tun, welcome, err := link.OpenTunnel(ctx, conn, &nodev1.TunnelHello{BootId: r.boot, Index: uint32(index), Facts: facts(link.Hash(id.Root)), TimeMs: time.Now().UnixMilli(), Https: true}, //nolint:gosec // 0 to 7
			get(r.cfg, link.SetDialTimeout))
		if err != nil {
			_ = conn.Close()
			return cut(d.At(), err)
		}
		r.mu.Lock()
		r.welcome = welcome
		if index > 0 && index >= int(welcome.Connections) { // the server wants fewer now, and this one dialed before it said so
			r.mu.Unlock()
			_ = tun.Close()
			return nil
		}
		r.up++
		r.state.Server = conn.RemoteAddr().String()
		r.mu.Unlock()
		r.set("connected", "")
		r.log.Info("connected to the server", "node", welcome.NodeName, "address", conn.RemoteAddr().String(), "connection", index)
		if err := r.adopt("", welcome.ServerAddresses); err != nil {
			r.log.Warn("saving the server's addresses", "err", err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			opened := time.Now()
			_ = link.Serve(ctx, tun, r.handler, r.silence(), int(max(welcome.MaxStreams, 10)))
			held := time.Since(opened) > r.lasting()
			r.mu.Lock()
			if r.up--; held {
				r.down = time.Now()
			}
			r.mu.Unlock()
		}()
		select {
		case <-done:
			return nil
		case <-renewed:
			select { // not every connection at the same moment
			case <-done:
				return nil
			case <-time.After(rand.N(time.Second)):
			}
		}
	}
}

// renewLoop asks for the next certificate once the current one has lived
// cluster.cert.renew_at of its life, or when the server says so.
func (r *remote) renewLoop(ctx context.Context) {
	for {
		cert, err := r.identity().TLS()
		if err != nil {
			r.log.Error("reading this node's certificate", "err", err)
			return
		}
		part := get(r.cfg, link.SetRenewAt)
		if w := r.greeting(); w != nil && w.RenewAt > 0 && w.RenewAt < 1 {
			part = w.RenewAt
		}
		life := cert.Leaf.NotAfter.Sub(cert.Leaf.NotBefore)
		due := time.Until(cert.Leaf.NotBefore.Add(time.Duration(float64(life) * part)))
		asked := false
		select {
		case <-ctx.Done():
			return
		case <-r.asked:
			asked = true
		case <-time.After(min(max(due, time.Second), time.Minute)): // looked at again each minute: the clock or the setting may change
		}
		if due > 0 && !asked {
			continue
		}
		if err := r.renew(ctx); err != nil && ctx.Err() == nil {
			r.log.Warn("renewing this node's certificate; trying again", "expires", cert.Leaf.NotAfter, "err", err)
		}
		select { // after a success too: with a clock that is days ahead every new certificate is due at once
		case <-ctx.Done():
			return
		case <-time.After(r.longest()):
		}
		select { // asked again meanwhile: this one answers that too
		case <-r.asked:
		default:
		}
	}
}

var renewMu sync.Mutex

// replace saves a newer version of this agent's identity, unless kild agent
// leave or join changed the file meanwhile: a key somebody deleted must not come back.
func (r *remote) replace(next *link.Identity) error {
	return next.Replace(r.path, func() error {
		now, err := link.LoadIdentity(r.path)
		if err != nil {
			return err
		}
		if now == nil || now.NodeID != next.NodeID || !now.JoinedAt.Equal(next.JoinedAt) {
			return errors.New("this machine left that node, or joined again, a moment ago")
		}
		return nil
	})
}

// renew trades the certificate for the next one, with a new key. The file is
// replaced in one step and the old certificate keeps working until the new one
// was used, so a crash anywhere here loses nothing.
func (r *remote) renew(ctx context.Context) error {
	renewMu.Lock()
	defer renewMu.Unlock()
	id := r.identity()
	key, csr, err := link.NewRequest()
	if err != nil {
		return err
	}
	d, err := r.dialer(id)
	if err != nil {
		return err
	}
	res, err := call(ctx, d, r.servers(), get(r.cfg, link.SetHeartbeatTimeout), func(ctx context.Context, cl nodev1connect.NodeServiceClient) (*connect.Response[nodev1.RenewResponse], error) {
		return cl.Renew(ctx, connect.NewRequest(&nodev1.RenewRequest{Csr: csr, BootId: r.boot}))
	})
	if err != nil {
		return err
	}
	next := *id
	next.Key, next.Certificate = key, res.Msg.Certificate
	if _, err := next.TLS(); err != nil {
		return err
	}
	if err := r.replace(&next); err != nil {
		return err
	}
	r.mu.Lock()
	r.id = &next
	r.again()
	r.mu.Unlock()
	r.log.Info("renewed this node's certificate")
	return nil
}

// again has every connection opened anew beside the one it replaces. Callers hold r.mu.
func (r *remote) again() {
	close(r.renewed)
	r.renewed = make(chan struct{})
}

// link is what `kild agent status` shows; nil when this machine is not a node.
func (r *remote) link() *agentv1.NodeLink {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.id == nil {
		return nil
	}
	l := &agentv1.NodeLink{NodeId: r.id.NodeID, Name: r.id.Name, Server: r.state.Server, State: r.state.State, Detail: r.state.Detail, SinceMs: r.state.SinceMs}
	if l.Server == "" {
		l.Server = strings.Join(r.id.Servers, ", ")
	}
	if r.welcome != nil {
		l.Name = r.welcome.NodeName
	}
	if c, err := r.id.TLS(); err == nil {
		l.CertificateExpiresMs = c.Leaf.NotAfter.UnixMilli()
	}
	return l
}

// ---- what the server may ask besides kild.agent.v1 ----

type nodeService struct{ r *remote }

func (n *nodeService) Heartbeat(ctx context.Context, req *connect.Request[nodev1.HeartbeatRequest]) (*connect.Response[nodev1.HeartbeatResponse], error) {
	r := n.r
	if req.Msg.Renew {
		select {
		case r.asked <- struct{}{}:
		default:
		}
	}
	res := usage(StateDir(r.cfg))
	res.Builds = r.builds.state(ctx, req.Msg.CheckBuilds)
	if req.Msg.NoBuilds {
		go r.builds.Clear() // gigabytes may take a while
	}
	r.mu.Lock()
	if r.welcome != nil {
		w := &nodev1.TunnelWelcome{NodeName: req.Msg.NodeName, ServerVersion: req.Msg.ServerVersion, Connections: r.welcome.Connections, HeartbeatTimeoutMs: r.welcome.HeartbeatTimeoutMs,
			MaxBackoffMs: r.welcome.MaxBackoffMs, RenewAt: r.welcome.RenewAt, ServerAddresses: req.Msg.ServerAddresses, MaxStreams: r.welcome.MaxStreams}
		r.welcome = w // cluster.advertise or the name may have changed
	}
	id := r.id
	res.UpdateError = r.updateErr
	r.mu.Unlock()
	if id != nil {
		if c, err := id.TLS(); err == nil {
			res.CertificateExpiresMs = c.Leaf.NotAfter.UnixMilli()
		}
		if err := r.adopt("", req.Msg.ServerAddresses); err != nil {
			r.log.Warn("saving the server's addresses", "err", err)
		}
	}
	return connect.NewResponse(res), nil
}

type updateRun struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
}

func (r *remote) updateFile() string { return filepath.Join(filepath.Dir(r.path), "update.json") }

// updateOutcome tells after a restart whether the update that caused it held.
func updateOutcome(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var u updateRun
	_ = json.Unmarshal(b, &u)
	if have, ok := update.ParseVersion(Version); ok && have.Raw == u.Version {
		_ = os.Remove(file)
		return ""
	}
	return "Kild " + u.Version + " did not stay up on this machine, so " + Version + " is back. The reason is in " + logOf(file) + " there"
}

func logOf(file string) string { return strings.TrimSuffix(file, ".json") + ".log" }

// Update runs this machine's own updater for the server's version. It is the
// one `sudo kild update` uses, with its checksums, signature and rollback. The
// updater restarts this agent, so it has to outlive it.
func (n *nodeService) Update(_ context.Context, req *connect.Request[nodev1.UpdateRequest]) (*connect.Response[nodev1.UpdateResponse], error) {
	r := n.r
	v, ok := update.ParseVersion(req.Msg.Version)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not a release version", req.Msg.Version))
	}
	file := r.updateFile()
	b, _ := json.Marshal(updateRun{Version: v.Raw, At: time.Now()})
	out, err := os.OpenFile(logOf(file), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		err = os.WriteFile(file, b, 0o600)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("prepare the update: %w", err))
	}
	cmd := exec.Command(r.exe, "update", "--version", v.Raw, "--yes", "--name", strings.TrimSuffix(UnitName(), "-agent")) //nolint:gosec // this binary, with a parsed version
	cmd.Stdout, cmd.Stderr = out, out
	detach(cmd)
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		_ = os.Remove(file)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("start the updater: %w", err))
	}
	r.mu.Lock()
	r.updateErr = ""
	r.mu.Unlock()
	r.log.Info("updating at the server's request", "version", v.Raw, "log", out.Name())
	go func() {
		err := cmd.Wait() // it ends while this agent still runs only when it failed or had nothing to do
		_ = out.Close()
		_ = os.Remove(file)
		if err != nil {
			why, _ := os.ReadFile(logOf(file))
			r.mu.Lock()
			r.updateErr = "the updater stopped: " + lastLine(string(why)) + ". The whole log is in " + logOf(file) + " on that machine"
			r.mu.Unlock()
			r.log.Warn("the update did not finish", "version", v.Raw, "err", err)
		}
	}()
	return connect.NewResponse(&nodev1.UpdateResponse{}), nil
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l[len(l)-1])
}

// UnitName is the service this agent runs as (KILD_NAME is set by the installer's unit).
func UnitName() string {
	if n := os.Getenv("KILD_NAME"); n != "" {
		return n + "-agent"
	}
	return "kild-agent"
}

// ---- joining and leaving, for the CLI ----

// call runs one NodeService call over a connection of its own. A server that says
// nothing for as long as most is taken for gone.
func call[T any](ctx context.Context, d *link.Dialer, servers []string, most time.Duration, f func(context.Context, nodev1connect.NodeServiceClient) (T, error)) (T, error) {
	var zero T
	conn, err := d.Dial(ctx, servers)
	if err != nil {
		return zero, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	res, err := f(ctx, nodev1connect.NewNodeServiceClient(&http.Client{Transport: link.Single(conn)}, "http://"+link.ServerName, connect.WithReadMaxBytes(1<<20)))
	if ref, ok := link.RefusalOf(err); ok {
		return zero, &link.Refused{Refusal: ref}
	}
	return res, err
}

// JoinOptions are what `kild agent join` was given.
type JoinOptions struct {
	Token    string
	Servers  []string
	Via      string // link.ViaTCP, link.ViaHTTP or link.ViaTailscale; "": where the first server leads
	Replace  bool   // take the place of the node this machine was
	Separate bool   // another machine than the node with the same machine id
}

// dialer makes the connections of a join. They prove the server and the clock, so
// a secret may be sent over one.
func (o JoinOptions) dialer(cfg *config.Resolver) (*link.Dialer, link.Token, error) {
	t, err := link.ParseToken(o.Token)
	if err != nil {
		return nil, t, err
	}
	return &link.Dialer{RootHash: t.RootHash, Timeout: get(cfg, link.SetDialTimeout), Tolerance: get(cfg, link.SetClockTolerance), Stagger: get(cfg, link.SetDialStagger)}, t, nil
}

// Join makes this machine a node: it proves the server, trades the token for a
// certificate and saves both root-only. A running agent notices by itself.
func Join(ctx context.Context, cfg *config.Resolver, o JoinOptions) (*link.Identity, error) {
	if setRequireRoot.Get(cfg, config.Instance) {
		if err := requireRoot(); err != nil {
			return nil, errors.New("joining needs root: it writes this machine's key where only root can read it. Run the same command with sudo")
		}
	}
	d, t, err := o.dialer(cfg)
	if err != nil {
		return nil, err
	}
	via, all, err := o.way()
	if err != nil {
		return nil, err
	}
	if err := secureDir(StateDir(cfg)); err != nil {
		return nil, err
	}
	path := link.IdentityPath(StateDir(cfg))
	old, err := link.LoadIdentity(path)
	if err != nil && !o.Replace {
		return nil, err
	}
	if old != nil && !o.Replace {
		return nil, fmt.Errorf("this machine is already node %s (%s). To join it again, make a command that takes its place on the server (kild nodes add --replace %s) and run that one here: what runs here stays. If this machine is a copy of another one's disk, run sudo kild agent leave first", old.Name, old.NodeID, old.Name)
	}
	key, csr, err := link.NewRequest()
	if err != nil {
		return nil, err
	}
	if old != nil && link.Hash(old.Root) == t.RootHash { // only this Kild's own certificate: another one's says nothing here
		d.Cert, _ = old.TLS()
	}
	// The answer may get lost after the server spent the token. It takes the same
	// key once more, so one more try is safe and needs no new command.
	var res *connect.Response[nodev1.JoinResponse]
	var root []byte
	for try := range 2 {
		res, err = call(ctx, d, link.Only(via, all), get(cfg, link.SetHeartbeatTimeout), func(ctx context.Context, cl nodev1connect.NodeServiceClient) (*connect.Response[nodev1.JoinResponse], error) {
			root = d.Root()
			return cl.Join(ctx, connect.NewRequest(&nodev1.JoinRequest{TokenId: t.ID, Secret: t.Secret, Csr: csr, Facts: facts(t.RootHash), Replace: o.Replace, Separate: o.Separate, Via: via}))
		})
		_, refused := link.RefusalOf(err)
		var de *link.DialError
		var ce *link.ClockError
		if err == nil || refused || errors.As(err, &de) || errors.As(err, &ce) || try == 1 {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	id := &link.Identity{NodeID: res.Msg.NodeId, Name: res.Msg.Name, Via: link.Under(via), Root: root, Certificate: res.Msg.Certificate, Key: key, JoinedAt: time.Now().UTC()}
	id.Proxy, id.NoProxy = link.ProxyFromEnvironment()
	id.Servers = slices.Clone(res.Msg.ServerAddresses)
	for _, a := range all { // those of the other way too: where TCP is blocked, it is said there
		if !slices.Contains(id.Servers, a) {
			id.Servers = append(id.Servers, a)
		}
	}
	if _, err := id.TLS(); err != nil {
		return nil, err
	}
	return id, id.Save(path)
}

// Identity is this machine's node identity, nil when it is no node.
func Identity(cfg *config.Resolver) (*link.Identity, error) {
	return link.LoadIdentity(link.IdentityPath(StateDir(cfg)))
}

// Forget deletes this machine's identity: its key is gone, so it can never
// connect as that node again. The certificates of its router go as well.
func Forget(cfg *config.Resolver) error {
	path := link.IdentityPath(StateDir(cfg))
	_ = os.WriteFile(path+leftMark, nil, 0o600)                                     // without it an agent that runs still notices
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), link.TempIdentity)) // what a power cut in the middle of a save left
	errs := []error{forgetRouters(StateDir(cfg))}
	_ = os.RemoveAll(buildsIn(cfg)) // of an agent that runs, one more build may be in there: it deletes that itself
	for _, f := range append(files, path) {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ---- what this machine is ----

// MachineHash is /etc/machine-id salted with the root's hash, so it says
// nothing outside this Kild; "" when there is none.
func MachineHash(rootHash string) string {
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
			return link.Hash([]byte("kild-node:" + rootHash + ":" + strings.TrimSpace(string(b))))
		}
	}
	return ""
}

func facts(rootHash string) *nodev1.NodeFacts {
	host, _ := os.Hostname()
	return &nodev1.NodeFacts{Hostname: host, Version: Version, Os: osName(), Arch: runtime.GOARCH, Kernel: kernel(), Machine: MachineHash(rootHash), Addresses: addresses()}
}

// ThisMachine describes the machine this process runs on as a node would describe itself.
func ThisMachine(dir string) (*nodev1.NodeFacts, *nodev1.HeartbeatResponse) {
	return facts(""), usage(dir)
}

// ThisUsage is the part of ThisMachine that changes all the time.
func ThisUsage(dir string) *nodev1.HeartbeatResponse { return usage(dir) }

var osName = sync.OnceValue(func() string { return require.LocalFacts().OSName })

// addresses are this machine's own, without those of container networks.
func addresses() []string {
	ifs, _ := net.Interfaces()
	var out []string
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || slices.ContainsFunc([]string{"kild", "docker", "br-", "veth", "cni", "virbr"}, func(p string) bool { return strings.HasPrefix(i.Name, p) }) {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() && len(out) < 16 {
				out = append(out, n.IP.String())
			}
		}
	}
	return out
}

// usage reads this machine's size and load; what cannot be read stays zero.
func usage(dir string) *nodev1.HeartbeatResponse {
	res := &nodev1.HeartbeatResponse{CpuCores: float64(runtime.NumCPU())}
	if h, err := telemetry.ReadHost(); err == nil {
		res.MemoryTotal, res.MemoryAvailable = h.MemTotal, h.MemAvailable
		if h.Cores > 0 {
			res.CpuCores = float64(h.Cores)
		}
		res.Counters = link.CountersOf(telemetry.ReadCounters(dir), h)
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		_, _ = fmt.Sscan(string(b), &res.Load)
	}
	res.DiskTotal, res.DiskFree = disk(dir)
	if h, err := hostmem.Read("/proc"); err == nil {
		res.Memory = link.MemoryOf(h)
	}
	return res
}

// ReadMemory says how this machine is off for memory. The server asks often, and decides (core/deploy).
func (n *nodeService) ReadMemory(_ context.Context, req *connect.Request[nodev1.ReadMemoryRequest]) (*connect.Response[nodev1.ReadMemoryResponse], error) {
	a, err := LookAtMemory(hostmem.Ask{Swap: req.Msg.Swap, Stuck: req.Msg.Stuck, Programs: int(min(req.Msg.Programs, 100))})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(link.AnswerOf(a)), nil
}

// LookAtMemory is hostmem.Look, with how much room there is for a swap file.
func LookAtMemory(q hostmem.Ask) (hostmem.Answer, error) {
	a, err := hostmem.Look(q)
	if a.Swap != nil {
		_, a.Swap.RootFree = disk("/")
	}
	return a, err
}
