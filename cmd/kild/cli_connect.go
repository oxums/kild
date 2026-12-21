package main

// kild connect: join an environment's network from this computer (core/api
// ops_connect.go, D211, D263 to D266). Ports mode (the default) needs no
// admin rights: one SSH connection to the gateway, listeners on 127.0.0.1,
// and every new local connection dialled by the service's .internal name,
// so a redeploy is picked up without reconnecting. Tunnel mode
// (cli_connect_tunnel.go) is a WireGuard interface on Linux and macOS. HTTP
// mode (cli_connect_http.go, D312) is ports mode with the SSH connection
// carried in a WebSocket on the dashboard's address, plus a local proxy for
// .internal names.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
)

type connectPeer struct {
	ID         string     `json:"id"`
	UserName   string     `json:"userName"`
	Device     string     `json:"device"`
	System     string     `json:"system"`
	Mode       string     `json:"mode"`
	Address    string     `json:"address"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	LastSeenAt *time.Time `json:"lastSeenAt"`
	RxBytes    int64      `json:"rxBytes"`
	TxBytes    int64      `json:"txBytes"`
	Mine       bool       `json:"mine"`
}

type connectForward struct {
	ResourceID string `json:"resourceId"`
	Service    string `json:"service"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	LocalPort  int    `json:"localPort"`
	Scheme     string `json:"scheme"`
	State      string `json:"state"`
	explicit   bool   // the local port was asked for
}

type connectClientCfg struct {
	Bind             string `json:"bind"`
	HeartbeatSeconds int    `json:"heartbeatSeconds"`
	MaxBackoffSecs   int    `json:"maxBackoffSeconds"`
	HandshakeSeconds int    `json:"handshakeSeconds"`
	KeepaliveSeconds int    `json:"keepaliveSeconds"`
	ProxyPort        int    `json:"proxyPort"`
}

type connectSession struct {
	Peer      connectPeer      `json:"peer"`
	Token     string           `json:"token"`
	ExpiresAt time.Time        `json:"expiresAt"`
	Forwards  []connectForward `json:"forwards"`
	Gateway   struct {
		Host    string `json:"host"`
		Port    int    `json:"port"`
		User    string `json:"user"`
		HostKey string `json:"hostKey"`
	} `json:"gateway"`
	Unavailable []struct {
		Service string `json:"service"`
		Reason  string `json:"reason"`
	} `json:"unavailable"`
	Stream string `json:"stream"` // http mode: the WebSocket path
	connectClientCfg
}

// connectSpec is one -s argument: service, service:REMOTE or service:LOCAL:REMOTE (kubectl's order).
type connectSpec struct {
	name          string
	local, remote int
}

func parseConnectSpec(s string) (connectSpec, error) {
	parts := strings.Split(s, ":")
	sp := connectSpec{name: parts[0]}
	bad := func() (connectSpec, error) {
		return sp, &cliError{What: "Can't read -s " + s, Why: "Ports are numbers from 1 to 65535.", Fix: "Name a service, then optionally LOCAL:REMOTE ports:",
			Cmd: "-s db   -s db:5432   -s db:15432:5432", Code: "usage"}
	}
	num := func(x string) (int, bool) {
		n, err := strconv.Atoi(x)
		return n, err == nil && n > 0 && n < 65536
	}
	var ok bool
	switch {
	case sp.name == "" || len(parts) > 3:
		return bad()
	case len(parts) == 2:
		if sp.remote, ok = num(parts[1]); !ok {
			return bad()
		}
	case len(parts) == 3:
		if sp.local, ok = num(parts[1]); !ok {
			return bad()
		}
		if sp.remote, ok = num(parts[2]); !ok {
			return bad()
		}
	}
	return sp, nil
}

// addrInUse reports a listen error caused by a taken port, on every system.
func addrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var en syscall.Errno
	if errors.As(err, &en) && runtime.GOOS == "windows" && (en == 10048 || en == 10013) { // WSAEADDRINUSE; WSAEACCES when another socket holds it exclusively
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "address already in use") || strings.Contains(s, "only one usage of each socket address")
}

