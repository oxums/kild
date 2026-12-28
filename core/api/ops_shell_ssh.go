package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/crypto/ssh"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/sshgw"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/terminal"
)

var (
	setSSHKeys = config.NewString("sshgw.authorized_keys", "",
		config.Desc("SSH public keys", "Your public keys for the SSH gateway, one per line (authorized_keys format). Manage them with `kild ssh-key` or the Shell tab's SSH panel."),
		config.In(config.ScopeUser), config.IsAdvanced())
	setSSHKeyCache = config.NewDuration("sshgw.key_cache", 30*time.Second,
		config.Desc("SSH key lookup cache", "How long the gateway remembers which key belongs to whom. A removed key may work this long after removal."), config.IsAdvanced())
)

// StartSSH starts the SSH gateway (cmd/kild calls it after Start).
func (s *Server) StartSSH(ctx context.Context) {
	be := &sshBackend{s: s}
	gw, err := sshgw.New(sshgw.Options{Config: s.cfg, Logger: s.log, DataDir: s.dataDir, Backend: be, Terminals: s.access.terms})
	if err != nil {
		s.log.Error("SSH gateway", "err", err)
		return
	}
	gw.Start(ctx)
	s.access.mu.Lock()
	s.access.gw, s.access.ssh = gw, be
	s.access.mu.Unlock()
}

func (s *Server) sshGateway() *sshgw.Gateway {
	s.access.mu.Lock()
	defer s.access.mu.Unlock()
	return s.access.gw
}

// sshBackend is the gateway's view of Kild.
type sshBackend struct {
	s *Server

	mu     sync.Mutex
	keys   map[string]string // fingerprint → user id
	keysAt time.Time
}

func (b *sshBackend) LoginToken(ctx context.Context, token, remote string) (*auth.Principal, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, "kild_") {
		return nil, errors.New("not a Kild token")
	}
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/v1/ssh", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	r.RemoteAddr = remote
	p, err := b.s.Auth.Authenticate(r)
	if err != nil {
		return nil, err
	}
	if p.Session != nil { // the connection would go on after the session: Alive asks about tokens
		return nil, errors.New("the key of a browser session is no SSH password: use a personal or project token")
	}
	return p, nil
}

// Alive ends gateway connections whose token was revoked or expired after
// sign-in (kild connect revokes a device's token, D265): one indexed read.
func (b *sshBackend) Alive(ctx context.Context, p *auth.Principal) bool {
	if p.Token == nil {
		return true
	}
	_, err := b.s.st.GetTokenByHash(ctx, p.Token.Hash)
	return !errors.Is(err, store.ErrNotFound)
}

func (b *sshBackend) LoginKey(ctx context.Context, key ssh.PublicKey) (*auth.Principal, error) {
	fp := ssh.FingerprintSHA256(key)
	uid, err := b.keyOwner(ctx, fp)
	if err != nil {
		return nil, err
	}
	u, err := b.s.st.GetUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	if u.DisabledAt != nil {
		return nil, auth.ErrDisabled
	}
	return &auth.Principal{User: u}, nil
}

func (b *sshBackend) keyOwner(ctx context.Context, fp string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.keys == nil || time.Since(b.keysAt) > setSSHKeyCache.Get(b.s.cfg, config.Instance) {
		keys := map[string]string{}
		page := store.Page{Limit: 500}
		for {
			list, err := b.s.st.ListUsers(ctx, page)
			if err != nil {
				return "", err
			}
			for _, u := range list.Items {
				for _, k := range parseSSHKeys(setSSHKeys.Get(b.s.cfg, config.Chain{{Scope: config.ScopeUser, ID: u.ID}})) {
					keys[k.Fingerprint] = u.ID
				}
			}
			if list.Next == "" {
				break
			}
			page.After = list.Next
		}
		b.keys, b.keysAt = keys, time.Now()
	}
	if uid, ok := b.keys[fp]; ok {
		return uid, nil
	}
	return "", sshgw.ErrUnknownKey
}

// DashboardURL: the address Kild is known at (build.public_url, a tunnel
// name, server.public_url); "" when none is set, as there is no request here.
func (b *sshBackend) DashboardURL(ctx context.Context) string {
	base := b.s.knownBase(ctx, "", false)
	if u, err := url.Parse(base); err != nil || u.Host == "" {
		return ""
	}
	return base
}

func (b *sshBackend) forget() {
	b.mu.Lock()
	b.keys = nil
	b.mu.Unlock()
}

