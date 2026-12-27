package functions

// Function sources (D121): a function's code is typed in the Code tab
// (manual), or fetched at every deploy from a repository (git: a file or a
// folder) or from a build of one (build: a file or folder of the built
// image). Both fetches are builds through the services' build path, so
// private repositories, uploads and every source provider work the same, and
// a push to the branch redeploys the function (core/build reads
// spec.function.source). The fetched files are written into the deployment's
// snapshot (spec.function.files, entry and origin), so each deployment keeps
// the exact code it ran: rollbacks, a runner that lost the function and the
// Code tab's read-only view all use it.
//
// A runner that takes compiled components (f/wasm, artifact.go) gets the .wasm
// file of a git or build source, or one pulled from an OCI registry (oci), or
// what the function's own files compile to (compile.go); the snapshot then
// names it by digest (spec.function.artifact).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Source kinds.
const (
	SourceManual = "manual"
	SourceGit    = "git"
	SourceBuild  = "build"
	SourceOCI    = "oci"
)

// fetchDir is where a git fetch's inline Dockerfile copies the path.
const fetchDir = "/kild-function"

var (
	SetSourceMaxFiles = config.NewInt("functions.source.max_files", 200, config.Range(1, 10_000), config.GroupOf("Functions"),
		config.Desc("Fetched files", "The most files a function may take from a repository or a build. Point the source at the folder the function needs (dist, not the whole project)."))
	SetSourceEntries = config.NewString("functions.source.entry_names", "index.ts,index.js,index.mjs,main.ts,main.js,mod.ts,worker.ts,worker.js,_worker.js", scoped, config.GroupOf("Functions"),
		config.Desc("Entry file names", "Comma-separated. When a function fetched from a repository or a build sets no entry and has several files, the first of these that exists is the entry."))
	SetSourceReadTimeout = config.NewDuration("functions.source.read_timeout", 2*time.Minute, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf("Functions"), config.IsAdvanced(),
		config.Desc("Reading built code", "How long reading a function's code out of the image its fetch built, or pulling its component from a registry, may take (the build itself is bound by deploy.build.timeout)."))
)

// Source is where a function's code comes from.
type Source struct {
	Kind          string `json:"kind,omitempty" enum:"manual,git,build,oci," doc:"manual (default): the files, edited in the Code tab, or the uploaded component (f/wasm). git: a file or folder of a repository, fetched at every deploy. build: the repository is built by a builder (b/*) and a file or folder of the result is the code. oci: a WebAssembly component pulled from a registry at every deploy (f/wasm). A push to the branch redeploys git and build functions."`
	Ref           string `json:"ref,omitempty" doc:"oci: the component's reference, ghcr.io/owner/name:tag or …@sha256:<digest>. Each deployment keeps the digest the tag had."`
	Repo          string `json:"repo,omitempty" doc:"git, build: the repository, as source providers name it (github.com/owner/name) or a clone URL. Private repositories need a source provider that reaches them (Settings → Components → g/github)."`
	Branch        string `json:"branch,omitempty" doc:"Empty: the repository's default branch."`
	Path          string `json:"path,omitempty" doc:"git: the file or folder in the repository (empty: its root), e.g. workers/hello.ts. build: the file or folder in the built image, relative to its working directory (dist/worker.js) or absolute (/app/dist)."`
	Entry         string `json:"entry,omitempty" doc:"The entry file among the fetched files (relative to the path). Empty: the only file, or the first of functions.source.entry_names; f/wasm: the only .wasm file, or for source files in a language Kild compiles, src/main.rs, main.go, function.ts, main.py and the like."`
	Builder       string `json:"builder,omitempty" enum:"auto,dockerfile,buildpacks,nixpacks," doc:"build: the builder, as a service's Builder setting (empty or auto: the default builder)."`
	RootDirectory string `json:"rootDirectory,omitempty" doc:"build: the folder the build runs in (monorepos)."`
	AutoDeploy    *bool  `json:"autoDeploy,omitempty" doc:"git, build: a push to the branch redeploys the function (default true). git sources redeploy only when the push changes the path."`
}