// listenLocal opens the local listener for f. A suggested port that is
// taken moves to the next free one (and the table shows it); a port asked
// for with -s that is taken is an error naming the next free one.
func listenLocal(bind string, f *connectForward, used map[int]bool, listen func(string) (net.Listener, error)) (net.Listener, error) {
	want := f.LocalPort
	if want == 0 {
		want = f.Port
	}
	if !f.explicit && want < 1024 { // ports below 1024 need admin rights on Linux and macOS
		want += 10000
	}
	free := func(from int) (net.Listener, int) {
		for p := from; p < from+200 && p < 65536; p++ {
			if used[p] {
				continue
			}
			if ln, err := listen(net.JoinHostPort(bind, strconv.Itoa(p))); err == nil {
				return ln, p
			}
		}
		return nil, 0
	}
	if f.explicit {
		ln, err := listen(net.JoinHostPort(bind, strconv.Itoa(want)))
		if err == nil && !used[want] {
			f.LocalPort, used[want] = want, true
			return ln, nil
		}
		if ln != nil {
			_ = ln.Close()
		}
		e := &cliError{What: fmt.Sprintf("Local port %d is taken", want), Code: "port_in_use"}
		switch {
		case used[want]:
			e.Why = "Another forward of this command already uses it."
		case err != nil && !addrInUse(err) && want < 1024:
			e.Why = fmt.Sprintf("Ports below 1024 need admin rights on this system (%v).", err)
		default:
			e.Why = "Another program on this computer listens on it."
		}
		if ln2, p := free(want + 1); ln2 != nil {
			_ = ln2.Close()
			e.Fix = fmt.Sprintf("Port %d is free. Pick it (or leave the local port out and kild picks one):", p)
			e.Cmd = fmt.Sprintf("-s %s:%d:%d", f.Service, p, f.Port)
		} else {
			e.Fix = "Pick another local port with -s " + f.Service + ":LOCAL:" + strconv.Itoa(f.Port) + "."
		}
		return nil, e
	}
	ln, p := free(want)
	if ln == nil {
		return nil, &cliError{What: "No free local port for " + f.Service, Why: fmt.Sprintf("Ports %d to %d on %s are all taken.", want, want+199, bind),
			Fix: "Pick one yourself:", Cmd: fmt.Sprintf("-s %s:LOCAL:%d", f.Service, f.Port), Code: "port_in_use"}
	}
	f.LocalPort, used[p] = p, true
	return ln, nil
}

// backoff is capped exponential backoff with full jitter (AWS Builders' Library).
func backoff(attempt int, maxWait time.Duration) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 16)
	if d <= 0 || d > maxWait {
		d = maxWait
	}
	return time.Duration(rand.Int64N(int64(d)) + 1)
}

// tunnelClient is what ports mode needs of an SSH client (ssh.Client; fakes in tests).
type tunnelClient interface {
	Dial(network, addr string) (net.Conn, error)
	Close() error
	Wait() error
}

// portsRun is one ports-mode connection: listeners, the SSH client behind
// them (replaced on reconnect), counters and the device's heartbeat.
type portsRun struct {
	ctx   context.Context
	start func(ctx context.Context) (*connectSession, error) // POST sessions (also renews)
	dial  func(ctx context.Context, s *connectSession) (tunnelClient, error)
	beat  func(ctx context.Context, peerID string, rx, tx int64) error
	say   func(g glyph, text string)
	via   string // what keep says it cannot reach

	mu      sync.Mutex
	sess    *connectSession
	cl      tunnelClient
	ready   chan struct{} // closed while cl is usable
	rx, tx  atomic.Int64
	stopped atomic.Bool
}

func newPortsRun(ctx context.Context, sess *connectSession) *portsRun {
	return &portsRun{ctx: ctx, sess: sess, ready: make(chan struct{}), say: func(glyph, string) {}, via: "the gateway"}
}

// client waits for a usable SSH client, at most wait.
func (r *portsRun) client(wait time.Duration) (tunnelClient, *connectSession, error) {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		r.mu.Lock()
		cl, sess, ready := r.cl, r.sess, r.ready
		r.mu.Unlock()
		if cl != nil {
			return cl, sess, nil
		}
		select {
		case <-ready:
		case <-t.C:
			return nil, nil, errors.New("still reconnecting")
		case <-r.ctx.Done():
			return nil, nil, r.ctx.Err()
		}
	}
}

