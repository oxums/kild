// Package sshgw is the SSH gateway (D19, docs/06-networking.md "SSH
// gateway"): `ssh <service>.<environment>[.<project>]@<host> -p 2222`
// opens a shell in a service's running container, runs commands, serves
// SFTP (scp, sftp, rsync over sftp) against its filesystem or a volume, and
// forwards local ports (-L) into the environment's network, dialled from
// inside the workload. `ssh <sandbox-id>@<host> -p 2222` does the same in a
// sandbox (D90). Interactive sessions run the image's own shell (core/terminal
// Manager.Open); `ssh host cmd` runs /bin/sh -c cmd.
//
// Login is with a Kild token as the password, or a public key registered in
// Kild (`ssh.authorized_keys`, `kild ssh-key add`). Access is checked on
// every channel with the key or token the server verified; agent, X11 and
// remote (-R) forwarding are refused. Everything is audited.
//
// It runs inside `kild server` (so it shares sign-in, permissions and the
// component connections) on sshgw.listen, :2222 by default.
package sshgw

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/filebrowser"
	"github.com/oxums/kild/core/netx"
	"github.com/oxums/kild/core/terminal"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

var (
	SetEnabled = config.NewBool("sshgw.enabled", true,
		config.Desc("SSH gateway", "Run the SSH gateway: ssh, scp, sftp and port forwarding into services with Kild tokens or registered keys."), config.NeedsRestart())
	SetListen = config.NewString("sshgw.listen", ":2222",
		config.Desc("SSH gateway address", "Where the gateway listens. 2222 never collides with the host's own SSH; use :22 on a second IP address to make plain `ssh` work (D19)."),
		config.NeedsRestart())
	SetPublicHost = config.NewString("sshgw.public_host", "",
		config.Desc("SSH host for commands", "The host name shown in copied ssh commands. Empty: the dashboard's own host."), config.ClientVisible())
	SetPublicPort = config.NewInt("sshgw.public_port", 0,
		config.Desc("SSH port for commands", "The port shown in copied ssh commands, when a router maps another one to the gateway. 0: the port it listens on."),
		config.Range(0, 65535), config.ClientVisible())
	setHostKeyPath = config.NewString("sshgw.host_key_path", "",
		config.Desc("Host key file", "The gateway's ed25519 host key. Empty: ssh/host_ed25519_key in the data directory, generated on first start."),
		config.NeedsRestart(), config.IsAdvanced())
	setPasswords = config.NewBool("sshgw.auth.tokens", true,
		config.Desc("Tokens as SSH passwords", "Accept a Kild personal or project token as the SSH password. Off: registered public keys only."))
	SetForward = config.NewBool("sshgw.forward.enabled", true,
		config.Desc("SSH port forwarding", "Allow ssh -L into this scope's environments, dialled from inside the chosen service."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setForwardPublic = config.NewBool("sshgw.forward.public", false,
		config.Desc("Forward to the internet", "Allow ssh -L to public addresses, not only the service itself, .internal names and private addresses."),
		config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment), config.IsDangerous())
	setIdle = config.NewDuration("sshgw.idle_timeout", time.Hour,
		config.Desc("SSH idle timeout", "Connections with no traffic for this long are closed. 0: never."))
	setLoginGrace = config.NewDuration("sshgw.login_grace", 30*time.Second,
		config.Desc("SSH login time", "How long a client has to finish the handshake and sign in."), config.IsAdvanced())
	setMaxAuthTries = config.NewInt("sshgw.max_auth_tries", 6,
		config.Desc("SSH sign-in attempts", "Keys and passwords one connection may try."), config.Range(1, 100), config.IsAdvanced())
	setMaxConns = config.NewInt("sshgw.max_connections", 256,
		config.Desc("SSH connections", "Open connections the gateway accepts at once."), config.Range(1, 100000), config.IsAdvanced())
	setMaxForwards = config.NewInt("sshgw.forward.max_open", 512,
		config.Desc("Forwarded connections per client", "Forwarded connections (ssh -L, kild connect) one SSH connection may hold open at once; more are refused with this setting's name. 0: no limit. A browser opens a few dozen."),
		config.Range(0, 100000), config.IsAdvanced())
	setInputCheck = config.NewDuration("sshgw.input_check", 5*time.Second,
		config.Desc("Check at the end of input", "When the input of an SSH command ends, the gateway asks the client whether it is still there, because a lost connection looks the same. A client that does not answer within this time counts as there."),
		config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced())
	setKeepalive = config.NewDuration("sshgw.keepalive", 15*time.Second,
		config.Desc("SSH keepalive", "How often the gateway sends each client a small message. It keeps a quiet connection open on its way through routers, and a shared one (ControlMaster) tells only after the next message that one of its commands was killed. It does not count for the idle timeout. 0: never."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.IsAdvanced())
	setMaxSFTPBuffer = config.NewInt("sshgw.sftp.reorder_bytes", 64<<20,
		config.Desc("SFTP reorder buffer", "Out-of-order write data held per uploaded file while an earlier chunk is in flight."),
		config.UnitOf("bytes"), config.Range(1<<20, 1<<32), config.IsAdvanced())
	setBanner = config.NewString("sshgw.banner", "",
		config.Desc("SSH banner", "Text shown before sign-in. Empty: none."), config.IsAdvanced())
	setUnknownKeyBanner = config.NewBool("sshgw.unknown_key_banner", true,
		config.Desc("Offer to authorize unknown keys", "When a client signs in with a key no account has, the gateway shows its fingerprint and a link to authorize it for your account (<dashboard>/ssh/authorize), then the sign-in fails so you connect again. Once per connection. Off: OpenSSH's plain Permission denied."))
)

// ErrUnknownKey: Backend.LoginKey found no account with this key. The
// gateway then shows a link to authorize it (sshgw.unknown_key_banner).
var ErrUnknownKey = errors.New("unknown key")

// Target is what an SSH user name resolves to.
type Target struct {
	EnvID, ProjectID, ResourceID, Name string
	Replica                            int // -1: the first running one
	Chain                              config.Chain
	// IsVolume: only SFTP works (a volume runs nothing).
	IsVolume bool
	// Sandbox: ResourceID is a sandbox (D90), reached by its id as the user name.
	Sandbox bool
	// Shell replaces the detected shell for interactive sessions (sandbox.shell); "": auto.
	Shell string
}

// Backend connects the gateway to Kild (core/api implements it).
type Backend interface {
	// LoginToken checks a Kild token sent as the password.
	LoginToken(ctx context.Context, token, remoteAddr string) (*auth.Principal, error)
	// LoginKey finds the user who registered key; ErrUnknownKey when nobody did.
	LoginKey(ctx context.Context, key ssh.PublicKey) (*auth.Principal, error)
	// DashboardURL is the address people reach the dashboard at (no trailing
	// slash), for links in banners; "" when none is known.
	DashboardURL(ctx context.Context) string
	// Resolve maps the SSH user name to a target p may open (editor role).
	// It runs again for every channel, so revoked access stops new channels.
	Resolve(ctx context.Context, p *auth.Principal, user string) (*Target, error)
	// Workload finds the replica to run in; Files the file target and
	// whether p may write it.
	Workload(ctx context.Context, t *Target) (*terminal.Workload, error)
	Files(ctx context.Context, p *auth.Principal, t *Target) (*filebrowser.Target, bool, error)
	// Audit records an action.
	Audit(ctx context.Context, p *auth.Principal, t *Target, action string, meta map[string]any)
}

// Aliver is an optional Backend method: false ends the connection within
// one watch tick (10 s), for a credential revoked after sign-in.
type Aliver interface {
	Alive(ctx context.Context, p *auth.Principal) bool
}

// Options wire a Gateway.
type Options struct {
	Config    *config.Resolver
	Logger    *slog.Logger
	DataDir   string
	Backend   Backend
	Terminals *terminal.Manager // shell list and environment
}

// Gateway is the SSH server.
type Gateway struct {
	o   Options
	log *slog.Logger

	mu      sync.Mutex
	signer  ssh.Signer
	keyPath string
	ln      net.Listener
	lnErr   error
	conns   map[*ssh.ServerConn]struct{}
	open    atomic.Int64
	wg      sync.WaitGroup
	closing atomic.Bool
}

// New loads or creates the host key. Start listens.
func New(o Options) (*Gateway, error) {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	g := &Gateway{o: o, log: o.Logger.With("area", "sshgw"), conns: map[*ssh.ServerConn]struct{}{}}
	g.keyPath = setHostKeyPath.Get(o.Config, config.Instance)
	if g.keyPath == "" {
		g.keyPath = filepath.Join(o.DataDir, "ssh", "host_ed25519_key")
	}
	s, err := loadOrCreateKey(g.keyPath)
	if err != nil {
		return nil, err
	}
	g.signer = s
	return g, nil
}

func loadOrCreateKey(p string) (ssh.Signer, error) {
	if b, err := os.ReadFile(p); err == nil {
		s, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return nil, fmt.Errorf("the SSH host key %s is unreadable (%w). Move it away to generate a new one (clients will then see a changed host key)", p, err)
		}
		return s, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the SSH host key %s: %w", p, err)
	}
	return writeNewKey(p)
}

func writeNewKey(p string) (ssh.Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "kild ssh gateway")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", filepath.Dir(p), err)
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, fmt.Errorf("write the SSH host key: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}

// Info describes the gateway for the dashboard.
type Info struct {
	Enabled     bool   `json:"enabled"`
	Listening   bool   `json:"listening"`
	Address     string `json:"address,omitempty" doc:"Where it listens."`
	Port        int    `json:"port" doc:"The port for commands (sshgw.public_port, else the listening port)."`
	Host        string `json:"host,omitempty" doc:"sshgw.public_host; empty means the dashboard's host."`
	Fingerprint string `json:"fingerprint" doc:"SHA256 fingerprint of the host key, as ssh prints it."`
	PublicKey   string `json:"publicKey" doc:"The host key in authorized_keys form, for known_hosts."`
	Error       string `json:"error,omitempty" doc:"Why it is not listening, and how to fix it."`
}

// Info reports the gateway's state.
func (g *Gateway) Info() Info {
	g.mu.Lock()
	defer g.mu.Unlock()
	in := Info{Enabled: SetEnabled.Get(g.o.Config, config.Instance), Host: SetPublicHost.Get(g.o.Config, config.Instance),
		Fingerprint: ssh.FingerprintSHA256(g.signer.PublicKey()), PublicKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(g.signer.PublicKey())))}
	if g.ln != nil {
		in.Listening, in.Address = true, g.ln.Addr().String()
		if _, port, err := net.SplitHostPort(in.Address); err == nil {
			_, _ = fmt.Sscan(port, &in.Port)
		}
	}
	if p := SetPublicPort.Get(g.o.Config, config.Instance); p > 0 {
		in.Port = p
	}
	if g.lnErr != nil {
		in.Error = g.lnErr.Error()
	}
	return in
}

