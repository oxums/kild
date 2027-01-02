package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/activity"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/functions"
	"github.com/oxums/kild/core/queue"
	"github.com/oxums/kild/core/queues"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/telemetry"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
	functionv1 "github.com/oxums/kild/gen/kild/function/v1"
	telemetryv1 "github.com/oxums/kild/gen/kild/telemetry/v1"
	"github.com/oxums/kild/plugins/function/source"
)

// Functions (P3, core/functions; docs/10): kind: function resources whose
// code is edited in the dashboard, saved as a revision of the environment and
// deployed on a runner (f/deno, f/workerd, f/wasm, f/source, f/oci). HTTP reaches
// them at /fn/{id}/… (public functions) or /v1/functions/{id}/invoke/… (any
// member or token that may deploy); schedules and queues trigger them too.

func init() {
	componentAspect[functions.Kind] = functions.Aspect // the runner binding, for component usage
}

// initFunctions wires core/functions: the deploy seam, the schedule job, the
// queue on the system database, and the trigger token for containers
// (chained after the OTLP variables, initObsP2).
func (s *Server) initFunctions() {
	// Queue names that are queue resources go to them (core/queues, D254); the rest stay on the table.
	s.queue = &queues.Router{Legacy: &queue.Table{Store: s.st, Config: s.cfg}, Service: func() *queues.Service {
		if s.qr == nil || !queues.Flag.On(s.cfg, config.Instance) {
			return nil
		}
		return s.qr.svc
	}}
	s.fn = functions.New(&functions.Service{Config: s.cfg, Store: s.st, Engine: s.deploy, Queue: s.queue, Log: s.log.With("area", "functions"),
		Logs:     func(resID, depID, stream string, lines ...string) { s.logs.append(resID, depID, stream, lines...) },
		LogLines: s.functionLogLines, OTEL: s.isolateOTEL, Spans: s.functionSpans,
		Publish: s.bus.PublishEphemeral}, s.jobs)
	if s.dataDir != "" {
		s.fn.CompiledDir = filepath.Join(s.dataDir, "wasm-compiled")
	}
	prev := deploy.WorkloadEnv
	deploy.WorkloadEnv = func(projectID, envID, resID, depID string, replica int, join *containerv1.NetworkJoin, env map[string]string) {
		if prev != nil {
			prev(projectID, envID, resID, depID, replica, join, env)
		}
		s.fn.WorkloadEnv(envID, resID, depID, env)
	}
}

// functionLogLines keeps a function's output with each line's tag (level, trace, attributes; D130).
func (s *Server) functionLogLines(resID, depID, stream string, lines []functions.LogLine) {
	texts := make([]string, len(lines))
	m := logMeta{app: true, each: make([]logMeta, len(lines))}
	for i, l := range lines {
		texts[i] = l.Text
		m.each[i] = logMeta{level: l.Level, attrs: l.Attrs, trace: l.TraceID, span: l.SpanID}
	}
	s.logs.appendAt(resID, depID, stream, time.Time{}, m, texts...)
}

// isolateOTEL is the OTEL_* variables of an isolate function: the workload
// ones (telemetry.otlp.inject, .endpoint) with the receiver on this host's
// loopback, where the runner's processes run.
func (s *Server) isolateOTEL(projectID, envID, resID, depID, name string) map[string]string {
	if s.obs2 == nil || s.obs2.receiver == nil || len(s.obs2.key) == 0 {
		return nil
	}
	port := s.obs2.receiver.Port()
	if port == 0 || !setInject.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}}) {
		return nil
	}
	ep := setWorkloadEndpoint.Get(s.cfg, config.Instance)
	if ep == "" {
		ep = "http://{gateway}:" + strconv.Itoa(port)
	}
	// shortcut: assumes the isolate runner runs on this server's host; a remote runner needs telemetry.otlp.endpoint set to an address it reaches.
	ep = strings.ReplaceAll(ep, "{gateway}", "127.0.0.1")
	return s.otelVars(projectID, envID, resID, depID, "", ep, map[string]string{"KILD_SERVICE_NAME": name})
}

// functionSpans sends Kild's invocation spans to the telemetry pipeline.
func (s *Server) functionSpans(sp ...*telemetryv1.Span) {
	if s.obs != nil && s.obs.pipe != nil {
		s.nameServices(sp)
		s.obs.pipe.Spans(sp...)
	}
}

// nameServices gives Kild's own spans the name of their service, as what its app sends has it (OTEL_SERVICE_NAME).
// The id stays in the label.
func (s *Server) nameServices(l []*telemetryv1.Span) {
	for _, sp := range l {
		if doc, _, err := s.envState(context.Background(), sp.Labels[telemetry.KeyEnvironment]); err == nil && doc != nil {
			if r := doc.Resources[sp.Labels[telemetry.KeyService]]; r != nil {
				sp.Service = r.Name
			}
		}
	}
}

func (s *Server) startFunctions(ctx context.Context) {
	if s.fn == nil {
		return
	}
	s.fn.TokenKey()
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.fn.Run(ctx) }()
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.storeInvocationCounts(ctx) }()
}

// storeInvocationCounts writes every function's running invocation totals to
// the telemetry store each telemetry.metrics.store_interval, as counters
// (invocations_total, invocation_errors_total): the resource metrics answer
// turns them into invocations per step. In-memory totals restart at 0 with the
// server; the reader treats a drop as a reset, like Prometheus' increase().
func (s *Server) storeInvocationCounts(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setStoreEvery.Get(s.cfg, config.Instance)):
		}
		if s.obs == nil || s.obs.pipe == nil {
			continue
		}
		now := time.Now().UnixMilli()
		for id, c := range s.fn.Counts() {
			labels := map[string]string{telemetry.KeyService: id, telemetry.KeyEnvironment: c.EnvironmentID, telemetry.KeyProject: s.projectOf(ctx, c.EnvironmentID)}
			s.obs.pipe.Metrics(&telemetryv1.MetricPoint{Name: "invocations_total", Labels: labels, TimeMs: now, Value: float64(c.Total)},
				&telemetryv1.MetricPoint{Name: "invocation_errors_total", Labels: labels, TimeMs: now, Value: float64(c.Failed)},
				&telemetryv1.MetricPoint{Name: "http_invocations_total", Labels: labels, TimeMs: now, Value: float64(c.HTTP)})
		}
	}
}