// keep holds the SSH connection up: dial, wait until it drops, back off and
// dial again; a refused sign-in (expired token) starts a new session first.
func (r *portsRun) keep() error {
	maxWait := time.Duration(max(r.sess.MaxBackoffSecs, 1)) * time.Second
	attempt := 0
	for r.ctx.Err() == nil {
		r.mu.Lock()
		sess := r.sess
		r.mu.Unlock()
		if time.Until(sess.ExpiresAt) < time.Minute { // renew before the gateway ends the session (D185's idea, for this token)
			ns, err := r.start(r.ctx)
			if err != nil {
				return err
			}
			r.mu.Lock()
			r.sess, sess = ns, ns
			r.mu.Unlock()
		}
		cl, err := r.dial(r.ctx, sess)
		if err != nil {
			if r.ctx.Err() != nil {
				return nil
			}
			var ce *cliError
			if errors.As(err, &ce) && connectFatal(ce.Code) {
				return err
			}
			if errors.As(err, &ce) && ce.Code == "auth_refused" { // the token went: renew once, else stop
				if gone := r.revoked(sess); gone != nil { // revoked or replaced, not expired: renewing would undo it
					return gone
				}
				ns, serr := r.start(r.ctx)
				if serr != nil {
					return serr
				}
				r.mu.Lock()
				r.sess = ns
				r.mu.Unlock()
			}
			wait := backoff(attempt, maxWait)
			attempt++
			r.say(gWarn, fmt.Sprintf("Can't reach %s (%v). Trying again in %s.", r.via, err, wait.Round(100*time.Millisecond)))
			select {
			case <-time.After(wait):
			case <-r.ctx.Done():
			}
			continue
		}
		if attempt > 0 {
			r.say(gOK, "Connected again.")
		}
		attempt = 0
		r.mu.Lock()
		r.cl = cl
		close(r.ready)
		r.mu.Unlock()
		done := make(chan struct{})
		go func() { _ = cl.Wait(); close(done) }()
		select {
		case <-done:
		case <-r.ctx.Done():
		}
		r.mu.Lock()
		r.cl, r.ready = nil, make(chan struct{})
		r.mu.Unlock()
		_ = cl.Close()
		if r.ctx.Err() == nil && !r.stopped.Load() {
			r.say(gWarn, "The connection dropped (sleep or a network change). Reconnecting.")
		}
	}
	return nil
}

// revoked asks the server why the session's token went: a device that
// was revoked or replaced ends the run with its reason (nil when it only
// expired, or Kild cannot say).
func (r *portsRun) revoked(sess *connectSession) error {
	if r.beat == nil {
		return nil
	}
	var ce *cliError
	if err := r.beat(r.ctx, sess.Peer.ID, r.rx.Load(), r.tx.Load()); errors.As(err, &ce) && (ce.Code == "peer_revoked" || ce.Code == "peer_replaced") {
		return ce
	}
	return nil
}

// connectFatal: a refusal that reconnecting cannot fix (revoked, mode
// turned off, a proxy that will never pass the WebSocket).
func connectFatal(code string) bool {
	switch code {
	case "mode_off", "connect_off", "connect_disabled", "forwarding_off", "wrong_token", "wrong_mode", "upgrade_refused", "server_too_old", "forbidden":
		return true
	}
	return strings.HasPrefix(code, "peer_")
}

// serve accepts local connections for f and pipes each to a new channel
// dialled by name, so every connection reaches the current deployment.
func (r *portsRun) serve(ln net.Listener, f connectForward) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go r.pipe(c, f)
	}
}

func (r *portsRun) pipe(c net.Conn, f connectForward) {
	defer func() { _ = c.Close() }()
	cl, _, err := r.client(time.Duration(max(r.sess.MaxBackoffSecs, 1)) * time.Second)
	if err != nil {
		r.say(gWarn, fmt.Sprintf("%s: a connection was dropped while reconnecting.", f.Service))
		return
	}
	rc, err := cl.Dial("tcp", net.JoinHostPort(f.Host, strconv.Itoa(f.Port)))
	if err != nil {
		r.say(gWarn, fmt.Sprintf("%s: %v", f.Service, gatewayReason(err)))
		return
	}
	r.join(c, rc)
}

