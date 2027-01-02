package api

// Dev boxes (core/coding, D212, D291-D294): personal development
// environments from a repository and its devcontainer.json, a long-lived
// sandbox with a persistent volume at /workspaces. "Dev box", never
// "workspace": a workspace is Kild's team space (domain.Workspace, D291).
// Only the owner opens a dev box's editor, shells, SSH and private ports
// (sandboxAccess refuses everyone else); project managers may stop and
// delete anyone's. Live: devbox.updated, devbox.deleted,
// devbox.prebuild.updated and devbox.prebuilds.updated on project.<id>.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	docsearch "github.com/lu2000luk/kild/core/docs"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	"github.com/lu2000luk/kild/site"
)

// DevboxList is a project's dev boxes and the limits that apply to the caller.
type DevboxList struct {
	Items     []*coding.Devbox  `json:"items" nullable:"false"`
	Limits    DevboxLimits      `json:"limits"`
	Owners    map[string]string `json:"owners" doc:"The owners' names by user id (one query)."`
	CanManage bool              `json:"canManage" doc:"You may stop and delete other people's dev boxes here (project admin)."`
}

// DevboxLimits are the quotas and defaults here (devbox.* settings).
type DevboxLimits struct {
	Enabled        bool    `json:"enabled" doc:"devbox.enabled"`
	Running        int     `json:"running" doc:"Your dev boxes running or starting now."`
	Total          int     `json:"total" doc:"Your dev boxes here."`
	DiskBytes      int64   `json:"diskBytes" doc:"Disk your dev boxes reserve."`
	MaxRunning     int     `json:"maxRunning" doc:"devbox.user.max_running"`
	MaxTotal       int     `json:"maxTotal" doc:"devbox.user.max_total"`
	MaxDiskBytes   int64   `json:"maxDiskBytes" doc:"devbox.user.max_disk"`
	ProjectRunning int     `json:"projectMaxRunning" doc:"devbox.project.max_running"`
	ProjectTotal   int     `json:"projectMaxTotal" doc:"devbox.project.max_total"`
	DiskDefault    int64   `json:"diskDefault" doc:"devbox.disk.default"`
	DiskMax        int64   `json:"diskMax" doc:"devbox.disk.max"`
	CPU            float64 `json:"cpu" doc:"devbox.cpu"`
	MemoryBytes    int64   `json:"memoryBytes" doc:"devbox.memory"`
	IdleTimeoutMs  int64   `json:"idleTimeoutMs" doc:"devbox.idle_timeout"`
}

// DevboxView is a dev box with its setup log.
type DevboxView struct {
	Devbox *coding.Devbox        `json:"devbox"`
	Log    []string              `json:"log" nullable:"false" doc:"The newest devbox.log.max_lines lines of its setup."`
	Owner  bool                  `json:"owner" doc:"You own it: ports carry openUrl, and its editor, shells and SSH are yours."`
	Git    *coding.DevboxGitPush `json:"git,omitempty" doc:"Only for its owner: whether you can push from it (your git credential for its host), and the fix when not."`
	Docs   string                `json:"docs,omitempty" doc:"The place in the guide that explains why its setup failed or a port cannot be reached (docs.base_url)."`
}

const devboxGuide = "guides/devboxes.mdx"

// devboxRows is the guide's troubleshooting: the words it explains are the words Kild says.
var devboxRows = sync.OnceValue(func() docsearch.Rows { return docsearch.Troubleshooting(site.Docs, devboxGuide) })

// devboxDocs is the address of the guide's section that explains text; section when none does.
// in, when given, are the only sections looked at.
func (s *Server) devboxDocs(text, section string, in ...string) string {
	rows := devboxRows()
	if len(in) > 0 {
		rows = rows.In(in...)
	}
	section = cmp.Or(rows.Section(text), section)
	link := docsearch.Link(setDocsBaseURL.Get(s.cfg, config.Instance), devboxGuide)
	if section == "" || link == "" {
		return ""
	}
	return link + "#" + section
}

// devboxFail is fail with a link to the guide's place for the error.
func (s *Server) devboxFail(err error) error {
	err = s.fail(err)
	var p *Problem
	if errors.As(err, &p) && p.Code != "internal" {
		p.Docs = s.devboxDocs(p.Title+"\n"+p.Detail, "")
	}
	return err
}

// devboxViewDocs links what a dev box says is wrong with it now.
func (s *Server) devboxViewDocs(b *coding.Devbox) string {
	switch b.State {
	case coding.DevSetupFailed, coding.DevFailed:
		// The message can hold a command's own words, like ssh's "Permission denied (publickey)", which another section explains for another place.
		return s.devboxDocs(b.Message, "setup-failed", "setup-failed", "creating-starting-and-stopping")
	case coding.DevRunning:
		for _, p := range b.Ports {
			if p.State == "error" {
				return s.devboxDocs(p.Message, "editor-ports-and-ssh")
			}
		}
	}
	return ""
}

