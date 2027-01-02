package functions

// The development copy of a process-tier function (D122; dev.go explains
// both tiers): a real deployment of the resource DevID(id), which is not in
// the document, built and run by the deploy engine like a service.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
)

// SetDevStartTimeout bounds a process-tier development copy's build and start.
var SetDevStartTimeout = config.NewDuration("functions.editor.dev_start_timeout", 20*time.Minute, config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.GroupOf("Functions"),
	config.Desc("Development copy start timeout", "Testing unsaved code of a function on a process runner (f/source, f/oci) builds and starts a development copy first. One still building or starting after this long is cancelled; raise it when your builds take longer."))

// devTitle starts the snapshot title of every development copy deployment; the version follows.
const devTitle = "Development copy "

// Development copy states (DevCopy.State).
const (
	DevNone      = "none"      // none, or stopped
	DevWaiting   = "waiting"   // queued, or held by a deploy gate
	DevBuilding  = "building"  // building its image
	DevStarting  = "starting"  // starting and health-checking its container
	DevReady     = "ready"     // running: tests reach it
	DevFailed    = "failed"    // the build or start failed, or it crashed
	DevCancelled = "cancelled" // stopped, superseded or timed out before it ran
)

// DevCopy is the development copy of a function's working copy.
type DevCopy struct {
	State        string     `json:"state" enum:"none,waiting,building,starting,ready,failed,cancelled" doc:"none: there is none (never started, stopped, or removed after functions.editor.dev_idle without tests); waiting: queued or held by a deploy gate; building: its image builds; starting: its container starts and is health-checked; ready: tests reach it; failed: the build or start failed (message says why, its logs say more); cancelled: stopped, replaced by a newer test or past functions.editor.dev_start_timeout."`
	DeploymentID string     `json:"deploymentId,omitempty" doc:"Its deployment (the resource <function id>-dev)."`
	Version      string     `json:"version,omitempty" doc:"What it runs: a hash of the prepared code, variables and bindings."`
	Message      string     `json:"message,omitempty" doc:"Where it is, or why it failed and what to do."`
	Process      bool       `json:"process" doc:"Built and run as a container (process runners f/source, f/oci). False: an isolate runner starts the copy at each test, nothing to wait for."`
	StartedAt    *time.Time `json:"startedAt,omitempty" doc:"When its deployment was created."`
}

// DevNotReady is DevInvoke's answer on a process runner when no development
// copy of this version runs: what, why and how to fix it.
type DevNotReady struct {
	Copy    DevCopy // the newest copy (State none when there is none)
	Version string  // the version the test wanted
}

func (e *DevNotReady) Error() string {
	why := "none was started (or it was removed after functions.editor.dev_idle without tests)"
	switch {
	case e.Copy.State == DevNone:
	case e.Copy.Version != e.Version:
		why = "the copy that exists (" + e.Copy.State + ") runs other code: it was started before your latest change"
	case e.Copy.State == DevFailed || e.Copy.State == DevCancelled:
		why = "it " + e.Copy.State + ": " + e.Copy.Message
	default:
		why = "it is " + e.Copy.State + ": " + e.Copy.Message
	}
	return "The development copy of this version of the function is not running yet, because " + why + ". " +
		"Start it with POST /v1/functions/{id}/workcopy/dev, wait until GET /v1/functions/{id}/workcopy/dev answers state ready (its build log: GET /v1/functions/{id}/workcopy/logs), then test again."
}

func (e *DevNotReady) Unwrap() error { return store.ErrConflict }

// Problem is how the API answers it (409 dev_copy_not_ready).
func (e *DevNotReady) Problem() (int, string, string, string) {
	return http.StatusConflict, "dev_copy_not_ready", "Development copy not running yet", e.Error()
}