// join pipes a local connection and a forwarded one both ways, counting
// traffic; each side's EOF is passed on as a half-close.
func (r *portsRun) join(c, rc net.Conn) {
	defer func() { _ = rc.Close() }()
	done := make(chan struct{}, 2)
	go func() { n, _ := io.Copy(rc, c); r.rx.Add(n); closeWrite(rc); done <- struct{}{} }()
	go func() { n, _ := io.Copy(c, rc); r.tx.Add(n); closeWrite(c); done <- struct{}{} }()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// gatewayReason is the gateway's refusal text without the SSH wrapping.
func gatewayReason(err error) string {
	var oc *ssh.OpenChannelError
	if errors.As(err, &oc) {
		return oc.Message
	}
	return err.Error()
}

// heartbeat reports traffic every interval; a 410 (revoked, replaced,
// expired) ends the run with the server's reason.
func (r *portsRun) heartbeat() error {
	every := time.Duration(max(r.sess.HeartbeatSeconds, 5)) * time.Second
	for {
		select {
		case <-r.ctx.Done():
			return nil
		case <-time.After(every):
		}
		r.mu.Lock()
		id := r.sess.Peer.ID
		r.mu.Unlock()
		if err := r.beat(r.ctx, id, r.rx.Load(), r.tx.Load()); err != nil {
			var ce *cliError
			if errors.As(err, &ce) && strings.HasPrefix(ce.Code, "peer_") {
				return ce
			}
			r.say(gWarn, "Couldn't reach Kild for the heartbeat; the connection itself goes on.")
		}
	}
}

// sshDial opens the SSH connection, accepting only the gateway's own key.
func sshDial(ctx context.Context, s *connectSession) (tunnelClient, error) {
	addr := net.JoinHostPort(s.Gateway.Host, strconv.Itoa(s.Gateway.Port))
	d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 15 * time.Second}
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return sshOver(ctx, nc, addr, s, 15*time.Second)
}

// sshOver signs in to the gateway over nc (TCP, or http mode's WebSocket)
// and keeps it alive every keepalive, so a dead connection is noticed.
func sshOver(ctx context.Context, nc net.Conn, addr string, s *connectSession, keepalive time.Duration) (tunnelClient, error) {
	hk, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s.Gateway.HostKey))
	if err != nil {
		_ = nc.Close()
		return nil, &cliError{What: "The gateway sent no usable host key", Why: err.Error(), Fix: "Update the server and this CLI to the same version.", Code: "bad_response"}
	}
	cfg := &ssh.ClientConfig{User: s.Gateway.User, Auth: []ssh.AuthMethod{ssh.Password(s.Token)}, HostKeyCallback: ssh.FixedHostKey(hk), Timeout: 15 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() }) // Ctrl-C mid-handshake
	conn, chans, reqs, err := ssh.NewClientConn(nc, addr, cfg)
	stop()
	if err != nil {
		_ = nc.Close()
		if strings.Contains(err.Error(), "unable to authenticate") {
			return nil, &cliError{What: "The gateway refused the session's token", Why: err.Error(), Code: "auth_refused"}
		}
		return nil, err
	}
	cl := ssh.NewClient(conn, chans, reqs)
	go func() { // notice a dead connection after sleep: keepalives fail, the client closes, keep() reconnects
		t := time.NewTicker(keepalive)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				ok := make(chan error, 1)
				go func() { _, _, err := cl.SendRequest("keepalive@openssh.com", true, nil); ok <- err }()
				select {
				case err := <-ok:
					if err != nil {
						_ = cl.Close()
						return
					}
				case <-time.After(max(keepalive*2/3, 5*time.Second)):
					_ = cl.Close()
					return
				}
			}
		}
	}()
	return cl, nil
}

// connectState remembers a running session's device, so --cleanup can end
// it when the CLI was killed.
type connectState struct {
	Server, PeerID, Mode, Conf, Iface string
	Env, Proxy                        string `json:",omitempty"` // http mode: the environment and its local proxy's address, for kild connect env
}

func connectDir() string {
	d, err := os.UserConfigDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "kild", "connect")
}

func saveConnectState(name string, st connectState) {
	_ = os.MkdirAll(connectDir(), 0o700)
	b, _ := json.Marshal(st)
	_ = os.WriteFile(filepath.Join(connectDir(), name+".json"), b, 0o600)
}

