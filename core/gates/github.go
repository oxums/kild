package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

// Approve from GitHub (docs/17): a pending deploy approval, or a fork
// preview waiting for a maintainer, is a check run with Approve and Reject
// buttons on its commit. A click counts only when the GitHub user has write
// access to the repository and is linked to a Kild user who may approve
// (gates.github.write_access_enough relaxes the second half).

const previewPrefix = "pv:" // external ids of fork preview approvals: pv:<environment id>

type reportArgs struct {
	RequestID string `json:"requestId,omitempty"`
	// Fork previews.
	Preview *PreviewCheck `json:"preview,omitempty"`
}

// PreviewCheck describes a fork preview's approval check.
type PreviewCheck struct {
	Source, ProjectID, EnvironmentID, Repository, SHA string
	Number                                            int
	Approved                                          bool
}

// enqueueReport updates the GitHub check run of a deploy approval after
// this transaction, when the project turned approve-from-GitHub on.
func (g *Gates) enqueueReport(ctx context.Context, tx store.Tx, r *envs.ChangeRequest, e *domain.Environment, wsID string) error {
	if r.Kind != envs.KindDeploy || r.Source == "" || r.Repository == "" || r.CommitSha == "" || g.o.Source == nil ||
		!SetGitHubApprovals.Get(g.o.Config, chainOf(e, wsID)) {
		return nil
	}
	// One job per state change: each reads the newest state, so their order does not matter.
	_, err := jobs.Enqueue(ctx, tx, g.o.Config, JobReport, reportArgs{RequestID: r.ID},
		jobs.UniqueKey("gates.report:"+r.ID+":"+strconv.FormatInt(r.UpdatedAt.UnixNano(), 10)))
	return err
}

// ReportPreview puts (or settles) the approval check of a fork preview's head commit.
func (g *Gates) ReportPreview(ctx context.Context, ops store.Ops, pc PreviewCheck) error {
	if g.o.Source == nil || pc.Source == "" || pc.SHA == "" {
		return nil
	}
	proj, err := ops.GetProject(ctx, pc.ProjectID)
	if err != nil {
		return err
	}
	if !SetGitHubApprovals.Get(g.o.Config, chainOf(&domain.Environment{ID: pc.EnvironmentID, ProjectID: proj.ID}, proj.WorkspaceID)) {
		return nil
	}
	_, err = jobs.Enqueue(ctx, ops, g.o.Config, JobReport, reportArgs{Preview: &pc},
		jobs.UniqueKey("gates.report:"+previewPrefix+pc.EnvironmentID+":"+pc.SHA+":"+strconv.FormatBool(pc.Approved)))
	return err
}

func (g *Gates) reportJob(ctx context.Context, job *domain.Job) error {
	var a reportArgs
	if err := json.Unmarshal(job.Args, &a); err != nil {
		return jobs.Permanent(err)
	}
	dash := ""
	if g.o.Dashboard != nil {
		dash = strings.TrimRight(g.o.Dashboard(), "/")
	}
	req := &sourcev1.ReportStatusRequest{Kind: sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK}
	var src, projectID, envID string
	if pc := a.Preview; pc != nil {
		src, projectID, envID = pc.Source, pc.ProjectID, pc.EnvironmentID
		req.Repository, req.Commit, req.ExternalId, req.PrNumber = pc.Repository, pc.SHA, previewPrefix+pc.EnvironmentID, uint32(pc.Number)
		req.State, req.Description = "pending", "A fork pull request waits for a maintainer"
		req.Body = fmt.Sprintf("This pull request comes from a fork, so its preview builds commit `%s` only after a maintainer approves it. "+
			"It then runs without secrets and without build cache.", short(pc.SHA))
		if pc.Approved {
			req.State, req.Description, req.Body = "success", "Approved: the preview is building", "A maintainer approved this commit."
		}
	} else {
		r, err := envs.GetRequest(ctx, g.o.Store, a.RequestID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		src, projectID, envID = r.Source, r.ProjectID, r.EnvironmentID
		req.Repository, req.Commit, req.ExternalId = r.Repository, r.CommitSha, r.ID
		req.State, req.Description, req.Body = checkText(ctx, g.o.Store, r)
	}
	proj, err := g.o.Store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	req.CheckName = SetCheckName.Get(g.o.Config, chainOf(&domain.Environment{ID: envID, ProjectID: projectID}, proj.WorkspaceID))
	if dash != "" {
		req.Url = dash + "/p/" + projectID + "/e/" + envID
	}
	c, err := g.o.Source(src)
	if err != nil {
		return nil // the provider is gone: nothing to tell
	}
	_, err = c.ReportStatus(ctx, connect.NewRequest(req))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		// Most likely an App without checks: write (access.go). Then retrying cannot help:
		// the deploy waits with the fix in its message, and reReport puts the check once it is granted.
		if a, aerr := g.Access(ctx, src, true); aerr == nil && a != nil && !a.Ready && a.Pending != "" {
			g.log.Warn("GitHub approval check not put: the App lacks a permission", "source", src, "help", a.Help)
			return nil
		}
	}
	if connect.CodeOf(err) == connect.CodeInvalidArgument || connect.CodeOf(err) == connect.CodeUnimplemented {
		g.log.Warn("GitHub approval check not reported", "source", src, "err", err)
		return nil // the provider cannot do it; retrying will not help
	}
	return err
}

