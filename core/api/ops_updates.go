package api

// Automatic updates for deployed apps (P2b, docs/17-adopted-features.md;
// engine in core/autoupdate). This file is the engine's host (what it needs
// from the rest of Kild) and the API the Updates screen (web/src/updates),
// `kild updates` and other apps use. Settings are the service's Updates group
// (ops_updates_schema.go); project defaults are the autoupdate.default.* config entries.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

type updateHost struct{ s *Server }

// updateSpec is the part of a resource's spec the updater reads.
type updateSpec struct {
	Source struct {
		Repo  string `json:"repo"`
		Image string `json:"image"`
	} `json:"source"`
	Config autoupdate.Settings `json:"config"`
}

// updateAuthor is the changeset author of a service's staged updates (one draft per service).
func updateAuthor(resID string) string { return "kild-updates:" + resID }

func (h updateHost) Services(ctx context.Context) ([]autoupdate.Service, error) {
	s := h.s
	list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, store.Page{Limit: 100_000})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list.Items))
	projects := map[string]*domain.Project{}
	for i, p := range list.Items {
		ids[i], projects[p.ID] = p.ID, p
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	var bases map[string][]autoupdate.BaseImage // built services' base images (base image watch, D204)
	forks := map[string]bool{}                  // environments whose code a stranger wrote
	if autoupdate.SetBaseEnabled.Get(s.cfg, config.Instance) {
		if bases = s.scanBases(ctx, envIDs); len(bases) > 0 {
			pvs, err := previews.List(ctx, s.st)
			if err != nil {
				return nil, err
			}
			for _, pv := range pvs {
				forks[pv.EnvironmentID] = pv.Fork
			}
		}
	}
	var out []autoupdate.Service
	for _, e := range envs {
		rev := heads[e.ID]
		if rev == nil || rev.Document == nil {
			continue
		}
		chain := config.Chain{{Scope: config.ScopeInstance}}
		if pr := projects[e.ProjectID]; pr != nil && pr.WorkspaceID != "" {
			chain = append(chain, config.Ref{Scope: config.ScopeWorkspace, ID: pr.WorkspaceID})
		}
		chain = append(chain, config.Ref{Scope: config.ScopeProject, ID: e.ProjectID}, config.Ref{Scope: config.ScopeEnvironment, ID: e.ID})
		tmpl := map[string]string{} // template id/service → image, once per environment
		for rid, r := range rev.Document.Resources {
			if (r.Kind != domain.KindService && r.Kind != domain.KindDatabase) || len(r.Spec) == 0 || r.InHA() { // a group's images are changed for all of it at once (D360)
				continue
			}
			var sp updateSpec
			if json.Unmarshal(r.Spec, &sp) != nil {
				continue
			}
			if sp.Source.Repo != "" {
				if sv, ok := baseService(s.cfg, chain, e, rid, r, sp, bases[e.ID+"/"+rid]); ok {
					sv.Fork = forks[e.ID]
					out = append(out, sv)
				}
				continue
			}
			if sp.Source.Image == "" {
				continue
			}
			pol := sp.Config.Policy(s.cfg, chain)
			if pol.Mode == "" || pol.Mode == autoupdate.ModeOff {
				continue
			}
			sv := autoupdate.Service{ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: rid, Name: r.Name, Kind: string(r.Kind), Image: sp.Source.Image, Policy: pol}
			if m := templateMeta(r); m != nil && m.ID != "" {
				k := m.ID + "/" + m.Service
				if _, ok := tmpl[k]; !ok {
					tmpl[k] = s.templateImage(m, chain)
				}
				sv.TemplateImage = tmpl[k]
			}
			out = append(out, sv)
		}
	}
	return out, nil
}

// baseService follows the base images of a service built from a repository
// (D204). Its Updates setting applies; left on Project default it notifies
// unless the project default is stronger, so a moved base is never silent
// while updates.base.enabled is on. Off stays off.
func baseService(cfg *config.Resolver, chain config.Chain, e *domain.Environment, rid string, r *domain.Resource, sp updateSpec, b []autoupdate.BaseImage) (autoupdate.Service, bool) {
	if len(b) == 0 { // built before base image watch, or nothing recorded yet: the watch starts at the next build
		return autoupdate.Service{}, false
	}
	pol := sp.Config.Policy(cfg, chain)
	if m := strings.TrimSpace(sp.Config.Mode); (m == "" || m == autoupdate.ModeDefault) && (pol.Mode == "" || pol.Mode == autoupdate.ModeOff) {
		pol.Mode = autoupdate.ModeNotify
	}
	if pol.Mode == autoupdate.ModeOff {
		return autoupdate.Service{}, false
	}
	pol.Source = autoupdate.SourceBase
	return autoupdate.Service{ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: rid, Name: r.Name, Kind: string(r.Kind), Image: b[0].Ref, Policy: pol, Bases: b}, true
}