// rewriteForAs points .internal addresses in --as variables at the local
// listeners. Sealed values are not touched (they are never sent here).
func rewriteForAs(rv *resolvedVars, fw []connectForward, bind string) {
	for i, v := range rv.Variables {
		if v.Secret {
			continue
		}
		for _, f := range fw {
			if f.LocalPort == 0 || !strings.HasSuffix(f.Host, ".internal") {
				continue
			}
			v.Value = strings.ReplaceAll(v.Value, net.JoinHostPort(f.Host, strconv.Itoa(f.Port)), net.JoinHostPort(bind, strconv.Itoa(f.LocalPort)))
		}
		rv.Variables[i] = v
	}
}

func copyLine(f connectForward, bind string) string {
	addr := net.JoinHostPort(bind, strconv.Itoa(f.LocalPort))
	if f.Scheme != "" {
		return f.Scheme + "://" + addr
	}
	return addr
}

func deviceName(flag string) string {
	if flag != "" {
		return flag
	}
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "this computer"
	}
	return h
}

func init() {
	var mode, device, as string
	var services, dests []string
	var wake, cleanup bool
	var proxyPort int
	cmd := &cobra.Command{
		Use:   "connect [environment]",
		Short: "Reach an environment's services from this computer (local ports over SSH or HTTPS, or a WireGuard tunnel)",
		Long: `Ports mode (the default) needs no admin rights: each service and database listens on
127.0.0.1 (the same port, moved up by 10000 below 1024, or the next free one), through the
SSH gateway. Connections are dialled by the service's .internal name, so a redeploy is picked
up without reconnecting. TCP only. After sleep or a network change kild reconnects by itself;
Ctrl-C disconnects.

--as <service> starts a shell with that service's variables, its .internal addresses pointed
at the local ports (sealed values are never sent here).

--mode http does the same over the address you open the dashboard at (HTTPS, port 443):
for networks that only let the web out, through a corporate proxy (HTTPS_PROXY is honoured),
with no SSH port and no admin rights. It also runs a local proxy (HTTP CONNECT and SOCKS5 on
127.0.0.1:1080, or the next free port) that reaches every .internal name: point a browser at
its proxy.pac, or run eval "$(kild connect env)" in another shell.

--mode tunnel joins the environment's network with WireGuard (Linux and macOS, needs root and
wireguard-tools; kild asks for sudo): every address and .internal name works as inside it, and nothing else is
routed. The environment must allow kild connect (Environment settings).`,
		Example: `  kild connect production
  kild connect production -s db -s api:8080
  kild connect staging -s db:15432:5432
  kild connect production --as api
  kild connect production --mode http
  eval "$(kild connect env)"            # in another shell: curl http://web.internal:3000
  kild connect production --mode tunnel
  kild connect --cleanup
  kild connect devices production`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cleanup {
				return connectCleanup(cmd)
			}
			sc, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := sc.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if wake {
				sp := stderr.spin("connect", "Waking "+sc.envLabel(e))
				if err := sc.c.do(ctx, http.MethodPost, envPath(e.ID, "/wake"), nil, nil, nil); err != nil {
					sp.end(gFail, "Couldn't wake "+sc.envLabel(e))
					return err
				}
				sp.end(gOK, "Waking "+sc.envLabel(e)+": its services start now")
			}
			switch mode {
			case "ports", "", "http":
				return connectPorts(ctx, sc, e, connectOpts{device: device, services: services, dests: dests, as: as, wake: wake, mode: cmp.Or(mode, "ports"),
					proxyPort: proxyPort, proxyExplicit: cmd.Flags().Changed("proxy-port")})
			case "tunnel":
				return connectTunnel(ctx, sc, e, device)
			}
			return &cliError{What: "Unknown mode " + strconv.Quote(mode), Why: "kild connect has three: ports, http and tunnel.",
				Fix: "Use ports (SSH port, no admin rights), http (the dashboard's HTTPS address, no admin rights) or tunnel (WireGuard):", Cmd: "kild connect " + e.Name + " --mode http", Code: "usage"}
		},
	}
	f := cmd.Flags()
	f.StringVar(&mode, "mode", "ports", "ports (local ports over the SSH gateway), http (the same over the dashboard's HTTPS address, plus a local proxy) or tunnel (WireGuard, Linux and macOS)")
	f.IntVar(&proxyPort, "proxy-port", 0, "http mode: the local proxy's port (default connect.http.proxy_port, 1080, or the next free one; 0 turns the proxy off)")
	f.StringArrayVarP(&services, "service", "s", nil, "only this service: name, name:REMOTE or name:LOCAL:REMOTE (repeat it)")
	f.StringArrayVar(&dests, "to", nil, "also forward to host:port inside the environment, a private address (repeat it)")
	f.StringVar(&as, "as", "", "start a shell with this service's variables, pointed at the local ports")
	f.StringVar(&device, "device", "", "this device's name in the device list (default: the host name)")
	f.BoolVar(&wake, "wake", false, "wake the environment first when it is asleep")
	f.BoolVar(&cleanup, "cleanup", false, "remove what a killed kild connect left behind (tunnels, devices) and exit")
	_ = cmd.RegisterFlagCompletionFunc("as", completeServices)
	envRefFlags(cmd)

	devices := &cobra.Command{Use: "devices [environment]", Short: "Devices connected to an environment", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeEnvs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := sc.env(firstOr(args, ""))
			if err != nil {
				return err
			}
			var list []connectPeer
			if err := sc.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/connect/peers"), nil, nil, &list); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(list)
			}
			if len(list) == 0 {
				stdout.step("connect", gInfo, "No devices connected to "+sc.envLabel(e)+". Connect one: kild connect "+e.Name)
			}
			for _, d := range list {
				seen := "never seen"
				if d.LastSeenAt != nil {
					seen = "seen " + ago(*d.LastSeenAt)
				}
				line := d.UserName + stdout.dot() + d.Mode + stdout.dot() + d.System + stdout.dot() + "since " + ago(d.CreatedAt) + stdout.dot() + seen +
					stdout.dot() + humanBytes(d.RxBytes) + " in, " + humanBytes(d.TxBytes) + " out" + stdout.dot() + d.ID
				if d.Address != "" {
					line += stdout.dot() + d.Address
				}
				stdout.step(d.Device, gOK, line)
			}
			return nil
		}}
	revoke := &cobra.Command{Use: "revoke <device id>", Short: "Cut a device off at once (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ok, err := mustConfirm("Revoke "+args[0]+"?", "The device is disconnected at once; its kild connect says who revoked it.", "kild connect revoke "+args[0])
			if err != nil || !ok {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/connect/peers/"+url.PathEscape(args[0]), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "revoked")
			return nil
		}}
	envRefFlags(devices)
	cmd.AddCommand(cli(clientFlags(devices)), cli(clientFlags(revoke)), cli(connectEnvCmd()))
	root.AddCommand(cli(clientFlags(cmd)))
}