// ---- views ----

// FunctionRunnerView is one runner instance and what it runs.
type FunctionRunnerView struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Component         string   `json:"component" doc:"f/deno, f/workerd, f/wasm, f/source, f/oci…"`
	IsDefault         bool     `json:"isDefault"`
	Enabled           bool     `json:"enabled"`
	Tier              string   `json:"tier,omitempty" enum:"isolate,process," doc:"isolate: runs the code in its own runtime; process: builds a container."`
	Available         bool     `json:"available" doc:"Its runtime is installed and it can run functions."`
	UnavailableReason string   `json:"unavailableReason,omitempty" doc:"Why not, and the exact command that fixes it."`
	Runtimes          []string `json:"runtimes,omitempty"`
	Presets           []string `json:"presets,omitempty" doc:"Languages it builds from files (f/source: node, bun, python, go, rust, php, ruby, java, dotnet; f/wasm: rust, go, javascript, python)."`
	Languages         []string `json:"languages,omitempty"`
	Permissions       bool     `json:"permissions" doc:"It enforces per-function permissions (hosts, variables, files)."`
	MaxTimeoutMs      uint32   `json:"maxTimeoutMs,omitempty"`
	Isolation         string   `json:"isolation,omitempty"`
	Artifacts         bool     `json:"artifacts" doc:"Its functions run as one compiled WebAssembly component: uploaded (spec.artifact), or compiled by Kild from files in one of presets."`
	Interfaces        []string `json:"interfaces,omitempty" doc:"artifacts: what a component may export, e.g. wasi-http@0.2."`
	MaxArtifactBytes  int64    `json:"maxArtifactBytes,omitempty" doc:"artifacts: the largest component it takes here."`
	Streams           bool     `json:"streams" doc:"Answers reach the client while the function still runs."`
	Fuel              bool     `json:"fuel,omitempty" doc:"It can count instructions and stop a function at limits.fuel."`
	Reuse             bool     `json:"reuse,omitempty" doc:"It honours limits.reuse."`
	Error             string   `json:"error,omitempty" doc:"Why it could not be asked (stopped, crashed)."`
}

// ScheduleView is one schedule with its next firing.
type ScheduleView struct {
	functions.Schedule
	Next *time.Time `json:"next,omitempty"`
}

// FunctionView is a function: its code, runner, triggers and deployments.
type FunctionView struct {
	ID              string            `json:"id"`
	EnvironmentID   string            `json:"environmentId"`
	ProjectID       string            `json:"projectId"`
	Name            string            `json:"name"`
	Revision        int64             `json:"revision" doc:"The environment's head revision the spec is from."`
	Runner          string            `json:"runner,omitempty" doc:"Its runner instance id (empty: none is set up)."`
	RunnerError     string            `json:"runnerError,omitempty" doc:"Why no runner could be picked."`
	Spec            functions.Spec    `json:"spec"`
	Serving         *DeploymentView   `json:"serving,omitempty" doc:"The deployment that answers now."`
	Latest          *DeploymentView   `json:"latest,omitempty" doc:"The newest deployment (it may still be deploying, or have failed)."`
	Schedules       []ScheduleView    `json:"schedules"`
	Exports         []string          `json:"exports,omitempty" doc:"f/wasm: what the serving component answers: http, schedule, queue. Without the last two, schedules and queue batches reach it as HTTP POST requests."`
	PublicPath      string            `json:"publicPath" doc:"Where anyone reaches it when http.public is on: /fn/{id}/."`
	InvokePath      string            `json:"invokePath" doc:"Where members and API tokens reach it: /v1/functions/{id}/invoke/."`
	DeployedFromRev int64             `json:"deployedFromRevision,omitempty"`
	Bindings        map[string]string `json:"bindings,omitempty"`
	FileList        []FunctionFile    `json:"fileList,omitempty" nullable:"false" doc:"With code=false: the files of spec without their contents."`
	Workcopy        *FunctionWorkcopy `json:"workcopy,omitempty" doc:"With code=false: your working copy, also without contents, when you have one."`
	Code            *FunctionCode     `json:"code,omitempty" doc:"When the source is git, build or oci: the code the serving deployment (else the newest one that fetched) runs, read-only. Change it at its source, or switch the source to manual."`
}

// FunctionCode is the code a deployment of a git, build or oci function fetched (D121).
type FunctionCode struct {
	DeploymentID string              `json:"deploymentId"`
	Revision     int64               `json:"revision"`
	Entry        string              `json:"entry"`
	Files        []functions.File    `json:"files"`
	FileList     []FunctionFile      `json:"fileList,omitempty" nullable:"false" doc:"With code=false: the files without their contents."`
	Artifact     *functions.Artifact `json:"artifact,omitempty" doc:"f/wasm: the component; files is empty."`
	Origin       functions.Origin    `json:"origin"`
}

// FunctionFile is a file of a function without its contents, for lists that only name it.
type FunctionFile struct {
	Path     string `json:"path"`
	Encoding string `json:"encoding,omitempty" doc:"base64: a binary file."`
	Bytes    int64  `json:"bytes" doc:"Its size."`
	Digest   string `json:"digest" doc:"sha256: and the hash of its bytes in hex: two files with the same digest are the same."`
}

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func fileList(files []functions.File) []FunctionFile {
	out := make([]FunctionFile, 0, len(files))
	for _, f := range files {
		b, err := f.Bytes()
		if err != nil { // never saved like this: Spec.Check refuses it
			b = []byte(f.Content)
		}
		enc := f.Encoding
		if !f.Binary() {
			enc = ""
		}
		out = append(out, FunctionFile{Path: f.Path, Encoding: enc, Bytes: int64(len(b)), Digest: digestOf(b)})
	}
	return out
}