// templateImage is the image the bundled template renders for a service now,
// with this instance's version settings (ui.add.versions.*); "" when unknown.
func (s *Server) templateImage(m *templates.Meta, chain config.Chain) string {
	cat, err := bundledCatalog()
	if err != nil {
		return ""
	}
	t := cat.Get(m.ID)
	if t == nil {
		return ""
	}
	plan, err := templates.Render(t, templates.RenderInput{Options: func(in templates.Input, _ map[string]string) []string { return s.inputOptions(in, chain) }})
	if err != nil {
		return ""
	}
	for _, r := range plan.Resources {
		if r.Key == m.Service || (m.Service == "" && r.Image != "") {
			return r.Image
		}
	}
	return ""
}

var errNoRegistry = errors.New("the embedded registry is off, and automatic updates read registries through it: set registry.enabled=true (KILD_REGISTRY_ENABLED=true) and restart kild")

func (h updateHost) Digest(ctx context.Context, ref string) (string, error) {
	if h.s.cache.reg == nil {
		return "", errNoRegistry
	}
	return h.s.cache.reg.RemoteDigest(ctx, ref)
}

func (h updateHost) Tags(ctx context.Context, ref string, max int) ([]string, error) {
	if h.s.cache.reg == nil {
		return nil, errNoRegistry
	}
	return h.s.cache.reg.RemoteTags(ctx, ref, max)
}

func (h updateHost) Labels(ctx context.Context, ref string) (map[string]string, error) {
	if h.s.cache.reg == nil {
		return nil, errNoRegistry
	}
	return h.s.cache.reg.RemoteLabels(ctx, ref)
}

// Prefetch pulls a digest-pinned image through the pull-through cache, so
// the staged update deploys without downloading.
func (h updateHost) Prefetch(ctx context.Context, ref string) error {
	reg := h.s.cache.reg
	if reg == nil || reg.Addr() == "" || !registry.MirrorEnabled(h.s.cfg) {
		return errNoRegistry
	}
	host, repo, _ := registry.SplitImageRef(ref)
	_, dg, _ := strings.Cut(ref, "@")
	base := "http://" + reg.Addr() + "/v2/" + registry.MirrorPrefix(h.s.cfg) + "/" + host + "/" + repo
	get := func(path string, v any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }() // read below
		if res.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			return fmt.Errorf("pre-pull %s: HTTP %d: %s", path, res.StatusCode, b)
		}
		if v == nil {
			_, err = io.Copy(io.Discard, res.Body)
			return err
		}
		return json.NewDecoder(res.Body).Decode(v)
	}
	type desc struct {
		Digest   string `json:"digest"`
		Platform *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	}
	var m struct {
		Config    *desc  `json:"config"`
		Layers    []desc `json:"layers"`
		Manifests []desc `json:"manifests"`
	}
	if err := get("/manifests/"+dg, &m); err != nil {
		return err
	}
	for _, c := range m.Manifests {
		if c.Platform != nil && c.Platform.OS == "linux" && c.Platform.Architecture == runtime.GOARCH {
			m.Manifests = nil
			if err := get("/manifests/"+c.Digest, &m); err != nil {
				return err
			}
			break
		}
	}
	if m.Config != nil {
		m.Layers = append(m.Layers, *m.Config)
	}
	for _, l := range m.Layers {
		if err := get("/blobs/"+l.Digest, nil); err != nil {
			return err
		}
	}
	return nil
}

// Gate asks the deploy gates (approvals, freeze windows, schedules,
// dependencies: core/gates, docs/26-p2b-build.md "Seams") whether a deploy may start now.
func (h updateHost) Gate(ctx context.Context, sv autoupdate.Service) error {
	if err := h.s.travelling(ctx, h.s.st, sv.EnvironmentID, sv.ResourceID); err != nil { // D379
		return err
	}
	return h.s.gates.MayStart(ctx, sv.EnvironmentID, deploy.TriggerUpdate)
}