// DevCopyVersion names what a development copy runs: the prepared resource's
// spec (with its container plan), variables and bindings.
func DevCopyVersion(r *domain.Resource) string {
	b, _ := json.Marshal(struct {
		Spec      json.RawMessage
		Variables map[string]domain.Variable
		Bindings  map[string]string
	}{r.Spec, r.Variables, r.Bindings})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// isDevCopy reports whether a deployment of resID titled title is a development copy.
func isDevCopy(resID, title string) bool {
	return strings.HasSuffix(resID, devSuffix) && strings.HasPrefix(title, devTitle)
}

// devState maps a development copy's deployment state to DevCopy.State.
func devState(st domain.DeploymentState) string {
	switch st {
	case domain.DeployQueued, domain.DeployWaiting:
		return DevWaiting
	case domain.DeployBuilding:
		return DevBuilding
	case domain.DeployDeploying:
		return DevStarting
	case domain.DeployActive, domain.DeploySleeping:
		return DevReady
	case domain.DeployFailed, domain.DeployCrashed:
		return DevFailed
	case domain.DeploySkipped, domain.DeployCancelled:
		return DevCancelled
	}
	return DevNone // draining, removed
}

func inPipeline(st domain.DeploymentState) bool {
	return st == domain.DeployQueued || st == domain.DeployWaiting || st == domain.DeployBuilding || st == domain.DeployDeploying
}

func devCopyOf(d *domain.Deployment) *DevCopy {
	if d == nil {
		return &DevCopy{State: DevNone, Process: true}
	}
	at := d.CreatedAt
	return &DevCopy{State: devState(d.State), DeploymentID: d.ID, Version: strings.TrimPrefix(deploy.ReadSnapshot(d).Title, devTitle),
		Message: d.Message, Process: true, StartedAt: &at}
}

// devDeployments are resID's development copy deployments in envID, newest first.
func (s *Service) devDeployments(ctx context.Context, envID, resID string, unfinished bool, limit int) ([]*domain.Deployment, error) {
	l, err := s.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: DevID(resID), Unfinished: unfinished}, store.Page{Limit: limit})
	return l.Items, err
}

var devMu sync.Mutex // one DevStart at a time: rapid tests dedupe instead of piling up builds

// DevStart starts the development copy of r (function resID with the working
// copy's code, prepared: runner binding and container plan) unless one of the
// same version is on its way or running. An older version still building is
// cancelled. On an isolate runner there is nothing to start.
func (s *Service) DevStart(ctx context.Context, env *domain.Environment, head *domain.Revision, resID string, r *domain.Resource) (*DevCopy, error) {
	devID, ver := DevID(resID), DevCopyVersion(r)
	devSeen.Store(devID, time.Now()) // before Create: the reconcile it triggers must keep it
	if Of(r).Tier == TierIsolate {
		return &DevCopy{State: DevReady, Version: ver, Message: "Isolate runners start the development copy at each test: nothing to build or wait for"}, nil
	}
	devMu.Lock()
	defer devMu.Unlock()
	list, err := s.devDeployments(ctx, env.ID, resID, true, 50)
	if err != nil {
		return nil, err
	}
	for _, d := range list {
		if c := devCopyOf(d); c.Version == ver && (inPipeline(d.State) || c.State == DevReady) {
			return c, nil
		}
	}
	for _, d := range list {
		if inPipeline(d.State) {
			if _, err := s.Engine.Abort(ctx, d, "a newer test (it was superseded by newer code)"); err != nil && !errors.Is(err, store.ErrConflict) {
				return nil, err
			}
		}
	}
	doc := head.Document.Clone()
	doc.Resources[devID] = devResource(head.Document, resID, r)
	var d *domain.Deployment
	err = s.Store.Tx(ctx, func(tx store.Tx) error {
		var err error
		d, err = s.Engine.Create(ctx, tx, deploy.Request{Env: env, Doc: doc, Revision: head.Number, Resource: devID, Title: devTitle + ver})
		return err
	})
	if err != nil {
		return nil, err
	}
	return devCopyOf(d), nil
}

// devResource is r adjusted to run beside the real function: no domains,
// cron or pre-deploy command, one replica that never sleeps, its own hostname.
func devResource(doc *domain.Document, resID string, r *domain.Resource) *domain.Resource {
	out := *r
	out.Name += " (development)"
	hosts := domain.EffectiveHostnames(doc)
	used := map[string]bool{}
	for _, h := range hosts {
		used[h] = true
	}
	base := hosts[resID]
	if len(base) > 55 {
		base = strings.TrimRight(base[:55], "-")
	}
	out.Hostname = base + "-dev"
	for i := 2; used[out.Hostname]; i++ {
		out.Hostname = fmt.Sprintf("%s-dev%d", base, i)
	}
	spec := map[string]any{}
	_ = json.Unmarshal(r.Spec, &spec) // a prepared function spec: valid JSON
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	delete(cfg, "domains")
	delete(cfg, "cronSchedule")
	delete(cfg, "preDeployCommand")
	if p, _ := cfg["placement"].(map[string]any); p != nil { // one, and not one for each place
		for _, key := range []string{"replicas", "each", "needed", "regions"} {
			delete(p, key)
		}
	}
	cfg["replicas"], cfg["sleepWhenIdle"] = 1, false
	spec["config"] = cfg
	out.Spec, _ = json.Marshal(spec)
	return &out
}

