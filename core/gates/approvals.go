package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// Deploy approvals are change requests of kind "deploy" (core/envs): one
// system for "apply my draft" and "let these deployments start", listed,
// approved and rejected through the same API, CLI and sheet. Deployments
// created together (one apply, one push) share one request.

// approvalFor finds or opens the deploy approval covering d. It returns the
// open request while approval is pending, nil once approved, or fail when
// the request was rejected, withdrawn or lapsed.
func (g *Gates) approvalFor(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, e *domain.Environment, proj *domain.Project, a *ApprovalRule) (*envs.ChangeRequest, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// shortcut: reads all of the environment's requests per check; index them by deployment when environments collect thousands.
	list, err := envs.ListRequests(ctx, g.o.Store, e.ID, "")
	if err != nil {
		return nil, "", err
	}
	trigger := triggerOf(snap)
	var join *envs.ChangeRequest
	for _, r := range list {
		if r.Kind != envs.KindDeploy {
			continue
		}
		if slices.Contains(r.DeploymentIDs, d.ID) {
			return g.settle(ctx, r, e)
		}
		if join == nil && r.State == envs.RequestOpen && r.Revision == d.Revision && r.Trigger == trigger && r.CommitSha == snap.CommitSha {
			join = r
		}
	}
	fresh := join == nil
	r := join
	if fresh {
		now := time.Now().UTC()
		exp := now.Add(g.expiry(e, proj, a))
		author := d.TriggeredBy
		if author == "system" {
			author = ""
		}
		r = &envs.ChangeRequest{Kind: envs.KindDeploy, EnvironmentID: e.ID, ProjectID: e.ProjectID, AuthorID: author, State: envs.RequestOpen,
			Message: snap.Title, Revision: d.Revision, Trigger: trigger, CommitSha: snap.CommitSha, Repository: repoName(snap),
			Source: snap.Bindings[deploy.KindSource], Required: a.required(), ExpiresAt: &exp, Deploy: true}
	}
	r.DeploymentIDs = append(r.DeploymentIDs, d.ID)
	r.ResourceIDs = append(r.ResourceIDs, d.ResourceID)
	r.Changes = len(r.DeploymentIDs)
	err = g.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := envs.SaveRequest(ctx, tx, r); err != nil {
			return err
		}
		if err := g.enqueueReport(ctx, tx, r, e, proj.WorkspaceID); err != nil {
			return err
		}
		if !fresh {
			return nil
		}
		if _, err := jobs.Enqueue(ctx, tx, g.o.Config, JobExpire, expireArgs{RequestID: r.ID}, jobs.UniqueKey("gates.expire:"+r.ID), jobs.At(*r.ExpiresAt)); err != nil {
			return err
		}
		return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "deploy.approval_requested", EnvironmentID: e.ID, DeploymentID: d.ID, ResourceID: d.ResourceID,
			Revision: d.Revision, Text: fmt.Sprintf("Deploy of %s to %s waits for approval", depName(d), e.Name), Message: snap.Title}))
	})
	if err != nil {
		return nil, "", err
	}
	if fresh {
		g.send(ctx, notify.Notification{Event: "deploy.approval_needed", Severity: notify.Warning, ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: d.ResourceID,
			UserIDs: a.Users, Link: "/p/" + e.ProjectID + "/e/" + e.ID, DedupKey: "deploy_approval:" + r.ID,
			Title: fmt.Sprintf("A deploy of %s to %s waits for approval", depName(d), e.Name), Body: snap.Title,
			Fields: map[string]string{"Trigger": trigger, "Needs": fmt.Sprintf("%d approval(s)", r.Required)}})
	}
	return r, "", nil
}

// settle turns a request's state into the gate's answer for its deployments.
func (g *Gates) settle(ctx context.Context, r *envs.ChangeRequest, e *domain.Environment) (*envs.ChangeRequest, string, error) {
	switch r.State {
	case envs.RequestApproved:
		return nil, "", nil
	case envs.RequestOpen:
		if r.ExpiresAt == nil || time.Now().Before(*r.ExpiresAt) {
			return r, "", nil
		}
		if err := g.expire(ctx, r, e); err != nil {
			return nil, "", err
		}
		fallthrough
	case envs.RequestExpired:
		return nil, "Nobody approved this deploy before its approval lapsed, so it did not start. Deploy again to ask again, or lengthen the expiry in the environment's Deploy gates.", nil
	case envs.RequestRejected:
		who := "an approver"
		if u, err := g.o.Store.GetUser(ctx, r.DecidedBy); err == nil {
			who = u.Name
		}
		msg := "Rejected by " + who
		if r.Reason != "" {
			msg += ": " + r.Reason
		}
		return nil, msg + ". Fix what they asked and deploy again.", nil
	}
	return nil, "The approval request was withdrawn, so this deploy did not start. Deploy again to ask again.", nil
}

