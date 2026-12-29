package static

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
)

// ErrNoRegistry is ImageFilesTo without the embedded registry.
var ErrNoRegistry = errors.New("the image registry is off")

// buildDir is where the build's last stage puts the site's files.
const buildDir = "/kild-static"

// Service is the core's side of static sites: the deploy seams, the
// supervisor of kild static-serve, the sweep.
type Service struct {
	Blobs   *Store
	St      store.Store
	Config  *config.Resolver
	Log     *slog.Logger
	Version string
	Sup     *Supervisor
	// ImageFilesTo reads a build's output (the embedded registry; nil when it is off).
	ImageFilesTo func(ctx context.Context, ref, dir, arch string, lim registry.FileLimits, sink registry.Sink) ([]registry.ImageRef, string, []string, error)
	Now          func() time.Time

	// Needs are deployments somebody may start again although the settings or a
	// site's history do not have them any more: their sites and files stay (D379).
	Needs func(ctx context.Context) ([]*domain.Deployment, error)

	// Counts are kild static-serve's request counts as last read (collect.go).
	Counts Collector

	sweepMu sync.Mutex
	statsMu sync.Mutex
}

// New makes the service over <dataDir>/static and sets the deploy seams.
func New(st store.Store, cfg *config.Resolver, dataDir, version string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	blobs := &Store{Root: filepath.Join(dataDir, "static")}
	s := &Service{Blobs: blobs, St: st, Config: cfg, Log: log.With("area", "static"), Version: version, Now: time.Now}
	s.Sup = &Supervisor{Store: blobs, Version: version, Log: s.Log,
		Addr:       func() string { return SetServeAddr.Get(cfg, config.Instance) },
		Manifests:  func() int { return SetManifestsCache.Get(cfg, config.Instance) },
		CheckEvery: func() time.Duration { return SetServeCheck.Get(cfg, config.Instance) },
		MaxBackoff: func() time.Duration { return SetServeBackoff.Get(cfg, config.Instance) }}
	deploy.StaticFetch = s.plan
	deploy.StaticFetched = s.fetched
	deploy.StaticFiles = FilesOf
	deploy.StaticWithFiles = func(r, from *domain.Resource) *domain.Resource {
		st := StateOf(from)
		if st == nil {
			return r
		}
		out, err := WithState(r, st)
		if err != nil {
			return r
		}
		return out
	}
	deploy.StaticDeploy = s.deploy
	deploy.StaticEndpoint = func() string { return SetServeAddr.Get(cfg, config.Instance) }
	return s
}

// Run supervises kild static-serve and sweeps unused files until ctx ends.
func (s *Service) Run(ctx context.Context) {
	go s.Sup.Run(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(SetSweepEvery.Get(s.Config, config.Instance)):
		}
		if res, err := s.Sweep(ctx); err != nil {
			s.Log.Warn("static sites: cleanup", "err", err)
		} else if res.Removed > 0 || res.SitesRemoved > 0 {
			s.Log.Info("static sites: cleaned up unused files", "files", res.Removed, "bytes", res.FreedBytes, "sites", res.SitesRemoved)
		}
	}
}

// Sweep removes files nothing uses (one environment head read per environment with sites).
func (s *Service) Sweep(ctx context.Context) (SweepResult, error) {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	needed, sets := map[string]bool{}, []string{}
	if s.Needs != nil {
		list, err := s.Needs(ctx)
		if err != nil {
			return SweepResult{}, fmt.Errorf("nothing was removed, because it is not known what going back in time still needs: %w", err)
		}
		for _, d := range list {
			needed[d.EnvironmentID+"/"+d.ResourceID] = true
			sets = append(sets, FilesOf(deploy.ReadSnapshot(d).Resource))
		}
	}
	heads := map[string]*domain.Document{}
	alive := func(env, res string) bool {
		if needed[env+"/"+res] {
			return true
		}
		doc, ok := heads[env]
		if !ok {
			rev, err := s.St.GetRevision(ctx, env, 0)
			switch {
			case err == nil:
				doc = rev.Document
			case !errors.Is(err, store.ErrNotFound):
				return true // can't tell: keep it
			}
			heads[env] = doc
		}
		return doc != nil && doc.Resources[res] != nil && doc.Resources[res].Kind == domain.KindStatic
	}
	return s.Blobs.Sweep(s.Now(), SetSweepGrace.Get(s.Config, config.Instance), s.keepOf(ctx, s.Config), alive, sets...)
}