// Save takes a snapshot of every volume the service uses and/or queues a
// backup of the service, through P2's snapshot API and core/backup.
func (h updateHost) Save(ctx context.Context, sv autoupdate.Service, before string) ([]autoupdate.Saved, error) {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	env, err := s.st.GetEnvironment(ctx, sv.EnvironmentID)
	if err != nil {
		return nil, err
	}
	rev, err := s.st.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return nil, err
	}
	r := rev.Document.Resources[sv.ResourceID]
	if r == nil {
		return nil, fmt.Errorf("service %s: %w", sv.ResourceID, store.ErrNotFound)
	}
	var out []autoupdate.Saved
	if before == autoupdate.BeforeSnapshot || before == autoupdate.BeforeBoth {
		if len(r.Volumes) == 0 {
			return out, fmt.Errorf("%s has no volume to snapshot: set Before updating to backup or nothing, or attach a volume", sv.Name)
		}
		for _, va := range r.Volumes {
			t, err := s.volumeOf(ctx, env, rev.Document, va.Volume)
			if err != nil {
				return out, fmt.Errorf("snapshot of volume %s: %w", va.Volume, err)
			}
			name := "Before update " + time.Now().UTC().Format("2006-01-02 15:04")
			labels := map[string]string{snapLabelName: name, snapLabelReason: "pre-update", snapLabelActor: "system", snapLabelActorName: "Automatic updates",
				deploy.LabelEnvironment: env.ID, deploy.LabelResource: va.Volume}
			c2, cancel := context.WithTimeout(ctx, setSnapshotTimeout.Get(s.cfg, config.Instance))
			res, err := t.driver.Snapshot(c2, connect.NewRequest(&volumev1.SnapshotRequest{VolumeId: t.key, SnapshotId: strings.ReplaceAll(domain.NewID("snap"), "_", "-"), Labels: labels}))
			cancel()
			if err != nil {
				if connect.CodeOf(err) == connect.CodeUnimplemented {
					return out, errors.New(snapshotFix(s.driverComponent(ctx, t.instance)))
				}
				return out, fmt.Errorf("the volume driver could not snapshot %s: %s", t.res.Name, connectMsg(err))
			}
			out = append(out, autoupdate.Saved{Kind: "snapshot", ID: res.Msg.SnapshotId, ResourceID: va.Volume, Name: t.res.Name + ": " + name, State: "done"})
		}
	}
	if before == autoupdate.BeforeBackup || before == autoupdate.BeforeBoth {
		b, _, err := s.backupService().BackupNow(ctx, backup.Request{EnvironmentID: env.ID, ResourceID: sv.ResourceID, Note: "Before an automatic update of " + sv.Name})
		if err != nil {
			return out, fmt.Errorf("the backup could not start: %w. Set up a backup destination (Settings › Backups), or set Before updating to snapshot or nothing", err)
		}
		out = append(out, autoupdate.Saved{Kind: "backup", ID: b.ID, ResourceID: sv.ResourceID, Name: b.ResourceName, State: "pending"})
	}
	return out, nil
}

func (h updateHost) BackupState(ctx context.Context, id string) (string, string, error) {
	b, err := h.s.st.GetBackup(ctx, id)
	if err != nil {
		return "", "", err
	}
	switch b.State {
	case store.BackupSucceeded:
		return "done", "", nil
	case store.BackupFailed:
		msg := "see the backup's logs"
		if b.Error != nil {
			msg = strings.TrimSpace(b.Error.What + ": " + b.Error.Why + " " + b.Error.Fix)
		}
		return "failed", msg, nil
	}
	return "pending", "", nil
}

func (h updateHost) Stage(ctx context.Context, sv autoupdate.Service, image, message string) (string, error) {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	var id string
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, sv.EnvironmentID, updateAuthor(sv.ResourceID))
		if err != nil {
			return err
		}
		patch := mustJSON(map[string]any{"spec": map[string]any{"source": map[string]any{"image": image}}})
		if _, err := tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: sv.ResourceID, Op: domain.PatchUpdate, Value: patch}); err != nil {
			return err
		}
		id = cs.ID
		return tx.SetChangesetMessage(ctx, cs.ID, message)
	})
	return id, err
}

func (h updateHost) ApplyStaged(ctx context.Context, sv autoupdate.Service, changesetID string) error {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	env, err := s.st.GetEnvironment(ctx, sv.EnvironmentID)
	if err != nil {
		return err
	}
	_, _, err = s.applyChangeset(ctx, nil, env, func(tx store.Tx) (*domain.Changeset, error) { return tx.GetChangeset(ctx, changesetID) },
		"Automatic update of "+sv.Name, false, false, nil)
	return err
}

