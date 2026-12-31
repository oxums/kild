package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/previews"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/static"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/timetravel"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/core/workflows"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// travelHost is what core/timetravel needs of deployments, the project and the
// machines (D379). ops_timetravel.go has the API.
type travelHost struct{ s *Server }

const travelBy = "time travel" // "Paused by time travel"

// travelLook is how often a resource is looked at that stops or starts.
const travelLook = 250 * time.Millisecond

func (h travelHost) Where(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string) (timetravel.Place, error) {
	b, err := h.s.deploy.ResourceBindings(ctx, env, doc, resID)
	if err != nil {
		return timetravel.Place{}, err
	}
	return h.place(ctx, env.ID, b, doc.Resources[resID])
}

func (h travelHost) Ran(ctx context.Context, d *domain.Deployment) (timetravel.Place, error) {
	snap := deploy.ReadSnapshot(d)
	return h.place(ctx, d.EnvironmentID, snap.Bindings, snap.Resource)
}

func (h travelHost) place(ctx context.Context, envID string, bindings map[string]string, r *domain.Resource) (timetravel.Place, error) {
	s := h.s
	at, err := s.deploy.PlaceWith(ctx, bindings)
	if err != nil {
		return timetravel.Place{}, err
	}
	driver := deploy.Anywhere(bindings[deploy.KindVolume])
	p := timetravel.Place{Driver: driver, Name: driver, ID: at.ID, Named: at.Named(), Claims: at.Claims()}
	if r == nil || s.fleet == nil || !s.fleet.On() {
		return p, nil
	}
	for _, v := range r.Volumes {
		if l, ok := s.fleet.Book.Lease(deploy.VolumeKey(envID, v.Volume)); ok && p.Node == "" {
			p.Node = l.Node
			for _, n := range s.fleet.List() {
				if n.ID == l.Node {
					p.Node = n.Name
				}
			}
		}
		p.Lost = cmp.Or(p.Lost, s.deploy.VolumeLost(envID, v.Volume))
	}
	return p, nil
}

// AsRan takes from ran what needs a deployment or a restart to take effect (D74).
func (h travelHost) AsRan(now, ran *domain.Document, id string, behind bool) *domain.Resource {
	is, was := now.Resources[id], ran.Resources[id]
	if is == nil || was == nil || is.HA != nil || was.HA != nil { // Kild writes what the parts of a group run
		return nil
	}
	alone := func(r *domain.Resource) (*domain.Document, any) {
		v := jsonValue(r)
		if _, ok := atPointer(v, "/spec/config"); !ok { // else all of it would count as one change
			setAt(v, "/spec/config", map[string]any{}, true)
		}
		c := &domain.Resource{}
		_ = json.Unmarshal(mustJSON(v), c) // it was marshalled a line ago
		return &domain.Document{Resources: map[string]*domain.Resource{id: c}}, v
	}
	a, from := alone(was)
	b, to := alone(is)
	differs := false
	for _, r := range domain.Diff(a, b).Resources {
		for _, f := range varFields(r.Fields, from, to) {
			ui, ptr := uiPathOf(f.Path)
			switch {
			case fieldImpact(ran, now, id, ui) == ImpactNone,
				ui == "name" && uniqueName(now, was.Name, id) != nil,
				ui == "files" && !behind && sameFiles(was.Files, is.Files): // they were written into it while it ran
				continue
			}
			v, set := atPointer(from, ptr)
			setAt(to, ptr, v, set)
			differs = true
		}
	}
	if !differs {
		return nil
	}
	out := &domain.Resource{}
	_ = json.Unmarshal(mustJSON(to), out)
	return out
}

// sameFiles says that files differ at most in content that is reloaded without a deployment.
func sameFiles(a, b []domain.FileMount) bool {
	return slices.EqualFunc(a, b, func(x, y domain.FileMount) bool {
		if deploy.Reloadable(x) && deploy.Reloadable(y) {
			x.Content, x.Encoding = y.Content, y.Encoding
		}
		return reflect.DeepEqual(x, y)
	})
}

