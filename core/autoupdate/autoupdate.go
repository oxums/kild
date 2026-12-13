// Package autoupdate follows the tag of services deployed from an external
// image: it polls the digest behind the tag and, by the service's policy,
// reports the update, stages it (pre-pulled into the registry cache, one click
// to deploy) or deploys it, watching the new deployment through a soak period
// and rolling back when it fails its health checks.
//
// Proven designs it follows:
//   - Diun (https://crazymax.dev/diun/): digest polling on a cron schedule (default every 6 h),
//     notify only. The default here is the same interval.
//   - Watchtower (https://containrrr.dev/watchtower/): compare the digest behind the tag with the
//     running one and redeploy pinned to the new digest; HEAD requests keep Docker Hub's pull
//     limit untouched.
//   - Renovate's stability days and Flux's image automation: a new version must stay healthy
//     for a soak period before it counts; a failed version is skipped, not retried in a loop.
//   - Railway's image auto-updates (https://docs.railway.com/guides/services#image-auto-updates):
//     a per-service setting with a maintenance window (here: the check schedule, a cron
//     expression), applying the update as a normal deployment.
//
// The policy lives in the service's settings (imageUpdates, imageUpdateSchedule,
// imageUpdateSoak, imageUpdateRollback), so it is versioned, staged and copied with
// the environment like every other setting. The follow state lives in a JSON
// file in the data directory.
package autoupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

