// Package tailscale talks to the host's own tailscaled (D109) through the
// tailscale CLI, the interface Tailscale documents and keeps compatible. The
// LocalAPI behind it (/localapi/v0 on tailscaled's socket) is marked "not
// necessarily stable" in its own source and client package, so Kild uses it
// only through the CLI: `status --json`, `serve`, `funnel`, `debug prefs`.
//
// Every failure people can fix comes back as a *Problem: what happened, why,
// and the exact command or setting that fixes it. n/ts, e/ts, the doctor and
// the setup wizard share them, so each says the same thing.
package tailscale

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os/exec"
	"os/user"
	"runtime"
	"strings"
	"time"
)

// InstallCommand installs Tailscale with Kild's installer, which also makes
// Kild's service user the operator (scripts/install.sh --with tailscale).
const InstallCommand = "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh -s -- --with tailscale"

// AdminDNS is where MagicDNS and HTTPS certificates are turned on.
const AdminDNS = "https://login.tailscale.com/admin/dns"

// Client runs the tailscale CLI. The zero value uses "tailscale" on PATH,
// the CLI's default socket and a 10 s timeout.
type Client struct {
	CLI     string        // the tailscale program: a name on PATH or a path
	Socket  string        // tailscaled's socket; empty: the CLI's default (/var/run/tailscale/tailscaled.sock, the Windows named pipe)
	Timeout time.Duration // per command
}

// Problem is a failure with its fix, in the doctor's three parts.
type Problem struct {
	Code    string // missing, timeout, stopped, socket, denied, login, approval, starting, https, funnel, tagged, conflict, exit-node, failed; of the API: credentials, api, unreachable
	What    string // what happened
	Why     string // why it matters or why it happened
	Fix     string // what to do, as prose
	Command string // the exact command, nothing else; may be empty
	Err     error
}

func (p *Problem) Error() string {
	s := p.What
	if p.Why != "" {
		s += ": " + p.Why
	}
	if p.Fix != "" {
		s += ". " + p.Fix
	}
	if p.Command != "" {
		s += ": " + p.Command
	}
	return s
}

func (p *Problem) Unwrap() error { return p.Err }

// Code is err's problem code, or "" when err is not a *Problem.
func Code(err error) string {
	var p *Problem
	if errors.As(err, &p) {
		return p.Code
	}
	return ""
}