// Origin is where a deployment's files came from: Kild writes it on the
// deployment's copy of the spec when it fetches them.
type Origin struct {
	Kind      string    `json:"kind" enum:"git,build,oci"`
	Repo      string    `json:"repo,omitempty"`
	Ref       string    `json:"ref,omitempty" doc:"oci: as the source names it."`
	Branch    string    `json:"branch,omitempty"`
	Commit    string    `json:"commit,omitempty" doc:"The pushed commit; empty for a deploy from the dashboard (the branch's head then)."`
	Path      string    `json:"path,omitempty" doc:"As the source names it."`
	Image     string    `json:"image,omitempty" doc:"The image the fetch built; oci: the reference with the digest that was pulled."`
	FetchedAt time.Time `json:"fetchedAt"`
}

// Fetched reports whether sp takes its code from a repository, a build or a registry.
func (sp *Spec) Fetched() bool {
	return sp.Source != nil && (sp.Source.Kind == SourceGit || sp.Source.Kind == SourceBuild || sp.Source.Kind == SourceOCI)
}

// SourceRepo is the repository a fetched function follows ("" for manual and oci).
func SourceRepo(sp *Spec) string {
	if !sp.Fetched() || sp.Source.Kind == SourceOCI {
		return ""
	}
	return sp.Source.Repo
}

// checkSource validates the source; Check calls it.
func (sp *Spec) checkSource() error {
	s := sp.Source
	if s == nil {
		return nil
	}
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: source: "+format, append([]any{store.ErrInvalid}, a...)...)
	}
	switch s.Kind {
	case "", SourceManual:
		return nil
	case SourceOCI:
		if s.Ref == "" || strings.TrimSpace(s.Ref) != s.Ref {
			return bad("name the component to pull, like ghcr.io/owner/name:1.0 (without spaces)")
		}
		if s.Repo != "" {
			return bad("repo belongs to git and build sources; an oci source has only ref")
		}
		return nil
	case SourceGit, SourceBuild:
	default:
		return bad("kind %q is not manual, git, build or oci", s.Kind)
	}
	if strings.TrimSpace(s.Repo) == "" {
		return bad("pick the repository the code comes from (github.com/owner/name)")
	}
	switch s.Builder {
	case "", "auto", "dockerfile", "buildpacks", "nixpacks":
	default:
		return bad("builder %q is not auto, dockerfile, buildpacks or nixpacks", s.Builder)
	}
	if strings.ContainsAny(s.Path, "*?[\\\n\"") || strings.ContainsAny(s.RootDirectory, "*?[\\\n\"") {
		return bad("the path %q has a character paths cannot have here (* ? [ \\ \" or a line break): name the file or folder itself", s.Path+s.RootDirectory)
	}
	p := strings.Trim(s.Path, "/")
	if s.Kind == SourceGit && (p == ".." || strings.HasPrefix(p, "../") || path.Clean("/"+p) != "/"+p && p != "") {
		return bad("path %q is not a clean path in the repository: write it like workers/hello.ts (no ..)", s.Path)
	}
	if s.Kind == SourceBuild && strings.TrimSpace(s.Path) == "" {
		return bad("name the file or folder of the build's result that is the function, e.g. dist/worker.js or dist")
	}
	if s.Entry != "" && (strings.HasPrefix(s.Entry, "/") || path.Clean(s.Entry) != s.Entry || strings.HasPrefix(s.Entry, "../")) {
		return bad("entry %q is not a clean relative path: write it like index.ts or src/main.ts", s.Entry)
	}
	return nil
}

// plan is the deploy seam deploy.FetchFunction: nil when r's code is in
// the snapshot (manual, or fetched already).
func plan(r *domain.Resource) *deploy.FetchPlan {
	sp := Of(r)
	if !sp.Fetched() || sp.Origin != nil {
		return nil
	}
	s := sp.Source
	if s.Kind == SourceOCI {
		return &deploy.FetchPlan{Pull: true, What: s.Ref}
	}
	at := s.Repo + "@" + firstNonEmpty(s.Branch, "its default branch")
	p := &deploy.FetchPlan{Repo: s.Repo, Branch: s.Branch}
	if s.Kind == SourceGit {
		from := strings.Trim(s.Path, "/")
		if from == "" {
			from = "."
		}
		args, _ := json.Marshal([]string{from, fetchDir + "/"})
		p.DockerfileInline = "# Kild: fetch a function's code (D121)\nFROM scratch\nCOPY " + string(args) + "\n"
		p.Builder, p.Dir = "dockerfile", fetchDir
		p.What = firstNonEmpty(strings.Trim(s.Path, "/"), "the root") + " of " + at
		p.Hint = fmt.Sprintf(". Kild copies %s of %s with a one-line build: check that the path exists on that branch (it is relative to the repository root), "+
			"and that Kild can reach the repository (a private one needs a source provider that reaches it: Settings → Components → g/github). Fix it in the function's Settings → Source, then redeploy",
			firstNonEmpty(strings.Trim(s.Path, "/"), "the root"), at)
		return p
	}
	if s.Builder != "auto" {
		p.Builder = s.Builder
	}
	p.RootDirectory, p.Dir = s.RootDirectory, s.Path
	p.What = s.Path + " of the build of " + at
	p.Hint = fmt.Sprintf(". Kild builds %s and takes %s from the result: fix the build (its log is above) or pick another builder in the function's Settings → Source, then redeploy", at, s.Path)
	return p
}

