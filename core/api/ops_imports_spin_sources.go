package api

// Where the components of a Spin application come from, and whether the
// function runner can run them: read at every preview, never guessed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/imports/spin"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// spinSource is a component's code for Kild.
type spinSource struct {
	src    *functions.Source // nil: file, an artifact to upload
	file   string
	digest string
	from   string // in words
	check  SpinImportCheck
	reason string // why there is no code for it; the function is not made
	fix    string
}

const (
	checkRuns    = "runs"
	checkMissing = "missing"
	checkUnread  = "unread"
	checkLogin   = "login"
)

func unread(text string) SpinImportCheck {
	return SpinImportCheck{State: checkUnread, Text: text, Missing: []functions.WitImport{}}
}

// spinSources resolves every component that is made.
// shortcut: one after the other, a few seconds for each remote one; read them side by side when applications with dozens of registry components turn up.
func (im *spinImport) sources(ctx context.Context) {
	im.srcs = map[string]*spinSource{}
	same := map[spin.Source]*spinSource{}
	for i := range im.app.Components {
		c := &im.app.Components[i]
		if im.skip["component/"+c.ID] {
			continue
		}
		if reason, _ := im.app.Unstartable(c.ID); reason != "" {
			continue
		}
		if s := same[c.Source]; s != nil && c.Source.Path == "" {
			im.srcs[c.ID] = s
			continue
		}
		var s *spinSource
		switch {
		case c.Files && strings.Contains(c.Source.URL+c.Source.Path+c.Source.Package, "fileserver"):
			s = &spinSource{reason: "it is Spin's file server, and functions have no files", fix: "make a static site of the same folder: Kild serves it without a component"}
		case c.Source.Path != "":
			s = im.pathSource(ctx, c)
		case im.s.cache.reg == nil:
			s = &spinSource{reason: "Kild's image registry is off, and it keeps the components of functions", fix: "turn on registry.enabled, restart Kild and import again"}
		case c.Source.URL != "":
			s = im.urlSource(ctx, c)
		default:
			s = im.packageSource(ctx, c)
		}
		im.srcs[c.ID], same[c.Source] = s, s
	}
}

// inspect reads the component at file and says whether the runner takes it.
func (im *spinImport) inspect(r io.Reader, s *spinSource) {
	v, refusal, err := im.s.fn.Inspect(im.caps, r)
	if err != nil {
		s.reason, s.fix = strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": "), "publish a component built for wasm32-wasip2 and import again"
		return
	}
	s.check = SpinImportCheck{State: checkRuns, Text: "The runner has everything it asks for.", Missing: []functions.WitImport{}}
	if refusal == "" {
		return
	}
	for _, i := range v.Imports {
		if i.State == functions.WitMissing {
			s.check.Missing = append(s.check.Missing, i)
		}
	}
	s.check.State, s.check.Text = checkMissing, refusal
	s.reason, s.fix = refusal, "change what is named here, build it again and import again"
}

func (im *spinImport) inspectFile(s *spinSource, file string) {
	f, err := os.Open(file) //nolint:gosec // one of ours
	if err != nil {
		s.check = unread("It could not be read (" + err.Error() + "): it is checked at the first deployment.")
		return
	}
	defer func() { _ = f.Close() }() // read-only
	im.inspect(f, s)
}

func (im *spinImport) temp() (*os.File, error) { return os.CreateTemp(im.dir, "component-*.wasm") }

func (im *spinImport) pathSource(ctx context.Context, c *spin.Component) *spinSource {
	if im.repo == nil {
		return &spinSource{reason: "its source is the file " + spin.Clean(c.Source.Path) + ", and a pasted manifest comes without files",
			fix: "import the repository instead, or publish the component to a registry and name it as the source"}
	}
	folder := path.Dir(im.file)
	full, ok := repoPath(folder, c.Source.Path)
	if !ok {
		return &spinSource{reason: "its source " + spin.Clean(c.Source.Path) + " is outside the repository", fix: "name a file inside the repository"}
	}
	in := im.in.Repository
	git := &functions.Source{Kind: functions.SourceGit, Repo: in.URL, Branch: in.Branch, Path: full}
	if kind, _ := im.repo.kind(ctx, full); kind == "blob" {
		s := &spinSource{src: git, from: full + " in the repository"}
		f, err := im.temp()
		if err == nil {
			err = errors.Join(im.repo.read(ctx, full, im.limit(), f), f.Close())
			defer func() { _ = os.Remove(f.Name()) }() // a deployment reads it from the repository
		}
		switch {
		case errors.Is(err, registry.ErrTooLarge):
			s.reason, s.fix = err.Error(), "build it without debug information, or have an admin raise functions.artifact.max_bytes and the runner's maxArtifactBytes"
		case err != nil:
			s.check = unread("It could not be read (" + err.Error() + "): it is checked at the first deployment.")
		default:
			im.inspectFile(s, f.Name())
		}
		return s
	}
	return im.builtSource(ctx, c, folder, full, git)
}