func (g *Gates) expiry(e *domain.Environment, proj *domain.Project, a *ApprovalRule) time.Duration {
	if a != nil && a.ExpiryMinutes > 0 {
		return time.Duration(a.ExpiryMinutes) * time.Minute
	}
	return SetExpiry.Get(g.o.Config, chainOf(e, proj.WorkspaceID))
}

func repoName(snap *deploy.Snapshot) string {
	if snap.Git.RepoOwner != "" {
		return snap.Git.RepoOwner + "/" + snap.Git.RepoName
	}
	return ""
}

// Stamp fills a new change request (kind changes) from the environment's
// approval rule: approvals needed and expiry, and schedules its expiry.
// Call inside the transaction that saves it, before SaveRequest.
func (g *Gates) Stamp(ctx context.Context, tx store.Tx, r *envs.ChangeRequest, e *domain.Environment) error {
	if r.ExpiresAt != nil {
		return nil
	}
	proj, err := tx.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	pol, err := GetPolicy(ctx, tx, e.ID)
	if err != nil {
		return err
	}
	a := pol.Approval
	if a == nil || !a.Enabled {
		return nil
	}
	exp := time.Now().UTC().Add(g.expiry(e, proj, a))
	r.Required, r.ExpiresAt = a.required(), &exp
	if r.ID == "" {
		r.ID = domain.NewID("crq")
	}
	_, err = jobs.Enqueue(ctx, tx, g.o.Config, JobExpire, expireArgs{RequestID: r.ID}, jobs.UniqueKey("gates.expire:"+r.ID), jobs.At(exp))
	return err
}

// MayDecide checks that p may approve or reject r: an approver of the
// environment (its approval rule's users and roles, else anyone who may
// manage it), not its author unless the rule allows that, and not twice.
func (g *Gates) MayDecide(ctx context.Context, p *auth.Principal, r *envs.ChangeRequest, e *domain.Environment) error {
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	pol, err := GetPolicy(ctx, g.o.Store, e.ID)
	if err != nil {
		return err
	}
	a := pol.Approval
	if a != nil && a.Enabled && (len(a.Users) > 0 || len(a.Roles) > 0) {
		ok, err := g.hasAny(ctx, p, a.Users, a.Roles, proj.WorkspaceID, proj.ID)
		if err != nil {
			return err
		}
		if !ok {
			return problem(http.StatusForbidden, "not_an_approver", "You are not an approver here",
				fmt.Sprintf("Approvals for “%s” come from the people and roles in its Deploy gates settings (roles: %s). Ask one of them, or ask an owner to add you there.",
					e.Name, orNone(a.Roles)))
		}
	} else if err := g.o.Authz.Check(ctx, p, authz.Manage, authz.EnvResource(e, proj)); err != nil {
		return err
	}
	if r.AuthorID == p.User.ID && (a == nil || !a.Enabled || !a.AllowSelf) {
		return problem(http.StatusForbidden, "own_request", "You cannot approve your own change",
			"Changes and deploys that need approval need a second person (as GitHub's required reviewers with “prevent self-review” do). "+
				"Ask another approver, or allow self-approval in the environment's Deploy gates settings.")
	}
	if slices.ContainsFunc(r.Approvals, func(x envs.Approval) bool { return x.UserID == p.User.ID }) {
		return problem(http.StatusConflict, "already_approved", "You already approved this",
			fmt.Sprintf("It needs %d more approval(s) from other approvers.", max(r.Required, 1)-len(r.Approvals)))
	}
	return nil
}

func orNone(l []string) string {
	if len(l) == 0 {
		return "none"
	}
	return strings.Join(l, ", ")
}

// Outcome of an approval.
type Outcome int

const (
	OutcomeApply   Outcome = iota // the last approval of a draft: the caller applies it now
	OutcomePartial                // recorded; more approvals are needed
	OutcomeDone                   // fully approved and handled here (deployments resumed, or a schedule applies it later)
)