// RotateHostKey replaces the host key. Clients that saved the old one will
// refuse to connect until they remove it (ssh-keygen -R).
func (g *Gateway) RotateHostKey() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	_ = os.Rename(g.keyPath, g.keyPath+".old")
	s, err := writeNewKey(g.keyPath)
	if err != nil {
		_ = os.Rename(g.keyPath+".old", g.keyPath)
		return "", err
	}
	g.signer = s
	return ssh.FingerprintSHA256(s.PublicKey()), nil
}

// Start listens and serves in the background. A busy port is logged and
// reported by Info, never fatal: the rest of Kild keeps working.
func (g *Gateway) Start(ctx context.Context) {
	if !SetEnabled.Get(g.o.Config, config.Instance) {
		g.log.Info("SSH gateway off (sshgw.enabled)")
		return
	}
	addr := SetListen.Get(g.o.Config, config.Instance)
	ln, err := netx.Listen("tcp", addr)
	if err != nil {
		g.mu.Lock()
		g.lnErr = fmt.Errorf("cannot listen on %s (%w). Another program uses the port (check: ss -ltnp 'sport = %s'), or ports under 1024 need root. "+
			"Set sshgw.listen to a free address, e.g. :2223, and restart kild", addr, err, portOf(addr))
		g.mu.Unlock()
		g.log.Warn("SSH gateway not started", "err", g.lnErr)
		return
	}
	g.mu.Lock()
	g.ln = ln
	g.mu.Unlock()
	g.log.Info("SSH gateway listening", "addr", ln.Addr().String(), "fingerprint", ssh.FingerprintSHA256(g.signer.PublicKey()))
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				if g.closing.Load() {
					return
				}
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					continue
				}
				g.log.Warn("accept", "err", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if g.open.Load() >= int64(setMaxConns.Get(g.o.Config, config.Instance)) {
				_ = c.Close()
				continue
			}
			g.open.Add(1)
			g.wg.Add(1)
			go func() {
				defer g.wg.Done()
				defer g.open.Add(-1)
				g.serve(ctx, c)
			}()
		}
	}()
}

