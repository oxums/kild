package bk

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
)

// Checkout is a source on disk.
type Checkout struct {
	Dir    string // the repository or archive root
	Root   string // Dir plus the source's root_dir: what gets built
	Commit string // resolved commit for git sources, the digest for archives
}

// ValidateSource checks a source without fetching it. The paths are JSON pointers.
func ValidateSource(c *Config, src *builderv1.Source) (string, string) {
	switch k := src.GetKind().(type) {
	case nil:
		if src.GetDockerfileInline() == "" {
			return "/source", "a source is required: a git repository, an archive, or an inline Dockerfile (built with an empty context)"
		}
		if src.GetRootDir() != "" {
			return "/source/rootDir", "an empty build context (an inline Dockerfile without a repository) has no root directory: clear it"
		}
	case *builderv1.Source_Git:
		u, err := url.Parse(k.Git.GetUrl())
		if err != nil || k.Git.GetUrl() == "" {
			return "/source/git/url", "the git URL is missing or not a URL"
		}
		switch u.Scheme {
		case "https", "http":
		case "file":
			if !c.AllowLocalSources {
				return "/source/git/url", "file:// sources are off on this builder (allowLocalSources)"
			}
		case "ssh":
			if k.Git.GetSshPrivateKey() == "" || k.Git.GetSshKnownHosts() == "" {
				return "/source/git/url", "an ssh:// source needs a deploy key and the server's known host key: connect the repository through g/git"
			}
		default:
			return "/source/git/url", "the git URL must be https:// or http:// (SSH needs a deploy key, which this builder does not take)"
		}
		if k.Git.GetCommit() != "" && !commitRe.MatchString(k.Git.GetCommit()) {
			return "/source/git/commit", "a commit is 7 to 64 hex digits"
		}
		if r := k.Git.GetRef(); r != "" && (strings.HasPrefix(r, "-") || strings.ContainsAny(r, " ~^:?*[\\")) {
			return "/source/git/ref", "not a valid git ref name"
		}
	case *builderv1.Source_Archive:
		if k.Archive.GetUrl() == "" {
			return "/source/archive/url", "the archive URL is required"
		}
		u, err := url.Parse(k.Archive.GetUrl())
		if err != nil || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "file") {
			return "/source/archive/url", "the archive URL must be https://, http:// or file://"
		}
		if !digestRe.MatchString(k.Archive.GetDigest()) {
			return "/source/archive/digest", "an archive needs its digest (sha256:<64 hex>), so a changed or swapped file is refused"
		}
	}
	if r := src.GetRootDir(); r != "" && !local(r) {
		return "/source/rootDir", "the root directory must be a relative path inside the source"
	}
	if p := src.GetConfigPath(); p != "" && !local(p) {
		return "/source/configPath", "the config path must be a relative path inside the root directory"
	}
	return "", ""
}

var (
	commitRe = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func local(p string) bool { return filepath.IsLocal(filepath.FromSlash(p)) }

// Fetch puts src into dir (which must not exist yet).
func Fetch(ctx context.Context, c *Config, src *builderv1.Source, dir string, logf func(string)) (*Checkout, error) {
	if p, msg := ValidateSource(c, src); p != "" {
		return nil, fmt.Errorf("%s: %s", p, msg)
	}
	co := &Checkout{Dir: dir}
	var err error
	switch k := src.GetKind().(type) {
	case nil: // an inline Dockerfile's empty context (ValidateSource)
		logf("no source: building the inline Dockerfile with an empty context")
		err = os.MkdirAll(dir, 0o750)
	case *builderv1.Source_Git:
		co.Commit, err = clone(ctx, c, k.Git, dir, logf)
	case *builderv1.Source_Archive:
		co.Commit, err = fetchArchive(ctx, c, k.Archive, dir, logf)
	}
	if err != nil {
		return nil, err
	}
	co.Root = filepath.Join(dir, filepath.FromSlash(src.GetRootDir()))
	if st, err := os.Stat(co.Root); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("the root directory %q does not exist in the source. Check the service's root directory setting", src.GetRootDir())
	}
	if !co.inside(co.Root) {
		return nil, fmt.Errorf("the root directory %q is a link that leads out of the source, and Kild builds only the source's own files. "+
			"Set the service's root directory to a real folder of the repository, or commit the folder instead of a link to it", src.GetRootDir())
	}
	return co, nil
}