func (h travelHost) Volumes(driver string) (volumev1connect.VolumeServiceClient, error) {
	return h.s.deploy.Components().Volume(driver)
}

func (h travelHost) Primary(ctx context.Context, doc *domain.Document, resID string) string {
	return h.s.haPrimary(ctx, doc, resID)
}

func (h travelHost) Vars(ctx context.Context, d *domain.Deployment) (map[string]string, error) {
	l, err := h.s.backupService().LiveOf(ctx, d.EnvironmentID, d.ResourceID, d.ID)
	if err != nil {
		return nil, err
	}
	return l.Vars(ctx)
}

// travelRefused is an API error as a run keeps it, with a fix that is right for
// a run and not for a deploy by hand.
func travelRefused(err error, fix string) error {
	var p interface {
		Problem() (int, string, string, string)
	}
	var own *Problem
	switch {
	case errors.As(err, &own):
		return backup.NewProblem(own.Code, own.Title, own.Detail, fix, store.ErrConflict)
	case errors.As(err, &p):
		_, code, title, detail := p.Problem()
		return backup.NewProblem(code, title, detail, fix, store.ErrConflict)
	}
	return err
}

func (h travelHost) Fits(ctx context.Context, st store.Ops, env *domain.Environment, now, doc *domain.Document) error {
	const change = "Take it from the other one, then try again."
	if err := h.s.checkPortsAtDeploy(ctx, st, env, now, doc); err != nil {
		return travelRefused(err, change)
	}
	if err := h.s.checkHostsAtDeploy(ctx, st, env, now, doc); err != nil {
		return travelRefused(err, change)
	}
	return travelRefused(h.s.gates.MayStart(ctx, env.ID, deploy.TriggerManual), "Wait until the window opens.")
}