// ErrBusy: the gateway is closing or holds sshgw.max_connections already.
var ErrBusy = errors.New("the SSH gateway holds sshgw.max_connections connections already, or is shutting down")

// ServeConn serves one SSH connection that arrived another way: kild
// connect's http mode carries it in a WebSocket on the HTTPS origin (D312).
// It counts toward sshgw.max_connections, works while the TCP listener is
// off, and returns when the connection ends.
func (g *Gateway) ServeConn(ctx context.Context, c net.Conn) error {
	if g.closing.Load() || g.open.Add(1) > int64(setMaxConns.Get(g.o.Config, config.Instance)) {
		g.open.Add(-1)
		_ = c.Close()
		return ErrBusy
	}
	defer g.open.Add(-1)
	g.wg.Add(1)
	defer g.wg.Done()
	g.serve(ctx, c)
	return nil
}

func portOf(addr string) string {
	if _, p, err := net.SplitHostPort(addr); err == nil {
		return ":" + p
	}
	return addr
}

// Close stops listening and closes every connection.
func (g *Gateway) Close() {
	g.closing.Store(true)
	g.mu.Lock()
	if g.ln != nil {
		_ = g.ln.Close()
	}
	for c := range g.conns {
		_ = c.Close()
	}
	g.mu.Unlock()
	g.wg.Wait()
}