// keepOf says how many deployments a site keeps by cfg; 0, all of them, when
// its project can't be read right now.
func (s *Service) keepOf(ctx context.Context, cfg *config.Resolver) func(env, res string) int {
	by := map[string]int{}
	return func(env, _ string) int {
		n, ok := by[env]
		if !ok {
			if e, err := s.St.GetEnvironment(ctx, env); err == nil {
				n = SetKeep.Get(cfg, chain(e.ProjectID))
			}
			by[env] = n
		}
		return n
	}
}

// Less says which kept deployments lose their files once the settings are as in now.
func (s *Service) Less(ctx context.Context, now *config.Resolver) ([]keep.Loss, error) {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	was, then := s.keepOf(ctx, s.Config), s.keepOf(ctx, now)
	var left map[string]bool
	var out []keep.Loss
	s.Blobs.sites(func(env, res string) {
		a, b := was(env, res), then(env, res)
		if b == 0 || a != 0 && b >= a {
			return
		}
		if left == nil {
			left = s.Blobs.inUse(s.Now(), then)
		}
		if n, size, oldest := s.Blobs.less(env, res, a, b, left); n > 0 {
			out = append(out, keep.Loss{Env: env, Resource: res, One: "deployment you can roll back to", Many: "deployments you can roll back to", Count: n, Bytes: size, Oldest: oldest})
		}
	})
	return out, ctx.Err()
}

// chain is a project's settings chain.
func chain(projectID string) config.Chain {
	if projectID == "" {
		return config.Instance
	}
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
}

// FileSetOptionsFor are the options a project's file sets are made with.
func (s *Service) FileSetOptionsFor(projectID string) FileSetOptions {
	c := chain(projectID)
	return FileSetOptions{Limits: LimitsOf(s.Config, c), Dotfiles: SetDotfiles.Get(s.Config, c), CompressMin: int64(SetCompressMin.Get(s.Config, c)),
		CompressTypes: strings.Split(SetCompressTypes.Get(s.Config, c), ","), Sniff: s.Blobs.Sniff}
}

// installScript installs a Node project's dependencies with the package
// manager its lock file names; nothing without a package.json.
const installScript = `if [ -f pnpm-lock.yaml ]; then corepack enable && pnpm install --frozen-lockfile; ` +
	`elif [ -f yarn.lock ]; then corepack enable && (yarn install --immutable || yarn install --frozen-lockfile); ` +
	`elif [ -f bun.lock ] || [ -f bun.lockb ]; then npm install -g bun && bun install --frozen-lockfile; ` +
	`elif [ -f package-lock.json ]; then npm ci; ` +
	`elif [ -f package.json ]; then npm install; fi`

// Dockerfile is the one-off build of a site: install, build, check the
// output folder, and copy it into an image of its own.
func Dockerfile(c Config, image string) string {
	out := c.Output()
	var b strings.Builder
	b.WriteString("# Kild: build a static site (D208)\n")
	fmt.Fprintf(&b, "FROM %s AS build\nWORKDIR /site\nCOPY . .\n", firstNonEmpty(strings.TrimSpace(c.BuildImage), image))
	install := strings.TrimSpace(c.InstallCommand)
	if install == "" && strings.TrimSpace(c.BuildCommand) != "" {
		install = installScript
	}
	if install != "" {
		fmt.Fprintf(&b, "RUN %s\n", install)
	}
	if bc := strings.TrimSpace(c.BuildCommand); bc != "" {
		fmt.Fprintf(&b, "RUN %s\n", bc)
	}
	fmt.Fprintf(&b, `RUN test -d "%[1]s" && [ -n "$(ls -A "%[1]s")" ] || { echo "Kild: the output folder %[1]s is missing or empty after the build. Set the site's Settings > Build > Output directory to the folder your build writes (Vite and Astro: dist, Next.js export: out, Create React App and Docusaurus: build, Gatsby and Hugo: public)." >&2; exit 1; }`+"\n", out)
	fmt.Fprintf(&b, "FROM scratch\nCOPY --from=build /site/%s/ %s/\n", strings.TrimSuffix(out, "/"), buildDir)
	return b.String()
}