var (
	setEnabled = config.NewBool("autoupdate.enabled", true,
		config.Desc("Image auto-update", "Check the tags of services deployed from an image whose imageUpdates setting is not off. Off: no checks at all."))
	setInterval = config.NewDuration("autoupdate.interval", 6*time.Hour,
		config.Desc("Check interval", "How often a followed tag is checked when the service sets no schedule (Diun's default is every 6 h). Each check is one HEAD request."),
		config.UnitOf("ms"), config.Range(60_000, 30*24*3_600_000))
	setTick = config.NewDuration("autoupdate.tick", time.Minute,
		config.Desc("Scheduler tick", "How often the scheduler looks for due checks and follows update deployments."),
		config.UnitOf("ms"), config.Range(5_000, 3_600_000), config.IsAdvanced())
	setSoak = config.NewDuration("autoupdate.soak", 5*time.Minute,
		config.Desc("Default soak", "How long an updated deployment must stay healthy before the update counts, when the service sets no soak."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000))
	setDeployTimeout = config.NewDuration("autoupdate.deploy_timeout", time.Hour,
		config.Desc("Update deploy timeout", "An update deployment that has not gone live after this is given up on and its version skipped."),
		config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.IsAdvanced())
	setRetry = config.NewDuration("autoupdate.retry_after_error", 15*time.Minute,
		config.Desc("Retry after a failed check", "When the registry cannot be reached, the next check waits this long."),
		config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced())
	setCheckTimeout = config.NewDuration("autoupdate.check_timeout", 30*time.Second,
		config.Desc("Check timeout", "How long one digest check may take."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced())
	setHistory = config.NewInt("autoupdate.history", 20,
		config.Desc("History kept", "Update events kept per service."), config.Range(1, 1000), config.IsAdvanced())
)

// Modes of the imageUpdates setting.
const (
	ModeOff    = "off"
	ModeNotify = "notify" // report the update
	ModeStage  = "stage"  // pre-pull it into the registry cache, deploy on one click
	ModeAuto   = "auto"   // deploy it
)

// Statuses of a followed service.
const (
	StatusUpToDate   = "up-to-date"
	StatusAvailable  = "available"
	StatusStaged     = "staged"
	StatusDeploying  = "deploying"
	StatusSoaking    = "soaking"
	StatusRolledBack = "rolled-back"
	StatusFailed     = "failed"
	StatusSkipped    = "skipped" // the newest digest is on the skip list
	StatusError      = "error"   // the last check failed
)

// Policy is a service's update policy (its settings).
type Policy struct {
	Mode     string        `json:"mode" enum:"off,notify,stage,auto"`
	Schedule string        `json:"schedule,omitempty" doc:"Cron expression (UTC) for checks, which is also the window auto mode deploys in. Empty: every autoupdate.interval."`
	Soak     time.Duration `json:"-"`
	Rollback bool          `json:"rollback"`
}

// Service is one service deployed from an image.
type Service struct {
	ProjectID, EnvironmentID, ResourceID, Name string
	Image                                      string // the followed reference, e.g. nginx:latest (a digest in it is ignored)
	Policy                                     Policy
}

// Key identifies a service in one environment.
func (s Service) Key() string { return s.EnvironmentID + "/" + s.ResourceID }

// UpdateEvent is one line of a service's update history.
type UpdateEvent struct {
	At           time.Time `json:"at"`
	Action       string    `json:"action" enum:"following,found,staged,deploying,updated,failed,rolled-back,skipped,error"`
	From         string    `json:"from,omitempty"`
	To           string    `json:"to,omitempty"`
	DeploymentID string    `json:"deploymentId,omitempty"`
	Message      string    `json:"message"`
}

// UpdateState is what the updater knows about one service.
type UpdateState struct {
	EnvironmentID string        `json:"environmentId"`
	ResourceID    string        `json:"resourceId"`
	ProjectID     string        `json:"projectId"`
	Name          string        `json:"name"`
	Image         string        `json:"image" doc:"The followed reference."`
	Mode          string        `json:"mode"`
	Status        string        `json:"status" enum:"up-to-date,available,staged,deploying,soaking,rolled-back,failed,skipped,error,"`
	Current       string        `json:"current,omitempty" doc:"Digest considered deployed (what the tag pointed to when following started, or the last applied update)."`
	Latest        string        `json:"latest,omitempty" doc:"Digest the tag points to at the last check."`
	Target        string        `json:"target,omitempty" doc:"Digest an update deployment in progress runs."`
	DeploymentID  string        `json:"deploymentId,omitempty"`
	LiveAt        time.Time     `json:"liveAt,omitzero"`
	CheckedAt     time.Time     `json:"checkedAt,omitzero"`
	NextCheck     time.Time     `json:"nextCheck,omitzero"`
	FoundAt       time.Time     `json:"foundAt,omitzero"`
	Error         string        `json:"error,omitempty"`
	Skipped       []string      `json:"skipped" doc:"Digests never applied automatically (failed updates, or skipped by hand)."`
	History       []UpdateEvent `json:"history" doc:"Newest first."`
}

// Host is what the updater needs from the rest of Kild.
type Host interface {
	// Services lists every service deployed from an image whose policy is not off.
	Services(ctx context.Context) ([]Service, error)
	// Digest is the manifest digest the image's tag points to now.
	Digest(ctx context.Context, ref string) (string, error)
	// Prefetch pulls ref (digest-pinned) into the registry cache; nil when not possible.
	Prefetch(ctx context.Context, ref string) error
	// Deploy deploys the service with image instead of its configured one.
	Deploy(ctx context.Context, s Service, image, title string) (deploymentID string, err error)
	Deployment(ctx context.Context, id string) (*domain.Deployment, error)
	// Rollback redeploys what ran before the failed deployment.
	Rollback(ctx context.Context, s Service, failedID string) (deploymentID string, err error)
	// Notify records an update event in the project's activity feed.
	Notify(ctx context.Context, s Service, kind, text string)
}

// Engine runs the checks. Safe for concurrent use.
type Engine struct {
	host Host
	cfg  *config.Resolver
	log  *slog.Logger
	path string

	mu    sync.Mutex
	state map[string]*UpdateState
	work  sync.Mutex // one check or follow pass at a time
}

// New loads the state file at path ("" keeps state in memory only).
func New(host Host, cfg *config.Resolver, path string, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	e := &Engine{host: host, cfg: cfg, log: log.With("component", "autoupdate"), path: path, state: map[string]*UpdateState{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &e.state); err != nil {
				e.log.Warn("image auto-update state is unreadable; following starts over", "file", path, "err", err)
				e.state = map[string]*UpdateState{}
			}
		}
	}
	return e
}

// Run ticks until ctx ends.
func (e *Engine) Run(ctx context.Context) {
	for {
		t := time.NewTimer(setTick.Get(e.cfg, config.Instance))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if setEnabled.Get(e.cfg, config.Instance) {
			e.Tick(ctx, time.Now())
		}
	}
}

