// Package tmpl is the engine behind the template routers n/nginx, n/traefik
// and n/envoy (D97): the same routes and rules as n/caddy, rendered from a
// template folder the admin can edit into the router's own configuration.
//
// Per table it builds a neutral Model (model.go), renders every template into
// a staging folder, asks the router to validate it, moves it into place and
// reloads (or lets the router pick it up). It runs the router as a child
// process when asked to, tails its JSON access log into the fixed schema,
// keeps certificates (certs.go) and answers rule decisions (responder.go).
package tmpl

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"connectrpc.com/connect"

	rules "github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/gate"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
	"github.com/lu2000luk/kild/gen/kild/ingress/v1/ingressv1connect"
	"github.com/lu2000luk/kild/plugins/ingress/internal/base"
	"github.com/lu2000luk/kild/plugins/ingress/internal/split"
	"github.com/lu2000luk/kild/plugins/internal/reclaim"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Flavor is one router.
type Flavor struct {
	ID, DisplayName, Description, Icon string
	Binary                             string              // default command
	Requirement                        require.Requirement // how to install Binary (D114)
	Templates                          embed.FS            // templates/<file>.tmpl
	Funcs                              template.FuncMap
	Router                             string // the decision service's dialect: nginx, traefik or envoy
	Fields, Actions                    []string
	// Run, Validate and Reload are command lines for the router with its
	// files in dir; nil Validate skips the check, nil Reload means the router
	// watches its files.
	Run, Validate, Reload func(c *Config, bin, dir string) []string
	// RestartFiles are files the router reads only at start: a change restarts it.
	RestartFiles []string
	ParseLog     func(line []byte) *ingressv1.AccessLogEntry
	// CheckRules refuses what this router cannot run (beyond Fields and Actions).
	CheckRules func(rs []rules.Rule, all *ingressv1.RouteSnapshot) string
}

// Config is the instance config every template router shares.
type Config struct {
	HTTPPort         int      `json:"httpPort"`
	HTTPSPort        int      `json:"httpsPort"`
	BindHost         string   `json:"bindHost"`
	Manage           bool     `json:"manage"`
	Binary           string   `json:"binary"`
	TemplateDir      string   `json:"templateDir"`
	ConfigDir        string   `json:"configDir"`
	Validate         bool     `json:"validate"`
	ReloadCommand    string   `json:"reloadCommand"`
	AutoTLS          string   `json:"autoTls"`
	ACMEEmail        string   `json:"acmeEmail"`
	ACMECA           string   `json:"acmeCa"`
	InternalSuffixes []string `json:"internalSuffixes"`
	PlainHTTP        []string `json:"plainHttpSuffixes"`
	ResponderPort    int      `json:"responderPort"`
	StatusMillis     int      `json:"statusMillis"`
	Backlog          int      `json:"backlog"`
	RestartSeconds   int      `json:"restartSeconds"`
	LogPollMillis    int      `json:"logPollMillis"`
	CommandSeconds   int      `json:"commandTimeoutSeconds"`
	AccessLogs       bool     `json:"accessLogs"`
}