// DevboxPrebuilds is a project's prebuild settings and prebuilds.
type DevboxPrebuilds struct {
	Settings *coding.PrebuildConfig `json:"settings"`
	Items    []*coding.Prebuild     `json:"items" nullable:"false" doc:"Newest first, without logs (GET /v1/devbox-prebuilds/{id} has one's)."`
}

func (s *Server) devboxes() *coding.Devboxes { return s.devbx }

func (s *Server) initDevboxes() {
	comps := s.deploy.Components()
	s.devbx = coding.NewDevboxes(&coding.Devboxes{Store: s.st, Config: s.cfg, Boxes: s.sbx(), Sources: aiComps{s}, Log: s.log.With("area", "devbox"),
		Volumes:       func(id string) (volumev1connect.VolumeServiceClient, error) { return comps.Volume(id) },
		WaitForMemory: func(ctx context.Context, say func(string)) { _, _ = s.deploy.WaitForMemory(ctx, time.Now(), say) },
		VolumeDriver: func(ctx context.Context, envID string) (string, error) {
			e, err := s.st.GetEnvironment(ctx, envID)
			if err != nil {
				return "", err
			}
			heads, err := s.st.HeadDocuments(ctx, []string{envID})
			if err != nil {
				return "", err
			}
			doc := &domain.Document{}
			if h := heads[envID]; h != nil && h.Document != nil {
				doc = h.Document
			}
			return s.deploy.DefaultVolumeDriver(ctx, e, doc)
		},
		Login: func(ctx context.Context, ref string) (string, string) {
			a, err := s.regs.For(ctx, registry.Project(ctx), ref)
			if err != nil {
				s.log.Warn("the login for a dev container feature cannot be used", "feature", ref, "err", err)
			}
			if a == nil {
				return "", ""
			}
			return a.Username, a.Password
		},
		Vars: func(ctx context.Context, envID, resourceID string) (map[string]string, error) {
			serving, err := s.st.ServingDeployments(ctx, envID)
			if err != nil {
				return nil, err
			}
			d := serving[resourceID]
			if d == nil {
				return nil, fmt.Errorf("%s has no running deployment in this environment: deploy it first, or leave service empty", resourceID)
			}
			return s.deploy.RunEnv(ctx, d)
		},
		Allowed: func(ctx context.Context, userID, envID string) (bool, error) {
			u, err := s.st.GetUser(ctx, userID)
			if errors.Is(err, store.ErrNotFound) || err == nil && u.DisabledAt != nil {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			_, _, err = s.Authz.Env(ctx, &auth.Principal{User: u}, authz.Edit, envID)
			if errors.Is(err, authz.ErrForbidden) || errors.Is(err, store.ErrNotFound) {
				return false, nil
			}
			return err == nil, err
		},
		CPU: func(sandboxID string) (float64, bool) {
			m, real, running := s.liveSample(sandboxID, time.Now())
			return m.CPU, real && running
		},
		KildURL: s.publicURL,
		Build:   s.devboxBuild,
		NodeFor: s.sbx().NodeFor,
		NodeUse: s.sbx().NodeUse,

		NodeImage:   s.nodeImage,
		BackendFits: s.devboxFits,
		GPU:         s.devboxGPU,
	})
	if s.builds != nil && s.builds.trigger != nil {
		s.builds.trigger.OnPush(s.devbx.OnPush) // prebuilds on push (D212)
	}
}

// devboxFits refuses dev boxes on a backend that mounts disk images only
// (microVMs), whether sandbox.backend names it or Kild picked it for want of
// another: a dev box's files are in a directory. One whose files are in a disk image already may stay.
func (s *Server) devboxFits(ctx context.Context, env sandbox.Env, driver string) error {
	set := s.cfg.Resolve("sandbox.backend", config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: env.ProjectID}, {Scope: config.ScopeEnvironment, ID: env.ID}})
	id := set.Value
	if id == "" {
		var err error
		if id, err = s.sbx().OwnBackend(ctx, env); err != nil {
			return nil //nolint:nilerr // there is none: the start says so
		}
	}
	list, err := s.containerBackends(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(b backendInstance) bool { return b.ci.ID == id })
	if i < 0 || !list[i].wantsDisks() || slices.Contains(list[i].drivers, driver) {
		return nil
	}
	const no = "That backend mounts disk images only, and a dev box keeps its files in a directory. "
	own := fmt.Sprintf("`kild config set sandbox.backend agent:gvisor --scope environment --id %s`", env.ID)
	refuse := func(detail string) error {
		return &coding.Problem{Status: http.StatusConflict, Code: "backend_no_devboxes", Title: "Dev boxes do not run on this sandbox backend", Detail: detail}
	}
	if set.Value == "" {
		return refuse(fmt.Sprintf("This server has no gVisor and sandbox.backend is not set, so Kild runs sandboxes on %s (%s). %s"+
			"Add gVisor (c/gvisor) in Settings → Components: new sandboxes and dev boxes then run on it. To keep the other sandboxes in microVMs, run `kild config set sandbox.backend %s`, and for this environment %s.",
			id, list[i].ci.Component, no, id, own))
	}
	where, fix := "for the whole server", "Go back to the default backend (gVisor): `kild config reset sandbox.backend`"
	switch {
	case set.Ref == nil:
		where, fix = "by "+set.Locked, "Remove it there and restart Kild to go back to the default backend (gVisor)"
	case set.Ref.Scope != config.ScopeInstance:
		where = fmt.Sprintf("for this %s", set.Ref.Scope)
		fix = fmt.Sprintf("Go back to what is set above it: `kild config reset sandbox.backend --scope %s --id %s`", set.Ref.Scope, set.Ref.ID)
	}
	return refuse(fmt.Sprintf("The setting sandbox.backend is %s (%s), set %s. %s"+
		"%s. Or keep it, and give this environment's sandboxes and dev boxes another one: %s. It is in Settings too, as Sandbox backend.",
		id, list[i].ci.Component, where, no, fix, own))
}