// inside reports whether p, with every link followed, is in the checkout.
func (co *Checkout) inside(p string) bool {
	top, err := filepath.EvalSymlinks(co.Dir)
	if err != nil {
		return false
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return false
	}
	rel, err := filepath.Rel(top, p)
	return err == nil && filepath.IsLocal(rel)
}

// ReadFile reads a file of the checkout (p is below Dir). A link that leads
// out of the checkout is refused: the source is not trusted, and this process
// can read files of the host that a build must never see.
func (co *Checkout) ReadFile(p string) ([]byte, error) {
	root, err := os.OpenRoot(co.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	rel, err := filepath.Rel(co.Dir, p)
	if err != nil {
		return nil, err
	}
	return root.ReadFile(rel)
}

// Closed runs f, a planner that reads (and may write) the checkout with this
// process's rights, while no link in it leads out of it: Railpack copies the
// source's php.ini into its plan, so php.ini -> /var/lib/kild/... would put a
// file of the host into the image. The links are back afterwards, as they
// belong into the image; BuildKit itself never follows them out of the context.
func (co *Checkout) Closed(f func() error) (err error) {
	links := map[string]string{}
	err = filepath.WalkDir(co.Dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink == 0 || co.inside(p) {
			return err
		}
		links[p], err = os.Readlink(p)
		return err
	})
	if err != nil {
		return fmt.Errorf("look for links in the source: %w", err)
	}
	defer func() {
		for p, to := range links {
			if _, there := os.Lstat(p); there == nil {
				continue // the planner made a file of its own there
			}
			if lerr := os.Symlink(to, p); lerr != nil && err == nil {
				err = fmt.Errorf("put a link of the source back: %w", diskHint(lerr))
			}
		}
	}()
	for p := range links {
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("take a link that leads out of the source away: %w", err)
		}
	}
	return f()
}

