package api

// Which CPU architectures an image has builds for (core/registry/platforms.go),
// said before a deploy: the service's Source card, the review sheet, the plan
// of a project file and the answer of an apply carry the same sentence. What
// nobody could look up is never warned about.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

var setImageWarn = config.NewBool("images.platforms.warn", true,
	config.Desc("Warn about images without a build for the CPU", "Say on the service, in the review of staged changes and in a plan when an image has no build for the architecture the service runs on. Kild asks the image's registry for that; it never pulls the image. Automatic updates and sandboxes refuse such an image. Off: the pull or the start fails instead."),
	config.GroupOf("images"), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))

// ImagePlatforms is what an image has builds for.
type ImagePlatforms struct {
	Ref       string   `json:"ref"`
	Known     bool     `json:"known" doc:"False when nobody could look it up (a private image without a login, no network, a rate limit). That says nothing about the image."`
	Reason    string   `json:"reason,omitempty" doc:"Why it is not known."`
	Digest    string   `json:"digest,omitempty"`
	Platforms []string `json:"platforms" nullable:"false" example:"[\"linux/amd64\",\"linux/arm64\"]"`
	Missing   string   `json:"missing,omitempty" doc:"Asked with architecture, and the image has no build for it: the sentence to show, with what to use instead."`
}

// ImageWarning says that a service's image has no build for its architecture.
type ImageWarning struct {
	Code         string   `json:"code" enum:"image_platform_missing"`
	ResourceID   string   `json:"resourceId,omitempty"`
	Name         string   `json:"name" doc:"The service."`
	Image        string   `json:"image"`
	Architecture string   `json:"architecture" doc:"The architecture the service runs on."`
	Platforms    []string `json:"platforms" nullable:"false" doc:"What the image has builds for."`
	Instead      string   `json:"instead,omitempty" doc:"An image of the same kind that has a build for the architecture; it was looked up."`
	Message      string   `json:"message"`
}

// ArchitectureChoice says how a service of an architecture would run here.
type ArchitectureChoice struct {
	Architecture string `json:"architecture" enum:"amd64,arm64,riscv64"`
	Runs         string `json:"runs" enum:"native,emulated,none"`
	Detail       string `json:"detail"`
}

// EnvironmentImages is what an environment's images and this Kild's machines can do.
type EnvironmentImages struct {
	Warn          bool                 `json:"warn" doc:"images.platforms.warn here. Off: there are no warnings."`
	Architecture  string               `json:"architecture" doc:"What a service set to Project default runs on."`
	Architectures []ArchitectureChoice `json:"architectures" nullable:"false"`
	Warnings      []ImageWarning       `json:"warnings" nullable:"false" doc:"The services whose image has no build for their architecture, with your staged changes counted in."`
}