func (h travelHost) Busy(ctx context.Context, st store.Ops, envID string) error {
	s := h.s
	head, err := st.GetRevision(ctx, envID, 0)
	if err != nil {
		return err
	}
	doc := head.Document
	busy := func(id, why, fix string) error {
		name := id
		if r := doc.Resources[id]; r != nil {
			name = r.Name
		}
		return backup.NewProblem("resource_busy", name+" is busy", why, fix, store.ErrConflict)
	}
	stays := func(id string) bool { return timetravel.Keeps(doc, id) }
	if id, why, fix, err := s.deploy.Underway(ctx, st, envID, stays); err != nil {
		return err
	} else if id != "" {
		return busy(id, why, fix)
	}
	rs, err := st.ListRestores(ctx, store.RestoreFilter{EnvironmentID: envID, States: []string{store.RestorePreparing, store.RestoreRestoring, store.RestoreVerifying}}, store.Page{Limit: 100})
	if err != nil {
		return err
	}
	for _, r := range rs.Items {
		if r.Purpose != backup.PurposeTravel && !stays(r.TargetResourceID) {
			return busy(r.TargetResourceID, "The restore "+r.ID+" of it is under way.", "Wait until it is done, or stop it in its Backups.")
		}
	}
	rots, err := rotationHost{s}.runs(ctx, st, envID, true)
	if err != nil {
		return err
	}
	for _, r := range rots {
		// One that waits to begin waits for the run too, and one that only has to retire the old value looks first whether it is in use again.
		if r.Step != rotation.StepFinish && (r.Step != rotation.StepCreate || r.State != rotation.StateWaiting) {
			return backup.NewProblem("resource_busy", r.OwnerName+" is busy", "Its "+r.Name+" is being rotated (step "+r.Step+").", "Wait until that is done, or cancel it: kild rotation cancel "+r.ID, store.ErrConflict)
		}
	}
	for id, r := range doc.Resources { // changes of its version and of its group
		if r.Kind == domain.KindDatabase && !stays(id) {
			if err := s.dbChanging(deploy.WithTravel(ctx, false), st, envID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h travelHost) Image(ctx context.Context, d *domain.Deployment) (timetravel.Image, error) {
	s, snap := h.s, deploy.ReadSnapshot(d)
	gone := timetravel.ImageGone
	if snap.RepoURL != "" && snap.CommitSha != "" { // an upload's source is not kept for long
		gone = timetravel.ImageBuild
	}
	r := snap.Resource
	switch {
	case r == nil:
		return timetravel.ImageGone, nil
	case r.Kind == domain.KindStatic:
		if s.static == nil {
			return gone, nil
		}
		set, err := s.static.FileSetOf(static.FilesOf(r))
		if err == nil {
			err = s.static.Blobs.Verify(set)
		}
		if err != nil { // a file or the list of them was cleaned up
			return gone, nil
		}
		return timetravel.ImageThere, nil
	case r.Kind == domain.KindFunction && functions.Of(r).Tier == functions.TierIsolate:
		a := functions.Of(r).Artifact
		if a == nil { // its files are in the deployment itself
			if len(functions.Of(r).Files) == 0 {
				return gone, nil
			}
			return timetravel.ImageThere, nil
		}
		if s.fn == nil {
			return timetravel.ImageGone, nil
		}
		_, f, err := s.fn.OpenArtifact(ctx, snap.ProjectID, d.ResourceID, a)
		if err != nil {
			return timetravel.ImageGone, ctx.Err()
		}
		return timetravel.ImageThere, f.Close()
	}
	name, digest, _ := strings.Cut(d.ImageDigest, "@")
	repo, ours := strings.CutPrefix(name, registry.RefHost(s.cfg)+"/")
	if !ours { // from another registry, which is asked when it is pulled
		return timetravel.ImageThere, nil
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	if s.cache.reg == nil {
		return gone, nil
	}
	if _, err := s.cache.reg.Resolve(ctx, repo, digest); errors.Is(err, registry.ErrNotFound) {
		return gone, nil
	} else if err != nil {
		return timetravel.ImageGone, err
	}
	return timetravel.ImageThere, nil
}

func (h travelHost) Commit(ctx context.Context, c timetravel.Commit) error {
	s := h.s
	ctx = deploy.WithTravel(store.WithActor(ctx, cmp.Or(c.By, "system")), false)
	e, err := s.st.GetEnvironment(ctx, c.EnvironmentID)
	if err != nil {
		return err
	}
	var before *domain.Document
	err = s.pgCommit(ctx, e, c.Message, func(tx store.Tx, doc *domain.Document) error {
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		next, err := c.Edit(head)
		if err != nil {
			return err
		}
		before, *doc = head.Document, *next
		return nil
	}, func(tx store.Tx, rev *domain.Revision) error {
		for _, id := range sortedKeys(before.Resources) {
			if rev.Document.Resources[id] == nil {
				if err := s.deploy.Teardown(ctx, tx, e.ID, id); err != nil {
					return err
				}
			}
		}
		if c.After != nil {
			return c.After(tx, rev.Number)
		}
		return nil
	})
	if err == nil {
		s.deploy.ResyncRoutes()
	}
	return err
}

func (h travelHost) Open(ctx context.Context, e *domain.Environment, doc *domain.Document, ids map[string]string, by, message string, after func(tx store.Tx) error) error {
	s := h.s
	ctx = store.WithActor(ctx, cmp.Or(by, "system"))
	if err := doc.Validate(); err != nil {
		return fmt.Errorf("%w: the copy is not a valid document: %v", store.ErrInvalid, err)
	}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		list, err := tx.ListEnvironments(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		for _, x := range list {
			if strings.EqualFold(x.Name, e.Name) {
				return fmt.Errorf("%w: this project already has an environment named “%s”", store.ErrConflict, x.Name)
			}
		}
		if err := tx.CreateEnvironment(ctx, e, nil); err != nil {
			return err
		}
		if err := previews.CopyPositions(ctx, tx, e.ProjectID, ids); err != nil {
			return err
		}
		if _, err := tx.AppendRevision(ctx, e.ID, 1, doc, message); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.duplicated", EnvironmentID: e.ID, Text: message, Message: fmt.Sprintf("%d resources", len(doc.Resources))})); err != nil {
			return err
		}
		return after(tx)
	})
	if err == nil {
		s.index.put(e.ID, doc)
	}
	return err
}

func (h travelHost) Deploy(ctx context.Context, d timetravel.Deploy, after func(tx store.Tx, id string) error) error {
	s := h.s
	ctx = deploy.WithTravel(store.WithActor(ctx, cmp.Or(d.By, "system")), d.Hold)
	e, err := s.st.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return err
	}
	var ran *domain.Resource
	if d.Reuse != nil {
		if ran = deploy.ReadSnapshot(d.Reuse).Resource; ran != nil && ran.Kind == domain.KindFunction && d.Reuse.ResourceID != d.ResourceID && s.fn != nil {
			if err := s.fn.HandOver(ctx, e.ProjectID, d.Reuse.ResourceID, d.ResourceID, ran); err != nil {
				return err
			}
		}
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		var x *domain.Deployment
		if d.Again != nil {
			var again *domain.Deployment
			if again, err = h.renewed(ctx, tx, d.Again); err == nil {
				x, err = s.deploy.Rollback(ctx, tx, again, d.Title)
			}
		} else {
			x, err = h.create(ctx, tx, e, d, ran)
		}
		if err != nil {
			return err
		}
		if d.Let { // the environment is down meanwhile: nothing may hold this
			if err := s.gates.Let(ctx, tx, e.ID, x.ID, d.By, d.Title); err != nil {
				return err
			}
		}
		return after(tx, x.ID)
	})
}