// checkText is the check run's state, title and summary for a request.
func checkText(ctx context.Context, ops store.Ops, r *envs.ChangeRequest) (state, title, body string) {
	names := []string{}
	if users, err := ops.GetUsers(ctx, approvers(r)); err == nil {
		for _, a := range r.Approvals {
			n := a.Login
			if u := users[a.UserID]; u != nil {
				n = u.Name
			}
			names = append(names, n)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s**: %d service(s) from a %s deploy.\n\n", r.Message, len(r.DeploymentIDs), r.Trigger)
	if len(names) > 0 {
		fmt.Fprintf(&b, "Approved by %s.\n\n", strings.Join(names, ", "))
	}
	switch r.State {
	case envs.RequestOpen:
		fmt.Fprintf(&b, "Press **Approve** or **Reject** above. It counts if you have write access to this repository and your GitHub account is linked to a Kild user who may approve.")
		return "pending", fmt.Sprintf("Waiting for approval (%d of %d)", len(r.Approvals), max(r.Required, 1)), b.String()
	case envs.RequestApproved:
		return "success", "Approved: deploying", b.String()
	case envs.RequestRejected:
		if r.Reason != "" {
			fmt.Fprintf(&b, "Reason: %s\n", r.Reason)
		}
		return "failure", "Rejected", b.String()
	case envs.RequestExpired:
		return "neutral", "Lapsed: nobody approved in time", b.String()
	}
	return "neutral", "Withdrawn", b.String()
}

func approvers(r *envs.ChangeRequest) []string {
	ids := []string{}
	for _, a := range r.Approvals {
		if a.UserID != "" {
			ids = append(ids, a.UserID)
		}
	}
	return ids
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// ssoLookup is the part of the store that links forge accounts to Kild users (core/sso).
type ssoLookup interface {
	ListSSOProviders(ctx context.Context) ([]*domain.SSOProvider, error)
	GetSSOIdentity(ctx context.Context, providerID, subject string) (*domain.SSOIdentity, error)
}

// linkedUser is the Kild user linked to a GitHub account through the
// sign-in that uses this g/github instance, or nil.
func (g *Gates) linkedUser(ctx context.Context, instance, senderID string) (*domain.User, error) {
	ss, ok := g.o.Store.(ssoLookup)
	if !ok || senderID == "" {
		return nil, nil
	}
	pvs, err := ss.ListSSOProviders(ctx)
	if err != nil {
		return nil, err
	}
	for _, pv := range pvs {
		if pv.Kind != domain.SSOGitHub || pv.SourceInstanceID != "" && pv.SourceInstanceID != instance {
			continue
		}
		id, err := ss.GetSSOIdentity(ctx, pv.ID, senderID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		u, err := g.o.Store.GetUser(ctx, id.UserID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		return u, err
	}
	return nil, nil
}

// HandleApproval acts on an Approve or Reject click from a source provider
// (core/build routes EVENT_TYPE_APPROVAL here). Clicks that do not count are
// written to the activity feed with the reason, never silently dropped.
func (g *Gates) HandleApproval(ctx context.Context, instance string, ev *sourcev1.SourceEvent) error {
	login := ev.Author
	ctx = store.WithActor(ctx, "github:"+login)
	if envID, ok := strings.CutPrefix(ev.ExternalId, previewPrefix); ok {
		return g.previewClick(ctx, instance, envID, ev)
	}
	r, err := envs.GetRequest(ctx, g.o.Store, ev.ExternalId)
	if errors.Is(err, store.ErrNotFound) {
		return nil // an old check whose request is gone
	}
	if err != nil {
		return err
	}
	e, err := g.o.Store.GetEnvironment(ctx, r.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	ignore := func(why string) error {
		return g.o.Store.Tx(ctx, func(tx store.Tx) error {
			if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "deploy.approval_ignored", EnvironmentID: e.ID,
				Text: fmt.Sprintf("@%s's %s on GitHub did not count", login, verb(ev.Approve)), Message: why})); err != nil {
				return err
			}
			return g.enqueueReport(ctx, tx, r, e, proj.WorkspaceID) // put the buttons back
		})
	}
	if r.State != envs.RequestOpen {
		return ignore(fmt.Sprintf("The request is already %s.", r.State))
	}
	if !ev.SenderCanWrite {
		return ignore(fmt.Sprintf("@%s has no write access to %s; only people who may push there can approve deploys from GitHub.", login, r.Repository))
	}
	u, err := g.linkedUser(ctx, instance, ev.SenderId)
	if err != nil {
		return err
	}
	var p *auth.Principal
	switch {
	case u != nil:
		p = &auth.Principal{User: u}
		if err := g.MayDecide(ctx, p, r, e); err != nil {
			return ignore(err.Error())
		}
	case SetGitHubWriteEnough.Get(g.o.Config, chainOf(e, proj.WorkspaceID)):
		p = &auth.Principal{User: &domain.User{ID: "github:" + ev.SenderId, Name: "@" + login}}
		if slices.ContainsFunc(r.Approvals, func(a envs.Approval) bool { return a.UserID == p.User.ID }) {
			return ignore("They already approved it.")
		}
	default:
		return ignore(fmt.Sprintf("@%s's GitHub account is not linked to a Kild user. Link it in Kild under Account › Connect GitHub, "+
			"or let repository write access be enough (gates.github.write_access_enough).", login))
	}
	if !ev.Approve {
		now := time.Now().UTC()
		r.State, r.DecidedBy, r.DecidedAt, r.Reason = envs.RequestRejected, p.User.ID, &now, "Rejected on GitHub by @"+login
		if err := g.o.Store.Tx(ctx, func(tx store.Tx) error { return envs.SaveRequest(ctx, tx, r) }); err != nil {
			return err
		}
		g.Settled(ctx, r, e)
		g.tellAuthor(ctx, r, e, "@"+login+" rejected")
		return nil
	}
	_, err = g.Approve(ctx, p, r, e, "github", login)
	return err
}

func verb(approve bool) string {
	if approve {
		return "approval"
	}
	return "rejection"
}

// previewClick approves a fork preview's head commit from GitHub. Reject
// leaves the preview waiting (closing the pull request removes it).
func (g *Gates) previewClick(ctx context.Context, instance, envID string, ev *sourcev1.SourceEvent) error {
	if !ev.Approve || g.o.PreviewApprove == nil {
		return nil
	}
	e, err := g.o.Store.GetEnvironment(ctx, envID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	note := func(why string) error {
		return g.o.Store.Tx(ctx, func(tx store.Tx) error {
			return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "preview.approval_ignored", EnvironmentID: e.ID,
				Text: fmt.Sprintf("@%s's approval of a fork preview on GitHub did not count", ev.Author), Message: why}))
		})
	}
	if !ev.SenderCanWrite {
		return note("Only people with write access to the repository approve fork previews.")
	}
	u, err := g.linkedUser(ctx, instance, ev.SenderId)
	if err != nil {
		return err
	}
	userID := "github:" + ev.SenderId
	if u != nil {
		userID = u.ID
	} else {
		proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
		if err != nil {
			return err
		}
		if !SetGitHubWriteEnough.Get(g.o.Config, chainOf(e, proj.WorkspaceID)) {
			return note("Their GitHub account is not linked to a Kild user (Account › Connect GitHub).")
		}
	}
	return g.o.PreviewApprove(ctx, envID, userID, ev.Commit)
}
