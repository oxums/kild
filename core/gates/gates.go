// Package gates answers "may this deployment start now?" for every deploy
// path (core/deploy's GateFunc seam, docs/26-p2b-build.md): approvals,
// freeze and deploy windows, break glass, service dependencies; and runs
// scheduled changesets (docs/17-adopted-features.md "Deploying").
//
// Designs followed:
//   - GitHub environment protection rules: required reviewers (named users
//     or teams), "prevent self-review", a job waits until approved, and admins
//     bypass only when allowed (https://docs.github.com/actions/reference/deployments-and-environments).
//     Kild adds a count of approvals (as GitLab's multiple approvals for
//     protected environments do) and an expiry.
//   - Argo CD sync windows: allow and deny windows as a cron schedule plus a
//     duration in a time zone; a deny window wins over an allow window; with
//     allow windows, nothing syncs outside them; manualSync lets chosen kinds
//     through (https://argo-cd.readthedocs.io/en/stable/user-guide/sync_windows/).
//     Kild's per-window trigger list generalises manualSync.
//   - GitLab deploy freezes: a freeze is a start and end in cron form with a
//     cron_timezone, set per project and grouped per group
//     (https://docs.gitlab.com/api/freeze_periods); Kild's workspace windows
//     are the group freezes. Railway and Vercel have no freeze: deploys queue.
//   - Kubernetes/Compose start order: depends_on with service_started,
//     service_healthy and service_completed_successfully.
//   - GitHub check runs with requested actions for Approve/Reject buttons
//     (identifier ≤ 20 characters, external_id carries Kild's request id;
//     https://docs.github.com/rest/checks/runs).
//
// Policy lives in records next to the environment's protection, not in the
// environment document: the rules that decide who may change the document
// cannot be changed by the changes they judge (D64).
package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

var scoped = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