// renewed is d with the tokens its key-value stores and queues have now. One
// that was revoked since is refused everywhere, and what runs again with it
// would not work. All else stays as it ran.
func (h travelHost) renewed(ctx context.Context, tx store.Tx, d *domain.Deployment) (*domain.Deployment, error) {
	s, snap := h.s, deploy.ReadSnapshot(d)
	head, err := tx.GetRevision(ctx, d.EnvironmentID, 0)
	if err != nil {
		return nil, err
	}
	key, changed := dataapi.EnvKey(s.qr.root, d.EnvironmentID), false
	renew := func(text string) string {
		return dataapi.InText.ReplaceAllStringFunc(text, func(old string) string {
			t, err := dataapi.Parse(old)
			if err != nil || t.Function || !t.Verify([]dataapi.Key{key}) || head.Document.Resources[t.Resource] == nil {
				return old
			}
			now := kvs.ConfigOf(head.Document.Resources[t.Resource]).TokenGeneration // the same for queues
			if now <= t.Generation {
				return old
			}
			changed = true
			return dataapi.Mint(key, t.Resource, now, t.Verbs)
		})
	}
	owner, open := "deploy."+d.ResourceID, vars.NewOpener(s.st.Sealer(), tx, d.EnvironmentID)
	sealed := func(name, value string) (string, error) {
		text, err := open(ctx, owner, name, value)
		if err != nil { // its deployment fails with this, and says so
			return value, ctx.Err()
		}
		if next := renew(text); next != text {
			return vars.Seal(ctx, s.st.Sealer(), tx, snap.ProjectID, d.EnvironmentID, owner, name, next)
		}
		return value, nil
	}
	for k, v := range snap.Env {
		snap.Env[k] = renew(v)
	}
	for k, v := range snap.SecretEnv {
		if snap.SecretEnv[k], err = sealed(k, v); err != nil {
			return nil, err
		}
	}
	for i, f := range snap.Files {
		if f.Sealed == "" {
			snap.Files[i].Content = []byte(renew(string(f.Content)))
			snap.Files[i].Size = len(snap.Files[i].Content)
		} else if snap.Files[i].Sealed, err = sealed("file:"+f.Path, f.Sealed); err != nil {
			return nil, err
		}
	}
	if !changed {
		return d, nil
	}
	out := *d
	out.Snapshot, err = json.Marshal(snap)
	return &out, err
}

