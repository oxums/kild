package api

// Which CPU architectures an image has builds for (core/registry/platforms.go),
// said before a deploy: the service's Source card, the review sheet, the plan
// of a project file and the answer of an apply carry the same sentence. What
// nobody could look up is never warned about.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"github.com/lu2000luk/kild/core/reglogin"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	bundled "github.com/lu2000luk/kild/templates"
)

var setImageWarn = config.NewBool("images.platforms.warn", true,
	config.Desc("Warn about images without a build for the CPU", "Say on the service, in the review of staged changes and in a plan when an image has no build for the architecture the service runs on. Kild asks the image's registry for that; it never pulls the image. Automatic updates refuse such an image. So do sandboxes on a riscv64 machine, and on an ARM64 one when the image is Kild's own. Off: the pull or the start fails instead."),
	config.GroupOf("images"), config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))

// ImagePlatforms is what an image has builds for.
type ImagePlatforms struct {
	Ref       string   `json:"ref"`
	Known     bool     `json:"known" doc:"False when nobody could look it up (a private image without a login, no network, a rate limit). That says nothing about the image."`
	Reason    string   `json:"reason,omitempty" doc:"Why it is not known."`
	LoginHost string   `json:"loginHost,omitempty" doc:"The registry that wants a login, when that is why: offer to add one for it (GET /v1/registry-logins?image=)."`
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
		ProjectID    string `query:"projectId" doc:"The project it is for: a private image is read with that project's registry logins."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-image-platforms", Method: http.MethodGet, Path: "/v1/images/platforms", Tags: []string{"Images"},
		Summary: "Platforms of an image", Description: "Which operating systems and CPU architectures an image has builds for, read from its registry without pulling it. Remembered for images.platforms.cache_ttl. When nobody can tell, known is false."},
		func(ctx context.Context, in *refIn) (*struct{ Body ImagePlatforms }, error) {
			caller, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.ProjectID != "" {
				if _, err := s.Authz.Project(ctx, caller, authz.Read, in.ProjectID); err != nil {
					return nil, s.fail(err)
				}
				ctx = registry.InProject(ctx, in.ProjectID)
			}
			out := ImagePlatforms{Ref: in.Ref, Platforms: []string{}}
			p, err := s.imagePlatforms(ctx, in.Ref, in.Architecture)
			if err != nil {
				if errors.Is(err, registry.ErrLogin) {
					out.LoginHost, _, _ = reglogin.Split(in.Ref)
				}
				if out.Reason = registry.UnknownWhy(err); errors.Is(err, errNoRegistry) {
					out.Reason = "Kild asks through its own registry, and that is off: set registry.enabled to true and restart Kild"
				}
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
			chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}, {Scope: config.ScopeEnvironment, ID: e.ID}}
			return &struct{ Body EnvironmentImages }{EnvironmentImages{
				Warn:         setImageWarn.Get(s.cfg, chain),
				Architecture: s.deploy.Architecture(&domain.Resource{}, e.ProjectID, e.ID), Architectures: s.architectures(ctx, chain, doc),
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

// imageArchs lists the processors of allArchs that an image has builds for, as the project's logins see it.
func (s *Server) imageArchs(ctx context.Context, projectID, ref string) (out []string, err error) {
	p, err := s.imagePlatforms(registry.InProject(ctx, projectID), ref, "")
	for _, a := range allArchs {
		if err == nil && p.Has(a) {
			out = append(out, a)
		}
	}
	return out, err
}

func (s *Server) knownPlatforms(ctx context.Context, ref, _ string) (registry.Platforms, error) {
	if s.cache.reg == nil {
		return registry.Platforms{}, errNoRegistry
	}
	return s.cache.reg.KnownPlatforms(ctx, ref)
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
	ctx = registry.InProject(ctx, projectID)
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

// loginWarnings says which images of doc their registry does not show to this project.
func (s *Server) loginWarnings(ctx context.Context, projectID, envID string, doc *domain.Document, only func(r *domain.Resource) bool) []string {
	if doc == nil {
		return nil
	}
	ctx = registry.InProject(ctx, projectID)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var out []string
	for _, r := range doc.Resources {
		ref := ""
		if (r.Kind == domain.KindService || r.Kind == domain.KindDatabase) && only(r) {
			ref = imageOfSpec(r)
		}
		if ref == "" {
			continue
		}
		wg.Go(func() {
			if _, err := s.imagePlatforms(ctx, ref, s.deploy.Architecture(r, projectID, envID)); errors.Is(err, registry.ErrLogin) {
				host, _, _ := reglogin.Split(ref)
				mu.Lock()
				defer mu.Unlock()
				out = append(out, fmt.Sprintf("%s: %s wants a login for %s, or has no such image. Check the name, or add a login: kild registry add %s --project %s (or Settings → Registries)", r.Name, host, ref, host, projectID))
			}
		})
	}
	wg.Wait()
	slices.Sort(out)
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
	for _, a := range allArchs {
		if p.Has(a) {
			on = append(on, archTitle(a))
		}
	}
	if len(on) > 0 {
		w.Message += ", or run it on " + strings.Join(on, " or ")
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

var allArchs = []string{"amd64", "arm64", "riscv64"}

// native names the machines that run each architecture without emulation, also while they are away or take no new
// work. Nodes count only while services may be placed on them (flags.placement).
func (s *Server) native() map[string][]string {
	out := map[string][]string{runtime.GOARCH: {"the server"}}
	if s.fleet != nil && s.fleet.Exists() {
		for _, n := range s.fleet.List() {
			if n.ID != placement.Server && n.Arch != "" {
				out[n.Arch] = append(out[n.Arch], n.Name)
			}
		}
	}
	return out
}

// emulated names the machines that run each architecture under emulation. The
// machines are asked at the same time, and only when none of some processor is there.
func (s *Server) emulated(ctx context.Context, chain config.Chain, doc *domain.Document, native map[string][]string) map[string][]string {
	out := map[string][]string{}
	if !slices.ContainsFunc(allArchs, func(a string) bool { return len(native[a]) == 0 }) {
		return out
	}
	list := []placement.Node{{ID: placement.Server, Name: "the server"}}
	if s.fleet != nil && s.fleet.Exists() {
		for _, n := range s.fleet.List() {
			if n.ID != placement.Server && !n.Gone {
				list = append(list, n)
			}
		}
	}
	can := make([][]string, len(list))
	var wg sync.WaitGroup
	for i, n := range list {
		wg.Go(func() {
			if n.ID == placement.Server {
				can[i] = s.deploy.Emulates(ctx, chain, doc, "")
				return
			}
			can[i] = s.deploy.Emulates(ctx, chain, doc, deploy.NodeInstance(n.ID, deploy.KindContainer))
		})
	}
	wg.Wait()
	for i, n := range list {
		for _, a := range can[i] {
			out[a] = append(out[a], n.Name)
		}
	}
	return out
}

// architectures says how a service of doc would run with each architecture on the machines there are.
func (s *Server) architectures(ctx context.Context, chain config.Chain, doc *domain.Document) []ArchitectureChoice {
	native := s.native()
	emulated := s.emulated(ctx, chain, doc, native)
	out := []ArchitectureChoice{}
	for _, a := range allArchs {
		c := ArchitectureChoice{Architecture: a, Runs: "native", Detail: "Runs natively on " + strings.Join(native[a], ", ") + "."}
		switch {
		case len(native[a]) > 0:
		case len(emulated[a]) > 0:
			c.Runs, c.Detail = "emulated", "Runs emulated on "+strings.Join(emulated[a], ", ")+", several times slower."
		default:
			c.Runs, c.Detail = "none", "Needs a node with "+archTitle(a)+", or emulation (Settings › Nodes)." // the picker shows about 65 characters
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
	native := s.native()
	here := sync.OnceValue(func() []string {
		emulated := s.emulated(ctx, config.Instance, nil, native)
		return slices.DeleteFunc(slices.Clone(allArchs), func(a string) bool { return len(native[a]) == 0 && len(emulated[a]) == 0 })
	})
	return func(t *templates.Template) string {
		if t == nil {
			return ""
		}
		// The container backend, which may be slow to answer, is asked only for a template that no machine runs natively.
		if image, _ := t.Unbuilt(bundledPlatforms(), slices.Collect(maps.Keys(native))); image == "" {
			return ""
		}
		image, builds := t.Unbuilt(bundledPlatforms(), here())
		if image == "" {
			return ""
		}
		var titles, others []string
		for _, a := range here() {
			titles = append(titles, archTitle(a))
		}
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

// cannotRun is imageWarning for what refuses instead of warning: nil too where the warnings are off, and for
// a lone image that backend ("": doc's own) runs under emulation: a pull takes that one, but from an index only arch.
func (s *Server) cannotRun(ctx context.Context, chain config.Chain, doc *domain.Document, backend, image, arch string) *ImageWarning {
	if !setImageWarn.Get(s.cfg, chain) {
		return nil
	}
	for _, r := range chain {
		if r.Scope == config.ScopeProject {
			ctx = registry.InProject(ctx, r.ID)
		}
	}
	w := s.imageWarning(ctx, s.imagePlatforms, image, arch)
	if w == nil {
		return nil
	}
	if p, err := s.knownPlatforms(ctx, image, arch); err == nil && p.Lone && slices.ContainsFunc(s.deploy.Emulates(ctx, chain, doc, backend), p.Has) {
		return nil
	}
	return w
}

// Runs refuses an update to an image without a build for the service's architecture.
func (h updateHost) Runs(ctx context.Context, sv autoupdate.Service, image, running string) error {
	ctx = registry.InProject(ctx, sv.ProjectID)
	rev, err := h.s.st.GetRevision(ctx, sv.EnvironmentID, 0)
	if err != nil || rev.Document == nil {
		return nil // nobody knows: the deploy says it
	}
	r := rev.Document.Resources[sv.ResourceID]
	if r == nil {
		return nil
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: sv.ProjectID}, {Scope: config.ScopeEnvironment, ID: sv.EnvironmentID}}
	arch := h.s.deploy.Architecture(r, sv.ProjectID, sv.EnvironmentID)
	w := h.s.cannotRun(ctx, chain, rev.Document, "", image, arch)
	if w == nil {
		return nil
	}
	// What runs now names the wrong CPU too: it was built on another machine without saying for which. A pull takes a
	// lone image whatever it names, so the next one runs as well. From an index the pull would find nothing.
	if p, err := h.s.knownPlatforms(ctx, image, arch); err == nil && p.Lone {
		if old, err := h.s.imagePlatforms(ctx, running, arch); err == nil && old.Lone && !old.Has(arch) {
			return nil
		}
	}
	tag, _, _ := strings.Cut(image, "@")
	return errors.New(strings.ReplaceAll(w.Message, image, tag) + " The running version stays until it has one")
}

// kildImages are Kild's own: what sandboxes and coding tasks start from by default. They exist for x86-64 only so far.
const kildImages = "cr.hf.co/lu2000luk/"

// sandboxRuns refuses a sandbox whose image has no build for its machine.
func (s *Server) sandboxRuns(ctx context.Context, chain config.Chain, backend, image string) error {
	arch := runtime.GOARCH
	if node, _, ok := deploy.ParseAgentID(backend); ok && node != "" {
		arch = s.nodes.Arch(node)
	}
	return s.sandboxRunsOn(ctx, chain, backend, image, arch)
}

// sandboxRunsOn asks nobody about x86-64 and ARM64, which nearly every image is built for, so no sandbox waits for a
// registry there: the pull says it. Only Kild's own images are looked up on ARM64.
func (s *Server) sandboxRunsOn(ctx context.Context, chain config.Chain, backend, image, arch string) error {
	if arch != "riscv64" && (arch != "arm64" || !strings.HasPrefix(image, kildImages)) {
		return nil
	}
	w := s.cannotRun(ctx, chain, nil, backend, image, arch)
	if w == nil {
		return nil
	}
	return problem(http.StatusUnprocessableEntity, w.Code, "This image cannot run here",
		"`"+image+"` has no "+archTitle(arch)+" build, and the sandbox's machine is "+archTitle(arch)+". Name another image, such as debian:trixie, or a node that the image has a build for. Where no image is named, a setting has it: sandbox.image for sandboxes, devbox.default_image for dev boxes, coding.image for coding tasks. If the image does run there, turn the setting images.platforms.warn off.")
}
