package api

// Reading a few files of a repository, for the Spin import: a shallow fetch
// without file contents (git's partial clone), then only the files asked for.
// Git runs as in the builders (plugins/builder/internal/bk/source.go): no
// configuration of the machine, no hooks, no prompts, credentials in the
// environment. What it says and what it stores is bounded: the other side may
// be anybody's server. An address nobody signed in for is first asked through the
// guarded HTTP client (core/webhooks/outbound), and git is held to the server
// that answered, so a repository URL cannot reach Kild's own network.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// repoReader is one commit of a repository.
type repoReader struct {
	dir, commit string
	env         []string
	secret      string
}

// maxGitText is how much of git's own words is kept: names and error messages.
const maxGitText = 64 << 10

var errNoFile = errors.New("the file is not in the repository")

// openRepo fetches the tip of a branch ("": the default one) into dir.
func (s *Server) openRepo(ctx context.Context, repo, branch, dir string) (*repoReader, error) {
	if s.host == nil {
		return nil, errors.New("components are not running, so no repository can be read: paste the manifest instead")
	}
	ref := ""
	if branch != "" {
		ref = "refs/heads/" + branch
	}
	src, _, err := build.ResolveSource(ctx, s.host, repo, ref, "")
	if err != nil {
		return nil, err
	}
	g := src.GetGit()
	if g == nil {
		return nil, errors.New("this is an uploaded source, not a git repository: paste its spin.toml instead")
	}
	return s.cloneTree(ctx, g, dir)
}

func (s *Server) cloneTree(ctx context.Context, g *builderv1.GitSource, dir string) (*repoReader, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("git is not installed on this server, and it reads the repository. %s", hostreq.Git.Fix())
	}
	home, tree := filepath.Join(dir, "home"), filepath.Join(dir, "repo")
	for _, d := range []string{home, tree} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	r := &repoReader{dir: tree, secret: g.GetPassword()}
	r.env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true", "GIT_ALLOW_PROTOCOL=https:http:ssh", "GIT_PROTOCOL_FROM_USER=0",
		"GIT_LFS_SKIP_SMUDGE=1", "PATH=" + os.Getenv("PATH"), "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "LANG=C"}
	cfg := [][2]string{{"core.hooksPath", os.DevNull}, {"protocol.file.allow", "never"}}
	remote := g.GetUrl()
	switch {
	case g.GetSshPrivateKey() != "":
		if _, err := exec.LookPath("ssh"); err != nil {
			return nil, fmt.Errorf("ssh is not installed on this server, and the repository is read over it. %s", hostreq.SSH.Fix())
		}
		key, hosts := filepath.Join(home, "id"), filepath.Join(home, "known_hosts")
		if err := errors.Join(os.WriteFile(key, []byte(strings.TrimSpace(g.GetSshPrivateKey())+"\n"), 0o600), os.WriteFile(hosts, []byte(g.GetSshKnownHosts()), 0o600)); err != nil {
			return nil, err
		}
		r.env = append(r.env, "GIT_SSH_COMMAND=ssh -F /dev/null -i '"+key+"' -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile='"+hosts+"'")
	case g.GetPassword() != "":
		cfg = append(cfg, [2]string{"http.extraHeader", "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(g.GetUsername()+":"+g.GetPassword()))})
	default:
		if err := gitPins(ctx); err != nil {
			return nil, err
		}
		var pin string
		var err error
		if remote, pin, err = s.publicRepo(ctx, remote); err != nil {
			return nil, err
		}
		cfg = append(cfg, [2]string{"http.followRedirects", "false"}, [2]string{"http.curloptResolve", pin})
	}
	r.env = append(r.env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)))
	for i, kv := range cfg {
		r.env = append(r.env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	if _, err := r.git(ctx, "init", "-q", "--bare"); err != nil {
		return nil, err
	}
	if _, err := r.git(ctx, "remote", "add", "origin", remote); err != nil {
		return nil, err
	}
	ref := g.GetRef()
	if ref == "" {
		ref = "HEAD"
	}
	if _, err := r.git(ctx, "fetch", "-q", "--no-tags", "--depth", "1", "--filter=blob:none", "origin", "--", ref); err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return nil, fmt.Errorf("the repository has no branch %s: check its name, or leave it empty for the default branch", strings.TrimPrefix(ref, "refs/heads/"))
		}
		return nil, fmt.Errorf("%w. Check the address; a private repository needs a source provider that reaches it (Settings → Components → g/github)", err)
	}
	out, err := r.git(ctx, "rev-parse", "FETCH_HEAD")
	r.commit = strings.TrimSpace(string(out))
	return r, err
}

// gitPins refuses a git that would not stay with the server Kild checked: http.curloptResolve came with 2.37, and an older one ignores it.
func gitPins(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "git", "--version").Output()
	if err != nil {
		return fmt.Errorf("git does not start on this server (%w). %s", err, hostreq.Git.Fix())
	}
	return gitCanPin(string(out))
}

func gitCanPin(version string) error {
	var v string // git version 2.39.5 (Apple Git-154)
	if f := strings.Fields(version); len(f) > 2 {
		v = f[2]
	}
	if require.Compare(v, "2.37") >= 0 {
		return nil
	}
	return fmt.Errorf("this server has git %s, and reading a public repository safely needs 2.37 or newer: an older one cannot be kept away from addresses of Kild's own network. Upgrade git (%s), read the repository through a source provider (Settings → Components → g/github), or paste the spin.toml", v, strings.TrimSuffix(hostreq.Git.Fix(), "."))
}