var (
	SetRecheck = config.NewDuration("gates.recheck.interval", 10*time.Second, config.GroupOf("Deploy gates"), config.UnitOf("ms"), config.Range(1000, 3_600_000),
		config.Desc("Waiting deployments: re-check interval", "How often deployments in Waiting are checked again, so one waiting for another service starts soon after that service is healthy. Approvals and windows that open resume them at once."))
	SetRecheckBatch = config.NewInt("gates.recheck.batch", 500, config.GroupOf("Deploy gates"), config.Range(1, 100_000), config.IsAdvanced(),
		config.Desc("Waiting deployments: per check", "At most this many waiting deployments are re-checked per interval."))
	SetExpiry = config.NewDuration("gates.approval.expiry", 72*time.Hour, scoped, config.GroupOf("Deploy gates"), config.UnitOf("ms"), config.Range(60_000, 90*24*3_600_000),
		config.Desc("Approval expiry", "A pending approval lapses after this long when its policy sets none; its deployments are cancelled and its author is told."))
	SetDepsOnFailure = config.NewEnum("gates.dependencies.on_failure", "fail", []string{"fail", "wait"}, scoped, config.GroupOf("Deploy gates"),
		config.Desc("When a dependency fails", "fail: a deployment waiting for a service whose deploy failed (and nothing of it runs) fails at once, naming it, and so do the ones waiting for it in turn. "+
			"wait: it keeps waiting until gates.dependencies.timeout, in case someone redeploys the dependency meanwhile."))
	SetDepsTimeout = config.NewDuration("gates.dependencies.timeout", 30*time.Minute, scoped, config.GroupOf("Deploy gates"), config.UnitOf("ms"), config.Range(10_000, 7*24*3_600_000),
		config.Desc("Dependency wait limit", "How long a deployment waits for the services it depends on before it fails, naming the one it waited for."))
	SetBreakGlassMin = config.NewInt("gates.break_glass.reason_min", 10, config.GroupOf("Deploy gates"), config.Range(1, 2000),
		config.Desc("Break glass: shortest reason", "A break-glass override needs a written reason at least this long; it is audited and sent to everyone watching the project."))
	SetGitHubApprovals = config.NewBool("gates.github.approvals", false, config.In(config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Deploy gates"),
		config.Desc("Approve from GitHub", "Pending deploy approvals and fork previews appear as a GitHub check run with Approve and Reject buttons on the commit (and its pull request)."))
	SetGitHubWriteEnough = config.NewBool("gates.github.write_access_enough", false, config.In(config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Deploy gates"),
		config.IsDangerous(),
		config.Desc("GitHub: repository write access is enough", "Count an approval given on GitHub by anyone with write access to the repository, even when their GitHub account is not linked to a Kild user who may approve."))
	SetCheckName = config.NewString("gates.github.check_name", "Kild approval", config.In(config.ScopeWorkspace, config.ScopeProject), config.GroupOf("Deploy gates"), config.IsAdvanced(),
		config.Desc("GitHub check name", "The name of the check run that carries Approve and Reject."))
	SetScheduleConflict = config.NewEnum("gates.schedule.on_conflict", ConflictRebase, []string{ConflictRebase, ConflictFail}, scoped, config.GroupOf("Deploy gates"),
		config.Desc("Scheduled changes: environment changed meanwhile", "rebase: apply the scheduled changes on top of what changed (refused when they touch the same setting). fail: do not apply; tell the author. A schedule can override it."))
	SetScheduleMaxAhead = config.NewDuration("gates.schedule.max_ahead", 90*24*time.Hour, config.GroupOf("Deploy gates"), config.UnitOf("ms"), config.Range(60_000, 3650*24*3_600_000),
		config.Desc("Scheduled changes: furthest ahead", "How far in the future changes can be scheduled."))
	SetScheduleLate = config.NewDuration("gates.schedule.late_grace", time.Hour, scoped, config.GroupOf("Deploy gates"), config.UnitOf("ms"), config.Range(0, 7*24*3_600_000),
		config.Desc("Scheduled changes: late start", "When the server was down at the scheduled time, apply anyway if it is back within this long; later, fail and tell the author."))
)

// Record kinds (store.Record).
const (
	KindPolicy   = "gates.policy"   // id = environment or workspace id
	KindOverride = "gates.override" // id = deployment id: a break-glass override
	KindSchedule = "gates.schedule" // scheduled changesets, scope environment
)

// Job kinds.
const (
	JobApply  = "gates.apply"  // apply a scheduled changeset
	JobExpire = "gates.expire" // lapse an open approval
	JobReport = "gates.report" // update the GitHub check run of an approval
)

// Options wire Gates.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Jobs   *jobs.Runner
	Deploy *deploy.Engine
	Authz  *authz.Authorizer
	Notify notify.Sender // nil: none sent
	Log    *slog.Logger
	// Source returns a source provider instance's client (GitHub check runs). nil: none.
	Source func(instance string) (sourcev1connect.SourceServiceClient, error)
	// Sources lists the source provider instances (approval-check access). nil: none.
	Sources func(ctx context.Context) ([]string, error)
	// Dashboard is the public dashboard address for links ("" when unknown).
	Dashboard func() string
	// Apply applies a scheduled changeset as its author (core/api). It returns
	// the new revision; a *Problem explains a refusal.
	Apply func(ctx context.Context, s *Schedule) (int64, error)
	// PreviewApprove approves a fork preview's head commit (core/previews), for approvals given on GitHub.
	PreviewApprove func(ctx context.Context, envID, userID, sha string) error
}

// Gates is the gate service. Build with New, then Start.
type Gates struct {
	o    Options
	log  *slog.Logger
	mu   sync.Mutex      // one approval request per deployment batch: creation is serialised (single node)
	acc  accessCache     // approval-check access per source instance (access.go)
	scan deploy.GateFunc // the image scan's verdict (scan.go); nil: none
}

// New builds the service, installs the deploy gate and registers its jobs.
func New(o Options) *Gates {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	g := &Gates{o: o, log: o.Log.With("area", "gates")}
	if o.Deploy != nil {
		o.Deploy.SetGate(g.Check)
	}
	if o.Jobs != nil {
		o.Jobs.Handle(JobApply, g.applyJob)
		o.Jobs.Handle(JobExpire, g.expireJob)
		o.Jobs.Handle(JobReport, g.reportJob)
	}
	return g
}

// Start re-checks waiting deployments until ctx ends.
func (g *Gates) Start(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(SetRecheck.Get(g.o.Config, config.Instance)):
			}
			if err := g.Recheck(ctx); err != nil && ctx.Err() == nil {
				g.log.Warn("re-checking waiting deployments", "err", err)
			}
		}
	}()
}

// Recheck asks the gate again for every waiting deployment (one query, then
// one coalescing job per deployment).
func (g *Gates) Recheck(ctx context.Context) error {
	l, err := g.o.Store.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployWaiting}},
		store.Page{Limit: SetRecheckBatch.Get(g.o.Config, config.Instance)})
	if err != nil {
		return err
	}
	for _, d := range l.Items {
		if err := g.o.Deploy.Resume(ctx, g.o.Store, d.ID); err != nil {
			return err
		}
	}
	return nil
}