func (s *Server) startDevboxes(ctx context.Context) { s.devboxes().Open(ctx) }
func (s *Server) stopDevboxes()                     { s.devboxes().Close() }

// devboxBuild builds a dev box's Dockerfile with a builder that builds Dockerfiles.
func (s *Server) devboxBuild(ctx context.Context, b coding.DevBuild) (string, error) {
	comps := s.deploy.Components()
	var id string
	for _, in := range build.Instances(comps, "builder") {
		if in.Component == "b/dockerfile" || in.Component == "b/fake" {
			id = in.ID
			break
		}
	}
	if id == "" {
		return "", errors.New("no Dockerfile builder (b/dockerfile) is running: add one in Settings → Components, or use image instead of build")
	}
	bc, err := comps.Builder(id)
	if err != nil {
		return "", err
	}
	ref := ""
	if b.Branch != "" {
		ref = "refs/heads/" + b.Branch
	}
	src, notes, err := build.ResolveSource(ctx, comps, b.Repository, ref, b.Commit)
	for _, n := range notes {
		b.Log("Note: " + n)
	}
	if err != nil {
		return "", err
	}
	ctxDir := path.Clean(b.Context)
	if ctxDir == "." {
		ctxDir = ""
	}
	file := b.Dockerfile
	if ctxDir != "" {
		var ok bool
		if file, ok = strings.CutPrefix(b.Dockerfile, ctxDir+"/"); !ok {
			return "", fmt.Errorf("the Dockerfile %s is outside its build context %s: move it into the context", b.Dockerfile, b.Context)
		}
	}
	src.RootDir, src.ConfigPath = ctxDir, file
	repo := ""
	if v, ok := s.cfg.Resolve("deploy.build.image_repository", config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: b.Env.ProjectID}}).Value.(string); ok {
		repo = strings.TrimSuffix(strings.TrimSpace(v), "/")
	}
	if repo == "" {
		repo = registry.RefHost(s.cfg) + "/kild"
	}
	req := &builderv1.BuildRequest{BuildId: "devbox-" + b.Tag + "-" + domain.NewID("b"), Source: src, BuildArgs: b.Args,
		ImageRef: strings.ToLower(fmt.Sprintf("%s/%s/devbox:%s", repo, b.Env.ProjectID, b.Tag))}
	if b.Node != "" {
		if req.Platforms, err = s.devboxPlatform(ctx, bc, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: b.Env.ProjectID}, {Scope: config.ScopeEnvironment, ID: b.Env.ID}}, id, b.Node, req.ImageRef); err != nil {
			return "", err
		}
	}
	var result *builderv1.BuildResult
	in := build.IsolatedBuild{Deployment: req.BuildId, Name: path.Base(b.Repository) + " (dev box)", Project: b.Env.ProjectID, Environment: b.Env.ID, Log: b.Log}
	if err := s.deploy.Isolate(ctx, in, id, bc, req, func(bc builderv1connect.BuilderServiceClient) (err error) {
		result, err = s.devboxBuilt(ctx, bc, req, b.Log)
		return err
	}); err != nil {
		return "", err
	}
	if result.GetImageRef() == "" {
		return "", errors.New("the builder finished without an image: see the log above")
	}
	img := result.ImageRef
	if result.Digest != "" && !strings.Contains(img, "@") {
		img += "@" + result.Digest
	}
	return img, nil
}