// Approve records p's approval of r (MayDecide first). A draft whose last
// approval this is comes back as OutcomeApply with r ready to be saved as
// approved by the caller's apply; everything else is saved here.
func (g *Gates) Approve(ctx context.Context, p *auth.Principal, r *envs.ChangeRequest, e *domain.Environment, via, login string) (Outcome, error) {
	now := time.Now().UTC()
	r.Approvals = append(r.Approvals, envs.Approval{UserID: p.User.ID, At: now, Via: via, Login: login})
	complete := len(r.Approvals) >= max(r.Required, 1)
	scheduled := false
	if r.Kind != envs.KindDeploy && complete {
		s, err := ScheduleFor(ctx, g.o.Store, e.ID, r.ChangesetID)
		if err != nil {
			return 0, err
		}
		if s == nil {
			return OutcomeApply, nil
		}
		scheduled = true
	}
	if complete {
		r.State, r.DecidedBy, r.DecidedAt = envs.RequestApproved, p.User.ID, &now
	}
	err := g.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := envs.SaveRequest(ctx, tx, r); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{Action: "gates.approve", TargetKind: "change_request", TargetID: r.ID, TargetName: e.Name, ProjectID: e.ProjectID,
			Meta: map[string]any{"via": via, "login": login, "complete": complete, "kind": r.Kind, "deployments": r.DeploymentIDs}}); err != nil {
			return err
		}
		if complete {
			for _, id := range r.DeploymentIDs {
				if err := g.o.Deploy.Resume(ctx, tx, id); err != nil {
					return err
				}
			}
		}
		proj, err := tx.GetProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		return g.enqueueReport(ctx, tx, r, e, proj.WorkspaceID)
	})
	if err != nil {
		return 0, err
	}
	switch {
	case !complete:
		return OutcomePartial, nil
	case scheduled || r.Kind == envs.KindDeploy:
		g.tellAuthor(ctx, r, e, fmt.Sprintf("%s approved", orSomeone(p.User.Name)))
	}
	return OutcomeDone, nil
}

// Settled is called after a request was rejected or withdrawn: its waiting
// deployments are re-checked at once (they end with the reason) and GitHub is updated.
func (g *Gates) Settled(ctx context.Context, r *envs.ChangeRequest, e *domain.Environment) {
	err := g.o.Store.Tx(ctx, func(tx store.Tx) error {
		for _, id := range r.DeploymentIDs {
			if err := g.o.Deploy.Resume(ctx, tx, id); err != nil {
				return err
			}
		}
		proj, err := tx.GetProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		return g.enqueueReport(ctx, tx, r, e, proj.WorkspaceID)
	})
	if err != nil {
		g.log.Warn("settling a change request", "request", r.ID, "err", err)
	}
}

func (g *Gates) tellAuthor(ctx context.Context, r *envs.ChangeRequest, e *domain.Environment, what string) {
	if r.AuthorID == "" {
		return
	}
	title := fmt.Sprintf("%s your deploy to %s", what, e.Name)
	if r.Kind != envs.KindDeploy {
		title = fmt.Sprintf("%s your %d change(s) to %s", what, r.Changes, e.Name)
	}
	g.send(ctx, notify.Notification{Event: "deploy.approval_decided", Severity: notify.Info, ProjectID: e.ProjectID, EnvironmentID: e.ID,
		UserIDs: []string{r.AuthorID}, Link: "/p/" + e.ProjectID + "/e/" + e.ID, Title: title, Body: r.Reason, DedupKey: "approval_decided:" + r.ID + ":" + r.State})
}

func orSomeone(name string) string {
	if strings.TrimSpace(name) == "" {
		return "Someone"
	}
	return name
}

// ---- expiry ----

type expireArgs struct {
	RequestID string `json:"requestId"`
}