// connectOpts are kild connect's flags for ports and http mode.
type connectOpts struct {
	device, as, mode    string
	services, dests     []string
	wake, proxyExplicit bool
	proxyPort           int
}

func connectPorts(ctx context.Context, sc *scope, e apiEnv, o connectOpts) error {
	device, services, dests, as, wake := o.device, o.services, o.dests, o.as, o.wake
	var specs []connectSpec
	var names []string
	for _, s := range services {
		sp, err := parseConnectSpec(s)
		if err != nil {
			return err
		}
		specs = append(specs, sp)
		n := sp.name
		if sp.remote > 0 {
			n += ":" + strconv.Itoa(sp.remote)
		}
		names = append(names, n)
	}
	body := map[string]any{"device": deviceName(device), "system": runtime.GOOS + "/" + runtime.GOARCH, "services": names, "destinations": dests}
	if o.mode == "http" {
		body["mode"] = "http"
	}
	start := func(ctx context.Context) (*connectSession, error) {
		var s connectSession
		err := sc.c.do(ctx, http.MethodPost, envPath(e.ID, "/connect/sessions"), nil, body, &s)
		for i := 0; wake && i < 30 && err != nil && strings.Contains(err.Error(), "is asleep"); i++ { // woken services take a moment to start
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
			err = sc.c.do(ctx, http.MethodPost, envPath(e.ID, "/connect/sessions"), nil, body, &s)
		}
		if err != nil {
			return nil, err
		}
		return &s, nil
	}
	sp := stderr.spin("connect", "Connecting to "+sc.envLabel(e))
	sess, err := start(ctx)
	if err != nil {
		sp.end(gFail, "Couldn't connect to "+sc.envLabel(e))
		return err
	}
	sp.end(gOK, "Session ready")
	r := newPortsRun(ctx, sess)
	r.start, r.dial = start, sshDial
	if o.mode == "http" {
		r.dial, r.via = wsDialer(sc.c), sc.c.base.Host
	}
	r.beat = func(ctx context.Context, id string, rx, tx int64) error {
		return sc.c.do(ctx, http.MethodPost, "/v1/connect/peers/"+url.PathEscape(id)+"/heartbeat", nil, map[string]any{"rxBytes": rx, "txBytes": tx}, nil)
	}
	r.say = func(g glyph, text string) { stderr.step("connect", g, text) }
	disconnect := func() {
		r.stopped.Store(true)
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		r.mu.Lock()
		id := r.sess.Peer.ID
		r.mu.Unlock()
		_ = sc.c.do(dctx, http.MethodDelete, "/v1/connect/peers/"+url.PathEscape(id), url.Values{"confirm": {"true"}}, nil, nil)
		_ = os.Remove(filepath.Join(connectDir(), id+".json"))
	}
	if o.mode == "http" && sess.Stream == "" { // an older server ignored the mode and made a ports session
		disconnect()
		return &cliError{What: sc.c.base.Host + " has no http mode", Why: "The server is older than this CLI (" + versionString() + "): it answered a ports-mode session.",
			Fix: "Update Kild on the server (Settings › Updates, or kild self-update there), or connect in ports mode:", Cmd: "kild connect " + e.Name, Code: "server_too_old"}
	}
	// Local ports first: a taken port is reported before anything else.
	used := map[int]bool{}
	var lns []net.Listener
	defer func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()
	fw := sess.Forwards
	for i := range fw {
		for _, s := range specs {
			if strings.EqualFold(s.name, fw[i].Service) && (s.remote == 0 || s.remote == fw[i].Port) && s.local > 0 {
				fw[i].LocalPort, fw[i].explicit = s.local, true
			}
		}
		ln, err := listenLocal(sess.Bind, &fw[i], used, func(a string) (net.Listener, error) { return net.Listen("tcp", a) })
		if err != nil {
			disconnect()
			return err
		}
		lns = append(lns, ln)
	}
	var proxy net.Listener
	if o.mode == "http" {
		port, explicit := sess.ProxyPort, o.proxyExplicit
		if explicit {
			port = o.proxyPort
		}
		if port > 0 {
			ln, err := listenProxy(sess.Bind, port, explicit, func(a string) (net.Listener, error) { return net.Listen("tcp", a) })
			if err != nil {
				disconnect()
				return err
			}
			proxy = ln
			defer func() { _ = ln.Close() }()
		}
	}
	st := connectState{Server: sc.c.base.String(), PeerID: sess.Peer.ID, Mode: o.mode, Env: e.Name}
	if proxy != nil {
		st.Proxy = proxy.Addr().String()
	}
	saveConnectState(sess.Peer.ID, st)
	if flagJSON {
		out := map[string]any{"peer": sess.Peer, "forwards": fw}
		if proxy != nil {
			out["proxy"], out["env"] = proxy.Addr().String(), proxyEnv(proxy.Addr().String())
		}
		_ = printJSON(out)
	} else {
		via := "ports mode through " + net.JoinHostPort(sess.Gateway.Host, strconv.Itoa(sess.Gateway.Port))
		if o.mode == "http" {
			via = "http mode through " + sc.c.base.Host
		}
		stdout.step("connect", gActive, sc.envLabel(e)+stdout.dot()+via+stdout.dot()+"TCP only")
		w := 0
		for _, f := range fw {
			w = max(w, len(f.Service))
		}
		for _, f := range fw {
			g, state := gOK, ""
			switch f.State {
			case "asleep":
				g, state = gWarn, "  asleep: kild connect "+e.Name+" --wake"
			case "stopped":
				g, state = gWarn, "  not running"
			}
			stdout.printf("%s %s %s%s  %s%s\n", stdout.label(""), stdout.glyph(g), f.Service, strings.Repeat(" ", w-len(f.Service)), stdout.paint(rBold, copyLine(f, sess.Bind)), stdout.paint(rDim, state))
		}
		for _, u := range sess.Unavailable {
			stdout.printf("%s %s %s\n", stdout.label(""), stdout.glyph(gNone), stdout.paint(rDim, u.Service+": "+u.Reason))
		}
		if proxy != nil {
			printProxy(proxy.Addr().String())
		}
		stdout.note("", "Ctrl-C disconnects.")
	}
	for i, ln := range lns {
		go r.serve(ln, fw[i])
	}
	if proxy != nil {
		lp := &localProxy{run: r, inside: insideHost(fw)}
		go lp.serve(proxy)
	}
	errs := make(chan error, 3)
	go func() { errs <- r.keep() }()
	go func() { errs <- r.heartbeat() }()
	if as != "" {
		go func() { errs <- connectShell(ctx, sc, e, as, fw, sess.Bind) }()
	}
	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}
	var ce *cliError
	if errors.As(runErr, &ce) && strings.HasPrefix(ce.Code, "peer_") { // revoked or replaced: nothing to disconnect
		_ = os.Remove(filepath.Join(connectDir(), sess.Peer.ID+".json"))
		return runErr
	}
	disconnect()
	if !flagJSON {
		stderr.step("connect", gDone, "Disconnected from "+sc.envLabel(e)+".")
	}
	return runErr
}