// devboxBuilt runs the build and passes on what it says.
func (s *Server) devboxBuilt(ctx context.Context, bc builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, log func(string)) (result *builderv1.BuildResult, err error) {
	stream, err := bc.Build(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	for stream.Receive() {
		switch ev := stream.Msg().Event.(type) {
		case *builderv1.BuildResponse_StepStarted:
			log("> " + ev.StepStarted.Name)
		case *builderv1.BuildResponse_Log:
			for _, l := range strings.Split(strings.TrimRight(ev.Log.Text, "\n"), "\n") {
				log(l)
			}
		case *builderv1.BuildResponse_StepFinished:
			if ev.StepFinished.Error != "" {
				log("ERROR: " + ev.StepFinished.Error)
			}
		case *builderv1.BuildResponse_Result:
			result = ev.Result
		case *builderv1.BuildResponse_Hold:
			if err := s.deploy.Hold(ctx, req, ev.Hold); err != nil {
				return nil, err
			}
		}
	}
	return result, stream.Err()
}

// devboxPlatform is what to build an image for that a node runs, nil when that
// is what the builder makes anyway. It fails before minutes go into a build the
// node could not get or run.
func (s *Server) devboxPlatform(ctx context.Context, bc builderv1connect.BuilderServiceClient, chain config.Chain, builder, node, ref string) ([]string, error) {
	n, err := s.nodes.Usable(node)
	if err != nil {
		return nil, err
	}
	if _, err := s.nodeImage(node, ref); err != nil {
		return nil, fmt.Errorf("it was not started, as node %s could not get the image: %w", n.Name, err)
	}
	if n.Arch == "" || n.Arch == runtime.GOARCH {
		return nil, nil
	}
	want := "linux/" + n.Arch
	if s.builders.Offers() { // which machine builds it, or why none can, is found out by the build
		return []string{want}, nil
	}
	if err := build.Emulate(s.cfg, chain, n.Arch); err != nil {
		return nil, fmt.Errorf("node %s has an %s processor: %w. Or use image in devcontainer.json with an image that has linux/%s", n.Name, n.Arch, err, n.Arch)
	}
	res, err := bc.GetCapabilities(ctx, connect.NewRequest(&builderv1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, fmt.Errorf("asking the builder %s whether it builds for %s: %w", builder, want, err)
	}
	if ok := res.Msg.GetCapabilities().GetPlatforms(); !slices.Contains(ok, want) {
		return nil, fmt.Errorf("node %s has an %s processor, and the builder %s builds for %s only. Use image in devcontainer.json with an image that has %s, "+
			"create the dev box on a machine with another processor, or add %s to the builder's platforms in Settings, Components",
			n.Name, n.Arch, builder, strings.Join(ok, ", "), want, want)
	}
	return []string{want}, nil
}

func devEnv(e *domain.Environment, pr *domain.Project) coding.DevEnv {
	return coding.DevEnv{ID: e.ID, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID}
}

// devboxSource refuses a source that p may not use (sources.github.share). want is the one asked for, or "".
func (s *Server) devboxSource(ctx context.Context, p *auth.Principal, pr *domain.Project, want string) error {
	id, err := s.devbx.CloneSource(ctx, want)
	if err != nil {
		return err
	}
	return s.Teams().MayUseSource(ctx, p, id, pr)
}

// devboxEnv is where a new dev box or prebuild runs: the given environment of
// the project, else its first one.
func (s *Server) devboxEnv(ctx context.Context, p *auth.Principal, act authz.Action, projectID, envID string) (*domain.Environment, *domain.Project, error) {
	if envID == "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
		if err != nil {
			return nil, nil, err
		}
		envs, err := s.st.ListEnvironments(ctx, pr.ID)
		if err != nil {
			return nil, nil, err
		}
		if len(envs) == 0 {
			return nil, nil, problem(http.StatusConflict, "no_environment", "No environment", "Dev boxes run in one of the project's environments, and it has none. Add an environment first.")
		}
		envID = envs[0].ID
	}
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, err
	}
	if pr.ID != projectID {
		return nil, nil, problem(http.StatusUnprocessableEntity, "invalid", "Environment not in this project", envID+" belongs to another project.")
	}
	return e, pr, nil
}

func isDevboxID(id string) bool { return strings.HasPrefix(id, "devbox_") }

// devboxSandbox is the sandbox the caller's own dev box is in now.
func (s *Server) devboxSandbox(ctx context.Context, p *auth.Principal, id string) (string, error) {
	if _, _, _, err := s.devboxAccess(ctx, p, id, true); err != nil { // first: its state is not for strangers
		return "", err
	}
	return s.devboxes().SandboxOf(ctx, id)
}