// fillFiles puts the content back into the files sent as a digest (D455): from the file of that path in have, else from
// the first with the same bytes. moved, when set, answers first: the sender did not touch these files, so a file that was
// changed meanwhile stays as it is there, and one that was deleted there (nil) stays deleted.
func fillFiles(files []functions.File, moved func(path string) (f *functions.File, ok bool), have ...[]functions.File) ([]functions.File, error) {
	if !slices.ContainsFunc(files, func(f functions.File) bool { return f.Digest != "" }) {
		return files, nil
	}
	by := map[string]functions.File{}
	for _, l := range have {
		for j, x := range fileList(l) {
			for _, k := range []string{x.Digest, x.Digest + " " + x.Path} {
				if _, ok := by[k]; !ok {
					by[k] = l[j]
				}
			}
		}
	}
	out := make([]functions.File, 0, len(files))
	for _, f := range files {
		if f.Digest != "" && f.Content == "" {
			var theirs *functions.File
			changed := false
			if moved != nil {
				theirs, changed = moved(f.Path)
			}
			x, ok := by[f.Digest+" "+f.Path]
			if !ok {
				x, ok = by[f.Digest]
			}
			switch {
			case moved != nil && (changed || !ok) && theirs == nil:
				continue
			case theirs != nil && (changed || !ok):
				x = *theirs
			case !ok:
				return nil, problem(http.StatusConflict, "function_code_gone", "The code changed meanwhile",
					f.Path+" is not in the function any more as you last saw it: someone saved other code since. Load the function again, or send the file's content.")
			}
			f.Content, f.Encoding = x.Content, x.Encoding
		}
		f.Digest = ""
		out = append(out, f)
	}
	return out, nil
}

// ownFiles is every file a save of r may name by its digest: your working copy's, the saved ones and the fetched ones.
func (s *Server) ownFiles(ctx context.Context, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource) ([][]functions.File, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	wc, err := s.workcopy(ctx, p, e, head, id, r)
	if err != nil {
		return nil, err
	}
	v, err := s.functionView(ctx, e, head, id, r)
	if err != nil {
		return nil, err
	}
	out := [][]functions.File{wc.Spec.Files, v.Spec.Files}
	if v.Code != nil {
		out = append(out, v.Code.Files)
	}
	return out, nil
}

// withoutCode leaves the files' contents out of v.
func (v *FunctionView) withoutCode() {
	v.FileList, v.Spec.Files = fileList(v.Spec.Files), nil
	if v.Code != nil {
		v.Code.FileList, v.Code.Files = fileList(v.Code.Files), []functions.File{}
	}
}

func (s *Server) functionView(ctx context.Context, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource) (*FunctionView, error) {
	v := &FunctionView{ID: id, EnvironmentID: e.ID, ProjectID: e.ProjectID, Name: r.Name, Revision: head.Number, Spec: *functions.Of(r),
		PublicPath: "/fn/" + id + "/", InvokePath: "/v1/functions/" + id + "/invoke/", Bindings: r.Bindings, Schedules: []ScheduleView{}}
	if v.Runner, _ = s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r); v.Runner == "" {
		_, err := s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r)
		v.RunnerError = err.Error()
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	ran := []*domain.Deployment{serving[id]}
	if d := serving[id]; d != nil {
		dv := deploymentView(d)
		v.Serving, v.DeployedFromRev, v.Exports = &dv, d.Revision, s.fn.Exports(id)
	}
	if l, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID, ResourceID: id}, store.Page{Limit: 1}); err == nil && len(l.Items) > 0 {
		dv := deploymentView(l.Items[0])
		v.Latest = &dv
		ran = append(ran, l.Items[0])
	}
	for _, d := range ran {
		if d == nil || !v.Spec.Fetched() {
			continue
		}
		if fs := functions.Of(deploy.ReadSnapshot(d).Resource); fs.Origin != nil {
			v.Code = &FunctionCode{DeploymentID: d.ID, Revision: d.Revision, Entry: fs.Entry, Files: fs.Files, Artifact: fs.Artifact, Origin: *fs.Origin}
			break
		}
	}
	for _, sc := range v.Spec.Schedules {
		sv := ScheduleView{Schedule: sc}
		if next, err := s.fn.NextFiring(e.ProjectID, e.ID, sc, time.Now()); err == nil {
			sv.Next = &next
		}
		v.Schedules = append(v.Schedules, sv)
	}
	return v, nil
}

// fnResource loads a function resource and checks act.
func (s *Server) fnResource(ctx context.Context, p *auth.Principal, act authz.Action, id string) (*domain.Environment, *domain.Revision, *domain.Resource, error) {
	e, _, head, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, err
	}
	if r.Kind != domain.KindFunction {
		return nil, nil, nil, problem(http.StatusConflict, "not_a_function", "Not a function",
			fmt.Sprintf("%s is a %s, not a function: these endpoints edit and call functions.", r.Name, r.Kind))
	}
	return e, head, r, nil
}

func cloneResource(r *domain.Resource) *domain.Resource {
	var out domain.Resource
	_ = json.Unmarshal(mustJSON(r), &out)
	return &out
}

// FunctionCheck is what the runner said about a function.
type FunctionCheck struct {
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
	Tier     string   `json:"tier,omitempty"`
}