func (h updateHost) Discard(ctx context.Context, _ autoupdate.Service, changesetID string) error {
	return h.s.st.DiscardChangeset(store.WithActor(ctx, "system"), changesetID)
}

func (h updateHost) Deploy(ctx context.Context, sv autoupdate.Service, image, title string) (string, error) {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	env, err := s.st.GetEnvironment(ctx, sv.EnvironmentID)
	if err != nil {
		return "", err
	}
	proj, err := s.st.GetProject(ctx, env.ProjectID)
	if err != nil {
		return "", err
	}
	rev, err := s.st.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return "", err
	}
	if rev.Document == nil || rev.Document.Resources[sv.ResourceID] == nil {
		return "", fmt.Errorf("service %s: %w", sv.ResourceID, store.ErrNotFound)
	}
	var d *domain.Deployment
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		d, err = s.deploy.Create(ctx, tx, deploy.Request{Project: proj, Env: env, Doc: rev.Document, Revision: rev.Number, Resource: sv.ResourceID, Title: title, Image: image})
		return err
	})
	if err != nil {
		return "", err
	}
	return d.ID, nil
}

func (h updateHost) Deployment(ctx context.Context, id string) (*domain.Deployment, error) {
	return h.s.st.GetDeployment(ctx, id)
}

func (h updateHost) Rollback(ctx context.Context, sv autoupdate.Service, failedID string) (string, error) {
	s := h.s
	ctx = store.WithActor(ctx, "system")
	list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: sv.EnvironmentID, ResourceID: sv.ResourceID}, store.Page{Limit: 50})
	if err != nil {
		return "", err
	}
	var target *domain.Deployment
	for _, d := range list.Items { // newest first: the last one that was live before the failed update
		if d.ID != failedID && (d.State == domain.DeployRemoved || d.State == domain.DeployDraining || d.State == domain.DeployActive || d.State == domain.DeploySleeping) {
			target = d
			break
		}
	}
	if target == nil {
		return "", errors.New("no earlier deployment that was live to roll back to")
	}
	if err := s.beforeUpgrade(ctx, target); err != nil { // D364
		return "", err
	}
	var d *domain.Deployment
	err = s.st.Tx(ctx, func(tx store.Tx) error {
		d, err = s.deploy.Rollback(ctx, tx, target, "Rollback: automatic update failed its health checks")
		return err
	})
	if err != nil {
		return "", err
	}
	return d.ID, nil
}

// Restore brings back what was saved: a backup is restored through
// core/backup (its pipeline backs up the current data first and ends ready
// to swap); a snapshot becomes a new volume staged in place of the old one,
// into the draft of the person who asked (automatic restores leave snapshots for a person to restore).
func (h updateHost) Restore(ctx context.Context, sv autoupdate.Service, saved []autoupdate.Saved) (string, error) {
	s := h.s
	if store.Actor(ctx) == "" {
		ctx = store.WithActor(ctx, "system")
	}
	var done []string
	for _, x := range saved {
		switch {
		case x.Kind == "backup" && x.State == "done":
			r, err := s.backupService().StartRestore(ctx, backup.RestoreRequest{BackupID: x.ID})
			if err != nil {
				return strings.Join(done, " "), fmt.Errorf("restoring backup %s: %w", x.ID, err)
			}
			done = append(done, fmt.Sprintf("Restore %s of backup %s started; swap it in from the Backups tab when it is ready.", r.ID, x.ID))
		case x.Kind == "snapshot":
			if _, err := me(ctx); err != nil { // automatic: a person stages it, so it lands in their draft
				done = append(done, fmt.Sprintf("Snapshot %s (%s) is kept: restore it with Restore saved data on the Updates screen.", x.ID, x.Name))
				continue
			}
			env, err := s.st.GetEnvironment(ctx, sv.EnvironmentID)
			if err != nil {
				return strings.Join(done, " "), err
			}
			rev, err := s.st.GetRevision(ctx, env.ID, 0)
			if err != nil {
				return strings.Join(done, " "), err
			}
			t, err := s.volumeOf(ctx, env, rev.Document, x.ResourceID)
			if err != nil {
				return strings.Join(done, " "), err
			}
			sn, err := s.findSnapshot(ctx, t, x.ID)
			if err != nil {
				return strings.Join(done, " "), err
			}
			id, err := s.stageVolumeFrom(ctx, t, sn, "", true, true)
			if err != nil {
				return strings.Join(done, " "), fmt.Errorf("restoring snapshot %s: %w", x.ID, err)
			}
			done = append(done, fmt.Sprintf("Snapshot %s is restored into a new volume (%s), staged in place of %s: review and deploy it in the environment's changes.", x.ID, id, t.res.Name))
		}
	}
	return strings.Join(done, " "), nil
}