// plan is deploy.StaticFetch.
func (s *Service) plan(r *domain.Resource) *deploy.FetchPlan {
	if FilesOf(r) != "" {
		return nil
	}
	src := SourceOf(r)
	if src.Repo == "" {
		return nil
	}
	c := ConfigOf(r)
	at := src.Repo + "@" + firstNonEmpty(src.Branch, "its default branch")
	steps := firstNonEmpty(strings.TrimSpace(c.BuildCommand), "no build command")
	return &deploy.FetchPlan{Repo: src.Repo, Branch: src.Branch, Builder: "dockerfile", RootDirectory: c.RootDirectory,
		DockerfileInline: Dockerfile(c, SetBuildImage.Get(s.Config, config.Instance)), Dir: buildDir,
		What: fmt.Sprintf("%s (%s, output %s)", at, steps, c.Output()),
		Hint: ". Fix the build (its log is above), or change the site's Settings > Build (build image, build command, output directory), then deploy again"}
}

// fetched is deploy.StaticFetched: the build's output streamed into the
// store, then a file set.
func (s *Service) fetched(ctx context.Context, snap *deploy.Snapshot, p *deploy.FetchPlan, image string) (*domain.Resource, []string, string) {
	if s.ImageFilesTo == nil {
		return nil, nil, "Kild cannot read the built site: the image registry is off (registry.enabled), so built images cannot be read back. Turn it on, restart Kild, then deploy again."
	}
	o := s.FileSetOptionsFor(snap.ProjectID)
	ctx, cancel := context.WithTimeout(ctx, SetBuildRead.Get(s.Config, config.Instance))
	defer cancel()
	sink := func(r io.Reader) (string, int64, error) {
		h, n, err := s.Blobs.Put(r, "", o.Limits.FileBytes)
		if errors.Is(err, ErrTooLarge) {
			return "", 0, fmt.Errorf("%w: a file is larger than %d bytes (static.file.max_bytes)", registry.ErrTooLarge, o.Limits.FileBytes)
		}
		return h, n, err
	}
	refs, _, skipped, err := s.ImageFilesTo(registry.InProject(ctx, snap.ProjectID), image, p.Dir, firstNonEmpty(snap.Architecture, "amd64"),
		registry.FileLimits{MaxBytes: int(o.Limits.SiteBytes), MaxFiles: o.Limits.Files}, sink)
	var notes []string
	if errors.Is(err, ErrNoRegistry) {
		return nil, nil, "Kild cannot read the built site: the image registry is off (registry.enabled), so built images cannot be read back. Turn it on, restart Kild, then deploy again."
	}
	for _, l := range skipped {
		notes = append(notes, strings.TrimPrefix(l, buildDir+"/")+" is a link: links are not followed, so it is left out")
	}
	c := ConfigOf(snap.Resource)
	switch {
	case errors.Is(err, registry.ErrNoSuchPath):
		return nil, notes, fmt.Sprintf("The build finished, but the output folder %s has no files. Set Settings > Build > Output directory to where the build writes the site, then deploy again.", c.Output())
	case errors.Is(err, registry.ErrTooLarge):
		return nil, notes, fmt.Sprintf("The built site is over a limit: %v. Leave out what the site does not serve (source maps, raw media), or raise static.files.max / static.site.max_bytes / static.file.max_bytes.", err)
	case errors.Is(err, context.DeadlineExceeded):
		return nil, notes, "Copying the built site out of the build image took longer than static.build.read_timeout. Check that the registry is reachable, or raise that setting, then deploy again."
	case err != nil:
		return nil, notes, fmt.Sprintf("Kild could not copy the built site out of the image %s: %v. Check that the image registry is reachable (Settings > Registry), then deploy again.", image, err)
	}
	entries := make([]Entry, 0, len(refs))
	for _, f := range refs {
		entries = append(entries, Entry{Path: "/" + f.Path, Hash: f.Ref, Size: f.Size})
	}
	set, err := s.Blobs.NewFileSet(entries, o)
	var le *LimitError
	if errors.As(err, &le) {
		return nil, notes, "The built site cannot be served: " + le.What + "."
	}
	if err != nil {
		return nil, notes, "Kild could not store the built site: " + err.Error() + ". Check free disk space under the data directory, then deploy again."
	}
	for _, w := range set.Warnings {
		notes = append(notes, w.File+": "+w.Text)
	}
	h, err := s.Blobs.PutJSON(set)
	if err != nil {
		return nil, notes, "Kild could not store the built site's file list: " + err.Error() + ". Check free disk space under the data directory, then deploy again."
	}
	src := SourceOf(snap.Resource)
	r, err := WithState(snap.Resource, &State{FileSet: h, Files: len(set.Files), Bytes: set.Bytes(),
		Origin: Origin{Kind: "build", Repo: src.Repo, Branch: src.Branch, Commit: snap.CommitSha, Image: image, At: s.Now().UTC()}})
	if err != nil {
		return nil, notes, err.Error()
	}
	notes = append(notes, fmt.Sprintf("Stored %d files (%d bytes); unchanged files were stored already", len(set.Files), set.Bytes()))
	return r, notes, ""
}