// plan is the package's plan, or a compile (compile.go) when the runner takes
// components and the function is source files.
func (s *Service) plan(r *domain.Resource) *deploy.FetchPlan {
	sp := Of(r)
	if sp.Artifact != nil || !sp.Compiled() {
		return plan(r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runner, err := s.Runner(ctx, nil, nil, r)
	if err == nil {
		var caps *functionv1.Capabilities
		if caps, err = s.lastCaps(ctx, runner); err == nil && !caps.GetArtifacts() {
			return nil // a runner of files, with the preset of an earlier one
		}
	}
	return &deploy.FetchPlan{Compile: true, What: sp.Entry} // with an error too: fetched explains it
}

// fetched is the deploy seam deploy.FetchedFunction.
func (s *Service) fetched(ctx context.Context, snap *deploy.Snapshot, p *deploy.FetchPlan, image string) (*domain.Resource, []string, string) {
	if s.ImageFiles == nil || s.Artifacts == nil {
		return nil, nil, "Kild cannot read the fetched code: the image registry is off (registry.enabled), so built images cannot be read back. Turn it on, restart Kild, then redeploy."
	}
	sp := Of(snap.Resource)
	runner, err := s.Runner(ctx, nil, nil, snap.Resource)
	if err != nil {
		return nil, nil, sentence(invalid(err)) + "."
	}
	caps, err := s.Capabilities(ctx, runner)
	if err != nil {
		return nil, nil, sentence(err.Error()) + ". Check it in Settings → Components, then redeploy."
	}
	if err := checkRunner(caps, sp); err != nil {
		return nil, nil, sentence(invalid(err)) + "."
	}
	if p.Compile {
		if !caps.GetArtifacts() {
			return snap.Resource, nil, ""
		}
		return s.compileFetched(ctx, caps, snap, p, sp, *sp)
	}
	maxBytes, maxFiles := SetFilesMax.Get(s.Config, config.Instance), SetSourceMaxFiles.Get(s.Config, config.Instance)
	limits := "functions.files.max_bytes / functions.source.max_files"
	if caps.GetArtifacts() {
		maxBytes, limits = int(s.ArtifactLimit(caps)), "functions.artifact.max_bytes / functions.source.max_files"
	}
	whole := ctx
	ctx, cancel := context.WithTimeout(ctx, SetSourceReadTimeout.Get(s.Config, config.Instance))
	defer cancel()
	if p.Pull {
		return s.fetchedArtifact(ctx, caps, snap, p.ResourceID, nil, nil)
	}
	arch := firstNonEmpty(snap.Architecture, "amd64")
	got, abs, skipped, err := s.ImageFiles(registry.InProject(ctx, snap.ProjectID), image, p.Dir, arch, registry.FileLimits{MaxBytes: maxBytes, MaxFiles: maxFiles})
	var notes []string
	for _, l := range skipped {
		notes = append(notes, l+" is a link: links are not followed, so it is left out")
	}
	switch {
	case errors.Is(err, registry.ErrNoSuchPath):
		if sp.Source.Kind == SourceGit {
			return nil, notes, fmt.Sprintf("%s is empty: no files to run. Put the function's code there, or point Settings → Source → Path at the file or folder that has it, then redeploy.", p.What)
		}
		return nil, notes, fmt.Sprintf("The build finished, but its result has nothing at %s (%s in the image). Check where the build writes its output (e.g. dist/ under the image's working directory) and set Settings → Source → Path to it, then redeploy.", sp.Source.Path, abs)
	case errors.Is(err, registry.ErrTooLarge):
		return nil, notes, fmt.Sprintf("%s is too large to be a function's code: %v. Point the source at the folder the function needs (its built output, not the whole project), or raise %s.", p.What, err, limits)
	case errors.Is(err, context.DeadlineExceeded):
		return nil, notes, "Reading the code out of the built image took longer than functions.source.read_timeout. Check that the registry is reachable, or raise that setting, then redeploy."
	case err != nil:
		return nil, notes, fmt.Sprintf("Kild could not read the code out of the built image %s: %v. Check that the image registry is reachable (Settings → Registry), then redeploy.", image, err)
	}
	if caps.GetArtifacts() {
		if src := s.repoSource(sp, got); src != nil {
			if err := src.Check(SetFilesMax.Get(s.Config, config.Instance)); err != nil {
				return nil, notes, fmt.Sprintf("The fetched code cannot be compiled: %s. Point Settings → Source → Path at the function's own folder, then redeploy.", strings.TrimSuffix(invalid(err), "."))
			}
			out := *sp
			out.Files, out.Entry = nil, ""
			out.Origin = &Origin{Kind: sp.Source.Kind, Repo: sp.Source.Repo, Branch: sp.Source.Branch, Commit: snap.CommitSha, Path: sp.Source.Path, FetchedAt: time.Now().UTC()}
			r, more, fail := s.compileFetched(whole, caps, snap, p, src, out)
			return r, append(notes, more...), fail
		}
		return s.fetchedArtifact(ctx, caps, snap, p.ResourceID, got, notes)
	}
	files := make([]File, 0, len(got))
	for _, f := range got {
		files = append(files, FileOf(f.Path, f.Content)) // binary files (a .wasm module) are kept, base64
	}
	entry, err := pickEntry(files, sp.Source.Entry, strings.Split(SetSourceEntries.Get(s.Config, config.Instance), ","))
	if err != nil {
		return nil, notes, "The fetched code has no entry file: " + err.Error() + ". Set it in Settings → Source → Entry, then redeploy."
	}
	out := *sp
	out.Files, out.Entry = files, entry
	out.Origin = &Origin{Kind: sp.Source.Kind, Repo: sp.Source.Repo, Branch: sp.Source.Branch, Commit: snap.CommitSha, Path: sp.Source.Path, Image: image, FetchedAt: time.Now().UTC()}
	if err := out.Check(maxBytes); err != nil {
		return nil, notes, fmt.Sprintf("The fetched code cannot be a function: %s.", strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": "))
	}
	return withSpec(snap.Resource, &out, notes)
}

// withSpec is fetched's answer: a copy of r with sp as its spec.function.
func withSpec(r *domain.Resource, sp *Spec, notes []string) (*domain.Resource, []string, string) {
	var out domain.Resource
	raw, _ := json.Marshal(r)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, notes, err.Error()
	}
	if err := Put(&out, sp); err != nil {
		return nil, notes, err.Error()
	}
	return &out, notes, ""
}

// pickEntry is the entry file of fetched files: the one asked for, the only
// file, or the first of names that exists.
func pickEntry(files []File, want string, names []string) (string, error) {
	has := map[string]bool{}
	list := make([]string, 0, len(files))
	var text []string // the entry is code: binary files never are
	for _, f := range files {
		has[f.Path] = true
		list = append(list, f.Path)
		if !f.Binary() {
			text = append(text, f.Path)
		}
	}
	if len(list) > 8 {
		list = append(list[:8], fmt.Sprintf("and %d more", len(files)-8))
	}
	switch {
	case len(text) == 0:
		return "", errors.New("no text files were fetched (an entry is a .ts or .js file), so there is nothing to run")
	case want != "" && has[want]:
		return want, nil
	case want != "":
		return "", fmt.Errorf("the entry file %s is not among the fetched files (%s)", want, strings.Join(list, ", "))
	case len(text) == 1:
		return text[0], nil
	}
	for _, n := range names {
		if n = strings.TrimSpace(n); has[n] {
			return n, nil
		}
	}
	return "", fmt.Errorf("several files were fetched (%s) and none is named like an entry file (functions.source.entry_names): say which one exports the handlers", strings.Join(list, ", "))
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