func (h updateHost) Notify(ctx context.Context, sv autoupdate.Service, kind, text string) {
	ev := activity.Event(store.WithActor(ctx, "system"), sv.ProjectID, activity.Entry{Kind: kind, Text: text, ActorID: "system",
		EnvironmentID: sv.EnvironmentID, ResourceID: sv.ResourceID})
	if err := h.s.bus.Publish(ctx, ev); err != nil {
		h.s.log.Warn("could not record an automatic update in the activity feed", "err", err)
	}
}

func (h updateHost) Audit(ctx context.Context, sv autoupdate.Service, action string, meta map[string]string) {
	if store.Actor(ctx) == "" {
		ctx = store.WithActor(ctx, "system")
	}
	err := h.s.st.Tx(ctx, func(tx store.Tx) error {
		if _, ok := tx.(audit.Store); !ok {
			return nil
		}
		err := audit.RecordWith(ctx, h.s.cfg, tx, audit.Entry{Action: action, TargetKind: "resource", TargetID: sv.ResourceID, TargetName: sv.Name, ProjectID: sv.ProjectID, Meta: meta})
		if errors.Is(err, audit.ErrUnsupported) {
			return nil
		}
		return err
	})
	if err != nil {
		h.s.log.Warn("audit", "action", action, "err", err)
	}
}

// ---- API ----

type updateBody struct {
	Version string `json:"version,omitempty" doc:"skip, unskip: the version (a digest or a tag). Default: the newest."`
	Digest  string `json:"digest,omitempty" doc:"Deprecated (P2): same as version."`
	Confirm bool   `json:"confirm,omitempty" doc:"apply: required for databases (a new database version can change its data files). restore: required."`
}