// SiteOf is how a deployment serves, from the site's settings.
func (s *Service) SiteOf(r *domain.Resource, projectID string) Site {
	c, ch := ConfigOf(r), chain(projectID)
	var dirs []string
	for _, d := range strings.Split(SetImmutableDirs.Get(s.Config, ch), ",") {
		if d = strings.Trim(strings.TrimSpace(d), "/"); d != "" {
			dirs = append(dirs, d)
		}
	}
	return Site{SPA: c.SPA, CleanURLs: c.Clean(), NotFound: c.NotFoundPage(), CacheAssetsMs: SetCacheAssets.Get(s.Config, ch).Milliseconds(), ImmutableDirs: dirs, SourceMaps: c.SourceMaps}
}

// deploy is deploy.StaticDeploy: the manifest, the preview, the pointer, the history.
func (s *Service) deploy(ctx context.Context, d *domain.Deployment, r *domain.Resource) ([]string, string, error) {
	st := StateOf(r)
	if st == nil {
		return nil, "This deployment names no files to serve. Deploy again from a repository, or upload a folder (kild up --static ./dist).", nil
	}
	env, err := s.St.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return nil, "", err
	}
	ch := chain(env.ProjectID)
	m, h, err := s.manifest(st, r, env.ProjectID)
	var me *MissingError
	if errors.As(err, &me) {
		return nil, "The site cannot go live: " + me.Error() + ". The live site is unchanged.", nil
	}
	if err != nil {
		return nil, "", err
	}
	k := Kept{Deployment: d.ID, FileSet: st.FileSet, Manifest: h, At: s.Now().UTC()}
	if err := s.Blobs.Stage(d.EnvironmentID, d.ResourceID, k, SetKeep.Get(s.Config, ch)); err != nil {
		s.Log.Warn("static sites: record a deployment's preview", "deployment", d.ID, "err", err)
	}
	if err := s.Blobs.SetLive(d.EnvironmentID, d.ResourceID, Pointer{Manifest: h, Deployment: d.ID, At: k.At}); err != nil {
		return nil, "", fmt.Errorf("switching the site live: %w", err)
	}
	if err := s.Blobs.Remember(d.EnvironmentID, d.ResourceID, k, SetKeep.Get(s.Config, ch)); err != nil {
		s.Log.Warn("static sites: remember a deployment (its files may be cleaned up early)", "deployment", d.ID, "err", err)
	}
	return WarningLines(m.Warnings), "", nil
}