var buildTools = []struct {
	re       *regexp.Regexp
	language string
}{
	{regexp.MustCompile(`\bcomponentize-py\b`), "python"},
	{regexp.MustCompile(`\bcargo\b`), "rust"},
	{regexp.MustCompile(`\b(tinygo|go)\s`), "go"},
	{regexp.MustCompile(`\b(npm|npx|pnpm|yarn|bun|j2w)\b`), "javascript"},
}

// title is a language as people write it.
func title(language string) string {
	for _, l := range functions.SnippetLanguages {
		if l.ID == language {
			return l.Label
		}
	}
	return language
}

// builtSource is for a component that the author builds and does not commit.
func (im *spinImport) builtSource(ctx context.Context, c *spin.Component, folder, full string, git *functions.Source) *spinSource {
	const commit = "commit the built .wasm, or publish it to a registry and name it as the source"
	missing := full + " is not in the repository"
	if c.Build == nil || c.Build.Command == "" {
		return &spinSource{reason: missing + ", and the file does not say how to build it", fix: commit}
	}
	dirs := []string{}
	if d, ok := repoPath(folder, c.Build.Workdir); ok {
		dirs = append(dirs, d)
	}
	if crate, _, ok := strings.Cut(full, "/target/"); ok { // cargo --manifest-path x/Cargo.toml
		dirs = append(dirs, crate)
	}
	has := func(dir string, names ...string) string {
		for _, n := range names {
			if kind, _ := im.repo.kind(ctx, path.Join(dir, n)); kind == "blob" {
				return n
			}
		}
		return ""
	}
	language := ""
	for _, t := range buildTools {
		if t.re.MatchString(c.Build.Command) {
			language = t.language
			break
		}
	}
	for _, d := range dirs {
		entry := ""
		if language != "" {
			entry = has(d, functions.CompileEntries(language)...)
		}
		if entry == "" {
			continue
		}
		if git.Path, git.Entry = d, entry; d == "." {
			git.Path = ""
		}
		return &spinSource{src: git, from: "compiled by Kild from " + path.Join(d, entry),
			check: unread("Kild compiles it with its own " + title(language) + " toolchain and not with the file's build command: it is checked at the first deployment.")}
	}
	for _, d := range dirs {
		out, inside := strings.CutPrefix(full, d+"/")
		if d == "." {
			out, inside = full, true
		}
		if !inside || has(d, "Dockerfile") == "" {
			continue
		}
		b := &functions.Source{Kind: functions.SourceBuild, Repo: git.Repo, Branch: git.Branch, Builder: "dockerfile", Path: out}
		if d != "." {
			b.RootDirectory = d
		}
		return &spinSource{src: b, from: "built with the Dockerfile in " + path.Join(d, "Dockerfile"),
			check: unread("The image it builds has to have the component at " + out + " in its working directory: it is checked at the first deployment.")}
	}
	return &spinSource{reason: missing + ", and Kild cannot build it: it compiles Rust, Go, JavaScript and Python from the folder's own source, and there is no Dockerfile", fix: commit}
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (im *spinImport) urlSource(ctx context.Context, c *spin.Component) *spinSource {
	const download = "download the file yourself, look at it, and upload it to a function"
	if !digestRE.MatchString(c.Source.Digest) {
		return &spinSource{reason: "its source is a download without a sha256 digest, so nothing says that it is the right file", fix: `add digest = "sha256:<64 hex digits>" to the source`}
	}
	u, err := outbound.CheckURL(c.Source.URL, false)
	if err != nil {
		return &spinSource{reason: "its download address cannot be used: " + err.Error(), fix: "correct the url of the source"}
	}
	s := &spinSource{digest: c.Source.Digest, from: "downloaded from " + u.Host}
	fail := func(why, fix string) *spinSource {
		s.reason, s.fix = "downloading it from "+u.Host+" failed: "+why, fix
		return s
	}
	res, err := im.s.guardedGet(ctx, u.String())
	if err != nil {
		fix := "try again, or " + download
		if errors.Is(err, outbound.ErrBlockedAddress) {
			fix = "use a public address, or have an admin add the host to outbound.allowed_hosts"
		}
		return fail(err.Error(), fix)
	}
	defer func() { _ = res.Body.Close() }() // read below
	if res.StatusCode != http.StatusOK {
		return fail("it answered "+res.Status, "check the address")
	}
	if why, fix := im.keep(s, res.Body); why != "" {
		return fail(why, fix)
	}
	im.inspectFile(s, s.file)
	return s
}

// keep writes a download to a file and checks that it is the one the manifest names; else it says why not.
func (im *spinImport) keep(s *spinSource, body io.Reader) (why, fix string) {
	f, err := im.temp()
	if err != nil {
		return err.Error(), "free disk space on the server and try again"
	}
	s.file = f.Name()
	h, limit := sha256.New(), im.limit()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, limit+1))
	err = errors.Join(err, f.Close())
	switch got := "sha256:" + hex.EncodeToString(h.Sum(nil)); {
	case err != nil:
		return err.Error(), "try again"
	case n > limit:
		return fmt.Sprintf("it has more than %d bytes", limit), "build it without debug information, or have an admin raise functions.artifact.max_bytes and the runner's maxArtifactBytes"
	case got != s.digest:
		return "the file is not the one the manifest names (its digest is " + got + ")", "find out why it changed before you trust it, then correct the digest"
	}
	return "", ""
}