// prepareFunction checks sp on runner and writes it, with the runner
// binding and (process tier) the container plan, into a copy of r.
func (s *Server) prepareFunction(ctx context.Context, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource, sp functions.Spec, runner string) (*domain.Resource, FunctionCheck, error) {
	chk := FunctionCheck{Errors: []string{}, Warnings: []string{}}
	sp.Origin = nil // Kild's own, on deployments only
	if sp.Fetched() {
		sp.Artifact = nil // each deployment gets its own
	}
	if slices.ContainsFunc(sp.Files, func(f functions.File) bool { return f.Digest != "" }) {
		have, err := s.ownFiles(ctx, e, head, id, r)
		if err == nil {
			sp.Files, err = fillFiles(sp.Files, nil, have...)
		}
		if err != nil {
			return nil, chk, err
		}
	}
	if err := sp.Check(functions.SetFilesMax.Get(s.cfg, config.Instance)); err != nil {
		return nil, chk, err
	}
	var err error
	if runner == "" {
		if runner, err = s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r); err != nil {
			return nil, chk, err
		}
	}
	caps, err := s.fn.Capabilities(ctx, runner)
	if err != nil {
		return nil, chk, problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error())
	}
	sp.Tier = functions.TierProcess
	if caps.Tier == functionv1.Tier_TIER_ISOLATE {
		sp.Tier = functions.TierIsolate
	}
	chk.Tier = sp.Tier
	if !caps.Available {
		chk.Warnings = append(chk.Warnings, "The runner cannot run functions now: "+caps.UnavailableReason)
	}
	if sp.Fetched() && sp.Tier != functions.TierIsolate {
		return nil, chk, problem(http.StatusUnprocessableEntity, "source_needs_isolate", "This runner cannot fetch code",
			fmt.Sprintf("%s builds a container from the function's own files, so its code cannot come from a repository, a build or a registry. Pick an isolate runner (f/deno, f/workerd, f/wasm) for this function, set the source back to Manual, or deploy the repository as a service instead.", runner))
	}
	if caps.Artifacts && len(sp.Files) > 0 {
		sp.Preset = functions.CompileLanguage(&sp)
	} else if sp.Preset == "javascript" { // f/wasm's name for it
		sp.Preset = ""
		if slices.Contains(caps.Presets, "node") {
			sp.Preset = "node"
		}
	}
	if err := s.fn.CheckCode(ctx, caps, e.ProjectID, id, &sp); err != nil {
		return nil, chk, err
	}
	nr := cloneResource(r)
	if nr.Bindings == nil {
		nr.Bindings = map[string]string{}
	}
	nr.Bindings[functions.Aspect] = runner
	if err := functions.Put(nr, &sp); err != nil {
		return nil, chk, err
	}
	m, err := s.fn.Manifest(ctx, caps, e.ProjectID, e.ID, id, "check", nr, nil)
	if err != nil {
		chk.Errors = append(chk.Errors, err.Error())
		return nr, chk, nil
	}
	if sp.Fetched() { // the code is fetched at deploy: the runner checks it then, and a refusal fails that deployment with its reason
		return nr, chk, nil
	}
	if caps.Artifacts && sp.Compiled() { // compiled at deploy: only what shows without that is checked here
		chk.Errors, chk.Warnings, err = withSourceCheck(chk, &sp)
		return nr, chk, err
	}
	errs, warns, err := s.fn.Validate(ctx, runner, m)
	if err != nil {
		return nil, chk, problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error())
	}
	chk.Errors, chk.Warnings = append(chk.Errors, errs...), append(chk.Warnings, warns...)
	if len(chk.Errors) > 0 || sp.Tier != functions.TierProcess {
		return nr, chk, nil
	}
	if err := s.fn.PlanProcess(ctx, runner, m, nr); err != nil {
		chk.Errors = append(chk.Errors, err.Error())
		return nr, chk, nil
	}
	cfg := specOf(nr).Config
	err = s.checkConfig(domain.KindFunction, cfg)
	if err == nil {
		err = s.settlePlaces(placesAt(e.ProjectID, e.ID), nil, cfg, nil)
	}
	if err != nil {
		chk.Errors = append(chk.Errors, err.Error())
	}
	return nr, chk, nil
}

func withSourceCheck(chk FunctionCheck, sp *functions.Spec) (errs, warns []string, err error) {
	errs, warns, err = functions.CheckSource(sp)
	return append(chk.Errors, errs...), append(chk.Warnings, warns...), err
}

func checkProblem(chk FunctionCheck) error {
	return problem(http.StatusUnprocessableEntity, "function_invalid", "The function has errors",
		strings.Join(chk.Errors, "\n")+"\nFix them in the editor (the runner checks the code the way it will run it) and save again.")
}

// commitFunction writes r as resource id in a new revision of e (one
// transaction) and, when deploy is set, deploys it.
func (s *Server) commitFunction(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, r *domain.Resource, msg string, deployIt bool, pos *Position) (*domain.Revision, *domain.Deployment, error) {
	var rev *domain.Revision
	var d *domain.Deployment
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		if err := uniqueName(doc, r.Name, id); err != nil {
			return err
		}
		doc.Resources[id] = r
		if rev, err = tx.AppendRevision(ctx, e.ID, head.Number, doc, msg); err != nil {
			return err
		}
		if pos != nil {
			if err := tx.SetPositions(ctx, e.ProjectID, map[string]domain.Position{id: {X: pos.X, Y: pos.Y}}); err != nil {
				return err
			}
		}
		if err := s.emitRevision(ctx, tx, p, e, head.Document, rev); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number,
			Text: msg + fmt.Sprintf(" (revision %d)", rev.Number), Message: msg})); err != nil {
			return err
		}
		if deployIt {
			d, err = s.createDeployment(ctx, tx, e, rev.Number, rev.Document, id, msg)
		}
		return err
	})
	return rev, d, err
}

// ---- operations ----