// Tick checks every due service and follows update deployments in progress.
func (e *Engine) Tick(ctx context.Context, now time.Time) {
	defer func() {
		if p := recover(); p != nil {
			e.log.Error("image auto-update tick panicked; it retries next tick", "panic", p)
		}
	}()
	svcs, err := e.host.Services(ctx)
	if err != nil {
		e.log.Warn("image auto-update cannot list services; retrying next tick", "err", err)
		return
	}
	e.work.Lock()
	defer e.work.Unlock()
	seen := map[string]bool{}
	for _, s := range svcs {
		seen[s.Key()] = true
		st := e.get(s)
		switch {
		case st.Status == StatusDeploying || st.Status == StatusSoaking:
			e.follow(ctx, s, st, now)
		case !now.Before(st.NextCheck):
			e.check(ctx, s, st, now)
		}
	}
	e.mu.Lock()
	for k, st := range e.state {
		if !seen[k] && st.Status != StatusDeploying && st.Status != StatusSoaking {
			delete(e.state, k) // policy turned off, service gone or no longer from an image
		}
	}
	e.mu.Unlock()
	e.save()
}

// get returns s's state, reset when the followed image changed.
func (e *Engine) get(s Service) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.state[s.Key()]
	if st == nil || st.Image != followed(s.Image) {
		st = &UpdateState{EnvironmentID: s.EnvironmentID, ResourceID: s.ResourceID, Skipped: []string{}, History: []UpdateEvent{}}
		e.state[s.Key()] = st
	}
	st.ProjectID, st.Name, st.Image, st.Mode = s.ProjectID, s.Name, followed(s.Image), s.Policy.Mode
	return st
}

// followed drops a digest from a reference: the tag is what is followed.
func followed(ref string) string { r, _, _ := strings.Cut(ref, "@"); return r }

func (e *Engine) next(s Service, now time.Time) time.Time {
	if s.Policy.Schedule != "" {
		if sch, err := cron.ParseStandard(s.Policy.Schedule); err == nil {
			return sch.Next(now.UTC())
		}
	}
	return now.Add(setInterval.Get(e.cfg, config.Instance))
}

func (e *Engine) record(st *UpdateState, ev UpdateEvent) {
	st.History = append([]UpdateEvent{ev}, st.History...)
	if n := setHistory.Get(e.cfg, config.Instance); len(st.History) > n {
		st.History = st.History[:n]
	}
}

func short(dg string) string {
	if _, h, ok := strings.Cut(dg, ":"); ok && len(h) >= 12 {
		return h[:12]
	}
	return dg
}

func (e *Engine) check(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	cctx, cancel := context.WithTimeout(ctx, setCheckTimeout.Get(e.cfg, config.Instance))
	defer cancel()
	dg, err := e.host.Digest(cctx, st.Image)
	st.CheckedAt = now
	if err != nil {
		st.Error, st.NextCheck = err.Error(), now.Add(setRetry.Get(e.cfg, config.Instance))
		if st.Status == "" || st.Status == StatusUpToDate {
			st.Status = StatusError
		}
		e.log.Info("image auto-update check failed", "service", s.Name, "image", st.Image, "err", err)
		return
	}
	st.Error, st.NextCheck = "", e.next(s, now)
	if st.Status == StatusError {
		st.Status = ""
	}
	if st.Current == "" {
		st.Current, st.Latest, st.Status = dg, dg, StatusUpToDate
		e.record(st, UpdateEvent{At: now, Action: "following", To: dg, Message: "Following " + st.Image + " at " + short(dg)})
		return
	}
	isNew := dg != st.Latest
	st.Latest = dg
	switch {
	case dg == st.Current:
		st.Status = StatusUpToDate
		return
	case slices.Contains(st.Skipped, dg):
		st.Status = StatusSkipped
		return
	}
	if isNew || st.FoundAt.IsZero() {
		st.FoundAt = now
		e.record(st, UpdateEvent{At: now, Action: "found", From: st.Current, To: dg, Message: fmt.Sprintf("%s now points to %s (was %s)", st.Image, short(dg), short(st.Current))})
	}
	switch s.Policy.Mode {
	case ModeAuto:
		e.deploy(ctx, s, st, now, "Auto-update")
	case ModeStage:
		if st.Status != StatusStaged || isNew {
			if err := e.host.Prefetch(ctx, pin(st.Image, dg)); err != nil {
				e.log.Info("could not pre-pull a staged update; it is pulled on deploy", "image", st.Image, "err", err)
			}
			st.Status = StatusStaged
			e.record(st, UpdateEvent{At: now, Action: "staged", To: dg, Message: "Update to " + short(dg) + " is downloaded and waits for approval"})
			e.host.Notify(ctx, s, "image.update.staged", fmt.Sprintf("Update for %s is ready to deploy (%s)", s.Name, short(dg)))
		}
	default:
		if st.Status != StatusAvailable || isNew {
			e.host.Notify(ctx, s, "image.update.available", fmt.Sprintf("Update available for %s: %s now points to %s", s.Name, st.Image, short(dg)))
		}
		st.Status = StatusAvailable
	}
}