// activityConn counts how often bytes moved, for the idle timeout.
type activityConn struct {
	net.Conn
	moves atomic.Int64
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.moves.Add(1)
	}
	return n, err
}

func (c *activityConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.moves.Add(1)
	}
	return n, err
}

func (g *Gateway) serve(ctx context.Context, raw net.Conn) {
	conn := &activityConn{Conn: raw}
	var principal *auth.Principal
	var mu sync.Mutex
	var offered bool // the authorize banner went out (once per connection: agents offer several keys)
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-Kild",
		MaxAuthTries:  setMaxAuthTries.Get(g.o.Config, config.Instance),
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			p, err := g.o.Backend.LoginKey(ctx, key)
			if errors.Is(err, ErrUnknownKey) && setUnknownKeyBanner.Get(g.o.Config, config.Instance) {
				mu.Lock()
				first := !offered
				offered = true
				mu.Unlock()
				if first { // a banner, not a session: auth goes on, so the token-as-password prompt still follows
					return nil, &ssh.BannerError{Err: err, Message: g.unknownKeyBanner(ctx, key)}
				}
			}
			if err != nil {
				return nil, err
			}
			mu.Lock()
			principal = p
			mu.Unlock()
			return &ssh.Permissions{Extensions: map[string]string{"kild-user": p.User.ID, "kild-method": "publickey", "kild-key": ssh.FingerprintSHA256(key)}}, nil
		},
		BannerCallback: func(ssh.ConnMetadata) string { return setBanner.Get(g.o.Config, config.Instance) },
	}
	if setPasswords.Get(g.o.Config, config.Instance) {
		cfg.PasswordCallback = func(meta ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			p, err := g.o.Backend.LoginToken(ctx, string(pw), meta.RemoteAddr().String())
			if err != nil {
				return nil, err
			}
			mu.Lock()
			principal = p
			mu.Unlock()
			return &ssh.Permissions{Extensions: map[string]string{"kild-user": p.User.ID, "kild-method": "token"}}, nil
		}
	}
	g.mu.Lock()
	cfg.AddHostKey(g.signer)
	g.mu.Unlock()
	_ = raw.SetDeadline(time.Now().Add(setLoginGrace.Get(g.o.Config, config.Instance)))
	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		_ = raw.Close()
		return
	}
	_ = raw.SetDeadline(time.Time{})
	mu.Lock()
	p := principal
	mu.Unlock()
	g.mu.Lock()
	g.conns[sc] = struct{}{}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.conns, sc)
		g.mu.Unlock()
		_ = sc.Close()
	}()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go g.watch(cctx, sc, conn, p)
	go keepalive(cctx, sc, conn, setKeepalive.Get(g.o.Config, config.Instance))

	t, rerr := g.o.Backend.Resolve(cctx, p, sc.User())
	started := time.Now()
	if t != nil {
		g.o.Backend.Audit(cctx, p, t, "ssh.connected", map[string]any{"method": sc.Permissions.Extensions["kild-method"],
			"key": sc.Permissions.Extensions["kild-key"], "remote": sc.RemoteAddr().String(), "client": string(sc.ClientVersion())})
		defer func() {
			g.o.Backend.Audit(context.WithoutCancel(cctx), p, t, "ssh.disconnected", map[string]any{"seconds": int(time.Since(started).Seconds())})
		}()
	}
	go func() { // global requests: keepalives yes, -R no
		for r := range reqs {
			if r.WantReply {
				_ = r.Reply(r.Type == "keepalive@openssh.com", nil)
			}
		}
	}()
	var forwards atomic.Int64
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go g.session(cctx, p, sc.User(), rerr, ch, creqs)
		case "direct-tcpip":
			if n := int64(setMaxForwards.Get(g.o.Config, config.Instance)); n > 0 && forwards.Load() >= n {
				_ = nc.Reject(ssh.ResourceShortage, fmt.Sprintf("kild: this connection has %d forwarded connections open, the most sshgw.forward.max_open allows. "+
					"Close some, or an admin raises it: kild config set sshgw.forward.max_open %d", n, n*2))
				continue
			}
			forwards.Add(1)
			go func() {
				defer forwards.Add(-1)
				g.forward(cctx, p, sc.User(), nc)
			}()
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "Kild's SSH gateway opens sessions and -L forwards only")
		}
	}
}