// Resolve maps "<service>.<environment>[.<project>][+replica]" (names,
// hostnames or ids, any case), a resource id or a sandbox id to a target.
func (b *sshBackend) Resolve(ctx context.Context, p *auth.Principal, user string) (*sshgw.Target, error) {
	s := b.s
	if isDevboxID(user) { // the same address before and after a rebuild, for ~/.ssh/config
		id, err := s.devboxSandbox(ctx, p, user)
		if err != nil {
			return nil, s.sshErr(err)
		}
		user = id
	}
	if isSandboxID(user) { // ssh sandbox_…@host: the id is the user, as E2B and Daytona name one machine
		sb, e, pr, err := s.sandboxAccess(ctx, p, authz.Edit, user)
		if err != nil {
			return nil, s.sshErr(err)
		}
		chain := accessChain(e, pr)
		return &sshgw.Target{EnvID: e.ID, ProjectID: pr.ID, ResourceID: sb.ID, Name: sb.Name, Replica: -1, Chain: chain,
			Sandbox: true, Shell: sandbox.SetShell.Get(s.cfg, chain)}, nil
	}
	name, replica := user, -1
	if i := strings.LastIndex(name, "+"); i > 0 {
		n, err := strconv.Atoi(name[i+1:])
		if err != nil || n < 0 {
			return nil, &terminal.Problem{Code: "invalid", Title: "Bad replica", Detail: "After + comes a replica number, e.g. web.production+1."}
		}
		replica, name = n, name[:i]
	}
	type match struct {
		env *domain.Environment
		pr  *domain.Project
		id  string
		res *domain.Resource
	}
	var found []match
	parts := strings.Split(name, ".")
	if len(parts) == 1 && strings.HasPrefix(parts[0], "res_") {
		e, pr, _, r, err := s.resource(ctx, p, authz.Edit, parts[0])
		if err != nil {
			return nil, s.sshErr(err)
		}
		found = append(found, match{e, pr, parts[0], r})
	} else {
		if len(parts) < 2 {
			return nil, &terminal.Problem{Code: "invalid", Title: "Which service?", Detail: fmt.Sprintf(
				"Log in as <service>.<environment>, e.g. ssh %s.production@host -p 2222 (add .<project> when two projects share the names, +N for a replica), or as a sandbox's id (sandbox_…).", name)}
		}
		svc, envName, proj := strings.ToLower(parts[0]), strings.ToLower(parts[1]), strings.ToLower(strings.Join(parts[2:], "."))
		projects, err := s.st.ListProjects(ctx, store.ProjectFilter{UserID: p.User.ID}, store.Page{Limit: 1000})
		if err != nil {
			return nil, err
		}
		byID := map[string]*domain.Project{}
		var ids []string
		for _, pr := range projects.Items {
			if proj == "" || strings.EqualFold(pr.ID, proj) || domain.Slugify(pr.Name) == proj || strings.EqualFold(pr.Name, proj) {
				byID[pr.ID] = pr
				ids = append(ids, pr.ID)
			}
		}
		envs, err := s.st.ListEnvironments(ctx, ids...)
		if err != nil {
			return nil, err
		}
		for _, e := range envs {
			if !strings.EqualFold(e.ID, envName) && domain.Slugify(e.Name) != envName && !strings.EqualFold(e.Name, envName) {
				continue
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				continue
			}
			for id, r := range head.Document.Resources {
				if strings.EqualFold(id, svc) || strings.EqualFold(r.Hostname, svc) || domain.Slugify(r.Name) == svc || strings.EqualFold(r.Name, svc) {
					found = append(found, match{e, byID[e.ProjectID], id, r})
				}
			}
		}
		if len(found) == 0 {
			return nil, &terminal.Problem{Code: "not_found", Title: "No such service", Detail: fmt.Sprintf(
				"No service %q in an environment %q that you can open. Copy the exact command from the service's Shell tab (SSH), or run `kild ssh <service>`.", svc, envName)}
		}
		if len(found) > 1 {
			var opts []string
			for _, m := range found {
				opts = append(opts, fmt.Sprintf("%s.%s.%s", svc, envName, domain.Slugify(m.pr.Name)))
			}
			sort.Strings(opts)
			return nil, &terminal.Problem{Code: "ambiguous", Title: "Several services match", Detail: "Add the project to pick one: " + strings.Join(opts, ", ")}
		}
		if _, _, err := s.Authz.Env(ctx, p, authz.Edit, found[0].env.ID); err != nil {
			return nil, s.sshErr(err)
		}
	}
	m := found[0]
	return &sshgw.Target{EnvID: m.env.ID, ProjectID: m.pr.ID, ResourceID: m.id, Name: m.res.Name, Replica: replica, Chain: accessChain(m.env, m.pr),
		IsVolume: m.res.Kind == domain.KindVolume}, nil
}

func (s *Server) sshErr(err error) error {
	var pr *Problem
	if errors.As(s.fail(err), &pr) {
		detail := pr.Detail
		if pr.Status == http.StatusForbidden {
			detail += " SSH needs the editor role (or higher) on the environment."
		}
		return &terminal.Problem{Status: pr.Status, Code: pr.Code, Title: pr.Title, Detail: detail}
	}
	return err
}