// pin returns ref pinned to digest (tag kept for readability).
func pin(ref, dg string) string { return followed(ref) + "@" + dg }

func (e *Engine) deploy(ctx context.Context, s Service, st *UpdateState, now time.Time, why string) {
	dg := st.Latest
	id, err := e.host.Deploy(ctx, s, pin(st.Image, dg), fmt.Sprintf("%s: %s to %s", why, st.Image, short(dg)))
	if err != nil {
		st.Status, st.Error = StatusFailed, "deploying the update failed: "+err.Error()
		e.record(st, UpdateEvent{At: now, Action: "failed", To: dg, Message: st.Error})
		return
	}
	st.Status, st.Target, st.DeploymentID, st.LiveAt, st.Error = StatusDeploying, dg, id, time.Time{}, ""
	e.record(st, UpdateEvent{At: now, Action: "deploying", From: st.Current, To: dg, DeploymentID: id, Message: why + ": deploying " + short(dg)})
}

func (e *Engine) soak(s Service) time.Duration {
	if s.Policy.Soak > 0 {
		return s.Policy.Soak
	}
	return setSoak.Get(e.cfg, config.Instance)
}

func (e *Engine) follow(ctx context.Context, s Service, st *UpdateState, now time.Time) {
	d, err := e.host.Deployment(ctx, st.DeploymentID)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		e.log.Info("image auto-update cannot read its deployment; retrying", "deployment", st.DeploymentID, "err", err)
		return
	}
	giveUp := func(status, action, msg string) {
		st.Skipped = append(st.Skipped, st.Target)
		st.Status, st.Error = status, msg
		e.record(st, UpdateEvent{At: now, Action: action, From: st.Current, To: st.Target, DeploymentID: st.DeploymentID, Message: msg})
		e.host.Notify(ctx, s, "image.update."+action, s.Name+": "+msg)
		st.Target, st.DeploymentID = "", ""
	}
	switch d.State {
	case domain.DeployActive, domain.DeploySleeping:
		if st.Status == StatusDeploying {
			st.Status, st.LiveAt = StatusSoaking, now
		}
		if now.Sub(st.LiveAt) >= e.soak(s) {
			msg := fmt.Sprintf("Updated %s to %s", st.Image, short(st.Target))
			e.record(st, UpdateEvent{At: now, Action: "updated", From: st.Current, To: st.Target, DeploymentID: st.DeploymentID, Message: msg})
			e.host.Notify(ctx, s, "image.update.applied", s.Name+": "+msg)
			st.Current, st.Status, st.Target, st.DeploymentID = st.Target, StatusUpToDate, "", ""
			if st.Latest != st.Current {
				st.Status = StatusAvailable
			}
		}
	case domain.DeployCrashed:
		if st.Status == StatusSoaking && s.Policy.Rollback {
			id, err := e.host.Rollback(ctx, s, st.DeploymentID)
			msg := fmt.Sprintf("%s crashed within the soak period; rolled back (%s). The version is skipped from now on", short(st.Target), id)
			if err != nil {
				msg = fmt.Sprintf("%s crashed within the soak period and the rollback failed: %v. Roll back by hand from the Deployments tab", short(st.Target), err)
			}
			giveUp(StatusRolledBack, "rolled-back", msg)
			return
		}
		giveUp(StatusFailed, "failed", short(st.Target)+" crashed after going live. The version is skipped from now on; turn on imageUpdateRollback to roll back automatically")
	case domain.DeployFailed:
		giveUp(StatusFailed, "failed", short(st.Target)+" failed to deploy (see its deployment's logs); the previous deployment kept serving. The version is skipped from now on")
	case domain.DeploySkipped, domain.DeployCancelled, domain.DeployRemoved, domain.DeployDraining:
		// Superseded or aborted by someone: let the next check decide again.
		st.Status, st.Target, st.DeploymentID = StatusAvailable, "", ""
		e.record(st, UpdateEvent{At: now, Action: "skipped", DeploymentID: d.ID, Message: "The update deployment was " + string(d.State) + " (superseded or aborted)"})
	default:
		if now.Sub(d.CreatedAt) > setDeployTimeout.Get(e.cfg, config.Instance) {
			giveUp(StatusFailed, "failed", fmt.Sprintf("%s did not go live within autoupdate.deploy_timeout", short(st.Target)))
		}
	}
}