// keepalive sends a client something it ignores. When ssh is killed on a shared connection, OpenSSH's master
// closes its channel only once anything else happens on the connection (clientloop.c: it looks for ended
// channels before it waits, and this one ends in between), so the command would wait for the rest of its input.
func keepalive(ctx context.Context, sc ssh.Conn, c *activityConn, every time.Duration) {
	if every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		n := c.moves.Load()
		if _, _, err := sc.SendRequest("keepalive@openssh.com", false, nil); err != nil {
			return
		}
		c.moves.CompareAndSwap(n+1, n) // this alone is no use of the connection
	}
}

// watch closes idle connections and those whose credential expired.
func (g *Gateway) watch(ctx context.Context, sc *ssh.ServerConn, c *activityConn, p *auth.Principal) {
	every := 10 * time.Second
	if idle := setIdle.Get(g.o.Config, config.Instance); idle > 0 {
		every = min(every, max(idle/2, time.Millisecond))
	}
	t := time.NewTicker(every)
	defer t.Stop()
	used, moves := time.Now(), c.moves.Load()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if exp := p.ExpiresAt(); !exp.IsZero() && now.After(exp) {
				_ = sc.Close()
				return
			}
			if a, ok := g.o.Backend.(Aliver); ok && !a.Alive(ctx, p) { // revoked since sign-in (kild connect, D265)
				_ = sc.Close()
				return
			}
			if n := c.moves.Load(); n != moves {
				used, moves = now, n
			}
			if idle := setIdle.Get(g.o.Config, config.Instance); idle > 0 && now.Sub(used) > idle {
				_ = sc.Close()
				return
			}
		}
	}
}