// devboxAccess loads a dev box and checks access: owner-only operations
// need the caller to own it; stop and delete also let project managers in.
func (s *Server) devboxAccess(ctx context.Context, p *auth.Principal, id string, ownerOnly bool) (*coding.Devbox, []string, coding.DevEnv, error) {
	b, log, err := s.devboxes().Get(ctx, id)
	if err != nil {
		return nil, nil, coding.DevEnv{}, err
	}
	e, pr, err := s.Authz.Env(ctx, p, authz.Read, b.EnvironmentID)
	if err != nil {
		return nil, nil, coding.DevEnv{}, err
	}
	env := devEnv(e, pr)
	if b.OwnerID == p.User.ID && inPerson(p) {
		if _, _, err := s.Authz.Env(ctx, p, authz.Edit, b.EnvironmentID); err != nil {
			return nil, nil, env, err
		}
		return b, log, env, nil
	}
	if ownerOnly {
		return nil, nil, env, problem(http.StatusForbidden, "not_owner", "Not your dev box",
			"Dev boxes are personal: only their owner starts, rebuilds and opens them. Create your own from the same repository.")
	}
	if _, err := s.Authz.Project(ctx, p, authz.Manage, pr.ID); err != nil {
		return nil, nil, env, problem(http.StatusForbidden, "not_owner", "Not your dev box",
			"Only its owner, or a project admin, stops or deletes someone's dev box.")
	}
	return b, log, env, nil
}

// devboxOpenURLs adds the owner's openUrl (with the sandbox's access token) to its ports.
func (s *Server) devboxOpenURLs(ctx context.Context, b *coding.Devbox) {
	if b.SandboxID == "" || len(b.Ports) == 0 {
		return
	}
	l, err := s.sbx().Ports(ctx, b.SandboxID)
	if err != nil || l.AccessToken == "" {
		return
	}
	for i := range b.Ports {
		if u := b.Ports[i].URL; u != "" {
			b.Ports[i].OpenURL = u + "/?" + sandbox.TokenQuery + "=" + l.AccessToken
			if b.Ports[i].Editor && b.EditorKey != "" {
				b.Ports[i].OpenURL += "&tkn=" + b.EditorKey // openvscode-server's own check
			}
		}
	}
}

// inPerson reports whether p is the person and not a token that only carries
// their name: a project's, a deploy's or a CI job's.
func inPerson(p *auth.Principal) bool {
	return p.Token == nil || p.Token.Type == domain.TokenPersonal || p.Token.Type == domain.TokenSession
}

// devboxGuard refuses a dev box's sandbox to everyone but its owner (D292).
// Prebuilds' sandboxes have no owner: nobody opens them.
func devboxGuard(sb *sandbox.Sandbox, p *auth.Principal) error {
	if _, ok := sb.Metadata[coding.MetaDevbox]; !ok || sb.Metadata[coding.MetaDevboxOwner] == p.User.ID && p.User.ID != "" && inPerson(p) {
		return nil
	}
	return problem(http.StatusForbidden, "devbox_owner_only", "Someone's dev box",
		"This sandbox is "+sb.Metadata[coding.MetaDevbox]+", a personal dev box: only its owner opens its shells, files, SSH and ports. Create your own dev box from the same repository.")
}