// publicRepo asks a repository's server through the guarded client: the address after redirects, and git's
// http.curloptResolve that keeps it to the server that answered.
func (s *Server) publicRepo(ctx context.Context, remote string) (at, pin string, err error) {
	const refs = "/info/refs?service=git-upload-pack"
	if _, err := outbound.CheckURL(remote, true); err != nil {
		return "", "", fmt.Errorf("%s is not a repository address: %w", remote, err)
	}
	var ip string
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) {
		ip, _, _ = net.SplitHostPort(c.Conn.RemoteAddr().String())
	}})
	res, err := s.guardedGet(ctx, remote+refs)
	if err != nil {
		return "", "", fmt.Errorf("the repository cannot be read: %w", err)
	}
	_ = res.Body.Close() // only where it is matters
	if res.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("%s answered %s: it does not exist, or it is private. A private repository needs a source provider that reaches it (Settings → Components → g/github)", remote, res.Status)
	}
	u := *res.Request.URL
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	pin = u.Hostname() + ":" + port + ":" + ip
	u.RawQuery, u.Path = "", strings.TrimSuffix(u.Path, "/info/refs")
	return u.String(), pin, nil
}

// guardedGet fetches an address a project member wrote: never one of Kild's own network, also not after a redirect.
func (s *Server) guardedGet(ctx context.Context, raw string) (*http.Response, error) {
	c := outbound.Client(s.cfg)
	c.Timeout = 0 // ctx has the time; a component takes longer than a webhook
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if n := setSpinRedirects.Get(s.cfg, config.Instance); len(via) > n {
			return fmt.Errorf("it redirects more than %d times (imports.spin.max_redirects)", n)
		}
		if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("it redirects from https to http")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // without the address, which the caller names
	}
	return res, err
}

func (r *repoReader) cmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // no argument can be an option: paths and refs come after --
	cmd.Dir, cmd.Env = r.dir, r.env
	isolateGroup(cmd) // git talks through helpers of its own, which have to end with it
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// kept holds the first max bytes written to it and drops the rest.
type kept struct {
	bytes.Buffer
	max int
}

func (k *kept) Write(p []byte) (int, error) {
	k.Buffer.Write(p[:min(len(p), k.max-k.Len())])
	return len(p), nil
}

// upTo passes left bytes on to w and then fails.
type upTo struct {
	w    io.Writer
	left int64
	over bool
}

func (u *upTo) Write(p []byte) (int, error) {
	if u.left -= int64(len(p)); u.left < 0 {
		u.over = true
		return 0, registry.ErrTooLarge
	}
	return u.w.Write(p)
}

func (r *repoReader) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := r.cmd(ctx, args...)
	out, msg := kept{max: maxGitText}, kept{max: maxGitText}
	cmd.Stdout, cmd.Stderr = &out, &msg
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		text := strings.TrimSpace(msg.String())
		if r.secret != "" {
			text = strings.ReplaceAll(text, r.secret, "***")
		}
		return nil, fmt.Errorf("git %s: %s", args[0], text)
	}
	return out.Bytes(), nil
}

// kind is "blob", "tree" or "" (not there, or something that is neither, like a symlink or a submodule).
func (r *repoReader) kind(ctx context.Context, p string) (kind, object string) {
	if p == "." || p == "" {
		return "tree", r.commit
	}
	out, err := r.git(ctx, "ls-tree", "-z", r.commit, "--", p)
	line, _, _ := strings.Cut(string(out), "\x00")
	meta, name, _ := strings.Cut(line, "\t")
	f := strings.Fields(meta)
	if err != nil || len(f) != 3 || name != p || f[0] == "120000" || f[1] == "commit" {
		return "", ""
	}
	return f[1], f[2]
}

// read copies a file of at most limit bytes to w.
func (r *repoReader) read(ctx context.Context, p string, limit int64, w io.Writer) error {
	kind, object := r.kind(ctx, p)
	if kind != "blob" {
		return errNoFile
	}
	cmd, out := r.cmd(ctx, "cat-file", "blob", object), &upTo{w: w, left: limit}
	cmd.Stdout = out
	err := cmd.Run()
	if out.over { // git ends when nobody reads on
		return fmt.Errorf("%w: %s has more than %d bytes", registry.ErrTooLarge, p, limit)
	}
	if err != nil {
		return fmt.Errorf("reading %s from the repository failed (%w): try again", p, err)
	}
	return nil
}

// errSpinDisk is why an import that wrote too much ends.
var errSpinDisk = errors.New("over imports.spin.max_disk")

// boundDisk ends ctx when dir grows over limit: git has no limit for what a server sends it.
// shortcut: it looks five times a second, so a fast server gets a little further; a quota of the file system when that matters.
func boundDisk(ctx context.Context, dir string, limit int64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			var sum int64
			_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if fi, err := d.Info(); err == nil { // else it is gone again
						sum += fi.Size()
					}
				}
				return nil
			})
			if sum > limit {
				cancel(errSpinDisk)
				return
			}
		}
	}()
	return ctx, func() { cancel(nil) }
}

// repoPath is p, written relative to folder, in the repository; ok is false when it leaves it.
func repoPath(folder, p string) (string, bool) {
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\r\n") || strings.Contains(p, ":") {
		return "", false
	}
	full := path.Join(folder, p)
	return full, full != ".." && !strings.HasPrefix(full, "../")
}
