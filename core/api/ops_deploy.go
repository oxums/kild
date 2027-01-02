package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/vars"
	livev1 "github.com/oxums/kild/gen/kild/live/v1"
)

// resourceIn names a resource; its environment is found through the index.
type resourceIn struct {
	ID string `path:"id" doc:"Resource id."`
}

type redeployIn struct {
	ID         string `path:"id" doc:"Resource id."`
	NoCache    bool   `query:"noCache" doc:"Build without what is in the build cache. Refused (422 no_build) where Kild builds nothing."`
	BuildOn    string `query:"buildOn" doc:"Build on this machine, whatever the build list says: its id or name, or server (list-service-build-machines). It builds there or not at all."`
	ClearCache bool   `query:"clearCache" doc:"After the build, its machine deletes what only this service has in the build cache there."`
	Confirm    bool   `query:"confirm" doc:"Required when buildOn is for services only, which an admin can ask for: the answer says what runs there (428)."`
}

// resource loads a resource's environment, checks act, and returns the head resource.
func (s *Server) resource(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*domain.Environment, *domain.Project, *domain.Revision, *domain.Resource, error) {
	envID, err := s.index.env(ctx, id)
	if err != nil {
		if s.stagedIn(ctx, p, id) != "" {
			return nil, nil, nil, nil, fmt.Errorf("resource %s: %w: it is staged but not deployed yet, and this needs one that is. Deploy your changes first", id, store.ErrNotFound)
		}
		return nil, nil, nil, nil, fmt.Errorf("resource %s: %w", id, store.ErrNotFound)
	}
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	head, err := s.st.GetRevision(ctx, envID, 0)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	r := head.Document.Resources[id]
	if r == nil {
		return nil, nil, nil, nil, fmt.Errorf("resource %s: %w", id, store.ErrNotFound)
	}
	return e, pr, head, r, nil
}

// stagedIn is the environment in which the caller has staged a resource that
// was never deployed, or "".
func (s *Server) stagedIn(ctx context.Context, p *auth.Principal, id string) string {
	drafts, err := s.st.ListDrafts(ctx, p.User.ID)
	if err != nil {
		return ""
	}
	for _, cs := range drafts {
		for _, c := range cs.Patches {
			if c.ResourceID == id {
				return cs.EnvironmentID
			}
		}
	}
	return ""
}

// resourceOrStaged is resource for reading what a service could be set to: one
// that is only staged comes from the caller's draft, so its settings can be
// filled in before the first deploy.
func (s *Server) resourceOrStaged(ctx context.Context, p *auth.Principal, id string) (*domain.Environment, *domain.Project, *domain.Document, *domain.Resource, error) {
	e, pr, head, r, err := s.resource(ctx, p, authz.Read, id)
	if err == nil {
		return e, pr, head.Document, r, nil
	}
	envID := ""
	if errors.Is(err, store.ErrNotFound) {
		envID = s.stagedIn(ctx, p, id)
	}
	if envID == "" {
		return nil, nil, nil, nil, err
	}
	if e, pr, err = s.Authz.Env(ctx, p, authz.Read, envID); err != nil {
		return nil, nil, nil, nil, err
	}
	doc, err := s.draftOrHead(ctx, p, e)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if r = doc.Resources[id]; r == nil {
		return nil, nil, nil, nil, fmt.Errorf("resource %s: %w", id, store.ErrNotFound)
	}
	return e, pr, doc, r, nil
}