// connectShell runs the user's shell with --as variables and ends the
// connection with its exit code.
func connectShell(ctx context.Context, sc *scope, e apiEnv, as string, fw []connectForward, bind string) error {
	svc := &service{c: sc.c}
	for _, f := range fw {
		if strings.EqualFold(f.Service, as) && f.ResourceID != "" {
			svc.id, svc.name = f.ResourceID, f.Service
		}
	}
	if svc.id == "" {
		_, _, r, err := sc.service(as)
		if err != nil {
			return err
		}
		svc.id, svc.name = r.ID, r.Name
	}
	rv, err := fetchResolved(ctx, svc)
	if err != nil {
		return err
	}
	rewriteForAs(rv, fw, bind)
	shell := os.Getenv("SHELL")
	if runtime.GOOS == "windows" {
		shell = os.Getenv("COMSPEC")
	}
	if shell == "" {
		shell = "/bin/sh"
	}
	return runWithVariables(svc, rv, []string{shell}, false)
}

// connectCleanup ends what killed sessions left: tunnels down, devices revoked, files removed.
func connectCleanup(cmd *cobra.Command) error {
	c, cerr := newClient(cmd, true)
	revoke := func(id string) error {
		if cerr != nil {
			return cerr
		}
		return c.do(cmd.Context(), http.MethodDelete, "/v1/connect/peers/"+url.PathEscape(id), url.Values{"confirm": {"true"}}, nil, nil)
	}
	if n := cleanupLeftovers(cmd.Context(), connectDir(), hostRunner, revoke); n == 0 {
		stdout.step("cleanup", gInfo, "Nothing left behind.")
	}
	return nil
}

