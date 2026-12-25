package cibuild

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	"github.com/lu2000luk/kild/plugins/builder/internal/runs"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// State is where a followed run stands.
type State int

const (
	Waiting State = iota // queued or running: poll again
	Success              // finished and kept what to deploy
	Done                 // finished without success: the deployment is skipped
)

// Query is what a build follows: a commit, its branch, and the job (GitLab)
// or workflow (Forgejo) whose artifacts it deploys, {arch} filled in.
type Query struct {
	SHA, Branch, Name, Arch string
	Artifact                string // the artifact's name, {arch} filled; empty: the only one
}

// Run is the CI run a build follows.
type Run struct {
	ID      string // the forge's id of the pipeline or run
	Label   string // "pipeline #12", "build.yml run #7"
	Status  string // the forge's own word
	State   State
	Why     string // for Done: why there is nothing to deploy, and the fix
	URL     string // the pipeline or run page
	JobURL  string // the job's page, when the forge has one
	SHA     string
	Created time.Time
	Data    any // the forge's own record
}

// Artifact is one downloadable archive.
type Artifact struct {
	Name    string
	Size    int64  // 0: unknown
	Digest  string // "sha256:<hex>" when the forge announces one
	Expired bool
	URL     string
}

// Forge is one CI system's API, scoped to one repository.
type Forge interface {
	// Poll looks the run up: cur is the one found before (nil at first).
	// Nil and no error: nothing has started for the commit yet.
	Poll(ctx context.Context, q Query, cur *Run) (*Run, error)
	// Artifacts lists what a finished run kept; an error wrapping
	// ErrExpired skips the deployment.
	Artifacts(ctx context.Context, r *Run, q Query) ([]Artifact, error)
	// Download fetches one artifact to dst and returns its SHA-256.
	Download(ctx context.Context, a *Artifact, dst string, limit int64) (string, error)
	// Log returns the run's log from offset on (at most limit bytes); a nil
	// slice and no error when the forge offers none.
	Log(ctx context.Context, r *Run, offset, limit int64) ([]byte, error)
	// Cancel cancels the run on the forge.
	Cancel(ctx context.Context, r *Run) error
	// Latest is Detect's view: the newest successful runs on a branch, one
	// per name (job or workflow) that kept artifacts.
	Latest(ctx context.Context, q Query) (map[string]*Run, error)
	// Repo is the repository's name, to rank executables.
	Repo() string
}

// Driver is what makes a builder of a forge.
type Driver struct {
	ID, DisplayName, Icon, Description, DocsURL string
	Forge, CI                                   string // "GitLab", "GitLab CI"
	// Name is the option naming what to follow ("job", "workflow"), and
	// NameHelp the fix when it is missing.
	Name, NameHelp string
	Schema         []byte
	// Connect reaches the forge for a repository (a version check belongs here).
	Connect func(ctx context.Context, c *Config, git *builderv1.GitSource, log func(string)) (Forge, error)
}

// New makes the plugin of a driver.
func New(d Driver) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		dir := ""
		if env.StateDir != "" {
			dir = filepath.Join(env.StateDir, "builds")
		}
		b := &Builder{d: d, env: env, runs: runs.New(runs.Options{Dir: dir})}
		return &sdk.Plugin{
			Info: sdk.Info{
				ID: d.ID, Kind: "builder", Version: "0.1.0", DisplayName: d.DisplayName, Icon: d.Icon, Description: d.Description, DocsURL: d.DocsURL,
				Contracts: map[string][]string{"builder": {"1.0"}}, InstanceSchema: d.Schema, ConfigVersion: 1, LiveReload: true,
			},
			Configure: func(_ context.Context, raw json.RawMessage) error {
				raw, err := bk.WithDefaults(d.Schema, raw)
				if err != nil {
					return err
				}
				var probe Config
				if err := json.Unmarshal(raw, &probe); err != nil {
					return err
				}
				if _, err := caPool(probe.CACert); err != nil {
					return err
				}
				c, err := b.cfg.Set(raw)
				if err != nil {
					return err
				}
				b.runs.Tune(time.Duration(c.KeepResultsHours)*time.Hour, time.Duration(c.DetachGraceSeconds)*time.Second)
				return nil
			},
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(builderv1connect.NewBuilderServiceHandler(b, opts...))
			},
			Close: b.runs.Close,
		}, nil
	}
}