// User is the user Kild runs as, for operator hints ("kild" when unknown).
func User() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		if _, name, ok := strings.Cut(u.Username, `\`); ok { // DOMAIN\user on Windows
			return name
		}
		return u.Username
	}
	return "kild"
}

func (c Client) cli() string { return cmp.Or(c.CLI, "tailscale") }

// Run runs the CLI with args and returns its standard output. A failure is
// a *Problem when it is one people can fix.
func (c Client) Run(ctx context.Context, args ...string) ([]byte, error) {
	if c.Socket != "" {
		args = append([]string{"--socket=" + c.Socket}, args...)
	}
	timeout := cmp.Or(c.Timeout, 10*time.Second)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.cli(), args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	err := cmd.Run()
	if err == nil {
		return out.Bytes(), nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(out.String())
	}
	return out.Bytes(), c.explain(args, msg, err, ctx.Err() != nil, timeout)
}

func (c Client) explain(args []string, msg string, err error, timedOut bool, timeout time.Duration) error {
	cmdline := "tailscale " + strings.Join(args, " ")
	low := strings.ToLower(msg)
	u := User()
	switch {
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist):
		return Missing(c.cli(), err)
	case timedOut:
		return &Problem{Code: "timeout", Err: err, What: cmdline + " did not answer within " + timeout.String(),
			Why: "tailscaled is hung or still starting", Fix: "Restart it, or raise the command timeout in the settings", Command: "sudo systemctl restart tailscaled"}
	case strings.Contains(low, "doesn't appear to be running") || strings.Contains(low, "failed to connect to local tailscale") ||
		strings.Contains(low, "connection refused") || strings.Contains(low, "no such file or directory") || strings.Contains(low, "cannot find the file"):
		p := &Problem{Code: "stopped", Err: err, What: "tailscaled is not running",
			Why: "the tailscale program is installed, but its service does not answer on " + cmp.Or(c.Socket, "its socket") + " (" + firstLine(msg) + ")",
			Fix: "Start it and keep it on at boot"}
		if runtime.GOOS == "linux" {
			p.Command = "sudo systemctl enable --now tailscaled"
		} else {
			p.Fix = "Start the Tailscale app"
		}
		return p
	case strings.Contains(low, "connect: permission denied"):
		return &Problem{Code: "socket", Err: err, What: u + " may not open tailscaled's socket",
			Why: "the socket " + cmp.Or(c.Socket, "/var/run/tailscale/tailscaled.sock") + " refuses " + u + "; tailscaled makes it open to every local user unless someone changed that",
			Fix: "Restore the default by restarting tailscaled, or set the socket path in the settings to one " + u + " may open", Command: "sudo systemctl restart tailscaled"}
	case strings.Contains(low, "profiles access denied"):
		return &Problem{Code: "denied", Err: err, What: "Kild may not change Tailscale's settings",
			Why: "this host's Tailscale is not logged in, so the operator cannot be stored yet", Fix: "Log in and make " + u + " the operator in one step",
			Command: "sudo tailscale up --operator=" + u}
	case strings.Contains(low, "access denied") || strings.Contains(low, "permission denied") || strings.Contains(low, "--operator"):
		return &Problem{Code: "denied", Err: err, What: "Kild may not change Tailscale's settings",
			Why: "tailscaled lets only root and its operator change settings, and Kild runs as " + u + " (" + firstLine(msg) + ")",
			Fix: "Make " + u + " Tailscale's operator (once; it survives restarts)", Command: "sudo tailscale set --operator=" + u}
	case strings.Contains(low, "must be tagged"):
		return &Problem{Code: "tagged", Err: err, What: "this machine cannot host Tailscale Services",
			Why: "names other than the machine's own are published as Tailscale Services, which only tagged machines may host",
			Fix: "Tag the machine (if it asks you to repeat your other settings, add the flags it prints)", Command: "sudo tailscale up --advertise-tags=tag:kild"}
	}
	return &Problem{Code: "failed", Err: err, What: cmdline + " failed", Why: cmp.Or(firstLine(msg), err.Error()),
		Fix: "Run it by hand to see the whole message", Command: cmdline}
}

// Missing is the problem of a tailscale program that isn't there.
func Missing(cli string, err error) *Problem {
	return &Problem{Code: "missing", Err: err, What: "Tailscale is not installed",
		Why: fmt.Sprintf("Kild uses this host's own Tailscale and found no %q program", cli),
		Fix: "Install it with Kild's installer, which also lets Kild's user manage it (or set the CLI path in the settings if it lives elsewhere)", Command: InstallCommand}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// ---- status ----

// Status is the part of `tailscale status --json` (ipnstate.Status) Kild reads.
type Status struct {
	Version        string
	TUN            bool   // false: userspace mode, in which other programs reach the tailnet only through its proxy
	BackendState   string // NoState, NeedsLogin, NeedsMachineAuth, Stopped, Starting, Running
	AuthURL        string
	Self           *Peer
	Peer           map[string]*Peer
	MagicDNSSuffix string
	CurrentTailnet *Tailnet
	ExitNodeStatus *ExitNode
	CertDomains    []string
}

type Tailnet struct {
	Name            string
	MagicDNSSuffix  string
	MagicDNSEnabled bool
}

type ExitNode struct {
	ID           string
	Online       bool
	TailscaleIPs []string // with prefix lengths: 100.64.0.9/32
}

type Peer struct {
	ID             string
	HostName       string
	DNSName        string // with a trailing dot
	OS             string // linux, windows, macOS, iOS, tvOS, android
	TailscaleIPs   []string
	Tags           []string
	Online         bool
	ExitNode       bool       // this peer is the exit node in use
	ExitNodeOption bool       // this peer offers itself as one
	ShareeNode     bool       // of somebody this machine is shared with
	Expired        bool       // its key ran out
	KeyExpiry      *time.Time // when that is or was; nil: never
	Capabilities   []string
	CapMap         map[string]json.RawMessage
}

// Ends is when the machine's sign-in runs out or ran out (180 days by default, never for
// tagged machines: tailscale.com/docs/features/access-control/key-expiry), the zero time
// for never.
func (p *Peer) Ends() time.Time {
	if p == nil || p.KeyExpiry == nil {
		return time.Time{}
	}
	return *p.KeyExpiry
}

// Over reports whether this machine's sign-in ran out, for which tailscaled says NeedsLogin.
func (s *Status) Over() bool {
	return s.BackendState == "NeedsLogin" && s.Self != nil && (s.Self.Expired || !s.Self.Ends().IsZero() && time.Now().After(s.Self.Ends()))
}

// Status reads `tailscale status --json`.
func (c Client) Status(ctx context.Context) (*Status, error) {
	out, err := c.Run(ctx, "status", "--json")
	if err != nil {
		return nil, err
	}
	var s Status
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, &Problem{Code: "failed", Err: err, What: "tailscale status --json printed something Kild cannot read",
			Why: err.Error() + "; this tailscale may be too old (Kild needs 1.86 or later for Services, 1.52 or later for serve)", Fix: "Update Tailscale",
			Command: "sudo tailscale update"}
	}
	return &s, nil
}

// FQDN is this machine's MagicDNS name, without the trailing dot.
func (s *Status) FQDN() string {
	if s == nil || s.Self == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(s.Self.DNSName, "."))
}

// Suffix is the tailnet's MagicDNS name, like tail1234.ts.net.
func (s *Status) Suffix() string {
	if s == nil {
		return ""
	}
	if s.CurrentTailnet != nil && s.CurrentTailnet.MagicDNSSuffix != "" {
		return strings.ToLower(s.CurrentTailnet.MagicDNSSuffix)
	}
	if s.MagicDNSSuffix != "" {
		return strings.ToLower(strings.Trim(s.MagicDNSSuffix, "."))
	}
	_, after, _ := strings.Cut(s.FQDN(), ".")
	return after
}

// Has reports whether this machine holds a node capability ("https", "funnel").
func (s *Status) Has(capability string) bool {
	if s == nil || s.Self == nil {
		return false
	}
	if _, ok := s.Self.CapMap[capability]; ok {
		return true
	}
	for _, c := range s.Self.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// Up is nil when tailscaled is logged in and connected, else the problem.
func (s *Status) Up() error {
	u := User()
	switch s.BackendState {
	case "Running":
		return nil
	case "NeedsLogin", "NoState", "":
		if s.Over() {
			return &Problem{Code: "login", What: "this host's sign-in to Tailscale ran out",
				Why: "Tailscale ends one after 180 days, unless key expiry is off for the machine", Fix: "Sign in again, with " + u + " as the operator",
				Command: "sudo tailscale up --force-reauth --operator=" + u}
		}
		p := &Problem{Code: "login", What: "this host's Tailscale is not logged in",
			Why: "tailscaled runs but has not joined a tailnet", Fix: "Log in, and make " + u + " the operator in the same step", Command: "sudo tailscale up --operator=" + u}
		if s.AuthURL != "" {
			p.Fix = "Open " + s.AuthURL + " to log in, or start over and make " + u + " the operator in the same step"
		}
		return p
	case "NeedsMachineAuth":
		return &Problem{Code: "approval", What: "this machine waits for approval in the tailnet",
			Why: "the tailnet requires an admin to approve new machines",
			Fix: "Approve it in the Tailscale admin console › Machines (https://login.tailscale.com/admin/machines)"}
	case "Stopped":
		return &Problem{Code: "stopped", What: "Tailscale is turned off on this host",
			Why: "someone ran tailscale down, so this machine is not on the tailnet", Fix: "Turn it back on", Command: "sudo tailscale up"}
	case "Starting":
		return &Problem{Code: "starting", What: "Tailscale is still connecting",
			Why: "tailscaled has not reached the tailnet yet", Fix: "Wait a few seconds; if it stays, read its log", Command: "sudo journalctl -u tailscaled -n 50 --no-pager"}
	}
	return &Problem{Code: "failed", What: "Tailscale is in an unknown state " + s.BackendState, Why: "Kild knows NeedsLogin, Stopped, Starting and Running",
		Fix: "Read its status", Command: "tailscale status"}
}

// HTTPS is nil when the tailnet issues HTTPS certificates to this machine,
// which `tailscale serve --https` needs.
func (s *Status) HTTPS() error {
	if s.Has("https") || len(s.CertDomains) > 0 {
		return nil
	}
	return &Problem{Code: "https", What: "HTTPS certificates are off in this tailnet",
		Why: "Tailscale Serve publishes over HTTPS with the tailnet's own certificate, which needs MagicDNS and HTTPS Certificates",
		Fix: "Turn both on in the Tailscale admin console › DNS (" + AdminDNS + ")"}
}

// Funnel is nil when the tailnet lets this machine use Funnel.
func (s *Status) Funnel() error {
	if s.Has("funnel") {
		return nil
	}
	return &Problem{Code: "funnel", What: "Funnel is not allowed for this machine",
		Why: "public access through Funnel needs the \"funnel\" node attribute in the tailnet's access controls",
		Fix: "In the Tailscale admin console › Access controls, add a nodeAttrs entry giving \"funnel\" to this machine or its tag (https://tailscale.com/kb/1223/funnel), or turn Funnel off"}
}

// Prefs is the part of `tailscale debug prefs` (ipn.Prefs) Kild reads.
type Prefs struct {
	OperatorUser string // may change tailscaled's settings without root
	ShieldsUp    bool   // tailscaled lets no connection in
	ControlURL   string // who runs the tailnet
}

// Official: Tailscale itself runs the tailnet, so its admin console has it. With
// Headscale and other control servers the console's pages lead nowhere.
func (p *Prefs) Official() bool {
	u, err := url.Parse(p.ControlURL)
	return p.ControlURL == "" || err == nil && strings.HasSuffix(u.Hostname(), ".tailscale.com")
}

// Prefs reads tailscaled's settings.
func (c Client) Prefs(ctx context.Context) (*Prefs, error) {
	out, err := c.Run(ctx, "debug", "prefs")
	if err != nil {
		return nil, err
	}
	p := &Prefs{}
	return p, json.Unmarshal(out, p)
}

// Operator reads the user allowed to change tailscaled's settings without root.
func (c Client) Operator(ctx context.Context) (string, error) {
	p, err := c.Prefs(ctx)
	if err != nil {
		return "", err
	}
	return p.OperatorUser, nil
}

// ---- serve ----

// ServeConfig is the part of `tailscale serve status --json` (ipn.ServeConfig) Kild reads.
type ServeConfig struct {
	TCP         map[string]*TCPHandler     `json:",omitempty"` // port →
	Web         map[string]*WebServer      `json:",omitempty"` // "host:port" →
	AllowFunnel map[string]bool            `json:",omitempty"` // "host:port" →
	Services    map[string]*ServiceConfig  `json:",omitempty"` // "svc:name" →
	Foreground  map[string]json.RawMessage `json:",omitempty"`
}

type TCPHandler struct {
	HTTPS      bool   `json:",omitempty"`
	HTTP       bool   `json:",omitempty"`
	TCPForward string `json:",omitempty"`
}

type WebServer struct {
	Handlers map[string]*Handler `json:",omitempty"` // mount path →
}

type Handler struct {
	Path  string `json:",omitempty"`
	Proxy string `json:",omitempty"`
	Text  string `json:",omitempty"`
}

type ServiceConfig struct {
	TCP map[string]*TCPHandler `json:",omitempty"`
	Web map[string]*WebServer  `json:",omitempty"`
}

// Serve reads the serve configuration.
func (c Client) Serve(ctx context.Context) (*ServeConfig, error) {
	out, err := c.Run(ctx, "serve", "status", "--json")
	if err != nil {
		return nil, err
	}
	sc := &ServeConfig{}
	if t := bytes.TrimSpace(out); len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if err := json.Unmarshal(t, sc); err != nil {
			return nil, &Problem{Code: "failed", Err: err, What: "tailscale serve status --json printed something Kild cannot read",
				Why: err.Error(), Fix: "Update Tailscale", Command: "sudo tailscale update"}
		}
	}
	return sc, nil
}

// Root is what the "/" handler of web[host:port] serves ("" when nothing),
// as "proxy <url>", "text …" or "path …".
func Root(web map[string]*WebServer, hostPort string) string {
	ws := web[hostPort]
	if ws == nil || ws.Handlers["/"] == nil {
		return ""
	}
	h := ws.Handlers["/"]
	switch {
	case h.Proxy != "":
		return "proxy " + strings.TrimSuffix(h.Proxy, "/")
	case h.Path != "":
		return "path " + h.Path
	}
	return "text " + h.Text
}

// ---- config migration ----

// DropKeys removes keys from a JSON object config: the tsnet-era settings
// (auth key, control URL, tags…) n/ts and e/ts no longer use (D109).
func DropKeys(raw json.RawMessage, keys ...string) (json.RawMessage, []string, error) {
	var m map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`), nil, nil
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, err
	}
	var dropped []string
	for _, k := range keys {
		if _, ok := m[k]; ok {
			delete(m, k)
			dropped = append(dropped, k)
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	var notes []string
	if len(dropped) > 0 {
		notes = append(notes, "uses this host's own Tailscale now (D109): removed "+strings.Join(dropped, ", ")+
			"; install and log in to Tailscale on the host if it isn't ("+InstallCommand+")")
	}
	return out, notes, nil
}