// FunctionInput creates a function.
type FunctionInput struct {
	Name     string            `json:"name" minLength:"1" maxLength:"100"`
	Runner   string            `json:"runner,omitempty" doc:"Runner instance id; empty: functions.instance, the default runner, or the only one."`
	Preset   string            `json:"preset,omitempty" enum:"node,bun,python,go,rust,php,ruby,java,dotnet,javascript," doc:"The language of its starter. f/source: node (the default), bun, python, go, rust, php, ruby, java or dotnet. f/wasm: rust, go, javascript or python, compiled on the server; empty: a ready made component to replace with your own."`
	Image    string            `json:"image,omitempty" doc:"f/oci: the image to run (it serves HTTP on $PORT)."`
	Public   bool              `json:"public,omitempty" doc:"Anyone may call it at /fn/{id}/."`
	Source   *functions.Source `json:"source,omitempty" doc:"Where its code comes from (empty: manual, the starter). git, build and oci (f/wasm) fetch it at every deploy; isolate runners only."`
	Deploy   *bool             `json:"deploy,omitempty" doc:"Deploy it at once (default true)."`
	Position *Position         `json:"position,omitempty" doc:"Where it goes on the canvas."`
}

// FunctionSave replaces a function's code and triggers.
type FunctionSave struct {
	Spec    functions.Spec `json:"spec"`
	Runner  string         `json:"runner,omitempty" doc:"Move it to another runner instance; empty: keep its runner."`
	Message string         `json:"message,omitempty" maxLength:"200" doc:"The revision's message; default \"Edit <name>\"."`
	Deploy  *bool          `json:"deploy,omitempty" doc:"Deploy the saved code (default true)."`
	BaseRev int64          `json:"baseRevision,omitempty" doc:"The revision the editor loaded: a newer one is refused (someone else saved meanwhile) unless 0."`
}

// FunctionSaved is the result of a save.
type FunctionSaved struct {
	Function   *FunctionView   `json:"function"`
	Revision   int64           `json:"revision"`
	Deployment *DeploymentView `json:"deployment,omitempty"`
	Warnings   []string        `json:"warnings"`
}

// FunctionTest is a test invocation from the editor.
type FunctionTest struct {
	Trigger  string            `json:"trigger,omitempty" enum:"http,schedule,queue," doc:"Default http."`
	Method   string            `json:"method,omitempty" doc:"Default GET (POST with a body)."`
	Path     string            `json:"path,omitempty" doc:"Default /."`
	Query    string            `json:"query,omitempty" doc:"Without the ?."`
	Headers  map[string]string `json:"headers,omitempty"`
	Body     string            `json:"body,omitempty"`
	Messages []any             `json:"messages,omitempty" doc:"queue: the message bodies of the test batch (nothing is sent to the real queue)."`
	Cron     string            `json:"cron,omitempty" doc:"schedule: the cron expression the event carries (default: its first schedule)."`
}

// FunctionTestResult is what the function answered.
type FunctionTestResult struct {
	Invocation functions.Invocation `json:"invocation"`
	Status     int                  `json:"status"`
	Headers    map[string]string    `json:"headers"`
	Body       string               `json:"body"`
	Base64     bool                 `json:"base64" doc:"The body is binary, base64-encoded."`
}

