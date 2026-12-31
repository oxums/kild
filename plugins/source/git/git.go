// Package git is g/git: any git remote over HTTPS (username and token) or
// SSH (a deploy key), without forge APIs or webhooks. Branch heads are polled
// with `git ls-remote` no more often than pollIntervalSeconds; changed files
// come from a blobless bare mirror (`git fetch --filter=blob:none`, then
// `git diff --name-only`). SSH host keys are pinned: given in sshKnownHosts,
// or learned on first contact (trust on first use, logged with the
// fingerprint) and kept in the component's state directory.
//
// Research: Coolify's and Dokploy's "deploy key" sources (a per-source SSH key
// whose public half is added as a read-only deploy key on the forge), git's
// own hardening knobs (GIT_CONFIG_NOSYSTEM, GIT_ALLOW_PROTOCOL,
// GIT_SSH_COMMAND, core.hooksPath), and partial clone
// (https://git-scm.com/docs/partial-clone).
package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/lu2000luk/kild/plugins/gitauth"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const ID = "g/git"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Repositories        []string `json:"repositories"`
	SSHPrivateKey       string   `json:"sshPrivateKey"`
	SSHKnownHosts       string   `json:"sshKnownHosts"`
	Username            string   `json:"username"`
	Password            string   `json:"password"`
	PollIntervalSeconds int      `json:"pollIntervalSeconds"`
	GitTimeoutSeconds   int      `json:"gitTimeoutSeconds"`
	MaxChangedFiles     int      `json:"maxChangedFiles"`
	CredentialTTL       int      `json:"credentialTTLSeconds"`
	AllowFile           bool     `json:"allowFileRemotes"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Git remote",
  "properties": {
    "repositories": {"type": "array", "items": {"type": "string", "minLength": 3}, "default": [], "uniqueItems": true, "title": "Repositories",
      "description": "Clone URLs: https://git.example.com/team/app.git, ssh://git@git.example.com/team/app.git or git@git.example.com:team/app.git.",
      "x-ui": {"group": "Remote", "order": 1, "widget": "tags"}},
    "sshPrivateKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Deploy key (private)",
      "description": "An OpenSSH private key whose public half is a read-only deploy key on the repository. Settings → GitLab, Gitea & git → Git → Generate makes one.",
      "x-ui": {"group": "SSH", "order": 10, "widget": "textarea"}},
    "sshKnownHosts": {"type": "string", "default": "", "title": "Known hosts",
      "description": "known_hosts lines for the servers (ssh-keyscan HOST). Empty: the host key is learned on first contact and pinned; compare the fingerprint Test connection shows with your forge's.",
      "x-ui": {"group": "SSH", "order": 11, "widget": "textarea", "advanced": true}},
    "username": {"type": "string", "default": "", "title": "HTTPS username",
      "description": "For HTTPS remotes that need a login (a token's user; any non-empty name for most forges).", "x-ui": {"group": "HTTPS", "order": 20}},
    "password": {"type": "string", "writeOnly": true, "x-secret": true, "title": "HTTPS password or token",
      "x-ui": {"group": "HTTPS", "order": 21, "widget": "password"}},
    "pollIntervalSeconds": {"type": "integer", "default": 60, "minimum": 5, "maximum": 86400, "title": "Poll interval",
      "description": "How often each repository's branches are checked with git ls-remote. Plain git has no webhooks, so this is how pushes are noticed.",
      "x-ui": {"group": "Behaviour", "order": 30, "unit": "s"}},
    "gitTimeoutSeconds": {"type": "integer", "default": 120, "minimum": 5, "maximum": 3600, "title": "git timeout",
      "x-ui": {"group": "Behaviour", "order": 31, "unit": "s", "advanced": true}},
    "maxChangedFiles": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 100000, "title": "Changed files cap",
      "x-ui": {"group": "Behaviour", "order": 32, "advanced": true}},
    "credentialTTLSeconds": {"type": "integer", "default": 3600, "minimum": 60, "maximum": 86400, "title": "Clone credential lifetime",
      "x-ui": {"group": "Behaviour", "order": 33, "unit": "s", "advanced": true}},
    "allowFileRemotes": {"type": "boolean", "default": false, "title": "Allow file:// remotes",
      "description": "Local repositories on this machine. For development and tests only.", "x-ui": {"group": "Behaviour", "order": 34, "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	s := &source{env: env, polls: map[string]pollMemo{}}
	if err := s.configure(nil); err != nil {
		return nil, err
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "Git remote", Icon: "git-branch",
			Description:    "Any git server over HTTPS or SSH with a deploy key. No webhooks: branches are polled on an interval.",
			DocsURL:        "docs/29-p3-sources.md#plain-git",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Requirements: []require.Requirement{hostreq.Git, hostreq.SSH},
		},
		Configure: func(_ context.Context, raw json.RawMessage) error { return s.configure(raw) },
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(s, opts...))
		},
		Validate: func(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
			if binding {
				return nil
			}
			return validateConfig(raw)
		},
		Test: s.test,
	}, nil
}

type source struct {
	sourcev1connect.UnimplementedSourceServiceHandler
	env *sdk.Env

	mu    sync.Mutex
	cfg   Config
	repos []remote
	polls map[string]pollMemo // url → last ls-remote
	fetch sync.Map            // mirror dir → *sync.Mutex
}

type pollMemo struct {
	at    time.Time
	heads map[string]string
}

// remote is one configured repository.
type remote struct {
	URL  string // as git uses it (scp-style rewritten to ssh://)
	Host string
	Path string // team/app
	SSH  bool
}

func (r remote) full() string {
	if r.Host == "" {
		return r.Path
	}
	return r.Host + "/" + r.Path
}

// parseRemote reads a clone URL.
func parseRemote(raw string, allowFile bool) (remote, error) {
	s := strings.TrimSpace(raw)
	if !strings.Contains(s, "://") {
		if at := strings.Index(s, "@"); at >= 0 && strings.Contains(s[at:], ":") { // git@host:team/app.git
			user, rest := s[:at], s[at+1:]
			host, path, _ := strings.Cut(rest, ":")
			s = "ssh://" + user + "@" + host + "/" + strings.TrimPrefix(path, "/")
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" {
		return remote{}, fmt.Errorf("%q is not a clone URL. Use https://host/team/app.git, ssh://git@host/team/app.git or git@host:team/app.git", raw)
	}
	r := remote{URL: s, Host: u.Hostname(), Path: strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")}
	switch u.Scheme {
	case "https", "http":
		if u.User != nil {
			return remote{}, fmt.Errorf("%q has credentials in the URL; put them in username and password instead, so they stay secret", redact(raw))
		}
	case "ssh":
		r.SSH = true
		if u.User == nil {
			return remote{}, fmt.Errorf("%q names no SSH user; forges use git (ssh://git@host/team/app.git)", raw)
		}
	case "file":
		if !allowFile {
			return remote{}, fmt.Errorf("%q is a file:// remote, which is off (allowFileRemotes)", raw)
		}
		r.Path = strings.TrimSuffix(strings.Trim(filepath.ToSlash(u.Path), "/"), ".git")
	default:
		return remote{}, fmt.Errorf("%q uses %s://; g/git speaks https:// and ssh:// (git:// is unauthenticated and unencrypted)", raw, u.Scheme)
	}
	if r.Path == "" {
		return remote{}, fmt.Errorf("%q names no repository path", raw)
	}
	return r, nil
}

func redact(s string) string {
	if u, err := url.Parse(s); err == nil && u.User != nil {
		u.User = url.User(u.User.Username())
		return u.String()
	}
	return s
}

func decode(raw json.RawMessage) (Config, []remote, error) {
	c, err := forge.Decode[Config](instanceSchema, raw)
	if err != nil {
		return c, nil, err
	}
	var rs []remote
	for _, u := range c.Repositories {
		r, err := parseRemote(u, c.AllowFile)
		if err != nil {
			return c, nil, err
		}
		rs = append(rs, r)
	}
	return c, rs, nil
}

func validateConfig(raw json.RawMessage) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	c, rs, err := decode(raw)
	if err != nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repositories", Code: "format", Message: err.Error()})
		return d
	}
	if c.SSHPrivateKey != "" {
		if _, err := ssh.ParsePrivateKey([]byte(c.SSHPrivateKey)); err != nil {
			msg := fmt.Sprintf("The deploy key cannot be read (%v). Paste the whole private key, including the -----BEGIN and -----END lines; a key with a passphrase is not supported.", err)
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/sshPrivateKey", Code: "format", Message: msg})
		}
	}
	if c.SSHKnownHosts != "" {
		for i, line := range strings.Split(c.SSHKnownHosts, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if _, _, _, _, _, err := ssh.ParseKnownHosts([]byte(line)); err != nil {
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/sshKnownHosts", Code: "format", Message: fmt.Sprintf("Line %d is not a known_hosts line (%v). Use the output of ssh-keyscan HOST.", i+1, err)})
			}
		}
	}
	for _, r := range rs {
		if r.SSH && c.SSHPrivateKey == "" {
			d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/sshPrivateKey", Code: "missing", Message: r.URL + " is an SSH remote, which needs a deploy key. Generate one (Settings → GitLab, Gitea & git → Git) and add its public key to the repository as a read-only deploy key."})
			break
		}
	}
	return d
}

func (s *source) configure(raw json.RawMessage) error {
	c, rs, err := decode(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg, s.repos = c, rs
	s.polls = map[string]pollMemo{}
	s.mu.Unlock()
	return nil
}

func (s *source) state() (Config, []remote) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.repos
}

func (s *source) log() *slog.Logger {
	if s.env.Logger != nil {
		return s.env.Logger
	}
	return slog.Default()
}

// find matches a repository reference ("team/app", a clone URL, host/team/app) to a configured remote.
func (s *source) find(ref string) (remote, error) {
	_, rs := s.state()
	want := strings.ToLower(strings.TrimSpace(ref))
	host := ""
	if r, err := parseRemote(ref, true); err == nil {
		host, want = strings.ToLower(r.Host), strings.ToLower(r.Path)
	} else if first, rest, ok := strings.Cut(want, "/"); ok && strings.Contains(first, ".") && strings.Count(want, "/") >= 2 {
		host, want = first, rest
	}
	want = strings.TrimSuffix(strings.Trim(want, "/"), ".git")
	for _, r := range rs {
		if strings.EqualFold(r.Path, want) && (host == "" || strings.EqualFold(r.Host, host)) {
			return r, nil
		}
	}
	return remote{}, connect.NewError(connect.CodeNotFound, fmt.Errorf("%s is not one of this g/git instance's repositories. Fix: add its clone URL to repositories in the instance's settings", ref))
}

func (s *source) mirrorDir(r remote) string {
	sum := sha256.Sum256([]byte(r.URL))
	base := s.env.StateDir
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "mirrors", hex.EncodeToString(sum[:8])+".git")
}

// knownHosts returns the pinned host keys for an SSH remote, learning them on first contact.
func (s *source) knownHosts(ctx context.Context, c Config, r remote) (string, error) {
	if !r.SSH {
		return "", nil
	}
	if strings.TrimSpace(c.SSHKnownHosts) != "" {
		return c.SSHKnownHosts, nil
	}
	file := filepath.Join(s.env.StateDir, "known_hosts")
	if b, err := os.ReadFile(file); err == nil && strings.Contains(string(b), knownhosts.Normalize(hostPort(r))) {
		return string(b), nil
	}
	line, fp, err := scanHostKey(ctx, hostPort(r), time.Duration(c.GitTimeoutSeconds)*time.Second)
	if err != nil {
		return "", err
	}
	s.log().Warn("pinned an SSH host key on first contact (trust on first use); compare its fingerprint with your forge's published one", "host", hostPort(r), "fingerprint", fp)
	if s.env.StateDir != "" {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(line + "\n")
			_ = f.Close()
		}
	}
	b, _ := os.ReadFile(file)
	if len(b) == 0 {
		b = []byte(line + "\n")
	}
	return string(b), nil
}

func hostPort(r remote) string {
	u, _ := url.Parse(r.URL)
	port := u.Port()
	if port == "" {
		port = "22"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// scanHostKey connects to an SSH server and records its host key (no login happens).
func scanHostKey(ctx context.Context, addr string, timeout time.Duration) (line, fingerprint string, err error) {
	var key ssh.PublicKey
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", "", fmt.Errorf("could not reach the SSH server %s (%v). Check the URL, that port 22 (or the URL's port) is open from this machine, and DNS", addr, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	cfg := &ssh.ClientConfig{User: "git", Auth: []ssh.AuthMethod{}, Timeout: timeout,
		HostKeyCallback: func(_ string, _ net.Addr, k ssh.PublicKey) error { key = k; return errors.New("host key recorded") }}
	_, _, _, _ = ssh.NewClientConn(conn, addr, cfg)
	if key == nil {
		return "", "", fmt.Errorf("%s did not present an SSH host key. Is it an SSH server? Set sshKnownHosts by hand (ssh-keyscan %s)", addr, addr)
	}
	return knownhosts.Line([]string{knownhosts.Normalize(addr)}, key), ssh.FingerprintSHA256(key), nil
}

// git runs git against a remote with a hardened environment (docs/07,
// "Cloning untrusted repositories"): no system or user config, no hooks, no
// prompts, only the protocols the remote needs, credentials in files or the
// environment rather than the command line.
func (s *source) git(ctx context.Context, c Config, r remote, dir string, args ...string) (string, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("git is not installed on this machine. %s", hostreq.Git.Fix()))
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.GitTimeoutSeconds)*time.Second)
	defer cancel()
	home, err := os.MkdirTemp("", "kild-git-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(home) }()
	protos := "https:http"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true", "GIT_PROTOCOL_FROM_USER=0", "GIT_LFS_SKIP_SMUDGE=1",
		"PATH=" + os.Getenv("PATH"), "LANG=C"}
	cfg := [][2]string{{"core.hooksPath", os.DevNull}, {"protocol.file.allow", map[bool]string{true: "always", false: "never"}[c.AllowFile]}}
	switch {
	case r.SSH:
		if _, err := exec.LookPath("ssh"); err != nil {
			return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("ssh is not installed on this machine, so SSH remotes cannot be read. %s", hostreq.SSH.Fix()))
		}
		if c.SSHPrivateKey == "" {
			return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is an SSH remote but no deploy key is set. Generate one in Settings → GitLab, Gitea & git → Git and add its public key to the repository", r.URL))
		}
		kh, err := s.knownHosts(ctx, c, r)
		if err != nil {
			return "", connect.NewError(connect.CodeUnavailable, err)
		}
		keyFile, khFile := filepath.Join(home, "id"), filepath.Join(home, "known_hosts")
		key := strings.TrimSpace(c.SSHPrivateKey) + "\n"
		if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
			return "", err
		}
		if err := os.WriteFile(khFile, []byte(kh), 0o600); err != nil {
			return "", err
		}
		protos = "ssh"
		env = append(env, "GIT_SSH_COMMAND=ssh -F /dev/null -i "+shellQuote(keyFile)+" -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile="+shellQuote(khFile))
	case c.Password != "":
		user := c.Username
		if user == "" {
			user = "git"
		}
		cfg = append(cfg, [2]string{"credential.helper", ""})
		if k, v, ok := gitauth.Header(r.URL, user, c.Password); ok {
			cfg = append(cfg, [2]string{k, v})
		}
	}
	if c.AllowFile {
		protos += ":file"
	}
	env = append(env, "GIT_ALLOW_PROTOCOL="+protos, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)))
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // arguments are built here, the URL is validated
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return "", connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("git %s on %s took longer than %ds (gitTimeoutSeconds)", args[0], redact(r.URL), c.GitTimeoutSeconds))
	}
	if err != nil {
		return string(out), connect.NewError(gitCode(string(out)), fmt.Errorf("git %s on %s failed: %s%s", args[0], redact(r.URL), strings.TrimSpace(strings.ReplaceAll(string(out), c.Password, "***")), gitHint(string(out), r)))
	}
	return string(out), nil
}

func gitCode(out string) connect.Code {
	switch {
	case strings.Contains(out, "Authentication failed"), strings.Contains(out, "Permission denied"), strings.Contains(out, "could not read Username"):
		return connect.CodeUnauthenticated
	case strings.Contains(out, "not found"), strings.Contains(out, "does not appear to be a git repository"), strings.Contains(out, "does not exist"):
		return connect.CodeNotFound
	case strings.Contains(out, "Host key verification failed"):
		return connect.CodeFailedPrecondition
	}
	return connect.CodeUnavailable
}

func gitHint(out string, r remote) string {
	switch gitCode(out) {
	case connect.CodeUnauthenticated:
		if r.SSH {
			return ". Why: the deploy key is not added to the repository, or it was removed. Fix: add the public key as a read-only deploy key in the repository's settings"
		}
		return ". Why: the username or token is wrong or expired, or lacks read access. Fix: update username and password in the g/git instance"
	case connect.CodeFailedPrecondition:
		return ". Why: the server's host key differs from the pinned one (it was reinstalled, or someone is intercepting). Fix: check the fingerprint with the server's admin, then update sshKnownHosts"
	case connect.CodeNotFound:
		return ". Fix: check the URL; private repositories also answer \"not found\" without access"
	}
	return ""
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (s *source) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	t := forge.NewTester()
	c, rs, err := decode(raw)
	if !t.Step("Read the settings", func() (string, error) {
		if err != nil {
			return "", err
		}
		if d := validateConfig(raw); len(d.Errors) > 0 {
			return "", errors.New(d.Errors[0].Message)
		}
		if len(rs) == 0 {
			return "", errors.New("no repositories: add at least one clone URL")
		}
		return fmt.Sprintf("%d repositories.", len(rs)), nil
	}) {
		return t.Res
	}
	tmp := &source{env: s.env, polls: map[string]pollMemo{}}
	_ = tmp.configure(raw)
	for _, r := range rs {
		t.Step("Read "+redact(r.URL), func() (string, error) {
			heads, err := tmp.lsRemote(ctx, c, r)
			if err != nil {
				return "", err
			}
			msg := fmt.Sprintf("%d branches and tags.", len(heads))
			if r.SSH {
				if line, fp, err := scanHostKey(ctx, hostPort(r), 10*time.Second); err == nil {
					_ = line
					msg += " Host key " + fp + "."
				}
			}
			return msg, nil
		})
	}
	if t.Res.Ok {
		t.Res.Message = "Every repository is readable."
	}
	return t.Res
}