// DevStatus is resID's newest development copy in envID. Asking counts as
// watching it: functions.editor.dev_idle starts again.
func (s *Service) DevStatus(ctx context.Context, envID, resID string) (*DevCopy, error) {
	list, err := s.devDeployments(ctx, envID, resID, false, 1)
	if err != nil || len(list) == 0 {
		return devCopyOf(nil), err
	}
	c := devCopyOf(list[0])
	if c.State != DevNone && c.State != DevFailed && c.State != DevCancelled {
		devSeen.Store(DevID(resID), time.Now())
	}
	return c, nil
}

// DevStop cancels resID's development copy builds and stops the running one.
func (s *Service) DevStop(ctx context.Context, envID, resID, by string) error {
	devSeen.Delete(DevID(resID))
	list, err := s.devDeployments(ctx, envID, resID, true, 50)
	if err != nil {
		return err
	}
	for _, d := range list {
		if inPipeline(d.State) {
			if _, err := s.Engine.Abort(ctx, d, by); err != nil && !errors.Is(err, store.ErrConflict) {
				return err
			}
		} else if d.State == domain.DeployActive || d.State == domain.DeploySleeping {
			s.Logs(d.ResourceID, d.ID, "system", "Development copy stopped by "+by)
		}
	}
	return s.Store.Tx(ctx, func(tx store.Tx) error { return s.Engine.Teardown(ctx, tx, envID, DevID(resID)) })
}

// devInvokeProcess invokes the running development copy of r's version.
func (s *Service) devInvokeProcess(ctx context.Context, projectID, envID, resID string, r *domain.Resource, req Request) (*Response, error) {
	ver := DevCopyVersion(r)
	list, err := s.devDeployments(ctx, envID, resID, true, 50)
	if err != nil {
		return nil, err
	}
	var d *domain.Deployment
	for _, o := range list {
		if c := devCopyOf(o); c.Version == ver && c.State == DevReady {
			d = o
			break
		}
	}
	if d == nil {
		cur, err := s.DevStatus(ctx, envID, resID)
		if err != nil {
			return nil, err
		}
		if len(list) > 0 && devCopyOf(list[0]).Version == ver { // the newest unfinished one is this version: report it
			cur = devCopyOf(list[0])
		}
		return nil, &DevNotReady{Copy: *cur, Version: ver}
	}
	devSeen.Store(DevID(resID), time.Now())
	snap := deploy.ReadSnapshot(d)
	timeout := s.devTimeout(projectID, envID, Of(r), req)
	if req.Header == nil {
		req.Header = http.Header{}
	}
	if req.Trigger == TriggerSchedule || req.Trigger == TriggerQueue {
		req.Header.Set("x-kild-trigger", req.Trigger)
		req.Header.Set("x-kild-trigger-token", s.Token(envID, resID)) // the real function's: the copy checks it (WorkloadEnv)
	}
	trace := s.traceInvocation(projectID, envID, Of(r), req.Header)
	start := time.Now()
	res, err := s.invokeProcess(ctx, d, &snap, req, timeout)
	if err != nil {
		res = &Response{Invocation: Invocation{Error: "Development copy: " + err.Error()}}
	}
	s.devRecord(ctx, projectID, envID, resID, req, res, start, trace)
	return res, nil
}

// reapDev is the reconciler's part for process-tier development copies
// (live deployments, newest first): one not tested or watched within
// functions.editor.dev_idle is torn down; one still building or starting
// after functions.editor.dev_start_timeout is cancelled.
func (s *Service) reapDev(ctx context.Context, devs []*domain.Deployment) {
	limit := SetDevStartTimeout.Get(s.Config, config.Instance)
	idle := map[[2]string]bool{}
	for _, d := range devs {
		switch {
		case !s.keepDev(d.ResourceID):
			if !idle[[2]string{d.EnvironmentID, d.ResourceID}] {
				s.Logs(d.ResourceID, d.ID, "system", fmt.Sprintf("Development copy removed: not tested or watched for %s (functions.editor.dev_idle). The next test starts it again.", SetDevIdle.Get(s.Config, config.Instance)))
			}
			idle[[2]string{d.EnvironmentID, d.ResourceID}] = true
		case inPipeline(d.State) && time.Since(d.CreatedAt) > limit:
			by := fmt.Sprintf("the start timeout: still not running after %s (functions.editor.dev_start_timeout). Raise it in Settings → Functions if builds take longer, then test again", limit)
			if _, err := s.Engine.Abort(ctx, d, by); err != nil && !errors.Is(err, store.ErrConflict) {
				s.Log.Warn("cancel a development copy past its start timeout", "deployment", d.ID, "err", err)
			}
		}
	}
	for k := range idle {
		if err := s.Store.Tx(ctx, func(tx store.Tx) error { return s.Engine.Teardown(ctx, tx, k[0], k[1]) }); err != nil {
			s.Log.Warn("remove an idle development copy", "resource", k[1], "err", err)
		}
	}
}