func (s *Server) registerUpdates() {
	utags := []string{"Automatic updates"}
	type listUpdatesIn struct {
		ProjectID string `query:"projectId" required:"true"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-image-updates", Method: http.MethodGet, Path: "/v1/image-updates", Tags: utags,
		Summary: "Services that follow new versions", Description: "Every service of the project with automatic updates on (its own setting or the project default), with its update state, what was saved before the last update, and history."},
		func(ctx context.Context, in *listUpdatesIn) (*struct{ Body []*autoupdate.UpdateState }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ProjectID); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*autoupdate.UpdateState }{s.cache.updates.List(in.ProjectID)}, nil
		})

	type updOut struct {
		Body *autoupdate.UpdateState
	}
	updateOp := func(id, method, path, summary, desc string, act authz.Action, run func(ctx context.Context, e *domain.Environment, r *domain.Resource, resID string, body *updateBody) (*autoupdate.UpdateState, error)) {
		type in struct {
			ID   string      `path:"id" doc:"Resource id."`
			Body *updateBody `required:"false"`
		}
		huma.Register(s.api, huma.Operation{OperationID: id, Method: method, Path: path, Tags: utags, Summary: summary, Description: desc},
			func(ctx context.Context, i *in) (*updOut, error) {
				p, err := me(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				e, _, _, r, err := s.resource(ctx, p, act, i.ID)
				if err != nil {
					return nil, s.fail(err)
				}
				b := i.Body
				if b == nil {
					b = &updateBody{}
				}
				if b.Version == "" {
					b.Version = b.Digest
				}
				st, err := run(ctx, e, r, i.ID, b)
				var pr *Problem
				switch {
				case errors.As(err, &pr):
					return nil, pr
				case errors.Is(err, autoupdate.ErrUnknown):
					return nil, problem(http.StatusConflict, "not_followed", "Automatic updates are off", err.Error())
				case errors.Is(err, autoupdate.ErrNothing):
					return nil, problem(http.StatusConflict, "no_update", "Already up to date", err.Error())
				case errors.Is(err, autoupdate.ErrBusy):
					return nil, problem(http.StatusConflict, "update_busy", "Update in progress", err.Error())
				case err != nil && st != nil:
					return nil, problem(http.StatusConflict, "update_not_started", "The update did not start", err.Error())
				case err != nil:
					return nil, s.fail(err)
				}
				return &updOut{st}, nil
			})
	}
	updateOp("get-image-update", http.MethodGet, "/v1/resources/{id}/image-update", "A service's update state", "Null body when it was never checked.", authz.Read,
		func(_ context.Context, e *domain.Environment, _ *domain.Resource, resID string, _ *updateBody) (*autoupdate.UpdateState, error) {
			return s.cache.updates.Status(e.ID, resID), nil
		})
	updateOp("check-image-update", http.MethodPost, "/v1/resources/{id}/image-update/check", "Check for a new version now",
		"Reads the registry (one HEAD for the digest track, the tag list otherwise) or the template catalog. In auto mode an update found is applied, inside the maintenance window and if the deploy gates allow.", authz.Deploy,
		func(ctx context.Context, e *domain.Environment, _ *domain.Resource, resID string, _ *updateBody) (*autoupdate.UpdateState, error) {
			return s.cache.updates.Check(ctx, e.ID, resID)
		})
	updateOp("apply-image-update", http.MethodPost, "/v1/resources/{id}/image-update/apply", "Apply the newest version now",
		"Any mode, outside the maintenance window, skipped versions too. Saves what the service's Before updating asks for, applies the staged changeset (tag updates), deploys, then watches it through the soak period. Databases need confirm: true.", authz.Deploy,
		func(ctx context.Context, e *domain.Environment, r *domain.Resource, resID string, b *updateBody) (*autoupdate.UpdateState, error) {
			if r.Kind == domain.KindDatabase && !b.Confirm {
				return nil, confirmRequired("Updating a database", `"confirm": true`)
			}
			return s.cache.updates.Apply(ctx, e.ID, resID)
		})
	updateOp("skip-image-update", http.MethodPost, "/v1/resources/{id}/image-update/skip", "Never apply a version automatically",
		"Puts the version (default: the newest) on the service's skip list and discards its staged changeset. For a permanent rule use the imageUpdateSkip setting (globs work).", authz.Deploy,
		func(ctx context.Context, e *domain.Environment, _ *domain.Resource, resID string, b *updateBody) (*autoupdate.UpdateState, error) {
			return s.cache.updates.Skip(ctx, e.ID, resID, b.Version)
		})
	updateOp("unskip-image-update", http.MethodPost, "/v1/resources/{id}/image-update/unskip", "Take a version off the skip list",
		"The next check (due at once) offers it again.", authz.Deploy,
		func(ctx context.Context, e *domain.Environment, _ *domain.Resource, resID string, b *updateBody) (*autoupdate.UpdateState, error) {
			if b.Version == "" {
				return nil, problem(http.StatusUnprocessableEntity, "version_required", "Which version?", `Send {"version": "<digest or tag>"} from the service's skipped list.`)
			}
			return s.cache.updates.Unskip(ctx, e.ID, resID, b.Version)
		})
	updateOp("restore-image-update", http.MethodPost, "/v1/resources/{id}/image-update/restore", "Restore what was saved before the last update",
		"Dangerous: brings data back to how it was before the update. Backups restore through the backup pipeline (which backs up the current data first, then waits for you to swap); snapshots become new volumes staged in place of the old ones. Needs confirm: true. Audited.", authz.Deploy,
		func(ctx context.Context, e *domain.Environment, r *domain.Resource, resID string, b *updateBody) (*autoupdate.UpdateState, error) {
			if !b.Confirm {
				return nil, confirmRequired("Restoring data saved before an update", `"confirm": true`)
			}
			st := s.cache.updates.Status(e.ID, resID)
			if st == nil || len(st.Saved) == 0 {
				return nil, problem(http.StatusConflict, "nothing_saved", "Nothing was saved", "No snapshot or backup was taken before this service's last update. Set its Before updating setting for the next one.")
			}
			sv := autoupdate.Service{ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: resID, Name: r.Name}
			h := updateHost{s}
			msg, err := h.Restore(ctx, sv, st.Saved)
			if err != nil {
				if msg != "" {
					msg = " Already done: " + msg
				}
				return nil, problem(http.StatusConflict, "restore_failed", "The restore did not finish", err.Error()+msg)
			}
			h.Audit(ctx, sv, "image.update.restore", map[string]string{"saved": fmt.Sprint(len(st.Saved)), "result": msg})
			h.Notify(ctx, sv, "image.update.restored", r.Name+": "+msg)
			return s.cache.updates.Status(e.ID, resID), nil
		})
}