// cleanupLeftovers brings every recorded tunnel down, revokes its device
// (one that expired already is fine) and removes the files. Returns how
// many sessions it found.
// shortcut: devices are revoked on the instance this command talks to; a session on another linked instance expires by itself (connect.peer.ttl).
func cleanupLeftovers(ctx context.Context, dir string, run cmdRunner, revoke func(id string) error) int {
	entries, _ := os.ReadDir(dir)
	n := 0
	for _, en := range entries {
		if !strings.HasSuffix(en.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, en.Name())
		b, err := os.ReadFile(p)
		var st connectState
		if err != nil || json.Unmarshal(b, &st) != nil {
			continue
		}
		if st.Conf != "" {
			if err := tunnelDown(ctx, run, st.Conf); err != nil {
				stderr.step("cleanup", gWarn, "Couldn't bring "+st.Iface+" down (it may be down already): "+err.Error())
			}
			_ = os.Remove(st.Conf)
		}
		if st.PeerID != "" {
			if err := revoke(st.PeerID); err != nil {
				stderr.step("cleanup", gInfo, st.PeerID+": "+err.Error()+" (it expires by itself)")
			}
		}
		_ = os.Remove(p)
		stdout.step("cleanup", gOK, "Removed "+st.Mode+" session "+st.PeerID)
		n++
	}
	return n
}