var (
	packageRE  = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*):([a-z0-9][a-z0-9-]*)$`)
	registryRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
	prefixRE   = regexp.MustCompile(`^([A-Za-z0-9._-]+/)*$`)
)

func (im *spinImport) packageSource(ctx context.Context, c *spin.Component) *spinSource {
	const write = `write the source like { registry = "ghcr.io", package = "acme:app", version = "1.0.0" }`
	pkg := packageRE.FindStringSubmatch(c.Source.Package)
	switch {
	case c.Source.Registry == "":
		return &spinSource{reason: "its source names no registry: Spin takes the one of the author's own computer", fix: write}
	case !registryRE.MatchString(c.Source.Registry), pkg == nil, c.Source.Version == "":
		return &spinSource{reason: "its registry, package or version is not one Kild can read", fix: write}
	}
	host, prefix, err := im.packageHome(ctx, c.Source.Registry)
	if err != nil {
		return &spinSource{reason: err.Error(), fix: "publish it to an OCI registry"}
	}
	ref := host + "/" + prefix + pkg[1] + "/" + pkg[2] + ":" + strings.ReplaceAll(c.Source.Version, "+", "_")
	s := &spinSource{src: &functions.Source{Kind: functions.SourceOCI, Ref: ref}, from: ref}
	err = im.s.cache.reg.ReadWasm(ctx, ref, im.limit(), func(digest string, r io.Reader) error {
		s.digest = digest // in the plan: a version published again between preview and import is another plan
		im.inspect(r, s)
		return nil
	})
	switch {
	case err == nil:
	case errors.Is(err, registry.ErrLogin):
		s.check = SpinImportCheck{State: checkLogin, Missing: []functions.WitImport{},
			Text: fmt.Sprintf("%s wants a login and Kild has none that works, so the component could not be read and a deployment would fail. An admin adds the login for %s to registry.mirror.logins (Settings → Registry).", host, host)}
	case errors.Is(err, registry.ErrNotFound), errors.Is(err, registry.ErrNotWasm), errors.Is(err, registry.ErrTooLarge):
		s.reason, s.fix = err.Error(), "correct the source in the file, or publish the component again"
	default:
		s.check = unread("It could not be read (" + err.Error() + "): it is checked at the first deployment.")
	}
	return s
}

// packageHome is where a registry keeps its packages: what it says itself, or its own host.
func (im *spinImport) packageHome(ctx context.Context, reg string) (host, prefix string, err error) {
	if h, ok := im.homes[reg]; ok {
		return h[0], h[1], nil
	}
	host = reg
	if res, gerr := im.s.guardedGet(ctx, "https://"+reg+"/.well-known/wasm-pkg/registry.json"); gerr == nil { // most have none
		var m struct {
			Preferred string `json:"preferredProtocol"`
			OCI       struct {
				Registry string `json:"registry"`
				Prefix   string `json:"namespacePrefix"`
			} `json:"oci"`
		}
		derr := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&m)
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK && derr == nil {
			if m.Preferred != "" && m.Preferred != "oci" && m.OCI.Registry == "" {
				return "", "", fmt.Errorf("the registry %s speaks the protocol %s, and Kild pulls from OCI registries", reg, spin.Clean(m.Preferred))
			}
			if registryRE.MatchString(m.OCI.Registry) {
				host = m.OCI.Registry
			}
			if prefixRE.MatchString(m.OCI.Prefix) {
				prefix = m.OCI.Prefix
			}
		}
	}
	im.homes[reg] = [2]string{host, prefix}
	return host, prefix, nil
}

func (im *spinImport) limit() int64 { return im.s.fn.ArtifactLimit(im.caps) }

// readManifest fetches the repository and its spin.toml.
func (im *spinImport) readManifest(ctx context.Context) ([]byte, error) {
	in, limit := im.in.Repository, setSpinMaxBytes.Get(im.s.cfg, config.Instance)
	file := strings.TrimSpace(in.Path)
	if !strings.HasSuffix(file, ".toml") {
		file = path.Join(file, "spin.toml")
	}
	full, ok := repoPath(".", file)
	if !ok {
		return nil, fmt.Errorf("the path %q is not inside the repository: write it like apps/shop/spin.toml", spin.Clean(in.Path))
	}
	im.file = full
	repo, err := im.s.openRepo(ctx, in.URL, in.Branch, im.dir)
	if err != nil {
		return nil, err
	}
	im.repo = repo
	out := filepath.Join(im.dir, "manifest")
	f, err := os.Create(out) //nolint:gosec // a new folder of ours
	if err != nil {
		return nil, err
	}
	err = errors.Join(repo.read(ctx, full, int64(limit), f), f.Close())
	if errors.Is(err, errNoFile) {
		return nil, fmt.Errorf("the repository has no %s: give the folder or path of the spin.toml", full)
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(out) //nolint:gosec // as above
}