func (g *Gates) expireJob(ctx context.Context, job *domain.Job) error {
	var a expireArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	r, err := envs.GetRequest(ctx, g.o.Store, a.RequestID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.State != envs.RequestOpen || r.ExpiresAt == nil || time.Now().Before(*r.ExpiresAt) {
		return nil
	}
	e, err := g.o.Store.GetEnvironment(ctx, r.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return g.expire(ctx, r, e)
}

// expire lapses an open request: saved, its deployments re-checked (they fail), its author told.
func (g *Gates) expire(ctx context.Context, r *envs.ChangeRequest, e *domain.Environment) error {
	now := time.Now().UTC()
	r.State, r.DecidedAt = envs.RequestExpired, &now
	err := g.o.Store.Tx(ctx, func(tx store.Tx) error {
		return envs.SaveRequest(ctx, tx, r)
	})
	if err != nil {
		return err
	}
	g.Settled(ctx, r, e)
	g.tellAuthor(ctx, r, e, "Nobody approved")
	return nil
}

// ---- break glass ----

// Override is a break-glass record: who let a deployment past approvals and windows, and why.
type Override struct {
	DeploymentID string    `json:"deploymentId"`
	UserID       string    `json:"userId"`
	Reason       string    `json:"reason"`
	At           time.Time `json:"at"`
	// Dependencies: it does not wait for them either (Let).
	Dependencies bool `json:"dependencies,omitempty"`
}

// BreakGlass lets a waiting deployment past approvals and windows: p must
// be listed in the policy's break glass, the reason is required; it is
// audited and sent to everyone watching the project as critical.
func (g *Gates) BreakGlass(ctx context.Context, p *auth.Principal, d *domain.Deployment, reason string) error {
	e, err := g.o.Store.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return err
	}
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	ok, err := g.MayBreakGlass(ctx, p, e, proj)
	if err != nil {
		return err
	}
	if !ok {
		return problem(http.StatusForbidden, "not_break_glass", "You may not break glass here",
			fmt.Sprintf("Only the people and roles listed under Break glass in “%s”'s Deploy gates may override its approvals and freeze windows. Ask one of them, or ask an owner to add you.", e.Name))
	}
	reason = strings.TrimSpace(reason)
	if n := SetBreakGlassMin.Get(g.o.Config, chainOf(e, proj.WorkspaceID)); len([]rune(reason)) < n {
		return problem(http.StatusUnprocessableEntity, "reason_required", "Say why",
			fmt.Sprintf("Breaking glass needs a written reason of at least %d characters; it is kept in the audit log and sent to the project.", n))
	}
	if d.State != domain.DeployWaiting && d.State != domain.DeployQueued {
		return problem(http.StatusConflict, "not_waiting", "Nothing to override", fmt.Sprintf("This deployment is %s, not waiting.", d.State))
	}
	o := Override{DeploymentID: d.ID, UserID: p.User.ID, Reason: reason, At: time.Now().UTC()}
	raw, _ := json.Marshal(o)
	err = g.o.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: KindOverride, ID: d.ID, Scope: "environment", ScopeID: e.ID, Data: raw}); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{Action: "gates.break_glass", TargetKind: "deployment", TargetID: d.ID, TargetName: depName(d),
			ProjectID: e.ProjectID, WorkspaceID: proj.WorkspaceID, Meta: map[string]any{"reason": reason, "environment": e.Name, "waited": d.Message}}); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "deploy.break_glass", EnvironmentID: e.ID, DeploymentID: d.ID, ResourceID: d.ResourceID,
			Text: fmt.Sprintf("%s broke glass to deploy %s to %s", p.User.Name, depName(d), e.Name), Message: reason})); err != nil {
			return err
		}
		return g.o.Deploy.Resume(ctx, tx, d.ID)
	})
	if err != nil {
		return err
	}
	g.send(ctx, notify.Notification{Event: "deploy.break_glass", Severity: notify.Critical, ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: d.ResourceID,
		Link: "/p/" + e.ProjectID + "/e/" + e.ID, DedupKey: "break_glass:" + d.ID,
		Title: fmt.Sprintf("%s broke glass to deploy %s to %s", p.User.Name, depName(d), e.Name), Body: reason,
		Fields: map[string]string{"Was waiting for": d.Message}})
	return nil
}

// Pending lists an environment's open deploy approvals, one line each (for
// the PR comment).
func (g *Gates) Pending(ctx context.Context, envID string) []string {
	list, err := envs.ListRequests(ctx, g.o.Store, envID, envs.RequestOpen)
	if err != nil {
		g.log.Warn("listing pending approvals", "environment", envID, "err", err)
		return nil
	}
	out := []string{}
	for _, r := range list {
		if r.Kind == envs.KindDeploy {
			out = append(out, fmt.Sprintf("%s: %d service(s), %d of %d approval(s); approve on the “Kild approval” check or in Kild",
				firstNonEmpty(r.Message, "A deploy"), len(r.DeploymentIDs), len(r.Approvals), max(r.Required, 1)))
		}
	}
	return out
}

// CanDecide is MayDecide for list views, computed once per environment:
// ok when p is an approver; allowSelf when authors may approve their own.
func (g *Gates) CanDecide(ctx context.Context, p *auth.Principal, e *domain.Environment, proj *domain.Project) (ok, allowSelf bool, err error) {
	pol, err := GetPolicy(ctx, g.o.Store, e.ID)
	if err != nil {
		return false, false, err
	}
	a := pol.Approval
	allowSelf = a != nil && a.Enabled && a.AllowSelf
	if a != nil && a.Enabled && (len(a.Users) > 0 || len(a.Roles) > 0) {
		ok, err = g.hasAny(ctx, p, a.Users, a.Roles, proj.WorkspaceID, proj.ID)
		return ok, allowSelf, err
	}
	ok, err = g.o.Authz.Can(ctx, p, authz.Manage, authz.EnvResource(e, proj))
	return ok, allowSelf, err
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}