// Problem is an error people can act on: what happened, why, how to fix it.
// core/api answers it as is.
type Problem struct {
	Status              int
	Code, Title, Detail string
}

func (p *Problem) Error() string                          { return p.Title + ": " + p.Detail }
func (p *Problem) Problem() (int, string, string, string) { return p.Status, p.Code, p.Title, p.Detail }
func problem(status int, code, title, detail string) *Problem {
	return &Problem{status, code, title, detail}
}

// ---- policy ----

// Policy is an environment's (or a workspace's) gate settings. A
// workspace's policy contributes only its windows, to every environment in it.
type Policy struct {
	Approval   *ApprovalRule `json:"approval,omitempty" doc:"Deploys that need approval. Off when absent or disabled."`
	Windows    []Window      `json:"windows,omitempty" doc:"Freeze (deny) and deploy (allow) windows."`
	BreakGlass *BreakGlass   `json:"breakGlass,omitempty" doc:"Who may override approvals and windows with a written reason."`
	OnConflict string        `json:"onConflict,omitempty" enum:"rebase,fail," doc:"Scheduled changes when the environment changed meanwhile; empty: the gates.schedule.on_conflict setting."`
	UpdatedAt  time.Time     `json:"updatedAt,omitzero"`
	UpdatedBy  string        `json:"updatedBy,omitempty"`
}

// ApprovalRule says which deployments need approval and from whom.
type ApprovalRule struct {
	Enabled         bool     `json:"enabled"`
	Users           []string `json:"users,omitempty" doc:"User ids who may approve. With roles empty too: anyone who may manage the environment."`
	Roles           []string `json:"roles,omitempty" doc:"Project or workspace roles who may approve (owner, editor, deployer, admin, member)."`
	Required        int      `json:"required,omitempty" minimum:"0" maximum:"10" doc:"Approvals needed; 0 or 1: one."`
	AllowSelf       bool     `json:"allowSelf,omitempty" doc:"The person who started a deploy (or asked for a change) may approve it."`
	Triggers        []string `json:"triggers,omitempty" doc:"What needs approval: manual, push, update, iac, assistant, schedule, rollback. Empty: everything but rollback."`
	DestructiveOnly bool     `json:"destructiveOnly,omitempty" doc:"Only deploys of a revision that deleted resources."`
	ExpiryMinutes   int      `json:"expiryMinutes,omitempty" minimum:"0" maximum:"129600" doc:"A pending approval lapses after this long; 0: the gates.approval.expiry setting."`
}

// BreakGlass lists who may override.
type BreakGlass struct {
	Users []string `json:"users,omitempty"`
	Roles []string `json:"roles,omitempty" doc:"Project, workspace or instance roles (owner, admin…)."`
}

var defaultTriggers = []string{deploy.TriggerManual, deploy.TriggerPush, deploy.TriggerUpdate, deploy.TriggerIaC, deploy.TriggerAssistant, deploy.TriggerSchedule}

// Needs reports whether a deployment started by trigger needs approval.
func (a *ApprovalRule) Needs(trigger string) bool {
	if a == nil || !a.Enabled {
		return false
	}
	if len(a.Triggers) == 0 {
		return slices.Contains(defaultTriggers, trigger)
	}
	return slices.Contains(a.Triggers, trigger)
}

func (a *ApprovalRule) required() int { return max(a.Required, 1) }

// Validate checks a policy and normalises it; the error says what to fix.
func (p *Policy) Validate() error {
	var errs []string
	if a := p.Approval; a != nil {
		for _, t := range a.Triggers {
			if !slices.Contains(deploy.Triggers, t) {
				errs = append(errs, fmt.Sprintf("approval trigger %q is not one of %s", t, strings.Join(deploy.Triggers, ", ")))
			}
		}
		if a.Required < 0 || a.Required > 10 {
			errs = append(errs, "approvals needed must be 1 to 10")
		}
	}
	ids := map[string]bool{}
	for i := range p.Windows {
		w := &p.Windows[i]
		if w.ID == "" {
			w.ID = domain.NewID("win")
		}
		if ids[w.ID] {
			errs = append(errs, fmt.Sprintf("window id %s is used twice", w.ID))
		}
		ids[w.ID] = true
		if err := w.Validate(); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if p.OnConflict != "" && p.OnConflict != ConflictRebase && p.OnConflict != ConflictFail {
		errs = append(errs, "onConflict must be rebase or fail")
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(errs, "; "))
	}
	return nil
}