// Schema is the instance schema, with the flavor's binary as the default.
func (f *Flavor) Schema() []byte {
	return []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": ` + strconv.Quote(f.DisplayName) + `,
  "properties": {
    "httpPort": {"type": "integer", "default": 80, "minimum": 1, "maximum": 65535, "title": "HTTP port", "x-ui": {"group": "Listening", "order": 1}},
    "httpsPort": {"type": "integer", "default": 443, "minimum": 1, "maximum": 65535, "title": "HTTPS port", "x-ui": {"group": "Listening", "order": 2}},
    "bindHost": {"type": "string", "default": "", "title": "Listen address", "description": "Empty: every address of this host.", "x-ui": {"group": "Listening", "order": 3, "advanced": true}},
    "manage": {"type": "boolean", "default": true, "title": "Run the router",
      "description": "On: Kild starts and restarts ` + f.DisplayName + ` itself with the generated files. Off: you run it (point it at the config folder) and Kild only writes the files and runs the reload command.",
      "x-ui": {"group": "Router", "order": 10}},
    "binary": {"type": "string", "default": ` + strconv.Quote(f.Binary) + `, "title": "Command", "description": "The router's executable: a name on PATH or a full path.", "x-ui": {"group": "Router", "order": 11}},
    "templateDir": {"type": "string", "default": "", "title": "Template folder",
      "description": "Empty: the built-in templates. A folder: your own; Kild copies the built-in ones there when it is empty, so you start from them. The template data is documented in docs/06-networking.md.",
      "x-ui": {"group": "Router", "order": 12}},
    "configDir": {"type": "string", "default": "", "title": "Config folder", "description": "Where the rendered files go. Empty: the component's state folder.", "x-ui": {"group": "Router", "order": 13, "advanced": true}},
    "validate": {"type": "boolean", "default": true, "title": "Check before applying", "description": "Ask the router to check the new files first; a failing check keeps the old ones live.", "x-ui": {"group": "Router", "order": 14, "advanced": true}},
    "reloadCommand": {"type": "string", "default": "", "title": "Reload command", "description": "When Kild does not run the router: the command that reloads it, like systemctl reload nginx.", "x-ui": {"group": "Router", "order": 15, "advanced": true}},
    "autoTls": {"type": "string", "enum": ["acme", "self-signed"], "default": "acme", "title": "Automatic certificates",
      "description": "acme: Let's Encrypt (or the CA below) over HTTP-01, so names must point here and port 80 must be reachable. self-signed: for testing.", "x-ui": {"group": "Certificates", "order": 20, "widget": "radio"}},
    "acmeEmail": {"type": "string", "default": "", "title": "ACME e-mail", "description": "Where the CA sends expiry warnings. Optional.", "x-ui": {"group": "Certificates", "order": 21}},
    "acmeCa": {"type": "string", "default": "https://acme-v02.api.letsencrypt.org/directory", "title": "ACME directory", "x-ui": {"group": "Certificates", "order": 22, "advanced": true}},
    "internalSuffixes": {"type": "array", "items": {"type": "string"}, "default": [".localhost", ".internal", ".local", ".test", ".home.arpa"], "title": "Internal suffixes",
      "description": "Names ending in these get a self-signed certificate, never ACME.", "x-ui": {"group": "Certificates", "order": 23, "widget": "tags", "advanced": true}},
    "plainHttpSuffixes": {"type": "array", "items": {"type": "string"}, "default": [".localhost"], "title": "Also over plain HTTP",
      "description": "Names ending in these are served over plain HTTP too, with no redirect to HTTPS, so they open before their certificate is trusted. Browsers treat http://*.localhost as a secure context. Empty: always redirect.", "x-ui": {"group": "Certificates", "order": 24, "widget": "tags", "advanced": true}},
    "responderPort": {"type": "integer", "default": 0, "minimum": 0, "maximum": 65535, "title": "Decision service port",
      "description": "Loopback port of Kild's rule and maintenance decisions. 0: any free port.", "x-ui": {"group": "Advanced", "order": 30, "advanced": true}},
    "statusMillis": {"type": "integer", "default": 1000, "minimum": 100, "maximum": 60000, "title": "Status refresh", "x-ui": {"group": "Advanced", "order": 31, "unit": "ms", "advanced": true}},
    "backlog": {"type": "integer", "default": 1000, "minimum": 0, "maximum": 100000, "title": "Access-log entries kept", "x-ui": {"group": "Advanced", "order": 32, "advanced": true}},
    "restartSeconds": {"type": "integer", "default": 2, "minimum": 1, "maximum": 600, "title": "Restart the router after", "x-ui": {"group": "Advanced", "order": 33, "unit": "s", "advanced": true}},
    "accessLogs": {"type": "boolean", "default": true, "title": "Stream access logs", "description": "Follow the router's JSON access log, so requests show in Kild.", "x-ui": {"group": "Advanced", "order": 29, "advanced": true}},
    "logPollMillis": {"type": "integer", "default": 250, "minimum": 20, "maximum": 10000, "title": "Access-log poll", "x-ui": {"group": "Advanced", "order": 34, "unit": "ms", "advanced": true}},
    "commandTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Command timeout", "x-ui": {"group": "Advanced", "order": 35, "unit": "s", "advanced": true}}
  }
}`)
}

// Router is a template router component.
type Router struct {
	*base.Base
	f     *Flavor
	env   *sdk.Env
	cfg   sdk.Config[Config]
	certs *certs
	dec   *responder
	proc  *proc

	mu        sync.Mutex
	responder net.Listener
	srv       *http.Server
	tailing   bool
	stop      chan struct{}
	once      sync.Once
	release   func() // reclaim registration
}

// New makes the component for a flavor.
func New(f *Flavor, env *sdk.Env) (*Router, error) {
	r := &Router{f: f, env: env, dec: &responder{flavor: f.Router}, proc: &proc{log: env.Logger}, stop: make(chan struct{})}
	r.certs = newCerts(filepath.Join(r.stateDir(), "certs"), env.Logger, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = r.Restore(ctx)
	})
	r.dec.certs = r.certs
	b, err := base.New(env, r, func() base.Options {
		c := r.cfg.Get()
		return base.Options{StatusEvery: time.Duration(max(100, c.StatusMillis)) * time.Millisecond, Backlog: c.Backlog}
	})
	if err != nil {
		return nil, err
	}
	r.Base = b
	if env.InstanceID != "" { // a killed in-process instance's router process and listeners go first
		r.release = reclaim.Take(f.ID+"/"+env.InstanceID, r.close)
	}
	return r, nil
}

// Plugin is the sdk plugin.
func (r *Router) Plugin() *sdk.Plugin {
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: r.f.ID, Kind: "ingress", Role: "router", Version: "0.1.0", DisplayName: r.f.DisplayName, Icon: r.f.Icon,
			Description: r.f.Description, Contracts: map[string][]string{"ingress": {"1.0"}},
			InstanceSchema: r.f.Schema(), ConfigVersion: 1, LiveReload: true,
			Provides:     []string{"tls.auto", "tls.provided", "websockets", "templates"},
			Requirements: []require.Requirement{r.f.Requirement},
		},
		Configure: r.configure,
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(ingressv1connect.NewIngressServiceHandler(r, opts...))
		},
		Close: r.close,
	}
}

func (r *Router) stateDir() string {
	if r.env.StateDir == "" {
		return filepath.Join(os.TempDir(), "kild-"+strings.ReplaceAll(r.f.ID, "/", "-")+"-"+r.env.InstanceID)
	}
	return r.env.StateDir
}

func (r *Router) confDir() string {
	if d := r.cfg.Get().ConfigDir; d != "" {
		return d
	}
	return filepath.Join(r.stateDir(), "conf")
}

func (r *Router) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := r.cfg.Set(raw)
	if err != nil {
		return err
	}
	for _, d := range []string{r.confDir(), filepath.Join(r.stateDir(), "certs"), filepath.Join(r.stateDir(), "logs")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w (check the disk and its permissions)", d, err)
		}
	}
	r.certs.configure(c.AutoTLS, c.ACMECA, c.ACMEEmail, c.InternalSuffixes)
	if err := r.startResponder(c.ResponderPort); err != nil {
		return err
	}
	r.mu.Lock()
	if !r.tailing && c.AccessLogs {
		r.tailing = true
		go tail(r.accessLog(), time.Duration(max(20, c.LogPollMillis))*time.Millisecond, r.stop, r.f.ParseLog, r.Record)
	}
	r.mu.Unlock()
	if !c.Manage {
		r.proc.stop()
	}
	return r.Restore(ctx)
}

func (r *Router) accessLog() string { return filepath.Join(r.stateDir(), "logs", "access.log") }

func (r *Router) startResponder(port int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.responder != nil {
		if port == 0 || r.responder.Addr().(*net.TCPAddr).Port == port {
			return nil
		}
		_ = r.srv.Close()
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("open the decision service on 127.0.0.1:%d: %w. Another program uses the port: set \"Decision service port\" to 0 (any free port) or another port", port, err)
	}
	r.responder, r.srv = ln, &http.Server{Handler: r.dec, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = r.srv.Serve(ln) }()
	return nil
}

func (r *Router) close() {
	if r.release != nil {
		r.release()
	}
	r.once.Do(func() { close(r.stop) })
	r.proc.stop()
	r.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srv != nil {
		_ = r.srv.Close()
	}
}

// ---- Driver ----

func (r *Router) Capabilities() *ingressv1.Capabilities {
	fields, actions := gateCaps(r.f)
	return &ingressv1.Capabilities{
		Role:          ingressv1.Role_ROLE_ROUTER,
		TlsModes:      []ingressv1.TlsMode{ingressv1.TlsMode_TLS_MODE_AUTO, ingressv1.TlsMode_TLS_MODE_PROVIDED, ingressv1.TlsMode_TLS_MODE_OFF},
		WildcardHosts: true, Websockets: true, StickySessions: true, AccessLogs: r.cfg.Get().AccessLogs,
		RuleFields: fields, RuleActions: actions, MaintenanceTeamBypass: true, Gate: true, Access: true, // the edge gate runs in the decision service (gate.go)
		WeightedBackends: true, SplitSticky: true, // release splits (split.go, D196)
	}
}

func (r *Router) Check(s *ingressv1.RouteSnapshot) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	base.CheckCommon(s, d)
	bad := func(path, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: msg})
	}
	for i, rt := range s.GetHttpRoutes() {
		p := fmt.Sprintf("/httpRoutes/%d", i)
		if t := rt.GetTls(); t.GetMode() == ingressv1.TlsMode_TLS_MODE_PROVIDED && (t.CertificatePem == "" || t.PrivateKeyPem == "") {
			bad(p+"/tls", "required", "TLS provided needs certificatePem and privateKeyPem: upload the certificate in Kild (project Settings → Certificates)")
		}
		rs, err := rules.Parse([]byte(rt.RulesJson))
		if err == nil {
			fields, actions := gateCaps(r.f)
			err = rules.Validate(rs, rules.Limits{}, rules.Caps{Fields: fields, Actions: actions}, nil)
		}
		if err != nil {
			bad(p+"/rulesJson", "rules", "router rules: "+err.Error())
		} else if r.f.CheckRules != nil {
			if msg := r.f.CheckRules(rs, s); msg != "" {
				bad(p+"/rulesJson", "rules", msg)
			}
		}
		if _, err := gate.Parse(rt.GateJson); err != nil { // the edge gate (gate.go)
			bad(p+"/gateJson", "gate", err.Error())
		}
		if sec := rt.GetMaintenance().GetBypassSecret(); sec != "" && !rules.ValidBypassSecret(sec) {
			bad(p+"/maintenance/bypassSecret", "format", "the team-bypass secret must be 22-128 characters of A-Z a-z 0-9 - _ (the core makes these; switch maintenance off and on to get a new one)")
		}
		for _, sp := range split.Validate(rt.GetSplit()) { // release splits (D196)
			bad(p+sp.Path, sp.Code, sp.Message)
		}
	}
	return d
}

// templates parses the admin's folder (seeded from the built-ins when
// empty) or the built-ins.
func (r *Router) templates() (*template.Template, []string, error) {
	t := template.New("kild").Option("missingkey=error").Funcs(funcs).Funcs(r.f.Funcs)
	src := fs.FS(r.f.Templates)
	root := "templates"
	if dir := r.cfg.Get().TemplateDir; dir != "" {
		if err := seed(dir, r.f.Templates); err != nil {
			return nil, nil, err
		}
		src, root = os.DirFS(dir), "."
	}
	names, err := fs.Glob(src, root+"/*.tmpl")
	if err != nil || len(names) == 0 {
		return nil, nil, fmt.Errorf("no *.tmpl templates in %s: copy the built-in ones there (empty the folder and Kild does it), or clear \"Template folder\"", r.cfg.Get().TemplateDir)
	}
	for _, n := range names {
		data, err := fs.ReadFile(src, n)
		if err != nil {
			return nil, nil, err
		}
		if _, err := t.New(filepath.Base(n)).Parse(string(data)); err != nil {
			return nil, nil, fmt.Errorf("template %s: %w", filepath.Base(n), err)
		}
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.TrimSuffix(filepath.Base(n), ".tmpl")
	}
	slices.Sort(out)
	return t, out, nil
}

// seed copies the built-in templates into an empty (or missing) folder.
func seed(dir string, builtin embed.FS) error {
	if es, err := os.ReadDir(dir); err == nil && len(es) > 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create the template folder %s: %w", dir, err)
	}
	return fs.WalkDir(builtin, "templates", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := builtin.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, filepath.Base(p)), data, 0o644)
	})
}

// Render renders a table into files (name → content) that live in dir.
func (r *Router) Render(s *ingressv1.RouteSnapshot, dir string) (map[string][]byte, Model, error) {
	c := r.cfg.Get()
	m := Model{HTTPPort: c.HTTPPort, HTTPSPort: c.HTTPSPort, Bind: c.BindHost, AccessLog: r.accessLog(), StateDir: dir, PlainSuffixes: c.PlainHTTP,
		nativeSplit: r.f.Router == "traefik"} // ForwardAuth cannot pick a service (split.go)
	r.mu.Lock()
	if r.responder != nil {
		m.Responder = r.responder.Addr().String()
	}
	r.mu.Unlock()
	m = build(s, m, r.certs.files)
	t, names, err := r.templates()
	if err != nil {
		return nil, m, err
	}
	out := map[string][]byte{}
	for _, n := range names {
		var b bytes.Buffer
		if err := t.ExecuteTemplate(&b, n+".tmpl", m); err != nil {
			return nil, m, fmt.Errorf("render %s: %w", n, err)
		}
		out[n] = b.Bytes()
	}
	return out, m, nil
}

func (r *Router) command(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(1, r.cfg.Get().CommandSeconds))*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%q is not installed (or not on PATH): install %s, or set \"Command\" to its full path", args[0], r.f.DisplayName)
		}
		return fmt.Errorf("`%s` failed: %v: %s", strings.Join(args, " "), err, msg)
	}
	return nil
}

// Apply renders the table, checks it, puts it in place and reloads.
func (r *Router) Apply(ctx context.Context, s *ingressv1.RouteSnapshot) error {
	c := r.cfg.Get()
	dir := r.confDir()
	stage := dir + ".next"
	bin := c.Binary
	// The check runs on a copy rendered for the staging folder (files name
	// each other by path); the live copy is rendered for the real one.
	if c.Validate && r.f.Validate != nil {
		if _, err := exec.LookPath(bin); err == nil || c.Manage {
			files, _, err := r.Render(s, stage)
			if err != nil {
				return err
			}
			if err := writeAll(stage, files); err != nil {
				return err
			}
			if err := r.command(ctx, r.f.Validate(c, bin, stage)); err != nil {
				return fmt.Errorf("%s refused the new configuration, so the old one stays live: %w", r.f.DisplayName, err)
			}
		}
	}
	files, m, err := r.Render(s, dir)
	if err != nil {
		return err
	}
	if err := writeAll(stage, files); err != nil {
		return err
	}
	restart := false
	for n, data := range files { // one rename per file: a watching router never reads half a file
		if slices.Contains(r.f.RestartFiles, n) {
			if old, err := os.ReadFile(filepath.Join(dir, n)); err == nil && !bytes.Equal(old, data) {
				restart = true
			}
		}
		if err := state.Rename(filepath.Join(stage, n), filepath.Join(dir, n)); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(stage)
	r.dec.set(s, m)
	if restart {
		r.proc.stop()
	}
	switch {
	case c.Manage:
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("%q is not installed (or not on PATH). %s; or set \"Command\" to its full path, or turn off \"Run the router\" and run it yourself", bin, r.f.Requirement.Fix())
		}
		running := r.proc.running()
		r.proc.ensure(r.f.Run(c, bin, dir), time.Duration(max(1, c.RestartSeconds))*time.Second)
		if running && r.f.Reload != nil {
			if err := r.command(ctx, r.f.Reload(c, bin, dir)); err != nil {
				return fmt.Errorf("reload %s: %w", r.f.DisplayName, err)
			}
		}
	case c.ReloadCommand != "":
		if err := r.command(ctx, strings.Fields(c.ReloadCommand)); err != nil {
			return fmt.Errorf("reload command: %w", err)
		}
	}
	return nil
}

func writeAll(dir string, files map[string][]byte) error {
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for n, data := range files {
		if err := os.WriteFile(filepath.Join(dir, n), data, 0o600); err != nil {
			return fmt.Errorf("write %s: %w (is the disk full?)", n, err)
		}
	}
	return nil
}

func (r *Router) publicURL(rt *ingressv1.HttpRoute, h string) string {
	c := r.cfg.Get()
	scheme, port, std := "https", c.HTTPSPort, 443
	if !tlsOn(rt) {
		scheme, port, std = "http", c.HTTPPort, 80
	}
	u := scheme + "://" + h
	if port != std {
		u += ":" + strconv.Itoa(port)
	}
	return u + strings.TrimSuffix(rt.PathPrefix, "/")
}

func (r *Router) Status(rt *ingressv1.HttpRoute) *ingressv1.RouteStatus {
	st := &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, CertificateReady: tlsOn(rt),
		UpstreamHealthy: rt.RedirectTo != "" || len(upstreams(rt.Endpoints)) > 0}
	for _, h := range rt.Hosts {
		hs := &ingressv1.HostStatus{Host: h, DnsReady: true}
		if tlsOn(rt) {
			ok, why := r.certs.Ready(strings.ToLower(h))
			hs.CertificateReady, hs.Message = ok, why
		}
		st.CertificateReady = st.CertificateReady && hs.CertificateReady
		if hs.Message != "" && st.Message == "" {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, h+": "+hs.Message
		}
		st.Hosts = append(st.Hosts, hs)
		st.PublicUrls = append(st.PublicUrls, r.publicURL(rt, h))
	}
	if r.cfg.Get().Manage {
		if msg := r.proc.problem(); msg != "" && st.State == ingressv1.RouteState_ROUTE_STATE_READY {
			st.State, st.Message = ingressv1.RouteState_ROUTE_STATE_PENDING, msg
		}
	}
	if !st.UpstreamHealthy && st.Message == "" {
		st.Message = "no running deployment to send traffic to"
	}
	return st
}