func (s *Service) manifest(st *State, r *domain.Resource, projectID string) (*Manifest, string, error) {
	ch := chain(projectID)
	return s.Blobs.NewManifest(st.FileSet, s.SiteOf(r, projectID),
		RuleLimits{Redirects: SetRedirectsMax.Get(s.Config, ch), Headers: SetHeadersMax.Get(s.Config, ch)}, s.Now())
}

// Stage makes deployment d's manifest before it goes live, so its preview
// answers while it waits (for approval, or in the queue): the API calls it
// when an upload is committed. A build's deployment goes live right after
// its files are stored and is staged by deploy.
func (s *Service) Stage(d *domain.Deployment, r *domain.Resource, projectID string) error {
	st := StateOf(r)
	if st == nil {
		return nil
	}
	_, h, err := s.manifest(st, r, projectID)
	if err != nil {
		return err
	}
	return s.Blobs.Stage(d.EnvironmentID, d.ResourceID, Kept{Deployment: d.ID, FileSet: st.FileSet, Manifest: h, At: s.Now().UTC()}, SetKeep.Get(s.Config, chain(projectID)))
}

// WarningLines formats warnings for a log: "_redirects line 4: …".
func WarningLines(ws []Warning) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		at := w.File
		if w.Line > 0 {
			at += fmt.Sprintf(" line %d", w.Line)
		}
		out = append(out, at+": "+w.Text)
	}
	return out
}

// Kept is a site's kept deployments by id (in every environment it has).
func (s *Service) KeptOf(env, res string) map[string]Kept {
	list, _ := s.Blobs.History(env, res) // none: nothing kept
	out := map[string]Kept{}
	for _, k := range list {
		out[k.Deployment] = k
	}
	return out
}

// ManifestOf reads a manifest blob.
func (s *Service) ManifestOf(h string) (*Manifest, error) {
	var m Manifest
	if err := s.Blobs.ReadJSON(h, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// FileSetOf reads a file set blob.
func (s *Service) FileSetOf(h string) (*FileSet, error) {
	var f FileSet
	if err := s.Blobs.ReadJSON(h, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// SortedPaths lists a file map's paths in order.
func SortedPaths(m map[string]File) []string {
	out := make([]string, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Commit turns a complete upload into a file set and returns the resource
// state naming it (the API makes the deployment).
func (s *Service) Commit(u *Upload, projectID string) (*State, []Warning, error) {
	o := s.FileSetOptionsFor(projectID)
	for _, e := range u.Entries {
		if !s.Blobs.Has(e.Hash) {
			missing, _ := s.Blobs.Missing(u, nil)
			return nil, nil, &MissingError{Paths: missingPaths(u, missing)}
		}
	}
	set, err := s.Blobs.NewFileSet(append([]Entry(nil), u.Entries...), o)
	if err != nil {
		return nil, nil, err
	}
	h, err := s.Blobs.PutJSON(set)
	if err != nil {
		return nil, nil, err
	}
	return &State{FileSet: h, Files: len(set.Files), Bytes: set.Bytes(),
		Origin: Origin{Kind: "upload", Upload: u.ID, By: u.By, At: s.Now().UTC()}}, set.Warnings, nil
}

func missingPaths(u *Upload, hashes []string) []string {
	want := map[string]bool{}
	for _, h := range hashes {
		want[h] = true
	}
	var out []string
	for _, e := range u.Entries {
		if want[e.Hash] {
			out = append(out, e.Path)
		}
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