// say writes a message to the client's terminal (stderr), CRLF-terminated.
func say(ch ssh.Channel, msg string) {
	_, _ = io.WriteString(ch.Stderr(), strings.ReplaceAll(strings.TrimRight(msg, "\n"), "\n", "\r\n")+"\r\n")
}

func exitStatus(ch ssh.Channel, code int32) {
	if code < 0 {
		code = 255
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
	_ = ch.Close()
}

func problemText(err error) string {
	var pr *terminal.Problem
	if errors.As(err, &pr) {
		return "kild: " + pr.Title + ". " + pr.Detail
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return "kild: " + ce.Message()
	}
	return "kild: " + err.Error()
}

type ptyReq struct {
	Term          string
	Cols, Rows    uint32
	Width, Height uint32
	Modes         string
}

func (g *Gateway) session(ctx context.Context, p *auth.Principal, user string, resolveErr error, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer func() { _ = ch.Close() }()
	var pty *ptyReq
	var stream *execStream
	for req := range reqs {
		switch req.Type {
		case "pty-req":
			var r ptyReq
			if ssh.Unmarshal(req.Payload, &r) == nil {
				pty = &r
			}
			_ = req.Reply(true, nil)
		case "env":
			_ = req.Reply(true, nil) // accepted and ignored: the service's own variables apply
		case "window-change":
			var r struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &r) == nil && stream != nil {
				stream.resize(r.Cols, r.Rows)
			}
		case "shell", "exec":
			if stream != nil {
				_ = req.Reply(false, nil)
				continue
			}
			var cmd []string
			if req.Type == "exec" {
				var r struct{ Command string }
				if ssh.Unmarshal(req.Payload, &r) != nil {
					_ = req.Reply(false, nil)
					continue
				}
				cmd = []string{"/bin/sh", "-c", r.Command} // the user's own command in their own container, as if typed in its shell
			}
			_ = req.Reply(true, nil)
			s, err := g.startExec(ctx, p, user, resolveErr, cmd, pty)
			if err != nil {
				say(ch, problemText(err))
				exitStatus(ch, 1)
				return
			}
			stream = s
			go func() {
				code := s.pipe(ch, setInputCheck.Get(g.o.Config, config.Instance))
				exitStatus(ch, code)
			}()
		case "subsystem":
			var r struct{ Name string }
			_ = ssh.Unmarshal(req.Payload, &r)
			if r.Name != "sftp" || stream != nil {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			g.serveSFTP(ctx, p, user, resolveErr, ch)
			return
		case "signal":
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		default: // auth-agent-req@openssh.com, x11-req and the rest
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
	if stream != nil {
		stream.left()
	}
}

// execStream is one Exec in a workload, bridged to an SSH channel.
type execStream struct {
	s      *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse]
	msgs   <-chan terminal.Recv
	mu     sync.Mutex
	tty    bool
	whole  atomic.Bool        // the command has all of its input
	cancel context.CancelFunc // leaves the command, which ends it unless it has all of its input (sdk/go/cutoff)
	done   func(code int32)
}

// left is for when the channel is gone, with or without the connection. A command that has all of its
// input runs to its end, as on any SSH server. A terminal is hung up, and every other command is ended.
func (e *execStream) left() {
	if e.tty || !e.whole.Load() {
		e.cancel()
		return
	}
	e.end()
}

// stillThere asks a client whose input has ended whether it is still there. A channel or a connection that breaks
// ends the input too, and Read says io.EOF for both, but then this request fails. A client that sent
// everything waits for the result and answers, as it does when OpenSSH's server asks with this name (libssh
// answers no other). One that says nothing while its channel stands has ended its input as well.
func stillThere(ch ssh.Channel, wait time.Duration) bool {
	answer := make(chan error, 1)
	go func() {
		_, err := ch.SendRequest("keepalive@openssh.com", true, nil)
		answer <- err
	}()
	select {
	case err := <-answer:
		if err == nil { // an ssh that was killed behind a shared connection: its master ends the input, answers, and closes the channel only then
			time.Sleep(min(wait, closeFollows))
		}
		return err == nil // once the channel has closed, left has cancelled the command, and no end of input reaches it
	case <-time.After(wait):
		return true
	}
}

// closeFollows is how long after the end of the input a channel may still close because its client was killed.
const closeFollows = 50 * time.Millisecond

func (e *execStream) resize(cols, rows uint32) {
	if cols == 0 || rows == 0 || cols > 1000 || rows > 1000 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Resize{Resize: &containerv1.Resize{Cols: cols, Rows: rows}}})
}