func (s *Server) registerDevboxes() {
	s.initDevboxes()
	d := s.devboxes()
	tags := []string{"Dev boxes"}
	type boxOut struct{ Body *coding.Devbox }

	type listIn struct {
		ID    string `path:"id"`
		Owner string `query:"owner" enum:"me,all" default:"all" doc:"me: only yours."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-devboxes", Method: http.MethodGet, Path: "/v1/projects/{id}/devboxes", Tags: tags,
		Summary: "List dev boxes", Description: "Newest first, with their live state, and your quotas. Everyone in the project sees the list; only owners open them. " +
			"Live: devbox.updated and devbox.deleted on project.<id>."},
		func(ctx context.Context, in *listIn) (*struct{ Body DevboxList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			owner := ""
			if in.Owner == "me" {
				owner = p.User.ID
			}
			items, err := d.List(ctx, pr.ID, owner)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			c := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: pr.WorkspaceID}, {Scope: config.ScopeProject, ID: pr.ID}}
			l := DevboxLimits{Enabled: coding.SetDevEnabled.Get(s.cfg, c), MaxRunning: coding.SetDevMaxRunning.Get(s.cfg, c), MaxTotal: coding.SetDevMaxTotal.Get(s.cfg, c),
				MaxDiskBytes: int64(coding.SetDevUserDisk.Get(s.cfg, c)), ProjectRunning: coding.SetDevProjectRunning.Get(s.cfg, c), ProjectTotal: coding.SetDevProjectTotal.Get(s.cfg, c),
				DiskDefault: int64(coding.SetDevDisk.Get(s.cfg, c)), DiskMax: int64(coding.SetDevDiskMax.Get(s.cfg, c)), CPU: coding.SetDevCPU.Get(s.cfg, c),
				MemoryBytes: int64(coding.SetDevMemory.Get(s.cfg, c)), IdleTimeoutMs: coding.SetDevIdle.Get(s.cfg, c).Milliseconds()}
			for _, b := range items {
				if b.OwnerID != p.User.ID {
					continue
				}
				l.Total++
				l.DiskBytes += b.DiskBytes
				switch b.State {
				case coding.DevCreating, coding.DevSettingUp, coding.DevRunning, coding.DevStarting:
					l.Running++
				case coding.DevSetupFailed:
					if b.Up {
						l.Running++
					}
				}
			}
			if items == nil {
				items = []*coding.Devbox{}
			}
			out := DevboxList{Items: items, Limits: l, Owners: map[string]string{}}
			_, err = s.Authz.Project(ctx, p, authz.Manage, pr.ID)
			out.CanManage = err == nil
			ids := make([]string, 0, len(items))
			for _, b := range items {
				ids = append(ids, b.OwnerID)
			}
			if users, err := s.st.GetUsers(ctx, ids); err == nil {
				for id, u := range users {
					out.Owners[id] = firstNonEmpty(u.Name, u.Email)
				}
			}
			return &struct{ Body DevboxList }{out}, nil
		})

	type createIn struct {
		ID   string `path:"id"`
		Body coding.DevboxCreate
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-devbox", Method: http.MethodPost, Path: "/v1/projects/{id}/devboxes", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Create a dev box",
		Description: "Makes its volume (the environment's volume driver, mounted at /workspaces), starts its sandbox and sets it up in the background: clone, devcontainer.json " +
			"(image or Dockerfile, features, create commands), the browser editor and forwarded ports. It starts from the newest ready prebuild of the branch when there is one. " +
			"Needs the editor role on the environment; attach (the environment's private network and a service's variables) needs deploy rights on it, so a protected environment needs its grant. " +
			"Refused with what, why and how to fix when a quota (devbox.user.*, devbox.project.*) is full."},
		func(ctx context.Context, in *createIn) (*boxOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if !inPerson(p) {
				return nil, s.devboxFail(problem(http.StatusForbidden, "personal_only", "Dev boxes are personal",
					"This token acts for a project or a CI job, and a dev box belongs to a person. Log in (kild login) or use a personal access token (Settings → Tokens)."))
			}
			if in.Body.Attach { // checked first: on a protected environment its message is the one that helps
				if _, _, err := s.devboxEnv(ctx, p, authz.Deploy, in.ID, in.Body.EnvironmentID); errors.Is(err, authz.ErrForbidden) {
					return nil, s.devboxFail(problem(http.StatusForbidden, "attach_needs_deploy", "Attaching needs deploy rights",
						"A dev box on the environment's network, with a service's variables, can reach its databases and read its secrets, so it needs the right to deploy there "+
							"(for a protected environment, its grant). Ask a project admin for the grant, or create the dev box without attach."))
				}
			}
			e, pr, err := s.devboxEnv(ctx, p, authz.Edit, in.ID, in.Body.EnvironmentID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if err := s.devboxSource(ctx, p, pr, in.Body.Source); err != nil {
				return nil, s.devboxFail(err)
			}
			b, err := d.Create(ctx, devEnv(e, pr), p.User.ID, in.Body)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			s.auditAccess(ctx, "devbox.create", b.ID, b.Name, pr.ID, map[string]any{"environmentId": e.ID, "repository": b.Repository, "branch": b.Branch, "attach": in.Body.Attach, "service": b.Service, "kind": "devbox"})
			return &boxOut{b}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-devbox", Method: http.MethodGet, Path: "/v1/devboxes/{id}", Tags: tags,
		Summary: "Get a dev box", Description: "With its setup log. For its owner, ports carry openUrl (the URL with the token a browser needs for a private port). " +
			"In a session with mustConfirm (GET /v1/session) they do not, and nothing opens the dev box: a password comes first (POST /v1/peers/main/confirm)."},
		func(ctx context.Context, in *idPath) (*struct{ Body DevboxView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			b, log, err := d.Get(ctx, in.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, b.EnvironmentID); err != nil {
				return nil, s.devboxFail(err)
			}
			v := DevboxView{Devbox: b, Log: log, Owner: b.OwnerID == p.User.ID && inPerson(p), Docs: s.devboxViewDocs(b)}
			if b.Service != "" && !v.Owner { // its commands may print the service's secrets
				if _, err := s.Authz.Project(ctx, p, authz.Manage, b.ProjectID); err != nil {
					v.Log = []string{"This log is for its owner and project admins: the dev box has a service's variables, and its commands may print them."}
				}
			}
			if v.Log == nil {
				v.Log = []string{}
			}
			if v.Owner {
				if _, _, err := s.Authz.Env(ctx, p, authz.Edit, b.EnvironmentID); err == nil && s.Auth.Lasting(p) == nil { // a read-only token opens nothing
					s.devboxOpenURLs(ctx, b)
				}
				if v.Git, err = d.GitPush(ctx, b, p.User.ID); err != nil {
					return nil, s.devboxFail(err)
				}
			}
			return &struct{ Body DevboxView }{v}, nil
		})

	type deleteIn struct {
		ID      string `path:"id"`
		Confirm string `query:"confirm" doc:"true: delete it, its sandbox and its volume (its files). Needed."`
		Force   bool   `query:"force" doc:"Remove it from Kild even when its sandbox or a volume cannot be deleted (a delete that answered delete_failed). What could not be deleted stays on the machine; the audit entry keeps what that is."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-devbox", Method: http.MethodDelete, Path: "/v1/devboxes/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a dev box", Description: "Deletes it with its sandbox and its volume: uncommitted and unpushed work in it is lost. Its owner, or a project admin. Needs ?confirm=true. " +
			"When its sandbox or a volume cannot be deleted the answer has the code delete_failed and it stays; force=true then removes it from Kild anyway."},
		func(ctx context.Context, in *deleteIn) (*struct{}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			b, _, env, err := s.devboxAccess(ctx, p, in.ID, false)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if in.Confirm != "true" {
				return nil, s.devboxFail(confirmRequired(fmt.Sprintf("Deleting dev box “%s” and its files", b.Name), "?confirm=true"))
			}
			meta := map[string]any{"ownerId": b.OwnerID, "repository": b.Repository, "kind": "devbox"}
			if in.Force {
				left, err := d.Forget(ctx, b.ID)
				if err != nil {
					return nil, s.devboxFail(err)
				}
				if left != "" {
					meta["forced"], meta["leftOnHost"] = true, left
				}
			} else if err := d.Delete(ctx, b.ID); err != nil {
				return nil, s.devboxFail(err)
			}
			s.auditAccess(ctx, "devbox.delete", b.ID, b.Name, env.ProjectID, meta)
			return nil, nil
		})

	for _, op := range []struct {
		name, summary, desc string
		ownerOnly           bool
		do                  func(ctx context.Context, env coding.DevEnv, id string) (*coding.Devbox, error)
	}{
		{"start", "Start a dev box", "Resumes it where it stopped (memory and files). When its sandbox cannot resume it starts fresh from the image with the same volume, and says so in notice. Counts against devbox.user.max_running. An attached one needs deploy rights, as creating it did.", true, d.Start},
		{"stop", "Stop a dev box", "Pauses it: its memory and files are kept and it no longer counts as running. Its owner, or a project admin.", false, d.Stop},
		{"rebuild", "Rebuild a dev box", "Sets it up again from its devcontainer.json in a new sandbox, keeping its volume (files under /workspaces; one with no volumeDriver starts over from the repository). Retries a failed setup.", true, d.Rebuild},
	} {
		huma.Register(s.api, huma.Operation{OperationID: op.name + "-devbox", Method: http.MethodPost, Path: "/v1/devboxes/{id}/" + op.name, Tags: tags,
			Summary: op.summary, Description: op.desc},
			func(ctx context.Context, in *idPath) (*boxOut, error) {
				p, err := me(ctx)
				if err != nil {
					return nil, s.devboxFail(err)
				}
				b, _, env, err := s.devboxAccess(ctx, p, in.ID, op.ownerOnly)
				if err != nil {
					return nil, s.devboxFail(err)
				}
				if op.name != "stop" && b.Network == sandbox.NetPrivate { // what attaching needed, it still needs
					if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, b.EnvironmentID); errors.Is(err, authz.ErrForbidden) {
						return nil, s.devboxFail(problem(http.StatusForbidden, "attach_needs_deploy", "This dev box needs deploy rights",
							"It is on the environment's network, and you may no longer deploy there. Its files are kept. Ask a project admin for the right to deploy (for a protected environment, its grant), "+
								"or create a dev box that is not attached."))
					} else if err != nil {
						return nil, s.devboxFail(err)
					}
				}
				out, err := op.do(ctx, env, b.ID)
				if err != nil {
					return nil, s.devboxFail(err)
				}
				s.auditAccess(ctx, "devbox."+op.name, b.ID, b.Name, env.ProjectID, map[string]any{"ownerId": b.OwnerID, "kind": "devbox"})
				return &boxOut{out}, nil
			})
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-devbox-prebuilds", Method: http.MethodGet, Path: "/v1/projects/{id}/devboxes/prebuilds", Tags: tags,
		Summary: "Dev box prebuilds", Description: "The branches prebuilt on every push, and the prebuilds. Live: devbox.prebuild.updated and devbox.prebuilds.updated on project.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body DevboxPrebuilds }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			pr, err := s.Authz.Project(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			c, err := d.PrebuildSettings(ctx, pr.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			items, err := d.Prebuilds(ctx, pr.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if items == nil {
				items = []*coding.Prebuild{}
			}
			return &struct{ Body DevboxPrebuilds }{DevboxPrebuilds{Settings: c, Items: items}}, nil
		})

	type prebuildSetIn struct {
		ID   string `path:"id"`
		Body coding.PrebuildConfig
	}
	huma.Register(s.api, huma.Operation{OperationID: "set-devbox-prebuilds", Method: http.MethodPut, Path: "/v1/projects/{id}/devboxes/prebuilds", Tags: tags,
		Summary: "Set dev box prebuilds", Description: "The branches to prebuild on every push and the environment prebuilds run in (default: the project's first). " +
			"A prebuild clones, installs features and runs onCreateCommand and updateContentCommand with no one's secrets, then keeps a snapshot. Needs the editor role."},
		func(ctx context.Context, in *prebuildSetIn) (*struct{ Body *coding.PrebuildConfig }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			e, pr, err := s.devboxEnv(ctx, p, authz.Edit, in.ID, in.Body.EnvironmentID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			old, err := d.PrebuildSettings(ctx, pr.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			for _, t := range in.Body.Targets {
				if slices.Contains(old.Targets, t) { // an admin's may stay
					continue
				}
				if err := s.devboxSource(ctx, p, pr, t.Source); err != nil {
					return nil, s.devboxFail(err)
				}
			}
			c, err := d.SetPrebuildSettings(ctx, devEnv(e, pr), in.Body)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			s.auditAccess(ctx, "devbox.prebuilds.update", pr.ID, pr.Name, pr.ID, map[string]any{"environmentId": e.ID, "targets": len(c.Targets), "kind": "devbox"})
			return &struct{ Body *coding.PrebuildConfig }{c}, nil
		})

	type prebuildRunIn struct {
		ID   string `path:"id"`
		Body coding.PrebuildTarget
	}
	huma.Register(s.api, huma.Operation{OperationID: "run-devbox-prebuild", Method: http.MethodPost, Path: "/v1/projects/{id}/devboxes/prebuilds/run", Tags: tags, DefaultStatus: http.StatusAccepted,
		Summary: "Prebuild a branch now", Description: "Prebuilds the branch's newest commit now (a running prebuild of the same branch is cancelled: the newest wins), in the prebuilds' environment. Needs the editor role."},
		func(ctx context.Context, in *prebuildRunIn) (*struct{ Body *coding.Prebuild }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			c, err := d.PrebuildSettings(ctx, in.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			e, pr, err := s.devboxEnv(ctx, p, authz.Edit, in.ID, c.EnvironmentID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if err := s.devboxSource(ctx, p, pr, in.Body.Source); err != nil {
				return nil, s.devboxFail(err)
			}
			pb, err := d.RequestPrebuild(ctx, devEnv(e, pr), in.Body, "")
			if err != nil {
				return nil, s.devboxFail(err)
			}
			s.auditAccess(ctx, "devbox.prebuild.run", pb.ID, in.Body.Repository+" "+in.Body.Branch, pr.ID, map[string]any{"environmentId": e.ID, "kind": "devbox"})
			return &struct{ Body *coding.Prebuild }{pb}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-devbox-prebuild", Method: http.MethodGet, Path: "/v1/devbox-prebuilds/{id}", Tags: tags,
		Summary: "Get a prebuild", Description: "With its log."},
		func(ctx context.Context, in *idPath) (*struct{ Body *coding.Prebuild }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			pb, err := d.GetPrebuild(ctx, in.ID)
			if err != nil {
				return nil, s.devboxFail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, pb.ProjectID); err != nil {
				return nil, s.devboxFail(err)
			}
			return &struct{ Body *coding.Prebuild }{pb}, nil
		})

	// git's credential helper in a dev box: its own token, no user session (D292).
	s.mux.HandleFunc("POST /v1/devbox-git/credential", s.serveDevboxGitCredential)
	s.registerDevboxGitCredentials()
}

// serveDevboxGitCredential answers git-credential(1) for a dev box's helper:
// ?op=get (the default), store or erase.
func (s *Server) serveDevboxGitCredential(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get("X-Kild-Devbox-Token")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large", "git sends a few lines; this was over 64 KiB.")
		return
	}
	out, err := s.devboxes().GitCredential(r.Context(), token, r.URL.Query().Get("op"), string(body))
	switch {
	case errors.Is(err, coding.ErrBadDevToken):
		writeProblem(w, http.StatusUnauthorized, "bad_devbox_token", "Dev box token not valid",
			"The token in /workspaces/.kild/token is not this dev box's current one (it was rebuilt, deleted, or its owner left the project). Rebuild the dev box to get a new one.")
		return
	case err != nil:
		writeProblem(w, http.StatusBadGateway, "source_unavailable", "No credential", err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, out)
}
