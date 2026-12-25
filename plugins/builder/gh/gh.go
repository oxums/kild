// Package gh is b/gh (D9): deploy what a GitHub Actions workflow built. It
// waits for the workflow run of the commit, skips the deployment when the run
// failed, downloads the artifact the run uploaded, checks the executable's
// architecture and linkage, and assembles an OCI image on a matching base
// without BuildKit (docs/07-build-and-source.md, "b/gh").
//
// Artifacts from fork pull requests are untrusted code; the core's fork
// policy decides whether such a build is requested at all.
package gh

import (
	"context"
	"encoding/json"
	"errors"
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

const ID = "b/gh"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	APIURL                 string   `json:"apiURL"`
	Token                  string   `json:"token"`
	PollIntervalSeconds    int      `json:"pollIntervalSeconds"`
	RunAppearSeconds       int      `json:"runAppearSeconds"`
	WaitTimeoutSeconds     int      `json:"waitTimeoutSeconds"`
	RequestTimeoutSeconds  int      `json:"requestTimeoutSeconds"`
	RetryLimit             int      `json:"retryLimit"`
	DownloadTimeoutSeconds int      `json:"downloadTimeoutSeconds"`
	BuildTimeoutSeconds    int      `json:"buildTimeoutSeconds"`
	MaxArtifactMB          int      `json:"maxArtifactMB"`
	MaxExtractedMB         int      `json:"maxExtractedMB"`
	MaxFiles               int      `json:"maxFiles"`
	DetectDownloadMB       int      `json:"detectDownloadMB"`
	DetectWorkflows        int      `json:"detectWorkflows"`
	StaticBase             string   `json:"staticBase"`
	GlibcBase              string   `json:"glibcBase"`
	MuslBase               string   `json:"muslBase"`
	AppDir                 string   `json:"appDir"`
	BaseViaMirror          bool     `json:"baseViaMirror"`
	MirrorPrefix           string   `json:"mirrorPrefix"`
	InsecureRegistries     []string `json:"insecureRegistries"`
	Registry               string   `json:"registry"`
	RegistryInsecure       bool     `json:"registryInsecure"`
	RegistryUsername       string   `json:"registryUsername"`
	RegistryPassword       string   `json:"registryPassword"`
	Platforms              []string `json:"platforms"`
	WorkDir                string   `json:"workDir"`
	KeepResultsHours       int      `json:"keepResultsHours"`
	DetachGraceSeconds     int      `json:"detachGraceSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "GitHub Actions artifacts",
  "properties": {
    "apiURL": {"type": "string", "default": "", "title": "API URL",
      "description": "GitHub's REST API. Empty: https://api.github.com for github.com, https://<host>/api/v3 for GitHub Enterprise Server.", "x-ui": {"group": "GitHub", "order": 1, "placeholder": "https://api.github.com"}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Token",
      "description": "Used only for repositories not connected through the GitHub App (g/github), whose short-lived tokens are preferred. Needs actions: read and contents: read.", "x-ui": {"group": "GitHub", "order": 2, "widget": "password"}},
    "requestTimeoutSeconds": {"type": "integer", "default": 30, "minimum": 1, "maximum": 600, "title": "Request timeout", "x-ui": {"group": "GitHub", "order": 3, "unit": "s", "advanced": true}},
    "retryLimit": {"type": "integer", "default": 5, "minimum": 0, "maximum": 100, "title": "Retries while waiting",
      "description": "Failed GitHub requests in a row tolerated while waiting for a run (network blips) before the build fails.", "x-ui": {"group": "GitHub", "order": 4, "advanced": true}},
    "pollIntervalSeconds": {"type": "integer", "default": 10, "minimum": 1, "maximum": 3600, "title": "Poll interval",
      "description": "How often Kild asks GitHub about the workflow run it waits for.", "x-ui": {"group": "Waiting for CI", "order": 10, "unit": "s"}},
    "runAppearSeconds": {"type": "integer", "default": 600, "minimum": 1, "maximum": 86400, "title": "Wait for the run to start",
      "description": "A commit with no workflow run after this fails the build (the workflow may not run on this branch).", "x-ui": {"group": "Waiting for CI", "order": 11, "unit": "s"}},
    "waitTimeoutSeconds": {"type": "integer", "default": 7200, "minimum": 10, "maximum": 604800, "title": "Wait for the run to finish",
      "description": "Longest Kild waits for a workflow run to complete.", "x-ui": {"group": "Waiting for CI", "order": 12, "unit": "s"}},
    "maxArtifactMB": {"type": "integer", "default": 2048, "minimum": 1, "maximum": 1048576, "title": "Largest artifact", "x-ui": {"group": "Artifact", "order": 20, "unit": "MB"}},
    "maxExtractedMB": {"type": "integer", "default": 8192, "minimum": 1, "maximum": 1048576, "title": "Largest unpacked artifact",
      "description": "Protects the disk from archives that unpack to far more than they weigh.", "x-ui": {"group": "Artifact", "order": 21, "unit": "MB"}},
    "maxFiles": {"type": "integer", "default": 100000, "minimum": 1, "maximum": 10000000, "title": "Most files in an artifact", "x-ui": {"group": "Artifact", "order": 22, "advanced": true}},
    "downloadTimeoutSeconds": {"type": "integer", "default": 1800, "minimum": 10, "maximum": 86400, "title": "Download timeout", "x-ui": {"group": "Artifact", "order": 23, "unit": "s", "advanced": true}},
    "detectDownloadMB": {"type": "integer", "default": 256, "minimum": 0, "maximum": 1048576, "title": "Detect download limit",
      "description": "Detect downloads the latest artifact up to this size to propose the executable. 0: never.", "x-ui": {"group": "Artifact", "order": 24, "unit": "MB", "advanced": true}},
    "detectWorkflows": {"type": "integer", "default": 20, "minimum": 1, "maximum": 500, "title": "Workflows Detect reads",
      "description": "With no workflow set, Detect reads up to this many workflow files to find the one that uploads an artifact.", "x-ui": {"group": "Artifact", "order": 25, "advanced": true}},
    "staticBase": {"type": "string", "default": "gcr.io/distroless/static-debian12", "minLength": 1, "title": "Base for static executables",
      "description": "For riscv64 the default is the Debian 13 one, as Debian 12 has no riscv64 build.", "x-ui": {"group": "Image", "order": 30}},
    "glibcBase": {"type": "string", "default": "debian:bookworm-slim", "minLength": 1, "title": "Base for glibc executables",
      "description": "For riscv64 the default is the Debian 13 one, as Debian 12 has no riscv64 build.", "x-ui": {"group": "Image", "order": 31}},
    "muslBase": {"type": "string", "default": "alpine:3", "minLength": 1, "title": "Base for musl executables", "x-ui": {"group": "Image", "order": 32}},
    "appDir": {"type": "string", "default": "/app", "pattern": "^/[^\\s]+$", "title": "App folder",
      "description": "Where the artifact's files go in the image; also the working directory.", "x-ui": {"group": "Image", "order": 33, "advanced": true}},
    "baseViaMirror": {"type": "boolean", "default": true, "title": "Pull bases through Kild's mirror",
      "description": "Take base images from the registry's pull-through mirror (no layer is copied, and upstream rate limits are avoided), falling back to the upstream registry.", "x-ui": {"group": "Image", "order": 34}},
    "mirrorPrefix": {"type": "string", "default": "mirror", "minLength": 1, "title": "Mirror path", "description": "Repository prefix of the pull-through mirror: <registry>/<prefix>/<upstream host>/<name>.", "x-ui": {"group": "Image", "order": 35, "advanced": true}},
    "insecureRegistries": {"type": "array", "items": {"type": "string", "minLength": 1}, "default": [], "uniqueItems": true, "title": "Plain HTTP registries",
      "description": "Base image registries (host:port) reached over HTTP instead of HTTPS.", "x-ui": {"group": "Image", "order": 36, "widget": "tags", "advanced": true}},
    "registry": {"type": "string", "default": "127.0.0.1:5100", "minLength": 1, "title": "Registry",
      "description": "host:port images are pushed to when a build names no image. Default: the embedded registry (registry.listen).", "x-ui": {"group": "Output", "order": 40}},
    "registryInsecure": {"type": "boolean", "default": true, "title": "Plain HTTP registry",
      "description": "Push over HTTP. Right for the embedded registry on loopback; turn off for a registry with TLS.", "x-ui": {"group": "Output", "order": 41}},
    "registryUsername": {"type": "string", "default": "", "title": "Registry username", "description": "When the registry needs a login (registry.auth.username).", "x-ui": {"group": "Output", "order": 42, "advanced": true}},
    "registryPassword": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Registry password", "x-ui": {"group": "Output", "order": 43, "widget": "password", "advanced": true}},
    "platforms": {"type": "array", "items": {"type": "string", "pattern": "^linux/(amd64|arm64|riscv64)$"}, "default": ["linux/amd64", "linux/arm64", "linux/riscv64"], "minItems": 1, "uniqueItems": true,
      "title": "Platforms", "description": "Platforms this builder accepts; a build without one targets this host's when listed, else the first.", "x-ui": {"group": "Output", "order": 44, "widget": "tags"}},
    "buildTimeoutSeconds": {"type": "integer", "default": 1800, "minimum": 30, "maximum": 86400, "title": "Build timeout",
      "description": "Download and image assembly, after the run finished. Default when a build request sets none.", "x-ui": {"group": "Limits", "order": 50, "unit": "s"}},
    "workDir": {"type": "string", "default": "", "title": "Work directory", "description": "Downloads and unpacked artifacts. Empty: the component's state directory.", "x-ui": {"group": "Limits", "order": 51, "advanced": true}},
    "keepResultsHours": {"type": "integer", "default": 24, "minimum": 1, "maximum": 8760, "title": "Keep finished builds",
      "description": "How long a finished build's result is kept, so a caller can reattach after a restart.", "x-ui": {"group": "Limits", "order": 52, "unit": "h", "advanced": true}},
    "detachGraceSeconds": {"type": "integer", "default": 120, "minimum": 1, "maximum": 86400, "title": "Unwatched build grace",
      "description": "A build nobody is attached to is cancelled after this.", "x-ui": {"group": "Limits", "order": 53, "unit": "s", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	dir := ""
	if env.StateDir != "" {
		dir = filepath.Join(env.StateDir, "builds")
	}
	b := &builder{env: env, runs: runs.New(runs.Options{Dir: dir})}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "builder", Version: "0.1.0", DisplayName: "GitHub Actions", Icon: "svgl:github",
			Description:    "Deploys what a GitHub Actions workflow built: waits for the run, takes its artifact and wraps the executable in an image. Failed runs skip the deployment.",
			DocsURL:        "docs/07-build-and-source.md#bgh-deploy-what-github-actions-built",
			Contracts:      map[string][]string{"builder": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			raw, err := bk.WithDefaults(instanceSchema, raw)
			if err != nil {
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

type builder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	env  *sdk.Env
	cfg  sdk.Config[Config]
	runs *runs.Manager
}

// options are the resource's settings: Detect's accepted proposals (the
// plan's options), overridden by the request's own.
type options struct{ Workflow, Artifact, Executable, Args, Branch, BaseImage, Port string }

func optionsOf(plan *builderv1.Plan, req map[string]string) options {
	m := maps.Clone(plan.GetOptions())
	if m == nil {
		m = map[string]string{}
	}
	maps.Copy(m, req)
	g := func(k string) string { return strings.TrimSpace(m[k]) }
	return options{Workflow: g("workflow"), Artifact: g("artifact"), Executable: strings.TrimPrefix(strings.TrimLeft(g("executable"), "/"), "./"),
		Args: m["args"], Branch: g("branch"), BaseImage: g("baseImage"), Port: g("port")}
}

func (b *builder) platforms() []string { return b.cfg.Get().Platforms }

// target is the platform a build makes.
func (b *builder) target(req []string) artifact.Platform {
	if len(req) > 0 {
		return artifact.ParsePlatform(req[0])
	}
	ok := b.platforms()
	if host := "linux/" + runtime.GOARCH; slices.Contains(ok, host) || len(ok) == 0 {
		return artifact.ParsePlatform(host)
	}
	return artifact.ParsePlatform(ok[0])
}

func (b *builder) GetCapabilities(context.Context, *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: &builderv1.Capabilities{
		Languages: []string{"binary"}, Platforms: b.platforms(), Detect: true}}), nil
}

func (b *builder) validate(req *builderv1.BuildRequest) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	bad := func(p, code, msg string) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	warn := func(p, code, msg string) {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: p, Code: code, Message: msg})
	}
	if req == nil {
		bad("", "required", "a build request is required")
		return d
	}
	switch src := req.GetSource(); {
	case src == nil:
		bad("/source", "required", "b/gh needs the repository's git source on GitHub")
	case src.GetGit() == nil:
		bad("/source", "unsupported", "b/gh deploys what GitHub Actions built for a commit, so it needs a git source; an uploaded archive can't be used (pick another builder)")
	default:
		if _, err := parseRepo(src.GetGit().GetUrl(), b.cfg.Get().APIURL); err != nil {
			bad("/source/git/url", "invalid", err.Error())
		}
	}
	o := optionsOf(req.GetPlan(), req.GetOptions())
	if o.Workflow == "" {
		bad("/options/workflow", "required", "set workflow to the workflow file that builds and uploads the artifact, e.g. build.yml (Detect proposes one)")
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
	ok := b.platforms()
	for i, p := range req.Platforms {
		if !slices.Contains(ok, p) {
			bad(fmt.Sprintf("/platforms/%d", i), "unsupported", p+" is not accepted here; this builder accepts "+strings.Join(ok, ", ")+" (platforms setting)")
		}
	}
	if len(req.Platforms) > 1 {
		warn("/platforms", "single", "b/gh makes one platform per build; it builds "+req.Platforms[0])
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

func (b *builder) Validate(_ context.Context, req *connect.Request[builderv1.ValidateRequest]) (*connect.Response[builderv1.ValidateResponse], error) {
	return connect.NewResponse(&builderv1.ValidateResponse{Diagnostics: b.validate(req.Msg.Request)}), nil
}

func (b *builder) client(r *repo, git *builderv1.GitSource) *client {
	c := b.cfg.Get()
	tok := git.GetPassword()
	if tok == "" {
		tok = c.Token
	}
	return &client{repo: r, token: tok, timeout: time.Duration(c.RequestTimeoutSeconds) * time.Second,
		http: &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Host != via[0].URL.Host || len(via) > 5 {
				return http.ErrUseLastResponse // other hosts get no token: handled by the caller
			}
			return nil
		}},
		plain: &http.Client{}}
}

func (b *builder) registry() *artifact.Registry {
	c := b.cfg.Get()
	return &artifact.Registry{HTTP: &http.Client{}, UA: "kild-b-gh",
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
func (b *builder) scratch(kind string) (string, error) {
	base := b.cfg.Get().WorkDir
	if base == "" {
		base = b.env.StateDir
	}
	if base == "" {
		base = filepath.Join(os.TempDir(), "kild-b-gh")
	}
	base = filepath.Join(base, kind)
	if err := os.MkdirAll(base, 0o750); err != nil {
		return "", fmt.Errorf("create %s: %w. Check the disk and its permissions, or set workDir", base, err)
	}
	return os.MkdirTemp(base, "")
}

func (b *builder) limits() artifact.Limits {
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
	return "" // a tag or PR ref: the commit alone finds the run
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// archVariants are the spellings of an architecture in artifact names.
var archVariants = map[string][]string{"amd64": {"amd64", "x86_64", "x64"}, "arm64": {"arm64", "aarch64"}, "riscv64": {"riscv64"}}

// pickArtifact chooses the artifact by name ({arch} filled), or the only one.
func pickArtifact(all []artifactInfo, name, arch string) (*artifactInfo, error) {
	var live []string
	for i, a := range all {
		if a.Expired {
			continue
		}
		live = append(live, a.Name)
		if name != "" && a.Name == strings.ReplaceAll(name, "{arch}", arch) {
			return &all[i], nil
		}
	}
	switch {
	case len(live) == 0 && len(all) > 0:
		return nil, errors.New("the run's artifacts have expired on GitHub (kept 90 days by default): re-run the workflow")
	case len(live) == 0:
		return nil, errors.New("the run uploaded no artifact: add an actions/upload-artifact step to the workflow")
	case name != "":
		return nil, fmt.Errorf("the run has no artifact named %q (it has %s): fix the artifact setting", strings.ReplaceAll(name, "{arch}", arch), strings.Join(live, ", "))
	case len(live) > 1:
		return nil, fmt.Errorf("the run uploaded %d artifacts (%s): set artifact to the one to deploy", len(live), strings.Join(live, ", "))
	}
	for i := range all {
		if !all[i].Expired {
			return &all[i], nil
		}
	}
	return nil, errors.New("unreachable")
}

// findExecutables lists the ELF executables in a tree, best first: the one
// named like the repository, then those nearest the root.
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

// baseFor picks the base image for an executable's linkage.
func baseFor(c *Config, bin *artifact.Binary) (string, string) {
	switch {
	case bin.Static:
		return artifact.BaseOn(c.StaticBase, bin.Arch), "statically linked"
	case bin.Libc == "musl":
		return c.MuslBase, "dynamically linked against musl (" + bin.Interpreter + ")"
	}
	return artifact.BaseOn(c.GlibcBase, bin.Arch), "dynamically linked against glibc (" + bin.Interpreter + ")"
}

func steps(wf, art string) []*builderv1.Step {
	if art == "" {
		art = "the artifact"
	}
	return []*builderv1.Step{
		{Id: "run", Name: "wait for " + wf + " on GitHub Actions"},
		{Id: "artifact", Name: "download " + art},
		{Id: "inspect", Name: "inspect the executable"},
		{Id: "image", Name: "assemble and push the image"},
	}
}

func startCommand(appDir, exe string, args []string) string {
	if exe == "" {
		return ""
	}
	return artifact.ShellJoin(append([]string{path.Join(appDir, exe)}, args...))
}

func ports(o options) []uint32 {
	if n, err := strconv.ParseUint(o.Port, 10, 16); err == nil && n > 0 {
		return []uint32{uint32(n)}
	}
	return nil
}