func (e *execStream) end() {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.s.CloseRequest()
}

func (e *execStream) pipe(ch ssh.Channel, wait time.Duration) int32 {
	defer e.cancel()
	go func() { // client → workload
		buf := make([]byte, 32<<10)
		for {
			n, err := ch.Read(buf)
			if n > 0 {
				e.mu.Lock()
				serr := e.s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: append([]byte(nil), buf[:n]...)}})
				e.mu.Unlock()
				if serr != nil {
					return
				}
			}
			if err != nil {
				if !stillThere(ch, wait) {
					return // half of a dump must not pass for all of it: left ends the command (D422)
				}
				e.mu.Lock()
				defer e.mu.Unlock()
				e.whole.Store(e.s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}) == nil)
				return
			}
		}
	}()
	code := int32(-1)
	for r := range e.msgs {
		if r.Err != nil {
			if !errors.Is(r.Err, io.EOF) && code < 0 {
				say(ch, problemText(r.Err))
			}
			break
		}
		switch m := r.Msg.Msg.(type) {
		case *containerv1.ExecResponse_Stdout:
			_, _ = ch.Write(m.Stdout)
		case *containerv1.ExecResponse_Stderr:
			_, _ = ch.Stderr().Write(m.Stderr)
		case *containerv1.ExecResponse_ExitCode:
			code = m.ExitCode
		}
		if code >= 0 {
			break // the exit code is last; a proxied stream may stay open until our side closes
		}
	}
	if code >= 0 { // after a cancel the end of the request could overtake it, and look like the end of the input
		e.end()
	}
	if e.done != nil {
		e.done(code)
	}
	return code
}