// ErrUnknown means the service is not followed (no image, or its policy is off).
var ErrUnknown = errors.New("this service is not deployed from an image with image updates on: set its imageUpdates setting to notify, stage or auto")

func (e *Engine) find(ctx context.Context, envID, resID string) (Service, error) {
	svcs, err := e.host.Services(ctx)
	if err != nil {
		return Service{}, err
	}
	for _, s := range svcs {
		if s.EnvironmentID == envID && s.ResourceID == resID {
			return s, nil
		}
	}
	return Service{}, ErrUnknown
}

// Check checks one service now, whatever its schedule. In auto mode an
// update found is deployed.
func (e *Engine) Check(ctx context.Context, envID, resID string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	if st.Status != StatusDeploying && st.Status != StatusSoaking {
		e.check(ctx, s, st, time.Now())
	}
	e.save()
	return e.snapshot(st), nil
}

// ErrNothing means there is no update to apply.
var ErrNothing = errors.New("there is no update to apply: the tag still points to the deployed digest. Check again later, or redeploy to pull it anyway")

// Apply deploys the newest digest now (any mode; skipped digests too, since a person asked).
func (e *Engine) Apply(ctx context.Context, envID, resID string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	switch {
	case st.Status == StatusDeploying || st.Status == StatusSoaking:
		return e.snapshot(st), fmt.Errorf("an update deployment (%s) is already in progress: wait for it or abort it in the Deployments tab", st.DeploymentID)
	case st.Latest == "" || st.Latest == st.Current:
		return e.snapshot(st), ErrNothing
	}
	st.Skipped = slices.DeleteFunc(st.Skipped, func(d string) bool { return d == st.Latest })
	e.deploy(ctx, s, st, time.Now(), "Update")
	e.save()
	return e.snapshot(st), nil
}

// Skip puts digest (default: the newest) on the service's skip list.
func (e *Engine) Skip(ctx context.Context, envID, resID, digest string) (*UpdateState, error) {
	s, err := e.find(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	e.work.Lock()
	defer e.work.Unlock()
	st := e.get(s)
	if digest == "" {
		digest = st.Latest
	}
	if digest == "" || digest == st.Current {
		return e.snapshot(st), ErrNothing
	}
	if !slices.Contains(st.Skipped, digest) {
		st.Skipped = append(st.Skipped, digest)
	}
	if digest == st.Latest && st.Status != StatusDeploying && st.Status != StatusSoaking {
		st.Status = StatusSkipped
	}
	e.record(st, UpdateEvent{At: time.Now(), Action: "skipped", To: digest, Message: "Skipped " + short(digest) + " by hand"})
	e.save()
	return e.snapshot(st), nil
}

// Status returns one service's state (nil when it was never checked).
func (e *Engine) Status(envID, resID string) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(e.state[envID+"/"+resID])
}

// List returns every followed service of a project ("" = all), by name.
func (e *Engine) List(projectID string) []*UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []*UpdateState{}
	for _, st := range e.state {
		if projectID == "" || st.ProjectID == projectID {
			out = append(out, e.snapshotLocked(st))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name || out[i].Name == out[j].Name && out[i].EnvironmentID < out[j].EnvironmentID
	})
	return out
}

func (e *Engine) snapshot(st *UpdateState) *UpdateState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(st)
}

func (e *Engine) snapshotLocked(st *UpdateState) *UpdateState {
	if st == nil {
		return nil
	}
	c := *st
	c.Skipped = slices.Clone(st.Skipped)
	c.History = slices.Clone(st.History)
	return &c
}

func (e *Engine) save() {
	if e.path == "" {
		return
	}
	e.mu.Lock()
	b, err := json.Marshal(e.state)
	e.mu.Unlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(e.path), 0o750); err == nil {
		tmp := e.path + ".tmp"
		if err = os.WriteFile(tmp, b, 0o640); err == nil {
			err = os.Rename(tmp, e.path)
		}
		if err != nil {
			e.log.Warn("could not save image auto-update state; it is rebuilt from the next checks", "file", e.path, "err", err)
		}
	}
}