func (s *Server) registerFunctions() {
	tags := []string{"Functions"}

	huma.Register(s.api, huma.Operation{OperationID: "list-function-runners", Method: http.MethodGet, Path: "/v1/function-runners", Tags: tags,
		Summary: "Function runners and what each runs", Description: "Every f/* instance with its capabilities: tier, languages, presets, and whether its runtime is installed (with the command that installs it when not)."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body []FunctionRunnerView }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.fn.Runners(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := make([]FunctionRunnerView, 0, len(list))
			for _, ci := range list {
				v := FunctionRunnerView{ID: ci.ID, Name: ci.Name, Component: ci.Component, IsDefault: ci.IsDefault, Enabled: ci.Enabled}
				cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				caps, err := s.fn.Capabilities(cctx, ci.ID)
				cancel()
				if err != nil {
					v.Error = err.Error()
				} else {
					v.Tier, v.Available, v.UnavailableReason = functions.TierProcess, caps.Available, caps.UnavailableReason
					if caps.Tier == functionv1.Tier_TIER_ISOLATE {
						v.Tier = functions.TierIsolate
					}
					v.Runtimes, v.Presets, v.Languages, v.Permissions, v.MaxTimeoutMs, v.Isolation = caps.Runtimes, caps.Presets, caps.Languages, caps.Permissions, caps.MaxTimeoutMs, caps.Isolation
					v.Artifacts, v.Interfaces, v.Streams = caps.Artifacts, caps.Interfaces, caps.HttpStream
					v.Fuel, v.Reuse = caps.Fuel, caps.WarmReuse
					if caps.Artifacts {
						v.MaxArtifactBytes = s.fn.ArtifactLimit(caps)
					}
				}
				out = append(out, v)
			}
			return &struct{ Body []FunctionRunnerView }{out}, nil
		})

	type createIn struct {
		EnvID string `path:"envId"`
		Body  FunctionInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-function", Method: http.MethodPost, Path: "/v1/environments/{envId}/functions", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary:     "Create a function",
		Description: "Adds a function resource with a starter that answers HTTP, a schedule and a queue, on the chosen runner, as a revision of its own, and deploys it. Protected environments need an owner (or a change request)."},
		func(ctx context.Context, in *createIn) (*struct{ Body FunctionSaved }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Deploy, in.EnvID)
			if err == nil {
				_, _, err = s.Authz.Env(ctx, p, authz.Edit, in.EnvID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.approvalGate(ctx, p, e); err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, e.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			id := domain.NewID(domain.PrefixResource)
			r := &domain.Resource{Kind: domain.KindFunction, Name: strings.TrimSpace(in.Body.Name), Icon: domain.Icon{Kind: domain.IconLucide, Value: "zap"}}
			runner := in.Body.Runner
			if runner == "" {
				if runner, err = s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, nil); err != nil {
					return nil, s.fail(err)
				}
			}
			caps, err := s.fn.Capabilities(ctx, runner)
			if err != nil {
				return nil, s.fail(problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error()))
			}
			sp := functions.Starter(in.Body.Name, caps.Tier == functionv1.Tier_TIER_ISOLATE, in.Body.Preset, len(caps.Presets) > 0, in.Body.Image)
			if entry, files := source.Starter(in.Body.Name, in.Body.Preset); sp.Preset != "" && entry != "" {
				sp.Preset, sp.Entry, sp.Files = in.Body.Preset, entry, nil
				for _, f := range files {
					sp.Files = append(sp.Files, functions.File{Path: f.Path, Content: string(f.Content)})
				}
			}
			if caps.Artifacts {
				sp.Preset, sp.Entry, sp.Files = "", "", nil
				if in.Body.Preset != "" && (in.Body.Source == nil || in.Body.Source.Kind == "" || in.Body.Source.Kind == functions.SourceManual) {
					if sp, err = functions.CompiledStarter(in.Body.Name, in.Body.Preset); err != nil {
						return nil, s.fail(err)
					}
				}
			}
			sp.HTTP.Public = in.Body.Public
			if sp.Source = in.Body.Source; functions.SourceRepo(sp) != "" {
				if err := s.repoGate(ctx, p, e.ProjectID, []string{sp.Source.Repo}); err != nil {
					return nil, s.fail(err)
				}
			}
			if caps.Artifacts && !sp.Fetched() && len(sp.Files) == 0 {
				if sp.Artifact, err = s.starterArtifact(ctx, caps, id); err != nil {
					return nil, s.fail(err)
				}
			}
			nr, chk, err := s.prepareFunction(ctx, e, head, id, r, *sp, runner)
			if err != nil {
				return nil, s.fail(err)
			}
			if len(chk.Errors) > 0 {
				return nil, checkProblem(chk)
			}
			deployIt := in.Body.Deploy == nil || *in.Body.Deploy
			rev, d, err := s.commitFunction(ctx, p, e, id, nr, "Add function "+nr.Name, deployIt, in.Body.Position)
			if err != nil {
				return nil, s.fail(err)
			}
			return s.saved(ctx, e, rev, id, nr, d, chk.Warnings)
		})

	type codeIn struct {
		ID   string `path:"id" doc:"The function's resource id."`
		Code bool   `query:"code" default:"true" doc:"false: leave the files' contents out."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-function", Method: http.MethodGet, Path: "/v1/functions/{id}", Tags: tags,
		Summary: "A function: code, runner, triggers, deployments",
		Description: "Everything about a function, its code with it. With code=false the files come without their contents (fileList: path, size and digest), " +
			"with your working copy in the same form when you have one: what a screen needs to show the function without loading its code."},
		func(ctx context.Context, in *codeIn) (*struct{ Body *FunctionView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.functionView(ctx, e, head, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Code {
				wc, err := s.workcopy(ctx, p, e, head, in.ID, r)
				if err != nil {
					return nil, s.fail(err)
				}
				v.withoutCode()
				if wc.Version != 0 {
					wc.withoutCode()
					v.Workcopy = &wc
				}
			}
			return &struct{ Body *FunctionView }{v}, nil
		})

	type checkIn struct {
		ID   string `path:"id"`
		Body FunctionSave
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-function", Method: http.MethodPost, Path: "/v1/functions/{id}/check", Tags: tags,
		Summary: "Check code without saving", Description: "The runner checks the code the way it would run it (bundling and imports for isolates, the build plan for containers). The editor calls it as you type."},
		func(ctx context.Context, in *checkIn) (*struct{ Body FunctionCheck }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			_, chk, err := s.prepareFunction(ctx, e, head, in.ID, r, in.Body.Spec, in.Body.Runner)
			if err != nil {
				if errors.Is(err, store.ErrInvalid) {
					chk.Errors = append(chk.Errors, strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": "))
					return &struct{ Body FunctionCheck }{chk}, nil
				}
				return nil, s.fail(err)
			}
			return &struct{ Body FunctionCheck }{chk}, nil
		})

	type saveIn struct {
		ID   string `path:"id"`
		Code string `query:"code" enum:"true,false" default:"true" doc:"false: answer without the files' contents (fileList instead)."` // not a bool: with a body huma puts the default back over false
		Body FunctionSave
	}
	huma.Register(s.api, huma.Operation{OperationID: "save-function", Method: http.MethodPut, Path: "/v1/functions/{id}", Tags: tags,
		Summary: "Save a function's code and triggers, and deploy",
		Description: "Saves the spec as a new revision of the environment (its history is the function's version history; roll back like any deployment) and deploys it. Refused when the runner finds errors, or when someone saved a newer revision since baseRevision. " +
			"spec.source picks where the code comes from: manual (spec.files; spec.artifact on f/wasm), git (a file or folder of a repository), build (a file or folder of the repository's build) or oci (f/wasm: a component in a registry); they fetch the code at every deploy, a push to the branch redeploys git and build, and each deployment keeps what it fetched (code, in GET /v1/functions/{id}). " +
			"A file that did not change can be sent as its digest instead of its content (digest, from fileList). " +
			"To fetch again without changing anything, POST /v1/resources/{id}/redeploy."},
		func(ctx context.Context, in *saveIn) (*struct{ Body FunctionSaved }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Deploy, in.ID)
			if err == nil {
				_, _, err = s.Authz.Env(ctx, p, authz.Edit, e.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.approvalGate(ctx, p, e); err != nil {
				return nil, s.fail(err)
			}
			if repo := functions.SourceRepo(&in.Body.Spec); repo != "" && !build.SameRepo(repo, resourceRepo(r)) {
				if err := s.repoGate(ctx, p, e.ProjectID, []string{repo}); err != nil {
					return nil, s.fail(err) // sources.github.share, as for a service's repository
				}
			}
			if in.Body.BaseRev > 0 && in.Body.BaseRev != head.Number && !reflectEqualJSON(functions.Of(r), functions.Of(s.resourceAt(ctx, e.ID, in.Body.BaseRev, in.ID))) {
				return nil, problem(http.StatusConflict, "function_changed", "Changed since you opened it",
					fmt.Sprintf("Someone saved %s after revision %d (now %d). Reload to see their version, then apply your edits again.", r.Name, in.Body.BaseRev, head.Number))
			}
			nr, chk, err := s.prepareFunction(ctx, e, head, in.ID, r, in.Body.Spec, in.Body.Runner)
			if err != nil {
				return nil, s.fail(err)
			}
			if len(chk.Errors) > 0 {
				return nil, checkProblem(chk)
			}
			msg := in.Body.Message
			if msg == "" {
				msg = "Edit " + r.Name
			}
			rev, d, err := s.commitFunction(ctx, p, e, in.ID, nr, msg, in.Body.Deploy == nil || *in.Body.Deploy, nil)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.saved(ctx, e, rev, in.ID, nr, d, chk.Warnings)
			if err == nil && in.Code == "false" {
				out.Body.Function.withoutCode()
			}
			return out, err
		})

	type stageIn struct {
		ID   string `path:"id"`
		Body struct {
			Spec   functions.Spec `json:"spec" doc:"The whole function: files, entry, triggers and limits (read it with get-function, change what you need)."`
			Runner string         `json:"runner,omitempty" doc:"Move it to another runner instance; empty: keep its runner."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "stage-function", Method: http.MethodPost, Path: "/v1/functions/{id}/stage", Tags: tags,
		Summary: "Stage a function's code into your draft",
		Description: "Checks the spec with the runner like save-function, then stages it into your draft instead of deploying: review it in Changes and apply it there. " +
			"Refused (422 function_invalid) when the runner finds errors. Returns the draft; the check's warnings come back as the X-Kild-Warnings header."},
		func(ctx context.Context, in *stageIn) (*struct {
			Warnings string `header:"X-Kild-Warnings"`
			Body     *ChangesetView
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			nr, chk, err := s.prepareFunction(ctx, e, head, in.ID, r, in.Body.Spec, in.Body.Runner)
			if err != nil {
				return nil, s.fail(err)
			}
			if len(chk.Errors) > 0 {
				return nil, checkProblem(chk)
			}
			var out *ChangesetView
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
				if err != nil {
					return err
				}
				if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: in.ID, Op: domain.PatchPut, Value: mustJSON(nr)}); err != nil {
					return err
				}
				out, err = s.publishDraft(ctx, tx, e, cs)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Warnings string `header:"X-Kild-Warnings"`
				Body     *ChangesetView
			}{strings.Join(chk.Warnings, "\n"), out}, nil
		})

	type testIn struct {
		ID   string `path:"id"`
		Body FunctionTest
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-function", Method: http.MethodPost, Path: "/v1/functions/{id}/test", Tags: tags,
		Summary:     "Invoke a function from the editor",
		Description: "Runs the serving deployment once: an HTTP request, a schedule firing, or a queue batch of the given messages (nothing goes through the real queue). Recorded as an invocation."},
		func(ctx context.Context, in *testIn) (*struct{ Body FunctionTestResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, r, err := s.fnResource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			req := testRequest(in.Body, functions.Of(r))
			res, err := s.fn.Invoke(ctx, e.ID, in.ID, req)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FunctionTestResult{Invocation: res.Invocation, Status: res.Status, Headers: map[string]string{}}
			for k := range res.Header {
				out.Headers[strings.ToLower(k)] = res.Header.Get(k)
			}
			if utf8.Valid(res.Body) {
				out.Body = string(res.Body)
			} else {
				out.Body, out.Base64 = base64.StdEncoding.EncodeToString(res.Body), true
			}
			return &struct{ Body FunctionTestResult }{out}, nil
		})

	type invIn struct {
		ID string `path:"id"`
		PageQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-function-invocations", Method: http.MethodGet, Path: "/v1/functions/{id}/invocations", Tags: tags,
		Summary:     "A function's invocations, newest first",
		Description: "Kept for functions.invocations.retention. Every failure, schedule, queue batch and test is kept; plain HTTP calls up to functions.invocations.max_per_second. Live: function.invocation events on env.<id>."},
		func(ctx context.Context, in *invIn) (*struct {
			Body store.List[*functions.Invocation]
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, _, err := s.fnResource(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.fn.Invocations(ctx, in.ID, store.Page{After: in.After, Limit: in.Limit})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct {
				Body store.List[*functions.Invocation]
			}{l}, nil
		})

	type logsIn struct {
		ID    string `path:"id"`
		After uint64 `query:"after" doc:"Lines after this sequence number."`
	}
	type runnerLog struct {
		Lines   []*functionv1.LogLine `json:"lines"`
		NextSeq uint64                `json:"nextSeq"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "function-runner-logs", Method: http.MethodGet, Path: "/v1/functions/{id}/runner-logs", Tags: tags,
		Summary:     "The runner's own log of a function",
		Description: "Isolate runners keep the runtime's output, including what happens outside invocations (a crash at start). Invocation logs are also in the resource's logs (GET /v1/resources/{id}/logs, live on resource.<id>)."},
		func(ctx context.Context, in *logsIn) (*struct{ Body runnerLog }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			runner, err := s.fn.Runner(ctx, s.envChain(ctx, e), head.Document, r)
			if err != nil {
				return nil, s.fail(err)
			}
			c, err := s.fn.Client(runner)
			if err != nil {
				return nil, s.fail(problem(http.StatusConflict, "runner_unreachable", "Runner not reachable", err.Error()))
			}
			res, err := c.Logs(ctx, connect.NewRequest(&functionv1.LogsRequest{FunctionId: in.ID, AfterSeq: in.After}))
			switch connect.CodeOf(err) {
			case connect.CodeNotFound, connect.CodeFailedPrecondition:
				return &struct{ Body runnerLog }{runnerLog{Lines: []*functionv1.LogLine{}, NextSeq: in.After}}, nil
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body runnerLog }{runnerLog{Lines: res.Msg.Lines, NextSeq: res.Msg.NextSeq}}, nil
		})

	// HTTP triggers: any method, any path below the function.
	s.mux.HandleFunc("/fn/{id}/{path...}", func(w http.ResponseWriter, r *http.Request) { s.serveFunction(w, r, true) })
	s.mux.HandleFunc("/v1/functions/{id}/invoke/{path...}", func(w http.ResponseWriter, r *http.Request) { s.serveFunction(w, r, false) })
	s.registerFunctionSocket()        // the Test tab's WebSocket bridge (ops_functions_socket.go)
	s.registerFunctionArtifacts(tags) // WebAssembly components (ops_function_artifact.go)
	s.registerFunctionCompile(tags)   // and compiling them (ops_function_compile.go)
}

func (s *Server) saved(ctx context.Context, e *domain.Environment, rev *domain.Revision, id string, r *domain.Resource, d *domain.Deployment, warns []string) (*struct{ Body FunctionSaved }, error) {
	v, err := s.functionView(ctx, e, rev, id, r)
	if err != nil {
		return nil, s.fail(err)
	}
	out := FunctionSaved{Function: v, Revision: rev.Number, Warnings: warns}
	if d != nil {
		dv := deploymentView(d)
		out.Deployment = &dv
	}
	return &struct{ Body FunctionSaved }{out}, nil
}

func (s *Server) resourceAt(ctx context.Context, envID string, rev int64, id string) *domain.Resource {
	r, err := s.st.GetRevision(ctx, envID, rev)
	if err != nil || r.Document.Resources[id] == nil {
		return &domain.Resource{}
	}
	return r.Document.Resources[id]
}

func reflectEqualJSON(a, b any) bool { return string(mustJSON(a)) == string(mustJSON(b)) }

func testRequest(t FunctionTest, sp *functions.Spec) functions.Request {
	req := functions.Request{Trigger: functions.TriggerTest, Method: t.Method, Path: t.Path, Query: strings.TrimPrefix(t.Query, "?"), Header: http.Header{}, Body: []byte(t.Body)}
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	functions.StripTriggerHeaders(req.Header)
	if req.Path == "" || req.Path[0] != '/' {
		req.Path = "/" + req.Path
	}
	if req.Method == "" {
		req.Method = http.MethodGet
		if t.Body != "" {
			req.Method = http.MethodPost
		}
	}
	switch t.Trigger {
	case functions.TriggerSchedule:
		cron := t.Cron
		if cron == "" && len(sp.Schedules) > 0 {
			cron = sp.Schedules[0].Cron
		}
		req.Trigger, req.Method, req.Path, req.Detail = functions.TriggerSchedule, http.MethodPost, "/", "test: "+cron
		req.Body, _ = json.Marshal(map[string]any{"cron": cron, "scheduledTime": time.Now().UnixMilli()})
	case functions.TriggerQueue:
		name := "test"
		if len(sp.Queues) > 0 {
			name = sp.Queues[0].Queue
		}
		msgs := make([]map[string]any, len(t.Messages))
		for i, b := range t.Messages {
			msgs[i] = map[string]any{"id": fmt.Sprintf("test-%d", i+1), "body": b, "attempts": 1, "timestamp": time.Now().UnixMilli()}
		}
		req.Trigger, req.Method, req.Path, req.Detail = functions.TriggerQueue, http.MethodPost, "/", fmt.Sprintf("test batch of %d message(s)", len(msgs))
		req.Body, _ = json.Marshal(map[string]any{"queue": name, "messages": msgs})
	}
	return req
}

// serveFunction is the HTTP trigger: /fn/{id}/… for public functions (no
// sign-in, so no cookies or tokens reach the function from Kild), and
// /v1/functions/{id}/invoke/… for anyone who may deploy it (their Kild
// credentials are removed before the request reaches the function).
func (s *Server) serveFunction(w http.ResponseWriter, r *http.Request, public bool) {
	ctx := r.Context()
	id := r.PathValue("id")
	envID, err := s.index.env(ctx, id)
	if err != nil {
		writeProblem(w, http.StatusNotFound, "not_found", "No such function", "There is no function "+id+". Check the id in the function's editor (its URL is shown under Triggers).")
		return
	}
	if !public {
		p := principalFrom(ctx)
		if p == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kild"`)
			writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in",
				"Call it with an API token that may deploy it (Authorization: Bearer …), or make the function public and call /fn/"+id+"/ instead.")
			return
		}
		if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, envID); err != nil {
			writeProblem(w, http.StatusForbidden, "forbidden", "Not allowed", "Calling a private function needs the deploy right on its environment.")
			return
		}
	}
	_, snap, err := s.fn.Serving(ctx, envID, id)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, "not_deployed", "Not deployed", err.Error())
		return
	}
	if public && !functions.Of(snap.Resource).HTTP.Public {
		writeProblem(w, http.StatusNotFound, "not_public", "Not a public function",
			"This function is private. Turn on Public in its Triggers to serve it here, or call /v1/functions/"+id+"/invoke/ with an API token.")
		return
	}
	call := functions.HTTPCall{Path: "/" + r.PathValue("path"), ClientIP: s.clientIP(r), StripAuth: !public}
	if !public {
		call.Origins = originHosts(s.origins) // a session cookie may authorise a WebSocket only from Kild's own origins
	}
	s.fn.ServeTrigger(w, r, envID, id, call)
}