// create deploys a resource with the settings it has now: never with
// LiveReload, which would leave it on the volumes it had.
func (h travelHost) create(ctx context.Context, tx store.Tx, e *domain.Environment, d timetravel.Deploy, ran *domain.Resource) (*domain.Deployment, error) {
	head, err := tx.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, err
	}
	q := deploy.Request{Env: e, Doc: head.Document, Revision: head.Number, Resource: d.ResourceID, Title: d.Title, Reuse: d.Reuse}
	if ran != nil && ran.Kind == domain.KindFunction && head.Document.Resources[d.ResourceID] != nil { // else it would fetch what its repository has today
		q.Doc = head.Document.Clone()
		if err := functions.CodeOf(q.Doc.Resources[d.ResourceID], ran); err != nil {
			return nil, err
		}
	}
	if d.Build != nil {
		old := deploy.ReadSnapshot(d.Build)
		q.CommitSha, q.CommitMessage, q.Author, q.Branch = old.CommitSha, old.Git.CommitMessage, old.Git.Author, old.Git.Branch
	}
	return h.s.deploy.Create(ctx, tx, q)
}

func (h travelHost) Stop(ctx context.Context, envID, resID string, forGood bool) error {
	s := h.s
	ctx = deploy.WithTravel(store.WithActor(ctx, "system"), false)
	var last error
	for {
		left, silent := 0, ""
		ds, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID, Unfinished: true}, store.Page{Limit: 100})
		if err != nil {
			return cmp.Or(last, err)
		}
		for _, d := range ds.Items {
			if deploy.Kept(d) && !deploy.Awake(d) && !s.deploy.Waking(d.ID) {
				continue // an old version that sleeps, and does not start while its service is stopped
			}
			switch {
			case d.State == domain.DeployPaused, deploy.Kept(d): // a pause can end with a container that did not stop
				if err = s.deploy.StopPaused(ctx, d); errors.Is(err, deploy.ErrSilent) {
					silent, err = err.Error(), nil
				} else if err != nil {
					left++
				}
			case d.State == domain.DeployActive, d.State == domain.DeploySleeping:
				left++
				_, err = s.deploy.PauseResource(ctx, envID, resID, travelBy, nil)
			case d.State == domain.DeployDraining:
				left++
			default:
				left++
				_, err = s.deploy.Abort(ctx, d, travelBy)
			}
			if err != nil && !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
				last = err
			}
		}
		if left == 0 {
			if silent != "" && !forGood {
				return fmt.Errorf("%w: %s", timetravel.ErrSilent, silent)
			}
			break
		}
		select {
		case <-ctx.Done():
			return cmp.Or(last, ctx.Err())
		case <-time.After(travelLook):
		}
	}
	if !forGood {
		return nil
	}
	return s.st.Tx(ctx, func(tx store.Tx) error { return s.deploy.Teardown(ctx, tx, envID, resID) })
}

func (h travelHost) Start(ctx context.Context, envID, resID, depID string, hold bool) error {
	s := h.s
	ctx = deploy.WithTravel(store.WithActor(ctx, "system"), false)
	for {
		d, err := s.st.GetDeployment(ctx, depID)
		if err != nil {
			return err
		}
		switch d.State {
		case domain.DeployActive, domain.DeploySleeping:
			return nil
		case domain.DeployPaused:
			if hold {
				return nil
			}
			switch _, err := s.deploy.ResumeResource(ctx, envID, resID, nil); {
			case errors.Is(err, deploy.ErrStartFailed):
				return fmt.Errorf("%w: %s", timetravel.ErrNotStarted, strings.TrimPrefix(err.Error(), deploy.ErrStartFailed.Error()+": "))
			case err != nil && !errors.Is(err, deploy.ErrStillStarting) && !errors.Is(err, store.ErrConflict):
				return err
			}
		case domain.DeployWaiting:
			return fmt.Errorf("%w: %s", timetravel.ErrWaiting, d.Message)
		case domain.DeployFailed, domain.DeployCrashed, domain.DeployCancelled, domain.DeploySkipped, domain.DeployRemoved, domain.DeployDraining:
			return fmt.Errorf("%w: its deployment %s is %s: %s", timetravel.ErrNotStarted, d.ID, d.State, d.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(travelLook):
		}
	}
}

// runsOf is the project of an environment whose workflow runs may do something.
// "": it has none, and gets no file for them, or it was deleted.
func (h travelHost) runsOf(ctx context.Context, envID string) (project string, err error) {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if slices.Contains(h.s.workflows().eng.Environments(e.ProjectID), envID) {
		return e.ProjectID, nil
	}
	head, err := h.s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return "", err
	}
	for _, r := range head.Document.Resources {
		if workflowsOn(r) {
			return e.ProjectID, nil
		}
	}
	return "", nil
}

