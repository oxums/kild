package api

// Durable workflows (D380): the server around core/workflows. The engine
// decides what is asked and stores the answers; this file knows where a
// deployment answers, gives it the key that signs Kild's requests, keeps the
// path closed to everybody else, and tells the engine what is deployed and
// deleted. The REST operations are in ops_workflows_api.go.

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/queues"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/timetravel"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
	"github.com/lu2000luk/kild/core/workflows"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

func init() {
	serviceSchema = withProps(serviceSchema, map[string]any{
		"workflows": x{"x-kild-impact": "restart", "type": "boolean", "title": "Workflows", "default": false,
			"description": "Kild asks this app which workflows it has and runs them: a run goes on after a crash, a deployment or a week of waiting. The app needs the handler of @kild/workflows.",
			"x-ui":        x{"group": "Deploy", "order": 30, "docs": docs + "#workflows"}},
		"tokenGeneration": x{"x-kild-impact": "none", "type": "integer", "title": "Token generation", "default": 0, "minimum": 0,
			"description": "Bumped by rotating the workflow token: tokens of an older generation are refused.", "x-ui": x{"hidden": true}},
	})
}

// workflowsOn reports whether Workflows is on for a service or function.
func workflowsOn(r *domain.Resource) bool {
	if r == nil || r.Kind != domain.KindService && r.Kind != domain.KindFunction {
		return false
	}
	var s struct {
		Config struct {
			Workflows bool `json:"workflows"`
		} `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &s) // a spec that cannot be read has nothing turned on
	return s.Config.Workflows
}

type workflowsState struct {
	eng    *workflows.Engine
	client *http.Client
	events chan domain.Event // deployments and deletes
	missed atomic.Bool       // some did not fit into events
	done   chan struct{}     // closed once the last answer is stored

	mu   sync.Mutex
	root dataapi.Key
}

var workflowsStates sync.Map // *Server → *workflowsState (no field on Server: api.go is shared)

func (s *Server) workflows() *workflowsState {
	v, _ := workflowsStates.LoadOrStore(s, &workflowsState{events: make(chan domain.Event, 1024), done: make(chan struct{})})
	return v.(*workflowsState)
}

// registerWorkflows wires the engine: after registerAnalytics (its files),
// registerStatic (managed rules), registerQueueResources (the data API) and initFunctions.
func (s *Server) registerWorkflows() {
	w := s.workflows()
	w.client = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, workflows.SetConnect.Get(s.cfg, config.Instance))
				defer cancel()
				return s.deploy.Dial(ctx, addr)
			},
			// A connection of its own for each request: one that was open already may be closed by
			// the app at that moment, and then nobody knows whether the step ran.
			DisableKeepAlives: true,
			// An app that compresses its answers would hold back the signs of life of a long step.
			DisableCompression: true,
		},
	}
	w.eng = workflows.New(workflows.Options{DB: s.an.db, Config: s.cfg, Log: s.log.With("area", "workflows"), Apps: workflowApps{s},
		Chain: func(project, env string) config.Chain {
			return s.envChain(context.Background(), &domain.Environment{ID: env, ProjectID: project})
		},
		Changed: func(project, env string, runs []string) {
			s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicProject(project)+".workflows", "workflows.changed", project, map[string]any{"environmentId": env, "ids": runs}))
		},
		Tell: s.workflowNotice, Called: s.workflowSpan})
	s.deploy.SetHolder(s.workflowVersions, func(d *domain.Deployment) {
		w.eng.Rested(deploy.ReadSnapshot(d).ProjectID, d.EnvironmentID, d.ResourceID, d.ID)
	})
	s.deploy.SetImageDigest(func(ctx context.Context, projectID, ref string) (string, error) {
		return updateHost{s}.Digest(registry.InProject(ctx, projectID), ref)
	})
	s.st.AfterCommit(func(c store.Commit) { // never blocks: the work is done off the hook
		for _, e := range c.Events {
			switch e.Kind {
			case "project.deleted":
				w.eng.Drop(e.SubjectID) // at once, so that nothing is written once its files are gone
			case "deployment.state", "resource.deleted", "environment.deleted":
			default:
				continue
			}
			select {
			case w.events <- e:
			default:
				w.missed.Store(true)
			}
		}
	})

	before := deploy.WorkloadEnv
	deploy.WorkloadEnv = func(projectID, envID, resID, depID string, replica int, join *containerv1.NetworkJoin, env map[string]string) {
		if before != nil {
			before(projectID, envID, resID, depID, replica, join, env)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		d, err := s.st.GetDeployment(ctx, depID)
		if err != nil {
			s.log.Error("a container starts without its workflow key, because its deployment could not be read; deploy the service again if it has workflows", "deployment", depID, "err", err)
			return
		}
		if workflowsOn(deploy.ReadSnapshot(d).Resource) {
			maps.Copy(env, s.workflowVars(ctx, projectID, envID, d))
		}
	}
	s.fn.WorkflowEnv = func(projectID, envID, resID, depID string, r *domain.Resource) map[string]string {
		if !workflowsOn(r) || !strings.HasPrefix(depID, domain.PrefixDeployment+"_") { // else a check or a working copy, which Kild asks for nothing
			return nil
		}
		d, err := s.st.GetDeployment(context.Background(), depID)
		if err != nil {
			s.log.Error("a function starts without its workflow key, because its deployment could not be read; deploy it again", "deployment", depID, "err", err)
			return nil
		}
		return s.workflowVars(context.Background(), projectID, envID, d)
	}

	rules := edge.ManagedRules
	edge.ManagedRules = func(r *domain.Resource) []router.Rule {
		var own []router.Rule
		if rules != nil {
			own = rules(r)
		}
		if !workflowsOn(r) && !routes(own) && !routes(edge.ConfigOf(r).Rules) { // one that routes may lead to a service that has them
			return own
		}
		return append([]router.Rule{{ID: "workflows", Name: "Workflows: only Kild asks here",
			When: &router.Cond{Field: "path", Op: "regex", Value: workflows.PathPattern}, Then: router.Action{Type: "block", Status: http.StatusNotFound}}}, own...)
	}

	s.registerWorkflowData()
	s.registerWorkflowsAPI()
}

func routes(l []router.Rule) bool {
	for _, r := range l {
		if r.Then.Type == "route" {
			return true
		}
	}
	return false
}

func (s *Server) startWorkflows(ctx context.Context) {
	w := s.workflows()
	s.wg.Go(func() {
		defer close(w.done)
		w.eng.Run(ctx)
	})
	s.wg.Go(func() {
		var again <-chan time.Time
		survey := func() {
			again = nil
			if err := s.workflowSurvey(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("workflows: what is deployed could not be read; it is tried again in a minute", "err", err)
				again = time.After(time.Minute)
			}
		}
		survey()
		for {
			select {
			case <-ctx.Done():
				return
			case <-again:
				survey()
			case e := <-w.events:
				if err := s.workflowEvent(ctx, e); err != nil && ctx.Err() == nil {
					s.log.Warn("workflows: a change was not taken in; everything is read again in a minute", "kind", e.Kind, "id", e.SubjectID, "err", err)
					again = time.After(time.Minute)
				}
				if again == nil && (e.Kind == "project.deleted" || e.Kind == "environment.deleted") {
					again = time.After(time.Minute) // a request that was on its way may have made its file once more
				}
				if w.missed.Swap(false) {
					survey()
				}
			}
		}
	})
}

// workflowEvent tells the engine that something was deployed or deleted.
func (s *Server) workflowEvent(ctx context.Context, e domain.Event) error {
	if e.Kind == "deployment.state" {
		var d domain.Deployment
		if err := json.Unmarshal(e.Payload, &d); err != nil {
			return err
		}
		if d.State != domain.DeployActive && d.State != domain.DeployDraining { // the others change nothing about which one answers
			return nil
		}
		return s.workflowsOf(ctx, d.EnvironmentID, d.ResourceID)
	}
	env, ok := strings.CutPrefix(e.Topic, "env.")
	if !ok {
		return nil // the same news on another topic
	}
	eng, project := s.workflows().eng, s.projectOf(ctx, env)
	switch {
	case project == "":
		return s.workflowSurvey(ctx)
	case e.Kind == "environment.deleted":
		return eng.DropEnvironment(project, env)
	}
	return s.workflowsGone(ctx, project, env, e.SubjectID)
}

// workflowsGone takes in that a service is not in its environment any more. Its
// runs go with it, unless going back in time removed it: then they wait for the
// undo, and are deleted once that is not possible any more (D379).
func (s *Server) workflowsGone(ctx context.Context, project, env, service string) error {
	back, err := s.heldFor(ctx, env, service)
	if err != nil {
		return err
	}
	if back == "" {
		return s.workflows().eng.DropService(project, env, service)
	}
	if head, err := s.st.GetRevision(ctx, env, 0); err != nil || head.Document.Resources[service] != nil { // it is back before this news of it
		return err
	}
	return s.workflows().eng.Off(project, env, service)
}

// workflowsDamaged is told that a project's file was moved away because it was
// damaged, and reports whether that was one of workflows. It never blocks.
func (s *Server) workflowsDamaged(project, name, moved string, cause error) bool {
	env, ok := strings.CutPrefix(name, workflows.File+"_")
	if !ok {
		return false
	}
	go func() {
		ctx, called := context.Background(), env
		if e, err := s.st.GetEnvironment(ctx, env); err == nil {
			called = e.Name
		}
		file, _, _ := strings.Cut(moved, ".corrupt-")
		if err := (lazyNotify{s}).Send(ctx, notify.Notification{Event: workflows.EventStuck, Severity: notify.Critical, ProjectID: project, EnvironmentID: env,
			Title: "The workflow runs of " + called + " are gone",
			Body: fmt.Sprintf("SQLite found the file %s damaged (%v). Kild moved it to %s and began an empty one. Runs in progress and the history are gone, and if the environment was paused, it is not any more. "+
				"Kild asks the apps for their workflows again, so schedules and events work. Older versions of the apps stay for %s more (workflows.versions.max_age), in case the runs come back. To get them back, stop Kild, delete the new file and the ones beside it that end in -wal and -shm, put the file from before in its place, and start Kild. "+
				"Take it from your own backup of Kild's data folder (kild export does not contain it), or save what sqlite3 3.40 or newer can still read: sqlite3 '%[3]s' .recover | sqlite3 '%[1]s'", file, cause, moved, timetravel.Length(workflows.SetVersionAge.Get(s.cfg, s.envChain(ctx, &domain.Environment{ID: env, ProjectID: project})))),
			DedupKey: workflows.EventStuck + ":" + moved, Link: "/p/" + project + "/workflows"}); err != nil {
			s.log.Warn("a notification about a damaged workflow file was not sent", "project", project, "environment", env, "err", err)
		}
	}()
	w := s.workflows()
	w.missed.Store(true) // what is deployed has to be told again
	select {
	case w.events <- domain.Event{}: // says nothing, but is looked at now
	default:
	}
	return true
}

// workflowsOf tells the engine which deployment of a service answers now, and whether Workflows is on in it.
func (s *Server) workflowsOf(ctx context.Context, env, service string) error {
	d, err := s.deploy.Current(ctx, env, service)
	if errors.Is(err, deploy.ErrNotServing) {
		return nil // its runs wait, and their page says why
	}
	if err != nil {
		return err
	}
	snap := deploy.ReadSnapshot(d)
	if workflowsOn(snap.Resource) {
		s.workflows().eng.Deployed(snap.ProjectID, env, service, d.ID)
		return nil
	}
	return s.workflows().eng.Off(snap.ProjectID, env, service)
}

// workflowSurvey takes in everything that may have happened unseen, before
// Kild was started or while news came too fast.
func (s *Server) workflowSurvey(ctx context.Context) error {
	eng := s.workflows().eng
	for page := (store.Page{Limit: 200}); ; {
		l, err := s.st.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}}, page)
		if err != nil {
			return err
		}
		for _, d := range l.Items {
			if snap := deploy.ReadSnapshot(d); workflowsOn(snap.Resource) || eng.Knows(ctx, snap.ProjectID, d.EnvironmentID, d.ResourceID) {
				if err := s.workflowsOf(ctx, d.EnvironmentID, d.ResourceID); err != nil {
					return err
				}
			}
		}
		if l.Next == "" {
			break
		}
		page.After = l.Next
	}
	for _, project := range s.an.db.Projects(workflows.File) {
		for _, env := range eng.Environments(project) {
			// From the store itself: what a cache does not have is no reason to delete anything.
			if _, err := s.st.GetEnvironment(ctx, env); errors.Is(err, store.ErrNotFound) {
				if err := eng.DropEnvironment(project, env); err != nil {
					return err
				}
				continue
			} else if err != nil {
				return err
			}
			services, err := eng.Services(ctx, project, env)
			if err != nil {
				s.log.Warn("workflows: the file of an environment could not be read", "project", project, "environment", env, "err", err)
				continue
			}
			head, err := s.st.GetRevision(ctx, env, 0)
			if err != nil {
				return err
			}
			for _, id := range services {
				if head.Document.Resources[id] == nil {
					if err := s.workflowsGone(ctx, project, env, id); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// ---- keys and variables ----

// workflowRoot is the key the others are made from. Containers may start before the data API has loaded it.
func (s *Server) workflowRoot() (dataapi.Key, error) {
	w := s.workflows()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.root.Secret) == 0 {
		root, err := dataapi.LoadRoot(context.Background(), s.st)
		if err != nil {
			return root, fmt.Errorf("the server's signing key could not be read (run kild doctor): %w", err)
		}
		w.root = root
	}
	return w.root, nil
}

// workflowKey signs Kild's requests to one deployment and no other.
func workflowKey(root dataapi.Key, env, service, deployment string) string {
	m := hmac.New(sha256.New, root.Secret)
	m.Write([]byte("kild.workflows/" + env + "/" + service + "/" + deployment))
	return outbound.SecretPrefix + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// workflowVars are what an app with workflows needs: the key it checks Kild's
// requests with, and where it starts workflows and sends events.
func (s *Server) workflowVars(ctx context.Context, project, env string, d *domain.Deployment) map[string]string {
	service, deployment := d.ResourceID, d.ID
	root, err := s.workflowRoot()
	if err != nil {
		s.log.Error("a deployment starts without its workflow key: its workflows wait until it is deployed again", "deployment", deployment, "err", err)
		return nil
	}
	var generation int64
	if doc, _, err := s.index.state(ctx, env); err != nil {
		s.log.Error("a deployment starts with a workflow token that is refused if it was ever rotated, because its settings could not be read; deploy the service again if it cannot start workflows", "deployment", deployment, "err", err)
	} else if doc.Resources[service] != nil {
		generation = queues.ConfigOf(doc.Resources[service]).TokenGeneration // spec.config.tokenGeneration, the same for all
	}
	out := map[string]string{
		"KILD_WORKFLOW_KEY":   workflowKey(root, env, service, deployment),
		"KILD_WORKFLOW_URL":   s.dataURL(project) + dataapi.Prefix + "workflows/" + service,
		"KILD_WORKFLOW_TOKEN": dataapi.Mint(dataapi.EnvKey(root, env), service, generation, []string{dataapi.VerbWorkflowStart, dataapi.VerbWorkflowEvent}),
	}
	if deploy.Kept(d) { // the whole old app starts, and has to know that a newer one does everything else
		out["KILD_WORKFLOWS_ONLY"] = "true"
	}
	return out
}

// ---- asking an app ----

// workflowApps is how the engine reaches the apps.
type workflowApps struct{ s *Server }

func (a workflowApps) Current(ctx context.Context, project, env, service string) (workflows.Place, error) {
	_, to, err := a.current(ctx, project, env, service)
	return to, err
}

func (a workflowApps) current(ctx context.Context, project, env, service string) (*domain.Deployment, workflows.Place, error) {
	d, err := a.s.deploy.Current(ctx, env, service)
	if errors.Is(err, deploy.ErrNotServing) {
		if a.s.notThere(ctx, env, service) {
			return nil, workflows.Place{}, errTravelled
		}
		return nil, workflows.Place{}, &workflows.Unreached{Reason: "The service is not running. Deploy it, or resume it if it was paused."}
	}
	if err != nil {
		return nil, workflows.Place{}, err
	}
	snap := deploy.ReadSnapshot(d)
	if !workflowsOn(snap.Resource) {
		return nil, workflows.Place{}, &workflows.Unreached{Reason: "Workflows is off in the version of the service that runs. Turn it on in the service's settings and deploy, or cancel its runs."}
	}
	return d, workflows.Place{Project: project, Env: env, Service: service, Deployment: d.ID, Moves: len(snap.Volumes) > 0}, nil
}

// errTravelled is about the runs of a service that is not in its environment any more, and are still there.
var errTravelled = &workflows.Unreached{Reason: "The service is gone. The run goes on if going back in time is undone, and is deleted when that is not possible any more."}

// notThere says that the settings do not have a service, whose runs wait for an undo.
func (s *Server) notThere(ctx context.Context, env, service string) bool {
	doc, _, err := s.index.state(ctx, env)
	return err == nil && doc.Resources[service] == nil
}

func (a workflowApps) GoesOn(ctx context.Context, project, env, service, began string) (workflows.Place, error) {
	d, err := a.s.st.GetDeployment(ctx, began)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return workflows.Place{}, err
	}
	here, soon := workflows.Place{Project: project, Env: env, Service: service, Deployment: began}, false
	if err == nil {
		var now bool
		if now, soon = a.s.deploy.GoesOn(d); now && !deploy.Kept(d) {
			return here, nil
		}
		here.Old = now
	}
	cur, to, err := a.current(ctx, project, env, service)
	switch {
	case err == nil && d != nil && (cur.ID == began || deploy.SameCode(d, cur)): // a kept one need not start then
		return to, nil
	case here.Old && !errors.Is(err, errTravelled):
		return here, nil
	case soon:
		return workflows.Place{}, leaves()
	case err != nil:
		return workflows.Place{}, err
	}
	return to, workflows.ErrVersionGone
}

// leaves is for a version that was replaced a moment ago, or stops.
func leaves() *workflows.Unreached {
	return &workflows.Unreached{Planned: true,
		Reason: "The version of the app this belongs to was replaced or stopped just now, and what runs in it comes to its end. It is asked again when that is done."}
}

// workflowVersions says which replaced deployments the runs of workflows still need (deploy.Holder).
func (s *Server) workflowVersions(ctx context.Context, project, env string, ds []*domain.Deployment) (map[string]bool, error) {
	if project == "" {
		return nil, errors.New("the deployments do not say which project they are in")
	}
	now := map[string]*domain.Deployment{}
	var l []workflows.Version
	for _, d := range ds {
		cur, asked := now[d.ResourceID]
		if !asked {
			var err error
			if cur, _, err = (workflowApps{s}).current(ctx, project, env, d.ResourceID); err != nil && !errors.As(err, new(*workflows.Unreached)) {
				return nil, err
			}
			now[d.ResourceID] = cur
		}
		v := workflows.Version{Service: d.ResourceID, Deployment: d.ID}
		if cur != nil && deploy.SameCode(d, cur) {
			v.Into = cur.ID
		}
		l = append(l, v)
	}
	return s.workflows().eng.Keep(ctx, project, env, l)
}

func (a workflowApps) Ended(ctx context.Context, p workflows.Place) (string, error) {
	return a.s.deploy.Ended(ctx, p.Deployment)
}

func (a workflowApps) Key(p workflows.Place) (string, error) {
	root, err := a.s.workflowRoot()
	return workflowKey(root, p.Env, p.Service, p.Deployment), err
}

func (a workflowApps) ServiceID(env, name string) string {
	doc, _, err := a.s.index.state(context.Background(), env)
	if err != nil {
		return ""
	}
	for id, r := range doc.Resources {
		if r != nil && r.Name == name && (r.Kind == domain.KindService || r.Kind == domain.KindFunction) {
			return id
		}
	}
	return ""
}

func (a workflowApps) Call(ctx context.Context, to workflows.Place, p workflows.Post) (*workflows.Raw, error) {
	d, err := a.s.st.GetDeployment(ctx, to.Deployment)
	if err != nil {
		return nil, &workflows.Unreached{Reason: "The deployment could not be read: " + err.Error()}
	}
	snap := deploy.ReadSnapshot(d)
	defer a.s.deploy.Busy(d.ID)() // it does not fall asleep in the middle of a long step
	if now, _ := a.s.deploy.GoesOn(d); !now {
		return nil, leaves()
	}
	if deploy.Kept(d) && snap.Resource.Kind == domain.KindFunction { // one without a container has no address that would wake it
		awake, cancel := context.WithTimeout(ctx, deploy.WakeTimeout(a.s.cfg))
		err := a.s.deploy.Rouse(awake, d)
		cancel()
		if err != nil {
			return nil, notStarted(err)
		}
	}
	send := func(ctx context.Context, p workflows.Post) (*workflows.Raw, error) {
		return a.s.askWorkflow(ctx, d, &snap, p)
	}
	if snap.Resource.Kind == domain.KindFunction {
		return a.s.fn.Workflow(ctx, d, &snap, p, send)
	}
	return send(ctx, p)
}

// notStarted says why a deployment could not be woken. What is meant to be so is no trouble.
func notStarted(err error) *workflows.Unreached {
	no := &workflows.Unreached{Reason: "The service could not be started: " + err.Error()}
	f := (*activator.Failure)(nil)
	if !errors.As(err, &f) {
		return no
	}
	no.Again = f.Again
	switch f.Reason {
	case "schedule", "paused", "turn":
		no.Planned, no.Reason = true, upperFirst(f.Error())+"."
	case "gone":
		return leaves()
	}
	return no
}

// askWorkflow posts a request to a deployment that has containers, and wakes it
// first. Until the app has the whole request, nothing of it can have run.
func (s *Server) askWorkflow(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, p workflows.Post) (*workflows.Raw, error) {
	port := cmp.Or(snap.Port, vars.HTTPPort(snap.Resource, deploy.DefaultPort(s.cfg, "", d.EnvironmentID)), 8080)
	awake, cancel := context.WithTimeout(ctx, deploy.WakeTimeout(s.cfg))
	addr, err := s.deploy.AddressOf(awake, d.ID, port, p.Key)
	cancel()
	if err != nil {
		return nil, notStarted(err)
	}
	more, body, err := p.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	send := workflows.SetSend.Get(s.cfg, config.Instance)
	limit := time.AfterFunc(send, func() { stop(context.DeadlineExceeded) })
	defer limit.Stop()
	var connected, sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
		WroteRequest: func(w httptrace.WroteRequestInfo) {
			if w.Err == nil {
				sent.Store(true)
				limit.Reset(p.Timeout) // from now on it is the time for the answer
				_ = body.Close()
			}
		}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+workflows.Path, body)
	if err != nil {
		return nil, &workflows.Unreached{Reason: err.Error()}
	}
	req.Header, req.ContentLength = p.Header.Clone(), body.Size()
	maps.Copy(req.Header, more)
	// why says that the time was over, and not that something was cancelled.
	why := func(err error) error { return cmp.Or(context.Cause(ctx), err) }
	resp, err := s.workflows().client.Do(req)
	if err != nil {
		if u := (*url.Error)(nil); errors.As(err, &u) {
			err = u.Err // without the address, which says nothing to anybody
		}
		switch err = why(err); {
		case !connected.Load() || errors.Is(err, deploy.ErrRefused):
			return nil, &workflows.Unreached{Reason: fmt.Sprintf("Nothing answers on port %d of the app (%v). It has to listen on 0.0.0.0, on the port in its variable PORT.", port, err)}
		case !sent.Load() && errors.Is(err, context.DeadlineExceeded):
			return nil, &workflows.Unreached{Reason: fmt.Sprintf("The app did not take the whole request within %s. It may be overloaded: look at its logs, give it more memory or replicas, or raise workflows.send.timeout.", send)}
		case !sent.Load():
			return nil, &workflows.Unreached{Reason: fmt.Sprintf("The app ended the connection before it had the whole request (%v). It may be starting or stopping: look at its logs.", err)}
		}
		return nil, fmt.Errorf("the app ended the connection without an answer (%w). It usually means that the process ended while the step ran: look at the service's logs", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get(workflows.Mark) != "" && resp.StatusCode != http.StatusUnauthorized {
		p.Begun()
	}
	b, err := workflows.ReadBody(resp.Body, p.Limit, p.Doing)
	if err != nil {
		return nil, why(err)
	}
	return &workflows.Raw{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// ---- from inside an app: the data API ----

// maxWorkflowData is the most workflows.step.max_result can be, and what is around the data.
const maxWorkflowData = 64<<20 + 64<<10

func (s *Server) registerWorkflowData() {
	d := s.qr.data
	d.BodyMax("workflows", func(config.Chain) int64 { return maxWorkflowData }) // the environment decides, below
	d.Handle("workflows", http.MethodPost, "runs", dataapi.VerbWorkflowStart, func(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
		var in struct {
			WorkflowStart
			From string `json:"from"`
		}
		if !s.readWorkflowData(w, r, res, &in, &in.From) {
			return
		}
		id, created, err := s.workflows().eng.Start(workflows.Input{Project: res.Project, Env: res.Env, Self: res.ID, Service: in.Service, Name: in.Workflow, Data: in.Data, Key: in.Key, From: in.From})
		if err != nil {
			writeErr(w, s.failWorkflows(err))
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeWorkflowData(w, status, WorkflowStarted{ID: id, Created: created})
	})
	d.Handle("workflows", http.MethodPost, "events", dataapi.VerbWorkflowEvent, func(w http.ResponseWriter, r *http.Request, res dataapi.Resource) {
		var in struct {
			WorkflowEventIn
			From string `json:"from"`
		}
		if !s.readWorkflowData(w, r, res, &in, &in.From) {
			return
		}
		sent, err := s.workflows().eng.Send(res.Project, res.Env, workflows.Event{ID: in.ID, Name: in.Name, Data: in.Data, Match: in.Match}, in.From)
		if err != nil {
			writeErr(w, s.failWorkflows(err))
			return
		}
		writeWorkflowData(w, http.StatusOK, sent)
	})
}

// readWorkflowData reads what an app sends. from is the run it says it is in, a part of in.
func (s *Server) readWorkflowData(w http.ResponseWriter, r *http.Request, res dataapi.Resource, in any, from *string) bool {
	limit := workflows.SetMaxResult.Get(s.cfg, s.envChain(r.Context(), &domain.Environment{ID: res.Env, ProjectID: res.Project}))
	r.Body = http.MaxBytesReader(w, r.Body, int64(limit)+64<<10)
	err := json.NewDecoder(r.Body).Decode(in)
	switch {
	case dataapi.MaxBodyError(err):
		dataapi.Problem(w, http.StatusRequestEntityTooLarge, "too_large", "Too much data", fmt.Sprintf("%s is the most (workflows.step.max_result). Store it in a bucket and send its name.", workflows.Bytes(int64(limit))))
	case err != nil:
		dataapi.Problem(w, http.StatusBadRequest, "invalid_body", "Not valid JSON", "The body has to be a JSON object: "+err.Error()+".")
	case !workflowsOn(&domain.Resource{Kind: res.Kind, Spec: res.Spec}): // but the runs of a version from before go on (D434)
		on, err := s.workflows().eng.InProgress(r.Context(), res.Project, res.Env, res.ID, *from)
		if err != nil {
			writeErr(w, s.failWorkflows(err))
		} else if !on {
			dataapi.Problem(w, http.StatusConflict, "workflows_off", "Workflows is off", "Workflows was turned off for "+res.Name+", so it starts none and sends no events, except from inside a run that is still in progress. Turn it on in the service's settings and deploy.")
		}
		return on
	}
	return err == nil
}

func writeWorkflowData(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the app may have left
}

// failWorkflows says what is wrong with a request about workflows.
func (s *Server) failWorkflows(err error) error {
	var no workflows.Invalid
	var clash workflows.Conflict
	switch {
	case errors.As(err, &no):
		return problem(http.StatusUnprocessableEntity, "invalid_workflow_request", "That cannot be used", no.Msg)
	case errors.As(err, &clash):
		return problem(http.StatusConflict, "workflow_conflict", "Not possible now", clash.Msg)
	case errors.Is(err, workflows.ErrOff):
		return problem(http.StatusConflict, "workflows_off", "Workflows are turned off", "An administrator turned them off for this server. The setting workflows.enabled turns them on again: kild config set workflows.enabled true.")
	case errors.Is(err, workflows.ErrGone):
		return problem(http.StatusNotFound, "not_found", "Environment not found", "It was deleted.")
	case errors.Is(err, workflows.ErrNotFound):
		if msg := strings.TrimPrefix(err.Error(), workflows.ErrNotFound.Error()+": "); msg != err.Error() {
			return problem(http.StatusNotFound, "workflow_not_found", "Not found", strings.ToUpper(msg[:1])+msg[1:]+".")
		}
		return problem(http.StatusNotFound, "run_not_found", "Run not found", "It was deleted, or it ended longer ago than workflows.retention. Or you may not see its environment. Reload the list.")
	case errors.Is(err, workflows.ErrNearlyFull):
		return problem(http.StatusInsufficientStorage, "workflows_storage_full", "The file of workflows is nearly full", strings.ToUpper(err.Error()[:1])+err.Error()[1:]+".")
	case errors.Is(err, projdb.ErrDiskFull):
		return problem(http.StatusInsufficientStorage, "workflows_disk_full", "The server's disk is full", "Nothing about workflows can be stored until there is room ("+err.Error()+"). kild doctor shows the disk. Then try again.")
	case projdb.IsFull(err):
		return problem(http.StatusInsufficientStorage, "workflows_storage_full", "The file of workflows is full", "Kild has deleted ended runs and events to make room, and that was not enough ("+err.Error()+"). Raise projdb.file.max_bytes, or cancel runs nobody needs.")
	case errors.Is(err, projdb.ErrCorrupt):
		return problem(http.StatusInsufficientStorage, "workflows_storage_damaged", "The file of workflows was damaged", err.Error()+". Try again. A notification says what is lost.")
	case projdb.IsPassing(err):
		return problem(http.StatusInsufficientStorage, "workflows_storage_failing", "The file of workflows cannot be used", "The server's disk or its memory failed ("+err.Error()+"). Look at both with kild doctor, then try again.")
	}
	return s.fail(err)
}

// ---- what people and traces are told ----

func (s *Server) workflowNotice(ctx context.Context, n workflows.Notice) {
	if s.notThere(ctx, n.Env, n.Service) {
		return // nobody can do anything about its runs
	}
	name := cmp.Or(s.issueServiceNames(ctx, []string{n.Env})[n.Service], "a service")
	reason, _ := s.redactorOf(n.Env).redact(n.Reason)
	x := notify.Notification{Event: n.Event, Severity: notify.Warning, ProjectID: n.Project, EnvironmentID: n.Env, ResourceID: n.Service, Body: reason,
		DedupKey: n.Event + ":" + n.Service + ":" + strings.Join(n.Runs, ","), Link: "/p/" + n.Project + "/workflows"}
	what := map[string]string{workflows.EventFailed: "failed", workflows.EventStuck: "cannot go on"}[n.Event]
	q := url.Values{"service": {n.Service}, "workflow": {n.Workflow}}
	switch {
	case n.Workflow == "":
		x.Title = "The workflows of " + name + " wait, because it cannot be reached"
		q.Del("workflow")
	case n.Count == 1:
		x.Title = fmt.Sprintf("Workflow %s of %s %s", n.Workflow, name, what)
		q = url.Values{"run": n.Runs[:1]}
	default:
		x.Title = fmt.Sprintf("%d runs of workflow %s of %s %s", n.Count, n.Workflow, name, what)
	}
	x.Link += "?" + q.Encode()
	if err := (lazyNotify{s}).Send(ctx, x); err != nil {
		s.log.Warn("a notification about workflows was not sent", "event", n.Event, "service", n.Service, "err", err)
	}
}

// workflowSpan makes a request to an app a span of the run's trace.
func (s *Server) workflowSpan(c workflows.Called) {
	sp := &telemetryv1.Span{TraceId: c.TraceID, SpanId: c.SpanID, Name: c.Workflow, Service: c.Service, Kind: "client",
		StartMs: c.Start.UnixMilli(), StartUs: c.Start.UnixMicro(), DurationUs: c.End.Sub(c.Start).Microseconds(),
		Attributes: map[string]string{"kild.workflow.name": c.Workflow, "kild.workflow.run.id": c.Run, "kild.workflow.attempt": strconv.Itoa(c.Attempt)},
		Labels: map[string]string{telemetry.KeyProject: c.Project, telemetry.KeyEnvironment: c.Env, telemetry.KeyService: c.Service,
			telemetry.KeyDeployment: c.Deployment, telemetry.KeyStream: "otlp"}}
	mask := s.redactorOf(c.Env)
	if c.Step != "" {
		step, _ := mask.redact(c.Step)
		sp.Name += ": " + step
		sp.Attributes["kild.workflow.step"] = step
	}
	if c.Err != nil {
		sp.Error = true
		sp.StatusMessage, _ = mask.redact(c.Err.Error())
	}
	s.functionSpans(sp)
}