// clone runs git with a hardened environment (docs/07, "Cloning untrusted
// repositories"): no system or user config, hooks off, only http(s)
// (and file when allowed) as protocols, an empty home, no prompts, and the
// credentials in the environment (readable only by this user) rather than in
// the URL or the command line.
func clone(ctx context.Context, c *Config, g *builderv1.GitSource, dir string, logf func(string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(10, c.GitTimeoutSeconds))*time.Second)
	defer cancel()
	if _, err := exec.LookPath("git"); err != nil {
		return "", fmt.Errorf("git is not installed on the build host. %s", hostreq.Git.Fix())
	}
	home, err := os.MkdirTemp("", "kild-git-home-")
	if err != nil {
		return "", diskHint(err)
	}
	defer func() { _ = os.RemoveAll(home) }()
	protos := "https:http"
	if c.AllowLocalSources {
		protos += ":file"
	}
	var sshEnv []string
	if key := g.GetSshPrivateKey(); key != "" { // g/git deploy key: strict host key checking, never a prompt
		keyFile, khFile := filepath.Join(home, "id"), filepath.Join(home, "known_hosts")
		if err := os.WriteFile(keyFile, []byte(strings.TrimSpace(key)+"\n"), 0o600); err != nil {
			return "", diskHint(err)
		}
		if err := os.WriteFile(khFile, []byte(g.GetSshKnownHosts()), 0o600); err != nil {
			return "", diskHint(err)
		}
		if _, err := exec.LookPath("ssh"); err != nil {
			return "", fmt.Errorf("ssh is not installed on the build host, so this SSH repository cannot be cloned. %s", hostreq.SSH.Fix())
		}
		protos += ":ssh"
		sshEnv = append(sshEnv, "GIT_SSH_COMMAND=ssh -F /dev/null -i '"+keyFile+"' -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile='"+khFile+"'")
	}
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "SSH_ASKPASS=true", "GIT_ALLOW_PROTOCOL=" + protos, "GIT_PROTOCOL_FROM_USER=0",
		"GIT_LFS_SKIP_SMUDGE=1", "PATH=" + os.Getenv("PATH"), "LANG=C"}
	env = append(env, sshEnv...)
	cfg := [][2]string{{"core.hooksPath", os.DevNull}, {"core.symlinks", "true"}, {"advice.detachedHead", "false"},
		{"protocol.file.allow", map[bool]string{true: "always", false: "never"}[c.AllowLocalSources]}}
	if g.GetPassword() != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(g.GetUsername() + ":" + g.GetPassword()))
		cfg = append(cfg, [2]string{"http.extraHeader", "Authorization: Basic " + auth})
	}
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(cfg)))
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // arguments are validated above
		cmd.Dir, cmd.Env = dir, env
		group(cmd)
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return string(out), fmt.Errorf("git %s timed out after %ds (gitTimeoutSeconds); a large repository may need more", args[0], c.GitTimeoutSeconds)
		}
		if err != nil {
			return string(out), fmt.Errorf("git %s: %s", args[0], redact(strings.TrimSpace(string(out)), g.GetPassword()))
		}
		return string(out), nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", diskHint(err)
	}
	safeURL := redactURL(g.GetUrl())
	logf("cloning " + safeURL + " " + firstNonEmpty(g.GetCommit(), g.GetRef(), "(default branch)"))
	if _, err := git("init", "-q"); err != nil {
		return "", err
	}
	if _, err := git("remote", "add", "origin", g.GetUrl()); err != nil {
		return "", err
	}
	fetch := func(what string, depth string) error {
		args := []string{"fetch", "-q", "--no-tags", "--depth", depth, "origin"}
		if what != "" {
			args = append(args, "--", what)
		}
		_, err := git(args...)
		return err
	}
	switch {
	case g.GetCommit() != "":
		// Forges allow fetching a reachable commit directly; fall back to the ref's recent history.
		if err := fetch(g.GetCommit(), "1"); err != nil {
			if g.GetRef() == "" {
				return "", cloneHint(err, safeURL)
			}
			if err := fetch(g.GetRef(), "200"); err != nil {
				return "", cloneHint(err, safeURL)
			}
			if _, err := git("checkout", "-q", g.GetCommit()); err != nil {
				return "", fmt.Errorf("commit %s is not in the last 200 commits of %s: %w", g.GetCommit(), g.GetRef(), err)
			}
			break
		}
		if _, err := git("checkout", "-q", "FETCH_HEAD"); err != nil {
			return "", err
		}
	default:
		if err := fetch(g.GetRef(), "1"); err != nil {
			return "", cloneHint(err, safeURL)
		}
		if _, err := git("checkout", "-q", "FETCH_HEAD"); err != nil {
			return "", err
		}
	}
	if c.GitSubmodules {
		logf("updating submodules")
		if _, err := git("submodule", "update", "--init", "--recursive", "--depth", "1"); err != nil {
			return "", err
		}
	}
	if c.GitLFS {
		if _, err := exec.LookPath("git-lfs"); err != nil {
			return "", fmt.Errorf("gitLfs is on but git-lfs is not installed on the build host. %s; or turn gitLfs off", hostreq.GitLFS.Fix())
		}
		logf("fetching Git LFS files")
		if _, err := git("lfs", "pull"); err != nil {
			return "", err
		}
	}
	out, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(out)
	if want := g.GetCommit(); want != "" && !strings.HasPrefix(commit, strings.ToLower(want)) {
		return "", fmt.Errorf("checked out %s, but the build asked for %s", commit, want)
	}
	_ = os.RemoveAll(filepath.Join(dir, ".git")) // not part of the build context
	if err := checkSize(dir, c); err != nil {
		return "", err
	}
	logf("checked out " + commit)
	return commit, nil
}

func cloneHint(err error, u string) error {
	s := err.Error()
	switch {
	case strings.Contains(s, "Authentication failed") || strings.Contains(s, "could not read Username") || strings.Contains(s, "403"):
		return fmt.Errorf("%w. The repository %s needs credentials: connect it through a source provider (g/github) so Kild issues a clone token, or check that the app can read it", err, u)
	case strings.Contains(s, "not found") || strings.Contains(s, "404"):
		return fmt.Errorf("%w. Check the repository URL %s and that the ref or commit exists", err, u)
	case strings.Contains(s, "Could not resolve host") || strings.Contains(s, "Connection refused") || strings.Contains(s, "timed out"):
		return fmt.Errorf("%w. The build host cannot reach %s: check its network and DNS", err, u)
	}
	return err
}