func (h travelHost) PauseRuns(ctx context.Context, envID string) error {
	project, err := h.runsOf(ctx, envID)
	if err != nil || project == "" {
		return err
	}
	done := make(chan error, 1)
	go func() { // it can't be interrupted, and waits for requests that are on their way to an app
		var err error
		for range 2 { // one may wait for a free place of its function for longer than that
			if err = h.s.workflows().eng.PauseEnvironment(project, envID, "it goes back in time"); !errors.As(err, new(workflows.Conflict)) {
				break
			}
			err = fmt.Errorf("An app has not taken a request of its workflow within %s (workflows.send.timeout), so a step may still begin", timetravel.Length(workflows.SetSend.Get(h.s.cfg, config.Instance))) //nolint:staticcheck // a sentence of the message
		}
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h travelHost) ResumeRuns(ctx context.Context, envID string) error {
	project, err := h.runsOf(ctx, envID)
	if err != nil || project == "" {
		return err
	}
	return h.s.workflows().eng.ResumeEnvironment(project, envID)
}

func (h travelHost) HoldRuns(ctx context.Context, envID string) error {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return err
	}
	return h.s.workflows().eng.Hold(e.ProjectID, envID, "a copy as of an earlier moment")
}

func (h travelHost) ActiveRuns(ctx context.Context, envID string) (map[string]int, error) {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return nil, err
	}
	return h.s.workflows().eng.ActiveRuns(ctx, e.ProjectID)
}

func (h travelHost) Forget(ctx context.Context, envID string, services []string) error {
	e, err := h.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return err
	}
	for _, id := range services {
		errs := h.s.issues().svc.DeleteService(ctx, e.ProjectID, id)
		if errors.Is(errs, issues.ErrNotFound) {
			errs = nil
		}
		err = errors.Join(err, errs, h.s.an.eng.DeleteService(ctx, e.ProjectID, id), h.s.workflows().eng.DropService(e.ProjectID, envID, id), h.s.dropIssueKey(ctx, id))
	}
	return err
}

// travelNeeds are the deployments that a run or its undo may start again.
func (s *Server) travelNeeds(ctx context.Context) ([]*domain.Deployment, error) {
	if s.timetravel == nil {
		return nil, nil
	}
	ids, err := s.timetravel.Images(ctx)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var out []*domain.Deployment
	for p := (store.Page{Limit: 1000}); ; {
		l, err := s.st.ListDeployments(ctx, store.DeploymentFilter{IDs: ids}, p)
		if err != nil {
			return nil, err
		}
		out = append(out, l.Items...)
		if p.After = l.Next; p.After == "" {
			return out, nil
		}
	}
}

// KeepsImages adds to what the registry's cleanup keeps (rest) the images and
// components that a run or its undo may start again.
func (s *Server) KeepsImages(rest registry.ProtectFunc) registry.ProtectFunc {
	return func(ctx context.Context) (func(repo, digest string) bool, error) {
		live, err := rest(ctx)
		if err != nil {
			return nil, err
		}
		needs, err := s.travelNeeds(ctx)
		if err != nil || len(needs) == 0 {
			return live, err
		}
		mine := map[string]bool{}
		for _, d := range needs {
			for _, digest := range deploy.Digests(d) {
				mine[digest] = true
			}
		}
		return func(repo, digest string) bool { return mine[digest] || live(repo, digest) }, nil
	}
}