func (b *sshBackend) Workload(ctx context.Context, t *sshgw.Target) (*terminal.Workload, error) {
	if t.Sandbox {
		wl, _, err := b.s.sbx().Workload(ctx, t.ResourceID)
		if err != nil {
			return nil, b.s.sshErr(err)
		}
		// An SSH session is attached until its connection ends: nothing runs down meanwhile (D151).
		context.AfterFunc(ctx, b.s.sbx().Attach(t.ResourceID))
		return wl, nil
	}
	head, err := b.s.st.GetRevision(ctx, t.EnvID, 0)
	if err != nil {
		return nil, err
	}
	return b.s.access.workloads.Find(ctx, t.EnvID, head.Document.Resources[t.ResourceID], t.ResourceID, t.Replica)
}

func (b *sshBackend) Files(ctx context.Context, p *auth.Principal, t *sshgw.Target) (*filebrowser.Target, bool, error) {
	if t.Sandbox {
		f, err := b.s.sandboxFS(ctx, p, t.ResourceID, false)
		if err != nil {
			return nil, false, b.s.sshErr(err)
		}
		return f.t, f.write, nil
	}
	f, err := b.s.fsFind(ctx, p, t.ResourceID, t.Replica, false)
	if err != nil {
		return nil, false, b.s.sshErr(err)
	}
	return f.t, f.write, nil
}

func (b *sshBackend) Audit(ctx context.Context, p *auth.Principal, t *sshgw.Target, action string, meta map[string]any) {
	if meta == nil {
		meta = map[string]any{}
	}
	meta["environmentId"] = t.EnvID
	ctx = store.WithActor(ctx, p.User.ID)
	tokenID := ""
	if p.Token != nil {
		tokenID = p.Token.ID
	}
	ctx = audit.WithClient(ctx, sshRemoteOf(meta), "ssh", p.User.Name, tokenID)
	if p.ThroughMain() {
		ctx = audit.ThroughMain(ctx)
	}
	b.s.auditAccess(ctx, action, t.ResourceID, t.Name, t.ProjectID, meta)
}

func sshRemoteOf(meta map[string]any) string {
	if r, ok := meta["remote"].(string); ok {
		if h, _, err := net.SplitHostPort(r); err == nil {
			return h
		}
	}
	return ""
}

// SSHKey is one registered public key.
type SSHKey struct {
	Type        string `json:"type" doc:"ssh-ed25519, ssh-rsa, ecdsa-…"`
	Fingerprint string `json:"fingerprint" doc:"SHA256:…, as ssh-keygen -lf prints it."`
	Comment     string `json:"comment,omitempty"`
	Line        string `json:"line" doc:"The key as stored."`
}

func parseSSHKeys(text string) []SSHKey {
	var out []SSHKey
	rest := []byte(text)
	for len(rest) > 0 {
		key, comment, _, r, err := ssh.ParseAuthorizedKey(rest)
		if err != nil {
			break
		}
		rest = r
		out = append(out, SSHKey{Type: key.Type(), Fingerprint: ssh.FingerprintSHA256(key), Comment: comment,
			Line: strings.TrimSpace(strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " " + comment)})
	}
	return out
}

// SSHInfo is how to reach the gateway.
type SSHInfo struct {
	sshgw.Info
	Command    string   `json:"command,omitempty" doc:"For resourceId: the ssh command to copy."`
	User       string   `json:"user,omitempty" doc:"For resourceId: the SSH user name (service.environment.project, or the sandbox id)."`
	KnownHosts string   `json:"knownHosts" doc:"A known_hosts line for the gateway."`
	Keys       []SSHKey `json:"keys" doc:"Your registered public keys."`
}