// GetPolicy reads a policy; a missing one is empty.
func GetPolicy(ctx context.Context, ops store.Ops, id string) (*Policy, error) {
	rec, err := ops.GetRecord(ctx, KindPolicy, id)
	if errors.Is(err, store.ErrNotFound) {
		return &Policy{}, nil
	}
	if err != nil {
		return nil, err
	}
	var p Policy
	if err := json.Unmarshal(rec.Data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// PutPolicy stores a policy for an environment (scope "environment") or a
// workspace (scope "workspace"), audited, and announces it on topic.
func PutPolicy(ctx context.Context, tx store.Tx, scope, id, projectID, workspaceID, name string, p *Policy) error {
	before, err := GetPolicy(ctx, tx, id)
	if err != nil {
		return err
	}
	p.UpdatedAt, p.UpdatedBy = time.Now().UTC().Truncate(time.Millisecond), store.Actor(ctx)
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: KindPolicy, ID: id, Scope: scope, ScopeID: id, Data: raw}); err != nil {
		return err
	}
	if err := audit.Record(ctx, tx, audit.Entry{Action: "gates.policy.update", TargetKind: scope, TargetID: id, TargetName: name,
		ProjectID: projectID, WorkspaceID: workspaceID, Before: before, After: p}); err != nil {
		return err
	}
	if scope == "environment" {
		return tx.Emit(store.NewEvent(ctx, domain.TopicEnv(id), "gates.policy.updated", id, p))
	}
	return nil
}

// policies loads an environment's policy and its workspace's windows (two reads).
func (g *Gates) policies(ctx context.Context, ops store.Ops, e *domain.Environment, workspaceID string) (*Policy, error) {
	p, err := GetPolicy(ctx, ops, e.ID)
	if err != nil {
		return nil, err
	}
	if workspaceID != "" {
		wp, err := GetPolicy(ctx, ops, workspaceID)
		if err != nil {
			return nil, err
		}
		for _, w := range wp.Windows {
			w.Workspace = true
			p.Windows = append(p.Windows, w)
		}
	}
	return p, nil
}

// ---- who may ----

// hasAny reports whether p is one of users or holds one of roles in the project.
func (g *Gates) hasAny(ctx context.Context, p *auth.Principal, users, roles []string, wsID, projectID string) (bool, error) {
	if p == nil || p.User == nil {
		return false, nil
	}
	if slices.Contains(users, p.User.ID) {
		return true, nil
	}
	if len(roles) == 0 {
		return false, nil
	}
	if slices.Contains(roles, string(p.User.Role)) {
		return true, nil
	}
	r, err := g.o.Store.Roles(ctx, p.User.ID, wsID, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return r.Project != "" && slices.Contains(roles, string(r.Project)) || r.Workspace != "" && slices.Contains(roles, string(r.Workspace)), nil
}

// MayBreakGlass reports whether p may override the gates of an environment.
func (g *Gates) MayBreakGlass(ctx context.Context, p *auth.Principal, e *domain.Environment, proj *domain.Project) (bool, error) {
	pol, err := g.policies(ctx, g.o.Store, e, proj.WorkspaceID)
	if err != nil || pol.BreakGlass == nil {
		return false, err
	}
	return g.hasAny(ctx, p, pol.BreakGlass.Users, pol.BreakGlass.Roles, proj.WorkspaceID, proj.ID)
}

func (g *Gates) send(ctx context.Context, n notify.Notification) {
	if g.o.Notify == nil {
		return
	}
	if err := g.o.Notify.Send(ctx, n); err != nil {
		g.log.Warn("notification not sent", "event", n.Event, "err", err)
	}
}

func init() {
	for _, e := range []notify.EventType{
		{Name: "deploy.approval_needed", Group: "Deployments", Title: "A deploy waits for approval", Description: "A deployment to an environment with deploy approvals waits for someone to approve it.", Severity: notify.Warning},
		{Name: "deploy.approval_decided", Group: "Deployments", Title: "Deploy approval decided", Description: "A deploy you started was approved, rejected or lapsed.", Severity: notify.Info},
		{Name: "deploy.break_glass", Group: "Deployments", Title: "Break glass used", Description: "Someone overrode an environment's approvals or freeze window.", Severity: notify.Critical},
		{Name: "schedule.applied", Group: "Environments", Title: "Scheduled changes applied", Description: "Changes scheduled for later were applied.", Severity: notify.Info},
		{Name: "schedule.failed", Group: "Environments", Title: "Scheduled changes not applied", Description: "Changes scheduled for later could not be applied; the reason says how to fix it.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(e)
	}
}