func (g *Gateway) startExec(ctx context.Context, p *auth.Principal, user string, resolveErr error, cmd []string, pty *ptyReq) (*execStream, error) {
	if resolveErr != nil {
		return nil, resolveErr
	}
	t, err := g.o.Backend.Resolve(ctx, p, user) // checked again for every channel
	if err != nil {
		return nil, err
	}
	if t.IsVolume {
		return nil, &terminal.Problem{Code: "invalid", Title: t.Name + " is a volume", Detail: "Volumes run nothing to open a shell in. Use sftp or scp to reach its files."}
	}
	if !terminal.SetEnabled.Get(g.o.Config, t.Chain) {
		return nil, &terminal.Problem{Code: "shell_disabled", Title: "Shell access is off here", Detail: "terminal.enabled is off for this environment. sftp and scp may still work."}
	}
	wl, err := g.o.Backend.Workload(ctx, t)
	if err != nil {
		return nil, err
	}
	_, env, probe := g.o.Terminals.ShellParams(t.Chain)
	tty, cols, rows := pty != nil, uint32(80), uint32(24)
	if pty != nil {
		if pty.Cols > 0 && pty.Rows > 0 {
			cols, rows = pty.Cols, pty.Rows
		}
		if pty.Term != "" {
			env["TERM"] = pty.Term
		}
	}
	var (
		s     *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse]
		msgs  <-chan terminal.Recv
		shell string
	)
	run, cancel := context.WithCancel(ctx)
	if cmd != nil { // ssh host cmd: exactly /bin/sh -c cmd, as OpenSSH runs it
		s, msgs, shell, err = terminal.OpenShell(run, wl, [][]string{cmd}, tty, cols, rows, env, probe)
	} else { // the image's own shell, as the web terminal picks it
		s, msgs, shell, err = g.o.Terminals.Open(run, wl, t.Chain, t.Shell, tty, cols, rows, env)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	what := "shell"
	meta := map[string]any{"replica": wl.Replica.Index, "tty": tty, "shell": shell}
	if t.Sandbox {
		meta["kind"] = "sandbox"
	}
	if cmd != nil {
		what = "exec"
		meta["command"] = cmd[2]
	}
	started := time.Now()
	g.o.Backend.Audit(ctx, p, t, "ssh."+what, meta)
	return &execStream{s: s, msgs: msgs, tty: tty, cancel: cancel, done: func(code int32) {
		meta := map[string]any{"exitCode": code, "seconds": int(time.Since(started).Seconds())}
		if code < 0 && run.Err() != nil {
			meta["reason"] = "the connection was lost"
		}
		g.o.Backend.Audit(context.WithoutCancel(ctx), p, t, "ssh."+what+".ended", meta)
	}}, nil
}

func (g *Gateway) serveSFTP(ctx context.Context, p *auth.Principal, user string, resolveErr error, ch ssh.Channel) {
	fail := func(err error) { say(ch, problemText(err)); exitStatus(ch, 1) }
	if resolveErr != nil {
		fail(resolveErr)
		return
	}
	t, err := g.o.Backend.Resolve(ctx, p, user)
	if err != nil {
		fail(err)
		return
	}
	ft, canWrite, err := g.o.Backend.Files(ctx, p, t)
	if err != nil {
		fail(err)
		return
	}
	fs := &sftpFS{ctx: ctx, t: ft, readOnly: !canWrite, maxWrite: int64(filebrowser.SetMaxUpload.Get(g.o.Config, t.Chain)),
		maxBuf: int64(setMaxSFTPBuffer.Get(g.o.Config, config.Instance)),
		audit:  func(action string, meta map[string]any) { g.o.Backend.Audit(ctx, p, t, action, meta) }}
	g.o.Backend.Audit(ctx, p, t, "ssh.sftp", map[string]any{"readOnly": !canWrite})
	srv := sftp.NewRequestServer(ch, fs.handlers())
	if err := srv.Serve(); err != nil && !errors.Is(err, io.EOF) {
		g.log.Debug("sftp", "err", err)
	}
	_ = srv.Close()
}

// unknownKeyBanner tells someone whose key no account has how to authorize
// it: the fingerprint to compare, the link (the key's wire form, base64url),
// and to connect again; with no known dashboard address, how to add it by hand.
func (g *Gateway) unknownKeyBanner(ctx context.Context, key ssh.PublicKey) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nKild: this SSH key is not on any Kild account.\n  %s %s\n\n", key.Type(), ssh.FingerprintSHA256(key))
	if base := g.o.Backend.DashboardURL(ctx); base != "" {
		fmt.Fprintf(&b, "Authorize it for your account (sign in, check the fingerprint matches, then Authorize):\n  %s/ssh/authorize?pub=%s\n",
			base, base64.RawURLEncoding.EncodeToString(key.Marshal()))
	} else {
		fmt.Fprintf(&b, "Add it to your account in the dashboard (a service's SSH dialog, Your public keys, Add a key) by pasting:\n  %s\n",
			strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))))
	}
	b.WriteString("Then connect again.\n")
	if setPasswords.Get(g.o.Config, config.Instance) {
		b.WriteString("Or sign in now with a Kild token as the password (kild tokens create).\n")
	}
	return b.String() + "\n"
}