func (s *Server) registerSSH() {
	tags := []string{"Shell"}
	huma.Register(s.api, huma.Operation{OperationID: "get-ssh", Method: http.MethodGet, Path: "/v1/ssh", Tags: tags,
		Summary: "How to reach the SSH gateway",
		Description: "The gateway's state, host key fingerprint and your keys; with resourceId, the exact ssh command for that service. " +
			"Log in with a registered key, or with a Kild token as the password."},
		func(ctx context.Context, in *struct {
			ResourceID string `query:"resourceId" doc:"A service, volume, sandbox (sandbox_…) or dev box (devbox_…) to build the command for."`
		}) (*struct{ Body SSHInfo }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			gw := s.sshGateway()
			out := SSHInfo{Keys: parseSSHKeys(setSSHKeys.Get(s.cfg, config.Chain{{Scope: config.ScopeUser, ID: p.User.ID}}))}
			if out.Keys == nil {
				out.Keys = []SSHKey{}
			}
			if gw == nil {
				out.Info = sshgw.Info{Enabled: sshgw.SetEnabled.Get(s.cfg, config.Instance), Error: "The SSH gateway is not running in this process (it starts with `kild server` and `kild dev`)."}
				return &struct{ Body SSHInfo }{out}, nil
			}
			out.Info = gw.Info()
			host := out.Host
			if host == "" {
				host = requestFrom(ctx).Host
				if h, _, err := net.SplitHostPort(host); err == nil {
					host = h
				}
			}
			out.KnownHosts = fmt.Sprintf("[%s]:%d %s", host, out.Port, out.PublicKey)
			if out.Port == 22 {
				out.KnownHosts = host + " " + out.PublicKey
			}
			if isSandboxID(in.ResourceID) || isDevboxID(in.ResourceID) {
				id := in.ResourceID
				if isDevboxID(id) {
					if id, err = s.devboxSandbox(ctx, p, id); err != nil {
						return nil, s.fail(err)
					}
				}
				if _, _, _, err := s.sandboxAccess(ctx, p, authz.Read, id); err != nil {
					return nil, s.fail(err)
				}
				out.User = in.ResourceID
			} else if in.ResourceID != "" {
				e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ResourceID)
				if err != nil {
					return nil, s.fail(err)
				}
				svc := r.Hostname
				if svc == "" {
					svc = domain.Slugify(r.Name)
				}
				out.User = fmt.Sprintf("%s.%s.%s", svc, domain.Slugify(e.Name), domain.Slugify(pr.Name))
			}
			if out.User != "" {
				out.Command = fmt.Sprintf("ssh %s@%s", out.User, host)
				if out.Port != 22 {
					out.Command += fmt.Sprintf(" -p %d", out.Port)
				}
			}
			return &struct{ Body SSHInfo }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-ssh-keys", Method: http.MethodPut, Path: "/v1/me/ssh-keys", Tags: tags,
		Summary: "Replace your SSH public keys", Description: "authorized_keys lines (ssh-ed25519, ecdsa, rsa). Answers the parsed keys; a line that does not parse is a 422."},
		func(ctx context.Context, in *struct {
			Body struct {
				Keys string `json:"keys" maxLength:"65536" doc:"One public key per line, e.g. the content of ~/.ssh/id_ed25519.pub."`
			}
		}) (*struct{ Body []SSHKey }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			var lines []string
			keys := []SSHKey{}
			for i, line := range strings.Split(in.Body.Keys, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				k := parseSSHKeys(line)
				if len(k) != 1 {
					return nil, problem(http.StatusUnprocessableEntity, "invalid", "Not a public key",
						fmt.Sprintf("Line %d is not an SSH public key. Paste the .pub file (e.g. ~/.ssh/id_ed25519.pub), never the private key. Make one with: ssh-keygen -t ed25519", i+1))
				}
				lines = append(lines, k[0].Line)
				keys = append(keys, k[0])
			}
			if err := s.cfg.Set(config.Ref{Scope: config.ScopeUser, ID: p.User.ID}, setSSHKeys.Key, strings.Join(lines, "\n"), p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			s.access.mu.Lock()
			if s.access.ssh != nil {
				s.access.ssh.forget() // the new keys work at once
			}
			s.access.mu.Unlock()
			s.auditAccess(ctx, "ssh.keys.set", "", p.User.Name, "", map[string]any{"fingerprints": sshFingerprints(keys)})
			return &struct{ Body []SSHKey }{keys}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-ssh-host-key", Method: http.MethodPost, Path: "/v1/admin/ssh/rotate-host-key", Tags: tags,
		Summary:     "Replace the SSH gateway's host key (admins)",
		Description: "Everyone who saved the old key gets a host key warning until they remove it (ssh-keygen -R '[host]:port'). Needs confirm=true."},
		func(ctx context.Context, in *struct {
			Confirm bool `query:"confirm"`
		}) (*struct{ Body sshgw.Info }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance}); err != nil {
				return nil, s.fail(err)
			}
			if !in.Confirm {
				return nil, confirmRequired("Replacing the SSH host key (every client sees a changed-key warning)", "?confirm=true")
			}
			gw := s.sshGateway()
			if gw == nil {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "SSH gateway not running", "It starts with kild server; check sshgw.enabled.")
			}
			old := gw.Info().Fingerprint
			fp, err := gw.RotateHostKey()
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditAccess(ctx, "ssh.host_key.rotated", "", "SSH gateway", "", map[string]any{"old": old, "new": fp})
			return &struct{ Body sshgw.Info }{gw.Info()}, nil
		})
}

func sshFingerprints(keys []SSHKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Fingerprint
	}
	return out
}