func (s *Server) registerImagePlatforms() {
	type refIn struct {
		Ref          string `query:"ref" required:"true" minLength:"1" maxLength:"512" example:"postgres:17"`
		Architecture string `query:"architecture" enum:"amd64,arm64,riscv64" doc:"The one it has to run on: missing then says what to do when the image has no build for it."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-image-platforms", Method: http.MethodGet, Path: "/v1/images/platforms", Tags: []string{"Images"},
		Summary: "Platforms of an image", Description: "Which operating systems and CPU architectures an image has builds for, read from its registry without pulling it. Remembered for images.platforms.cache_ttl. When nobody can tell, known is false."},
		func(ctx context.Context, in *refIn) (*struct{ Body ImagePlatforms }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			out := ImagePlatforms{Ref: in.Ref, Platforms: []string{}}
			p, err := s.imagePlatforms(ctx, in.Ref, in.Architecture)
			if err != nil {
				out.Reason = registry.UnknownWhy(err)
				return &struct{ Body ImagePlatforms }{out}, nil
			}
			out.Known, out.Digest, out.Platforms = true, p.Digest, p.Platforms
			if in.Architecture != "" {
				if w := s.imageWarning(ctx, s.imagePlatforms, in.Ref, in.Architecture); w != nil {
					out.Missing = w.Message
				}
			}
			return &struct{ Body ImagePlatforms }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-environment-images", Method: http.MethodGet, Path: "/v1/environments/{id}/images/platforms", Tags: []string{"Images"},
		Summary: "Images that cannot run here", Description: "The services whose image has no build for the architecture they run on, with your staged changes counted in, and how each architecture runs on the machines there are."},
		func(ctx context.Context, in *idPath) (*struct{ Body EnvironmentImages }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var doc *domain.Document
			err = s.st.Read(ctx, func(ops store.Ops) error {
				rev, err := ops.GetRevision(ctx, e.ID, 0)
				if err != nil {
					return err
				}
				doc = rev.Document
				cs, err := myDraft(ctx, ops, p, e.ID)
				if err != nil || cs == nil || len(cs.Patches) == 0 {
					return err
				}
				if draft, _, err := ops.DraftDocument(ctx, cs.ID); err == nil { // a draft that no longer applies is the review sheet's to say
					doc = draft
				}
				return nil
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body EnvironmentImages }{EnvironmentImages{
				Warn:         setImageWarn.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}, {Scope: config.ScopeEnvironment, ID: e.ID}}),
				Architecture: s.deploy.Architecture(&domain.Resource{}, e.ProjectID, e.ID), Architectures: s.architectures(ctx),
				Warnings: s.imageWarnings(ctx, s.imagePlatforms, e.ProjectID, e.ID, doc, nil),
			}}, nil
		})
}

// platformLookup is imagePlatforms, or knownPlatforms for an answer that must not wait.
type platformLookup func(ctx context.Context, ref, arch string) (registry.Platforms, error)

func (s *Server) imagePlatforms(ctx context.Context, ref, arch string) (registry.Platforms, error) {
	if s.cache.reg == nil {
		return registry.Platforms{}, errNoRegistry
	}
	return s.cache.reg.Platforms(ctx, ref, arch)
}

func (s *Server) knownPlatforms(_ context.Context, ref, _ string) (registry.Platforms, error) {
	if s.cache.reg == nil {
		return registry.Platforms{}, errNoRegistry
	}
	return s.cache.reg.KnownPlatforms(ref)
}

// imageInstead names an image of the same kind for one that lacks an
// architecture. It is suggested only when its registry says it has a build.
var imageInstead = map[string]string{
	"docker.io/library/mariadb": "postgres:17",
	"docker.io/library/mysql":   "postgres:17",
	"docker.io/library/percona": "postgres:17",
	"docker.io/valkey/valkey":   "redis:8",
}

func archTitle(a string) string {
	switch a {
	case "amd64":
		return "x86-64"
	case "arm64":
		return "ARM64"
	}
	return a
}

// imageWarnings looks up the images of doc's services and databases (only:
// just these resources), all at the same time.
func (s *Server) imageWarnings(ctx context.Context, look platformLookup, projectID, envID string, doc *domain.Document, only func(id string, r *domain.Resource) bool) []ImageWarning {
	out := []ImageWarning{}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}
	if envID != "" {
		chain = append(chain, config.Ref{Scope: config.ScopeEnvironment, ID: envID})
	}
	if doc == nil || !setImageWarn.Get(s.cfg, chain) {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for id, r := range doc.Resources {
		if r.Kind != domain.KindService && r.Kind != domain.KindDatabase || only != nil && !only(id, r) {
			continue
		}
		ref, arch := imageOfSpec(r), s.deploy.Architecture(r, projectID, envID)
		if ref == "" {
			continue
		}
		wg.Go(func() {
			if w := s.imageWarning(ctx, look, ref, arch); w != nil {
				w.ResourceID, w.Name = id, r.Name
				mu.Lock()
				out = append(out, *w)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b ImageWarning) int { return strings.Compare(a.Name+a.ResourceID, b.Name+b.ResourceID) })
	return out
}

// imageWarning is nil when image has a build for arch, or nobody knows.
func (s *Server) imageWarning(ctx context.Context, look platformLookup, image, arch string) *ImageWarning {
	p, err := look(ctx, image, arch)
	if err != nil || p.Has(arch) {
		return nil
	}
	w := &ImageWarning{Code: "image_platform_missing", Image: image, Architecture: arch, Platforms: p.Platforms}
	host, repo, _ := registry.SplitImageRef(image)
	if alt := imageInstead[host+"/"+repo]; alt != "" {
		if a, err := look(ctx, alt, arch); err == nil && a.Has(arch) {
			w.Instead = alt
		}
	}
	w.Message = "`" + image + "` has no " + archTitle(arch) + " build. "
	if w.Instead != "" {
		w.Message += "Use `" + w.Instead + "`, which has one"
	} else {
		w.Message += "Use an image that has one"
	}
	var on []string
	for _, a := range []string{"amd64", "arm64", "riscv64"} {
		if p.Has(a) {
			on = append(on, archTitle(a))
		}
	}
	if len(on) > 0 {
		w.Message += ", or run this service on " + strings.Join(on, " or ")
	}
	w.Message += "."
	return w
}

// imageOfSpec is the image a service or database runs, "" when it is built.
func imageOfSpec(r *domain.Resource) string {
	var sp updateSpec
	if json.Unmarshal(r.Spec, &sp) != nil || sp.Source.Repo != "" {
		return ""
	}
	return strings.TrimSpace(sp.Source.Image)
}

// architectures says how a service of each architecture would run on the machines there are.
func (s *Server) architectures(ctx context.Context) []ArchitectureChoice {
	native := map[string][]string{runtime.GOARCH: {"the server"}}
	if s.fleet != nil && s.fleet.On() {
		for _, n := range s.fleet.List() {
			if n.ID != placement.Server && n.Out == "" && n.Arch != "" {
				native[n.Arch] = append(native[n.Arch], n.Name)
			}
		}
	}
	emulated := s.deploy.Emulates(ctx)
	out := []ArchitectureChoice{}
	for _, a := range []string{"amd64", "arm64", "riscv64"} {
		c := ArchitectureChoice{Architecture: a, Runs: "native", Detail: "Runs natively on " + strings.Join(native[a], ", ") + "."}
		switch {
		case len(native[a]) > 0:
		case slices.Contains(emulated, a):
			c.Runs, c.Detail = "emulated", "Runs under emulation (QEMU) on the server, several times slower."
		default:
			c.Runs, c.Detail = "none", "No machine here runs it. Add a node with "+archTitle(a)+", or turn on Allow emulation in the container backend's settings."
		}
		out = append(out, c)
	}
	return out
}

// bundledPlatforms is templates/platforms.json, decoded once.
var bundledPlatforms = sync.OnceValue(func() map[string][]string {
	var m map[string][]string
	_ = json.Unmarshal(bundled.Platforms, &m) // TestPlatformsFile reads it; without it no template is marked
	return m
})

// templateUnavailable says why a bundled template cannot run on the machines there are ("" when it can,
// or nobody knows): an image it starts with its defaults has no build for any of them.
func (s *Server) templateUnavailable(ctx context.Context) func(*templates.Template) string {
	if !setImageWarn.Get(s.cfg, config.Instance) {
		return func(*templates.Template) string { return "" }
	}
	var here, titles []string
	for _, a := range s.architectures(ctx) {
		if a.Runs != "none" {
			here, titles = append(here, a.Architecture), append(titles, archTitle(a.Architecture))
		}
	}
	return func(t *templates.Template) string {
		if t == nil {
			return ""
		}
		image, builds := t.Unbuilt(bundledPlatforms(), here)
		if image == "" {
			return ""
		}
		var others []string
		for _, a := range builds {
			others = append(others, archTitle(a))
		}
		return "Cannot run on the machines there are: `" + image + "` has no " + strings.Join(titles, " or ") + " build. It needs a node with " + strings.Join(others, " or ") + "."
	}
}

func lastIf(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// cannotRun is imageWarning for what refuses instead of warning: nil too where the warnings are off, and
// where the server runs another of the image's builds under emulation.
func (s *Server) cannotRun(ctx context.Context, chain config.Chain, image, arch string) *ImageWarning {
	if !setImageWarn.Get(s.cfg, chain) {
		return nil
	}
	w := s.imageWarning(ctx, s.imagePlatforms, image, arch)
	if w == nil || slices.ContainsFunc(s.deploy.Emulates(ctx), func(a string) bool { return slices.Contains(w.Platforms, "linux/"+a) }) {
		return nil
	}
	return w
}

// Runs refuses an update to an image without a build for the service's architecture.
func (h updateHost) Runs(ctx context.Context, sv autoupdate.Service, image string) error {
	rev, err := h.s.st.GetRevision(ctx, sv.EnvironmentID, 0)
	if err != nil || rev.Document == nil {
		return nil // nobody knows: the deploy says it
	}
	r := rev.Document.Resources[sv.ResourceID]
	if r == nil {
		return nil
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: sv.ProjectID}, {Scope: config.ScopeEnvironment, ID: sv.EnvironmentID}}
	w := h.s.cannotRun(ctx, chain, image, h.s.deploy.Architecture(r, sv.ProjectID, sv.EnvironmentID))
	if w == nil {
		return nil
	}
	tag, _, _ := strings.Cut(image, "@")
	return errors.New(strings.ReplaceAll(w.Message, image, tag) + " The running version stays until it has one")
}

// sandboxRuns refuses a sandbox whose image has no build for its machine.
// x86-64 machines, for which everything is built, wait for no lookup.
func (s *Server) sandboxRuns(ctx context.Context, chain config.Chain, backend, image string) error {
	arch := runtime.GOARCH
	if node, _, ok := deploy.ParseAgentID(backend); ok && node != "" {
		arch = s.nodes.Arch(node)
	}
	if arch == "" || arch == "amd64" {
		return nil
	}
	w := s.cannotRun(ctx, chain, image, arch)
	if w == nil {
		return nil
	}
	return problem(http.StatusUnprocessableEntity, w.Code, "This image cannot run here",
		"`"+image+"` has no "+archTitle(arch)+" build, and the sandbox's machine is "+archTitle(arch)+". Name another image, such as debian:trixie, or a node it has a build for. The default is sandbox.image. If it does run there, turn images.platforms.warn off.")
}