func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.User(u.User.Username())
	return u.String()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// fetchArchive downloads (or reads) a .tar.gz, checks its digest and unpacks
// it safely: no absolute paths, no "..", no links leaving the tree, and the
// configured size limit.
func fetchArchive(ctx context.Context, c *Config, a *builderv1.ArchiveSource, dir string, logf func(string)) (string, error) {
	u, _ := url.Parse(a.GetUrl())
	var body io.ReadCloser
	if u.Scheme == "file" {
		f, err := os.Open(filepath.FromSlash(u.Path))
		if err != nil {
			return "", fmt.Errorf("open the uploaded archive: %w. It may have been pruned; upload the source again", err)
		}
		body = f
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.GetUrl(), nil)
		if err != nil {
			return "", err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("download the source archive: %w", err)
		}
		if res.StatusCode != http.StatusOK {
			_ = res.Body.Close()
			return "", fmt.Errorf("download the source archive: %s answered %s", redactURL(a.GetUrl()), res.Status)
		}
		body = res.Body
	}
	defer func() { _ = body.Close() }()
	logf("unpacking archive " + a.GetDigest())
	hash := sha256.New()
	limit := int64(max(1, c.MaxSourceMB)) << 20
	if err := untar(io.TeeReader(io.LimitReader(body, limit+1), hash), dir, limit, a.GetCheckout()); err != nil {
		return "", err
	}
	_, _ = io.Copy(hash, io.LimitReader(body, limit)) // hash trailing bytes
	got := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	if got != a.GetDigest() {
		return "", fmt.Errorf("the source archive's digest is %s, not %s: it changed after upload. Upload it again", got, a.GetDigest())
	}
	return got, nil
}

// untar unpacks a .tar.gz into dir. checkout: it was a clone (PackSource), whose
// links may lead anywhere. Nothing follows them out of dir, here or later.
func untar(r io.Reader, dir string, limit int64, checkout bool) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("the source archive is not a .tar.gz: %w", err)
	}
	tr := tar.NewReader(gz)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return diskHint(err)
	}
	// Everything goes through root: a link the archive made earlier (s -> ., then
	// s/t -> ..) can lead a later path out of dir, which no look at the names shows.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return diskHint(err)
	}
	defer func() { _ = root.Close() }()
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the source archive is damaged: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("the source archive has an unsafe path %q (absolute or leaving the archive)", h.Name)
		}
		target := filepath.FromSlash(name)
		failed := func(err error) error {
			return fmt.Errorf("unpack %q of the source archive (a path must not lead out of the archive through a link): %w", h.Name, diskHint(err))
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(target, 0o750); err != nil {
				return failed(err)
			}
		case tar.TypeReg:
			total += h.Size
			if total > limit {
				return fmt.Errorf("the source is larger than %d MB (maxSourceMB). Exclude build output and dependencies, or raise the limit", limit>>20)
			}
			if err := root.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return failed(err)
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := root.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return failed(err)
			}
			_, err = io.CopyN(f, tr, h.Size)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return diskHint(err)
			}
		case tar.TypeSymlink:
			dest := path.Join(path.Dir(name), h.Linkname)
			if !checkout && (path.IsAbs(h.Linkname) || !filepath.IsLocal(filepath.FromSlash(dest))) {
				return fmt.Errorf("the source archive has a link %q pointing outside the source (%q)", h.Name, h.Linkname)
			}
			if err := root.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return failed(err)
			}
			if err := root.Symlink(h.Linkname, target); err != nil {
				return failed(err)
			}
		default: // hard links, devices, fifos: not part of a source tree
		}
	}
}

func checkSize(dir string, c *Config) error {
	limit := int64(max(1, c.MaxSourceMB)) << 20
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		if total > limit {
			return fmt.Errorf("the checkout is larger than %d MB (maxSourceMB). Raise the limit, or keep build output out of the repository", limit>>20)
		}
		return nil
	})
	return err
}