// Builder serves the builder contract for one driver.
type Builder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	d    Driver
	env  *sdk.Env
	cfg  sdk.Config[Config]
	runs *runs.Manager
}

// options are the resource's settings: Detect's proposals overridden by the request's own.
type options struct{ Name, Artifact, Executable, Args, Branch, BaseImage, Port string }

func (b *Builder) optionsOf(plan *builderv1.Plan, req map[string]string) options {
	m := maps.Clone(plan.GetOptions())
	if m == nil {
		m = map[string]string{}
	}
	maps.Copy(m, req)
	g := func(k string) string { return strings.TrimSpace(m[k]) }
	return options{Name: g(b.d.Name), Artifact: g("artifact"), Executable: strings.TrimPrefix(strings.TrimLeft(g("executable"), "/"), "./"),
		Args: m["args"], Branch: g("branch"), BaseImage: g("baseImage"), Port: g("port")}
}

func (b *Builder) target(req []string) artifact.Platform {
	if len(req) > 0 {
		return artifact.ParsePlatform(req[0])
	}
	ok := b.cfg.Get().Platforms
	if host := "linux/" + runtime.GOARCH; slices.Contains(ok, host) || len(ok) == 0 {
		return artifact.ParsePlatform(host)
	}
	return artifact.ParsePlatform(ok[0])
}

func (b *Builder) GetCapabilities(context.Context, *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: &builderv1.Capabilities{
		Languages: []string{"binary"}, Platforms: b.cfg.Get().Platforms, Detect: true}}), nil
}

func (b *Builder) validate(req *builderv1.BuildRequest) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(p, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	if req == nil {
		bad("", "required", "a build request is required")
		return d
	}
	switch src := req.GetSource(); {
	case src == nil:
		bad("/source", "required", b.d.ID+" needs the repository's git source on "+b.d.Forge)
	case src.GetGit() == nil:
		bad("/source", "unsupported", b.d.ID+" deploys what "+b.d.CI+" built for a commit, so it needs a git source; an uploaded archive can't be used (pick another builder)")
	}
	o := b.optionsOf(req.GetPlan(), req.GetOptions())
	if o.Name == "" {
		bad("/options/"+b.d.Name, "required", b.d.NameHelp)
	}
	if o.Port != "" {
		if n, err := strconv.ParseUint(o.Port, 10, 16); err != nil || n == 0 {
			bad("/options/port", "invalid", fmt.Sprintf("port %q must be a number from 1 to 65535", o.Port))
		}
	}
	if _, err := artifact.SplitArgs(o.Args); err != nil {
		bad("/options/args", "invalid", err.Error())
	}
	if o.BaseImage != "" {
		if _, _, _, err := artifact.ParseRef(o.BaseImage); err != nil {
			bad("/options/baseImage", "invalid", err.Error())
		}
	}
	if o.Executable != "" && !filepath.IsLocal(filepath.FromSlash(o.Executable)) {
		bad("/options/executable", "invalid", fmt.Sprintf("executable %q must be a path inside the artifact, such as bin/server", o.Executable))
	}
	ok := b.cfg.Get().Platforms
	for i, p := range req.Platforms {
		if !slices.Contains(ok, p) {
			bad(fmt.Sprintf("/platforms/%d", i), "unsupported", p+" is not accepted here; this builder accepts "+strings.Join(ok, ", ")+" (platforms setting)")
		}
	}
	if len(req.Platforms) > 1 {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/platforms", Code: "single", Message: b.d.ID + " makes one platform per build; it builds " + req.Platforms[0]})
	}
	if req.ImageRef != "" {
		if _, _, tag, err := bk.SplitRef(req.ImageRef); err != nil {
			bad("/imageRef", "invalid", err.Error())
		} else if strings.HasPrefix(tag, "@") {
			bad("/imageRef", "invalid", "the image reference must end in a tag, not a digest")
		}
	}
	return d
}

func (b *Builder) Validate(_ context.Context, req *connect.Request[builderv1.ValidateRequest]) (*connect.Response[builderv1.ValidateResponse], error) {
	return connect.NewResponse(&builderv1.ValidateResponse{Diagnostics: b.validate(req.Msg.Request)}), nil
}