func (s *Server) registerDeploy() {
	tags := []string{"Deployments"}

	type depsIn struct {
		ID string `path:"id"`
		PageQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-deployments", Method: http.MethodGet, Path: "/v1/resources/{id}/deployments", Tags: tags,
		Summary: "A resource's deployments, newest first"},
		func(ctx context.Context, in *depsIn) (*struct{ Body []DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			envID, err := s.index.env(ctx, in.ID)
			if err != nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w", in.ID, store.ErrNotFound))
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, envID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: in.ID}, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			out := make([]DeploymentView, len(list.Items))
			for i, d := range list.Items {
				out[i] = deploymentView(d)
			}
			return &struct{ Body []DeploymentView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-environment-deployments", Method: http.MethodGet, Path: "/v1/environments/{id}/deployments", Tags: tags,
		Summary: "An environment's deployments, newest first"},
		func(ctx context.Context, in *depsIn) (*struct {
			Body store.List[DeploymentView]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: in.ID}, in.page())
			if err != nil {
				return nil, s.fail(err)
			}
			out := store.List[DeploymentView]{Items: make([]DeploymentView, len(list.Items)), Next: list.Next}
			for i, d := range list.Items {
				out.Items[i] = deploymentView(d)
			}
			return &struct{ Body store.List[DeploymentView] }{out}, nil
		})

	type depDetail struct {
		Body struct {
			BuildWhy    *deploy.BuildWhy               `json:"buildWhy,omitempty" doc:"How the machine that builds or built its image was picked (deployment.builtOn). Missing while only the server builds."`
			Deployment  DeploymentView                 `json:"deployment"`
			Transitions []*domain.DeploymentTransition `json:"transitions"`
			Pull        *deploy.PullState              `json:"pull,omitempty" doc:"Its image pull, while it starts and for deploy.pull.keep after (when the container backend reports pulls)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-deployment", Method: http.MethodGet, Path: "/v1/deployments/{id}", Tags: tags,
		Summary: "One deployment with its state history",
		Description: "Includes `pull`, the image pull of a starting deployment: phase, bytes done and total, per-layer progress, a smoothed speed and the time left. " +
			"Live updates of it are `deployment.pull` events (typed `kild.live.v1.ImagePull`, ephemeral) on the `env.<id>` topic of GET /v1/live and /v1/live/stream."},
		func(ctx context.Context, in *idPath) (*depDetail, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			ts, err := s.st.ListDeploymentTransitions(ctx, d.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if ts == nil {
				ts = []*domain.DeploymentTransition{}
			}
			out := &depDetail{}
			out.Body.Deployment, out.Body.Transitions, out.Body.BuildWhy = deploymentView(d), ts, deploy.ReadSnapshot(d).BuildWhy
			if p, ok := s.deploy.Pull(d.ID); ok {
				out.Body.Pull = &p
			}
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "redeploy-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/redeploy", Tags: tags,
		Summary: "Deploy the current revision of a resource again", DefaultStatus: http.StatusCreated,
		Description: "With noCache it is built without what is in the build cache, and its later builds ignore that too (share-build-cache takes this back). Nothing changes for other services. " +
			"With buildOn one machine builds it, which you picked: the service and its build list stay as they are. Each of the three has an image built, also where one of the same commit is there."},
		func(ctx context.Context, in *redeployIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !deployable(r.Kind) {
				return nil, s.fail(fmt.Errorf("%w: a %s is not deployed", store.ErrInvalid, r.Kind))
			}
			if err := s.noCacheFits(r, in.NoCache || in.ClearCache); err != nil {
				return nil, err
			}
			on, err := s.buildOn(ctx, p, pr, in.ID, in.BuildOn, in.Confirm)
			if err != nil {
				return nil, s.fail(err)
			}
			var d *domain.Deployment
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.haBusy(ctx, tx, r, in.ID, false); err != nil { // D360
					return err
				}
				d, err = s.deployRequest(ctx, tx, deploy.Request{Env: e, Doc: head.Document, Revision: head.Number, Resource: in.ID, Title: "Redeploy", NoCache: in.NoCache,
					BuildOn: on, ClearCache: in.ClearCache || on != nil && on.Anyway})
				if err != nil || on == nil || !on.Anyway {
					return err
				}
				return audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: "build.services_machine", TargetKind: "node", TargetID: on.Node, TargetName: s.nodes.Name(on.Node),
					WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"serviceId": in.ID, "deploymentId": d.ID}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "restart-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/restart", Tags: tags,
		Summary: "Restart a resource's running deployment", Description: "Same deployment, fresh process.", DefaultStatus: http.StatusAccepted},
		func(ctx context.Context, in *resourceIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.haBusy(ctx, s.st, r, in.ID, false); err != nil { // D360
				return nil, s.fail(err)
			}
			serving, err := s.st.ServingDeployments(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d := serving[in.ID]
			if d == nil || d.State != domain.DeployActive {
				why := "Nothing of it is running"
				if d != nil {
					why = "Its deployment is " + string(d.State) + ", not running"
				} else if last, lerr := s.st.ListDeployments(ctx, store.DeploymentFilter{ResourceID: in.ID}, store.Page{Limit: 1}); lerr == nil && len(last.Items) > 0 {
					why = "Its last deployment " + string(last.Items[0].State) + " and nothing of it is running"
				}
				return nil, problem(http.StatusConflict, "not_running", "Not running",
					why+", so there is no process to restart: a restart starts the running deployment's processes again. Redeploy it instead (right-click › Redeploy, or kild redeploy), after fixing what its deploy logs show.")
			}
			if s.deploy.Restarting(in.ID) {
				return nil, problem(http.StatusConflict, "restarting", "Already restarting", "This service is restarting now.")
			}
			s.logs.append(in.ID, d.ID, "system", "Restart requested by "+p.User.Name)
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.deploy.Restart(ctx, tx, d); err != nil {
					return err
				}
				st, err := s.statusEvent(ctx, tx, e.ID, in.ID)
				if err != nil {
					return err
				}
				return tx.Emit(st)
			})
			if err != nil {
				s.deploy.NotRestarted(in.ID)
			}
			return nil, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "rollback-deployment", Method: http.MethodPost, Path: "/v1/deployments/{id}/rollback", Tags: tags,
		Summary: "Deploy an earlier deployment's snapshot again", Description: "Reuses its frozen spec and image: no rebuild. Refused (409 domain_taken, port_taken) when it had a domain or public port that the service does not have any more and that somebody else has by now.", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *idPath) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			target, err := s.deployment(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.beforeUpgrade(ctx, target); err != nil { // D364
				return nil, s.fail(err)
			}
			var d *domain.Deployment
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				if err := s.checkRollback(ctx, tx, target); err != nil {
					return err
				}
				d, err = s.deploy.Rollback(ctx, tx, target, "Rollback to "+deploymentView(target).Title)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "abort-deployment", Method: http.MethodPost, Path: "/v1/deployments/{id}/abort", Tags: tags,
		Summary: "Cancel a deployment that has not finished", DefaultStatus: http.StatusAccepted},
		func(ctx context.Context, in *idPath) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if d.State.Terminal() || d.State == domain.DeployActive || d.State == domain.DeploySleeping || d.State == domain.DeployDraining || d.State == domain.DeployPaused {
				return nil, problem(http.StatusConflict, "finished", "Already finished", fmt.Sprintf("The deployment is %s.", d.State))
			}
			d, err = s.deploy.Abort(ctx, d, p.User.Name)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})

	// ---- logs, metrics, variables ----

	type logsIn struct {
		ID        string `path:"id"`
		FromSeq   uint64 `query:"fromSeq" doc:"Only lines after this log seq."`
		BeforeSeq uint64 `query:"beforeSeq" doc:"Only lines before this log seq (to page back through older lines)."`
		Limit     int    `query:"limit" minimum:"0" maximum:"100000" doc:"At most this many (newest kept). 0 = all kept."`
		LogFilterQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "resource-logs", Method: http.MethodGet, Path: "/v1/resources/{id}/logs", Tags: []string{"Observability"},
		Summary: "Recent log lines of a resource", Description: "Oldest first. The filters (q, regex, case, levels, since, until, deploymentId, streams) combine with AND. " +
			"Each line has a level (error, warn, info, debug): the one its source gave, else detected as the levels filter describes; absent when unknown. " +
			"A line that started with a [kild:…] marker (logs.markers.scope) has it in `marker` without brackets (step, killed, red, estimated_wait:30, healthcheck:240/300) and `text` without it: the raw line is `[kild:<marker>] <text>`; filters match the text without the marker. " +
			"Live lines arrive on the resource.<id>.logs topic (WebSocket or /v1/live/stream), or filtered on /v1/resources/{id}/logs/stream."},
		func(ctx context.Context, in *logsIn) (*struct{ Body []*livev1.LogLine }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			envID, err := s.index.env(ctx, in.ID)
			if err != nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w", in.ID, store.ErrNotFound))
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, envID); err != nil {
				return nil, s.fail(err)
			}
			f, err := in.filter(s.cfg)
			if err != nil {
				return nil, err
			}
			f.beforeSeq = in.BeforeSeq
			return &struct{ Body []*livev1.LogLine }{s.logs.lines(ctx, in.ID, in.FromSeq, in.Limit, f)}, nil
		})

	type metricsIn struct {
		ID    string `path:"id"`
		Range string `query:"range" default:"1h" enum:"5m,15m,1h,6h,24h,7d" doc:"How far back."`
	}
	type series struct {
		T    []int64   `json:"t" doc:"Sample times, ms since epoch."`
		CPU  []float64 `json:"cpu"`
		Mem  []uint64  `json:"mem"`
		Swap []uint64  `json:"swap,omitempty" doc:"Memory the kernel moved to disk, beside mem. Absent when there was none in the range (Docker does not report it)."`
		Rx   []uint64  `json:"rx"`
		Tx   []uint64  `json:"tx"`
		// Services with GPUs only (D381).
		GPU            []float64 `json:"gpu,omitempty" doc:"How busy its GPUs were, in percent, on average. Absent when it used none in the range, like the next two."`
		GPUMemory      []uint64  `json:"gpuMemory,omitempty" doc:"Used memory of its GPUs, together."`
		GPUMemoryTotal []uint64  `json:"gpuMemoryTotal,omitempty" doc:"All memory of its GPUs. 0 where their driver does not say it."`
		// Functions only: runs per step, from invocations_total (every invocation, recorded or not).
		Invocations []uint64 `json:"invocations,omitempty" doc:"Functions: invocations in each step (tests excluded)."`
		Failures    []uint64 `json:"invocationErrors,omitempty" doc:"Functions: failed invocations (an error, or a 5xx answer) in each step."`
		Requests    []uint64 `json:"requests,omitempty" doc:"Functions: invocations by an HTTP request in each step. Static sites: requests kild static-serve answered in each step."`
		// Static sites only: from static_request_errors_total.
		RequestErrors []uint64 `json:"requestErrors,omitempty" doc:"Static sites: requests answered with a 5xx status in each step."`
		// Static sites only: requests to deployment previews, apart from requests and requestErrors (D310).
		PreviewRequests      []uint64 `json:"previewRequests,omitempty" doc:"Static sites: requests to the site's deployment previews in each step (not in requests)."`
		PreviewRequestErrors []uint64 `json:"previewRequestErrors,omitempty" doc:"Static sites: preview requests answered with a 5xx status in each step."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "resource-metrics", Method: http.MethodGet, Path: "/v1/resources/{id}/metrics", Tags: []string{"Observability"},
		Summary: "Metric history of a resource", Description: "120 points over the range. Live samples arrive on env.<id>.metrics."},
		func(ctx context.Context, in *metricsIn) (*struct{ Body series }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			span, err := time.ParseDuration(strings.Replace(in.Range, "d", "h", 1))
			if err != nil {
				span = time.Hour
			}
			if strings.HasSuffix(in.Range, "d") {
				span *= 24
			}
			latest, err := s.st.LatestDeployments(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d := latest[in.ID]
			var since time.Time
			if d != nil {
				since = d.CreatedAt
			}
			const points = 120
			calls := func(out *series) {
				if r.Kind == domain.KindStatic { // counted by kild static-serve (D307)
					t, v, ok := s.querySeries(ctx, in.ID, span, points, "static_requests_total", "static_request_errors_total", "static_preview_requests_total", "static_preview_request_errors_total")
					if !ok {
						return
					}
					if len(out.T) == 0 {
						out.T = t
					}
					out.Requests, out.RequestErrors = increases(v["static_requests_total"]), increases(v["static_request_errors_total"])
					out.PreviewRequests, out.PreviewRequestErrors = increases(v["static_preview_requests_total"]), increases(v["static_preview_request_errors_total"])
					return
				}
				if r.Kind != domain.KindFunction {
					return
				}
				t, v, ok := s.querySeries(ctx, in.ID, span, points, "invocations_total", "invocation_errors_total", "http_invocations_total")
				if !ok {
					return
				}
				if len(out.T) == 0 {
					out.T = t
				}
				out.Invocations, out.Failures, out.Requests = increases(v["invocations_total"]), increases(v["invocation_errors_total"]), increases(v["http_invocations_total"])
			}
			if h, ok := s.storedMetrics(ctx, in.ID, span, points); ok { // real workloads: from the telemetry store
				out := series{T: h.T, CPU: h.CPU, Mem: h.Mem, Rx: h.Rx, Tx: h.Tx}
				if slices.Max(h.Swap) > 0 {
					out.Swap = h.Swap
				}
				out.GPU, out.GPUMemory, out.GPUMemoryTotal = s.gpuHistory(ctx, in.ID, r, span, points)
				calls(&out)
				return &struct{ Body series }{out}, nil
			}
			now := time.Now()
			out := series{}
			for i := points - 1; i >= 0; i-- {
				t := now.Add(-span * time.Duration(i) / points)
				m := s.sampleAt(in.ID, r, t, running(d) && t.After(since))
				out.T = append(out.T, t.UnixMilli())
				out.CPU, out.Mem, out.Rx, out.Tx = append(out.CPU, m.CPU), append(out.Mem, m.Mem), append(out.Rx, m.Rx), append(out.Tx, m.Tx)
			}
			calls(&out)
			return &struct{ Body series }{out}, nil
		})

	type VariableView struct {
		Name     string `json:"name"`
		Value    string `json:"value,omitempty" doc:"Absent for sealed variables."`
		Sealed   bool   `json:"sealed"`
		Shared   bool   `json:"shared,omitempty"`
		Platform bool   `json:"platform,omitempty" doc:"Provided by Kild (KILD_*); read-only."`
		Scope    string `json:"scope" enum:"build,run,both"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "resource-variables", Method: http.MethodGet, Path: "/v1/resources/{id}/variables", Tags: []string{"Variables"},
		Summary: "A resource's variables, including the ones Kild provides", Description: "Shows your staged edits when you have a draft. Sealed values are never returned."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body []VariableView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := head.Document
			if cs, err := myDraft(ctx, s.st, p, e.ID); err == nil && cs != nil {
				if draft, _, err := s.st.DraftDocument(ctx, cs.ID); err == nil && draft.Resources[in.ID] != nil {
					r, doc = draft.Resources[in.ID], draft
				}
			}
			out := []VariableView{}
			for name, v := range r.Variables {
				x := VariableView{Name: name, Sealed: vars.IsSealed(v), Scope: string(v.Scope)}
				if x.Scope == "" {
					x.Scope = "both"
				}
				if !x.Sealed {
					x.Value = v.Value
				}
				out = append(out, x)
			}
			for _, k := range r.SharedVariables {
				if v, ok := doc.SharedVariables[k]; ok {
					x := VariableView{Name: k, Shared: true, Sealed: vars.IsSealed(v), Scope: or(string(v.Scope), "both")}
					if !x.Sealed {
						x.Value = v.Value
					}
					out = append(out, x)
				}
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			for _, pv := range vars.PlatformVars(s.platform(pr, e, doc, in.ID)) {
				scope := "both"
				if pv.RunOnly {
					scope = "run"
				}
				v := VariableView{Name: pv.Name, Value: pv.Value, Platform: true, Scope: scope}
				if pv.Secret { // a queue token: Copy token on the queue reads it (ops_queues.go)
					v.Value, v.Sealed = "", true
				}
				out = append(out, v)
			}
			return &struct{ Body []VariableView }{out}, nil
		})
	s.registerVariables()
	s.registerActivity()
}

// deployment loads a deployment and checks act on its environment.
func (s *Server) deployment(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*domain.Deployment, error) {
	d, err := s.st.GetDeployment(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.Authz.Env(ctx, p, act, d.EnvironmentID); err != nil {
		return nil, err
	}
	return d, nil
}