func (b *Builder) registry() *artifact.Registry {
	c := b.cfg.Get()
	return &artifact.Registry{HTTP: &http.Client{}, UA: "kild-" + strings.ReplaceAll(b.d.ID, "/", "-"),
		Insecure: func(host string) bool {
			return (host == c.Registry && c.RegistryInsecure) || slices.Contains(c.InsecureRegistries, host)
		},
		Creds: func(host string) (string, string) {
			if host == c.Registry {
				return c.RegistryUsername, c.RegistryPassword
			}
			return "", ""
		}}
}

// scratch makes a fresh work directory.
func (b *Builder) scratch(kind string) (string, error) {
	base := b.cfg.Get().WorkDir
	if base == "" {
		base = b.env.StateDir
	}
	if base == "" {
		base = filepath.Join(os.TempDir(), "kild-"+strings.ReplaceAll(b.d.ID, "/", "-"))
	}
	base = filepath.Join(base, kind)
	if err := os.MkdirAll(base, 0o750); err != nil {
		return "", fmt.Errorf("create %s: %w. Check the disk and its permissions, or set workDir", base, err)
	}
	return os.MkdirTemp(base, "")
}

func (b *Builder) limits() artifact.Limits {
	c := b.cfg.Get()
	return artifact.Limits{MaxBytes: int64(c.MaxExtractedMB) << 20, MaxFiles: c.MaxFiles}
}

// branchOf is the branch to follow: the option, else refs/heads/<branch>.
func branchOf(o options, git *builderv1.GitSource) string {
	if o.Branch != "" {
		return o.Branch
	}
	if br, ok := strings.CutPrefix(git.GetRef(), "refs/heads/"); ok {
		return br
	}
	return ""
}

// ShortSHA is the first seven characters of a commit.
func ShortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// findExecutables lists the ELF executables in a tree, best first: the one
// named like the repository, then those nearest the root (as b/gh).
func findExecutables(dir, repoName string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || strings.Contains(d.Name(), ".so") || !artifact.IsELF(p) {
			return nil
		}
		if bin, err := artifact.InspectELF(p); err == nil && bin.Arch != "" {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	rank := func(s string) int {
		r := strings.Count(s, "/") * 2
		if !strings.EqualFold(strings.TrimSuffix(path.Base(s), path.Ext(s)), repoName) {
			r += 100
		}
		return r
	}
	slices.SortStableFunc(out, func(a, b string) int { return rank(a) - rank(b) })
	return out
}

// topEntries lists up to n entries at the root of a tree, for "not found" messages.
func topEntries(dir string, n int) string {
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) == 0 {
		return "nothing"
	}
	var out []string
	for _, e := range ents {
		if len(out) == n {
			out = append(out, fmt.Sprintf("and %d more", len(ents)-n))
			break
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out = append(out, name)
	}
	return strings.Join(out, ", ")
}

func baseFor(c *Config, bin *artifact.Binary) (string, string) {
	switch {
	case bin.Static:
		return artifact.BaseOn(c.StaticBase, bin.Arch), "statically linked"
	case bin.Libc == "musl":
		return c.MuslBase, "dynamically linked against musl (" + bin.Interpreter + ")"
	}
	return artifact.BaseOn(c.GlibcBase, bin.Arch), "dynamically linked against glibc (" + bin.Interpreter + ")"
}

func (b *Builder) steps(name string) []*builderv1.Step {
	return []*builderv1.Step{
		{Id: "run", Name: "wait for " + name + " on " + b.d.CI},
		{Id: "artifact", Name: "download the artifacts"},
		{Id: "inspect", Name: "inspect the executable"},
		{Id: "image", Name: "assemble and push the image"},
	}
}

func listOr(s []string, none string) string {
	if len(s) == 0 {
		return none
	}
	return strings.Join(s, ", ")
}

func ports(o options) []uint32 {
	if n, err := strconv.ParseUint(o.Port, 10, 16); err == nil && n > 0 {
		return []uint32{uint32(n)}
	}
	return nil
}

// archVariants are the spellings of an architecture in names.
var archVariants = map[string][]string{"amd64": {"amd64", "x86_64", "x64"}, "arm64": {"arm64", "aarch64"}, "riscv64": {"riscv64"}}

func hasArch(name, arch string) bool {
	n := strings.ToLower(name)
	for _, v := range archVariants[arch] {
		if strings.Contains(n, v) {
			return true
		}
	}
	return false
}
