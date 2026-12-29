package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// Protected environments that require approval (docs/11 "Protected
// environments: optionally, changes need approval"). Who may change a
// protected environment at all is decided by core/authz; here, people who
// may change it but not manage it send their draft as a change request, and
// someone who may manage it (not the author) approves it, like GitHub's
// required reviewers for deployment environments.

// ChangeRequestView is a change request with its author, for lists.
type ChangeRequestView struct {
	envs.ChangeRequest
	Author    *AuthorView   `json:"author,omitempty"`
	Decider   *AuthorView   `json:"decider,omitempty"`
	Approvers []*AuthorView `json:"approvers,omitempty" doc:"Who approved so far, in order (deploy gates: several approvals)."`
	CanDecide bool          `json:"canDecide" doc:"You may approve or reject it (manage rights, and not its author); with approvalOff: you may apply it."`
	// Approval was switched off while it waited: nobody has to approve it, and nobody applies it by himself.
	ApprovalOff bool                 `json:"approvalOff,omitempty" doc:"Open drafts: the environment needs no approval any more. Whoever may change it applies this with approve, its author too, or takes it back with DELETE."`
	Diff        *domain.DocumentDiff `json:"diff,omitempty" doc:"Open drafts, single reads: what approving would change. An added resource has everything it is made with, values of variables masked."`
	Services    []string             `json:"services,omitempty" doc:"Deploy approvals, open, single reads: the names of the services it lets start."`
	Version     string               `json:"version,omitempty" doc:"Open requests, single reads: send it when approving, so that only what you looked at is approved."`
}

func (s *Server) registerEnvsProtection() {
	tags := []string{"Environments"}

	type crIn struct {
		ID   string `path:"id"`
		Body struct {
			Message string `json:"message,omitempty" maxLength:"2000" doc:"What the change does and why; reviewers see it."`
			Deploy  bool   `json:"deploy,omitempty" doc:"Deploy the changed resources once approved."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "request-approval", Method: http.MethodPost, Path: "/v1/environments/{id}/change-requests", Tags: tags,
		Summary: "Ask for your staged changes to be approved", DefaultStatus: http.StatusCreated,
		Description: "For protected environments with Require approval on. Your draft stays yours (you can keep editing it); an owner who is not you approves or rejects it. Asking again updates the open request."},
		func(ctx context.Context, in *crIn) (*struct{ Body *ChangeRequestView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !envs.NeedsApproval(e) {
				return nil, problem(http.StatusConflict, "approval_not_required", "No approval needed",
					fmt.Sprintf("“%s” does not require approval, so apply your changes directly (POST /v1/environments/%s/changeset/apply).", e.Name, e.ID))
			}
			var out *envs.ChangeRequest
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				cs, err := myDraft(ctx, tx, p, e.ID)
				if err != nil {
					return err
				}
				if cs == nil || len(cs.Patches) == 0 {
					return problem(http.StatusUnprocessableEntity, "nothing_staged", "Nothing to approve", "Stage a change first, then ask for approval.")
				}
				r, err := envs.OpenRequestFor(ctx, tx, e.ID, cs.ID)
				if err != nil {
					return err
				}
				fresh := r == nil
				if fresh {
					r = &envs.ChangeRequest{EnvironmentID: e.ID, ProjectID: e.ProjectID, ChangesetID: cs.ID, AuthorID: p.User.ID, State: envs.RequestOpen}
					if err := s.gates.Stamp(ctx, tx, r, e); err != nil { // approvals needed, expiry (ops_gates.go)
						return err
					}
				}
				r.Message, r.Deploy, r.Changes = strings.TrimSpace(in.Body.Message), in.Body.Deploy, len(cs.Patches)
				if r.Message != "" {
					if err := tx.SetChangesetMessage(ctx, cs.ID, r.Message); err != nil {
						return err
					}
				}
				if err := envs.SaveRequest(ctx, tx, r); err != nil {
					return err
				}
				out = r
				if !fresh {
					return nil
				}
				return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "changes.requested", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Asked for approval of %d change(s) to %s", r.Changes, e.Name), Message: r.Message}))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.notifyRequest(ctx, e, out, p.User.Name)
			v, err := s.requestViews(ctx, p, e, []*envs.ChangeRequest{out}, false)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *ChangeRequestView }{&v[0]}, nil
		})

	type listIn struct {
		ID    string `path:"id"`
		State string `query:"state" enum:"open,approved,rejected,withdrawn," doc:"Only this state; empty: all, newest first."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-change-requests", Method: http.MethodGet, Path: "/v1/environments/{id}/change-requests", Tags: tags,
		Summary: "An environment's change requests", Description: "Newest first. Authors and deciders in one extra query."},
		func(ctx context.Context, in *listIn) (*struct{ Body []ChangeRequestView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			list, err := envs.ListRequests(ctx, s.st, e.ID, in.State)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.requestViews(ctx, p, e, list, false)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []ChangeRequestView }{v}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-change-request", Method: http.MethodGet, Path: "/v1/change-requests/{id}", Tags: tags,
		Summary: "One change request", Description: "An open request carries the diff approving it would apply."},
		func(ctx context.Context, in *idPath) (*struct{ Body *ChangeRequestView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			r, e, err := s.loadRequest(ctx, p, in.ID, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.requestViews(ctx, p, e, []*envs.ChangeRequest{r}, true)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *ChangeRequestView }{&v[0]}, nil
		})

	type decideIn struct {
		ID   string `path:"id"`
		Body struct {
			ConfirmDestructive bool   `json:"confirmDestructive,omitempty" doc:"Required when the changes delete resources."`
			Version            string `json:"version,omitempty" maxLength:"64" doc:"The version of the request you looked at. Answers 409 request_changed when its changes are others by now: their author can go on editing, and Terraform adds one after another."`
		}
	}
	type decideOut struct {
		Body struct {
			Request     *ChangeRequestView `json:"request"`
			Revision    int64              `json:"revision"`
			Deployments []DeploymentView   `json:"deployments"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "approve-change-request", Method: http.MethodPost, Path: "/v1/change-requests/{id}/approve", Tags: tags,
		Summary:     "Approve and apply a change request",
		Description: "Applies the author's draft as a new revision (and deploys what changed when the author asked). Needs manage rights on the environment; authors cannot approve their own requests. When the environment needs no approval any more (approvalOff), the right to change it is enough, for its author too. Send the version of the request you looked at, so that nothing that was added since is applied with it."},
		func(ctx context.Context, in *decideIn) (*decideOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			r, e, err := s.decidable(ctx, p, in.ID, true)
			if err != nil {
				return nil, s.fail(err)
			}
			if r.Deploy {
				if _, _, err := s.Authz.Env(ctx, p, authz.Deploy, e.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			if in.Body.Version != "" { // an approval that only counts is for what was looked at, too
				var cs *domain.Changeset
				if r.Kind != envs.KindDeploy {
					cs, err = s.st.GetChangeset(ctx, r.ChangesetID)
				}
				if err == nil {
					err = sameRequest(in.Body.Version, r, cs)
				}
				if err != nil {
					return nil, s.fail(err)
				}
			}
			if v, err := s.gatesApprove(ctx, p, r, e); v != nil || err != nil { // more approvals needed, deploy approvals, scheduled drafts (ops_gates.go)
				if err != nil {
					return nil, s.fail(err)
				}
				out := &decideOut{}
				out.Body.Request, out.Body.Deployments = v, []DeploymentView{}
				return out, nil
			}
			cs, err := s.st.GetChangeset(ctx, r.ChangesetID)
			if err == nil && cs.State != domain.ChangesetDraft {
				_ = s.withdraw(ctx, r, "") // best effort: the answer below says what happened either way
				err = problem(http.StatusConflict, "changeset_gone", "The draft is gone",
					"The author discarded or applied these changes since asking, so nothing was applied and the request is now withdrawn.")
			}
			if err != nil {
				return nil, s.fail(err)
			}
			out := &decideOut{}
			rev, deps, err := s.applyChangeset(ctx, p, e, func(tx store.Tx) (*domain.Changeset, error) {
				var err error
				if cs, err = tx.GetChangeset(ctx, r.ChangesetID); err == nil {
					err = sameRequest(in.Body.Version, r, cs)
				}
				return cs, err
			}, r.Message, r.Deploy, in.Body.ConfirmDestructive, func(tx store.Tx, rev *domain.Revision) error {
				now := time.Now().UTC()
				r.State, r.DecidedBy, r.DecidedAt, r.Revision, r.Changes = envs.RequestApproved, p.User.ID, &now, rev.Number, len(cs.Patches)
				return envs.SaveRequest(ctx, tx, r)
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.notifyRequest(ctx, e, r, p.User.Name)
			v, err := s.requestViews(ctx, p, e, []*envs.ChangeRequest{r}, false)
			if err != nil {
				return nil, s.fail(err)
			}
			out.Body.Request, out.Body.Revision, out.Body.Deployments = &v[0], rev.Number, deps
			return out, nil
		})

	type rejectIn struct {
		ID   string `path:"id"`
		Body struct {
			Reason string `json:"reason,omitempty" maxLength:"2000" doc:"Tell the author what to change."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "reject-change-request", Method: http.MethodPost, Path: "/v1/change-requests/{id}/reject", Tags: tags,
		Summary: "Reject a change request", Description: "The author keeps their draft, can change it and ask again."},
		func(ctx context.Context, in *rejectIn) (*struct{ Body *ChangeRequestView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			r, e, err := s.decidable(ctx, p, in.ID, false)
			if err != nil {
				return nil, s.fail(err)
			}
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				now := time.Now().UTC()
				r.State, r.DecidedBy, r.DecidedAt, r.Reason = envs.RequestRejected, p.User.ID, &now, strings.TrimSpace(in.Body.Reason)
				if err := envs.SaveRequest(ctx, tx, r); err != nil {
					return err
				}
				return tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "changes.rejected", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Rejected %d change(s) to %s", r.Changes, e.Name), Message: r.Reason}))
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.notifyRequest(ctx, e, r, p.User.Name)
			s.gates.Settled(ctx, r, e) // deploy approvals: its waiting deployments end now (ops_gates.go)
			v, err := s.requestViews(ctx, p, e, []*envs.ChangeRequest{r}, false)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *ChangeRequestView }{&v[0]}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "withdraw-change-request", Method: http.MethodDelete, Path: "/v1/change-requests/{id}", Tags: tags,
		Summary: "Withdraw a change request", Description: "Its author (or someone who may manage the environment) takes it back. The draft stays.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			r, e, err := s.loadRequest(ctx, p, in.ID, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			if r.AuthorID != p.User.ID {
				if _, _, err := s.Authz.Env(ctx, p, authz.Manage, e.ID); err != nil {
					return nil, s.fail(err)
				}
			}
			if r.State != envs.RequestOpen {
				return nil, nil
			}
			if err := s.withdraw(ctx, r, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			s.gates.Settled(ctx, r, e) // deploy approvals: its waiting deployments end now (ops_gates.go)
			return nil, nil
		})
}

// requestVersion is a fingerprint of what approving r would do. cs is nil for a
// deploy approval, which more deployments can join while it is open.
func requestVersion(r *envs.ChangeRequest, cs *domain.Changeset) string {
	what := []any{r.DeploymentIDs}
	if cs != nil {
		what = []any{cs.Patches, r.Deploy}
	}
	sum := sha256.Sum256(mustJSON(what))
	return hex.EncodeToString(sum[:8])
}

// sameRequest refuses an approval of something else than what was looked at.
func sameRequest(seen string, r *envs.ChangeRequest, cs *domain.Changeset) error {
	if seen == "" || cs != nil && cs.State != domain.ChangesetDraft || seen == requestVersion(r, cs) {
		return nil
	}
	return problem(http.StatusConflict, "request_changed", "The changes are others by now",
		"More was added, or something was edited, after you opened this request. Nothing was approved. Look at its changes again, then approve it.")
}

// approvalGate refuses a direct change to an environment that requires
// approval, unless p may manage it. Called by apply and put-document.
func (s *Server) approvalGate(ctx context.Context, p *auth.Principal, e *domain.Environment) error {
	if !envs.NeedsApproval(e) {
		return nil
	}
	proj, err := s.st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return err
	}
	ok, err := s.Authz.Can(ctx, p, authz.Manage, authz.EnvResource(e, proj))
	if err != nil || ok {
		return err
	}
	return approvalRequired(e)
}

func approvalRequired(e *domain.Environment) error {
	return problem(http.StatusConflict, "approval_required", "Approval required",
		fmt.Sprintf("“%s” is protected and its changes need approval from an owner, so they were not applied. "+
			"Ask for approval: Review › Ask for approval in the dashboard, or POST /v1/environments/%s/change-requests. Your staged changes are kept.", e.Name, e.ID))
}

func (s *Server) loadRequest(ctx context.Context, p *auth.Principal, id string, act authz.Action) (*envs.ChangeRequest, *domain.Environment, error) {
	r, err := envs.GetRequest(ctx, s.st, id)
	if err != nil {
		return nil, nil, err
	}
	e, _, err := s.Authz.Env(ctx, p, act, r.EnvironmentID)
	if err != nil {
		return nil, nil, err
	}
	return r, e, nil
}

// approvalOff reports whether r waits for an approval nobody asks for any more.
func approvalOff(r *envs.ChangeRequest, e *domain.Environment) bool {
	return r.State == envs.RequestOpen && r.Kind != envs.KindDeploy && !envs.NeedsApproval(e)
}

// decidable loads an open request p may approve or reject.
func (s *Server) decidable(ctx context.Context, p *auth.Principal, id string, approve bool) (*envs.ChangeRequest, *domain.Environment, error) {
	r, e, err := s.loadRequest(ctx, p, id, authz.Read)
	if err != nil {
		return nil, nil, err
	}
	if r.State != envs.RequestOpen {
		return nil, nil, problem(http.StatusConflict, "already_decided", "Already decided", fmt.Sprintf("This change request is %s.", r.State))
	}
	// Approvers, self-approval and double approval follow the environment's
	// deploy gates; without a policy: manage rights, and not the author (core/gates).
	if approve && approvalOff(r, e) { // applying it is a change like any other now
		if !authz.CanApply(p) {
			return nil, nil, fmt.Errorf("%w: this credential may only stage changes (token scope \"stage\"), never apply them. Use a token with the edit scope: kild tokens create --scope read,edit,deploy", authz.ErrForbidden)
		}
		if _, _, err := s.Authz.Env(ctx, p, authz.Edit, e.ID); err != nil {
			return nil, nil, err
		}
		r.Required = 1
		return r, e, nil
	}
	if err := s.gates.MayDecide(ctx, p, r, e); err != nil {
		return nil, nil, err
	}
	return r, e, nil
}

func (s *Server) withdraw(ctx context.Context, r *envs.ChangeRequest, by string) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		now := time.Now().UTC()
		r.State, r.DecidedBy, r.DecidedAt = envs.RequestWithdrawn, by, &now
		return envs.SaveRequest(ctx, tx, r)
	})
}

// requestViews adds authors and decide rights: one users query, one permission check.
func (s *Server) requestViews(ctx context.Context, p *auth.Principal, e *domain.Environment, list []*envs.ChangeRequest, withDiff bool) ([]ChangeRequestView, error) {
	out := make([]ChangeRequestView, 0, len(list))
	ids := []string{}
	for _, r := range list {
		ids = append(ids, r.AuthorID)
		if r.DecidedBy != "" {
			ids = append(ids, r.DecidedBy)
		}
		for _, a := range r.Approvals {
			ids = append(ids, a.UserID)
		}
	}
	users, err := s.st.GetUsers(ctx, ids)
	if err != nil {
		return nil, err
	}
	proj, err := s.st.GetProject(ctx, e.ProjectID)
	if err != nil {
		return nil, err
	}
	manage, allowSelf, err := s.gates.CanDecide(ctx, p, e, proj) // approvers from the deploy gates (ops_gates.go)
	if err != nil {
		return nil, err
	}
	edit, err := s.Authz.Can(ctx, p, authz.Edit, authz.EnvResource(e, proj))
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		mine := slices.ContainsFunc(r.Approvals, func(a envs.Approval) bool { return a.UserID == p.User.ID })
		v := ChangeRequestView{ChangeRequest: *r, Author: authorView(r.AuthorID, users[r.AuthorID]),
			CanDecide: manage && r.State == envs.RequestOpen && (allowSelf || r.AuthorID != p.User.ID) && !mine}
		if approvalOff(r, e) {
			v.ApprovalOff, v.CanDecide = true, edit && authz.CanApply(p)
		}
		if r.DecidedBy != "" {
			v.Decider = authorView(r.DecidedBy, users[r.DecidedBy])
		}
		for _, a := range r.Approvals {
			av := authorView(a.UserID, users[a.UserID])
			if users[a.UserID] == nil && a.Login != "" {
				av.Name = "@" + a.Login // approved on GitHub by an unlinked account with write access
			}
			v.Approvers = append(v.Approvers, av)
		}
		if withDiff && r.State == envs.RequestOpen {
			if err := s.showRequest(ctx, r, &v); err != nil {
				return nil, err
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// showRequest adds what approving the open request r would do.
func (s *Server) showRequest(ctx context.Context, r *envs.ChangeRequest, v *ChangeRequestView) error {
	if r.Kind == envs.KindDeploy {
		heads, err := s.st.HeadDocuments(ctx, []string{r.EnvironmentID})
		if err != nil {
			return err
		}
		for _, id := range r.ResourceIDs {
			name := id // deleted since
			if h := heads[r.EnvironmentID]; h != nil && h.Document != nil && h.Document.Resources[id] != nil {
				name = h.Document.Resources[id].Name
			}
			v.Services = append(v.Services, name)
		}
		v.Version = requestVersion(r, nil)
		return nil
	}
	cs, err := s.st.GetChangeset(ctx, r.ChangesetID) // before the diff: a change in between is refused, not missed
	if errors.Is(err, store.ErrNotFound) || err == nil && cs.State != domain.ChangesetDraft {
		return nil // the draft is gone: approving says so
	}
	if err != nil {
		return err
	}
	doc, diff, err := s.st.DraftDocument(ctx, r.ChangesetID)
	if err != nil {
		return err
	}
	for i, d := range diff.Resources {
		if d.Change == domain.ResourceAdded {
			diff.Resources[i].Fields = domain.MadeWith(doc.Resources[d.ID])
		}
	}
	diff = envs.RedactDiff(diff)
	v.Diff, v.Version, v.Changes = &diff, requestVersion(r, cs), len(cs.Patches)
	return nil
}

// applyChangeset applies a changeset chosen by pick inside one transaction:
// the revision, the canvas events, the activity entry and, with deploy, a
// deployment per changed resource. after runs in the same transaction.
func (s *Server) applyChangeset(ctx context.Context, p *auth.Principal, e *domain.Environment, pick func(store.Tx) (*domain.Changeset, error),
	message string, deploy, confirm bool, after func(store.Tx, *domain.Revision) error) (*domain.Revision, []DeploymentView, error) {
	var rev *domain.Revision
	deps := []DeploymentView{}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := pick(tx)
		if err != nil {
			return err
		}
		if len(cs.Patches) == 0 {
			return problem(http.StatusUnprocessableEntity, "nothing_staged", "Nothing to apply", "The draft has no changes.")
		}
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		_, diff, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		if removes(diff) && !confirm {
			return confirmRequired("Deleting resources"+s.andRuns(ctx, e.ProjectID, removed(diff)...), `"confirmDestructive": true`)
		}
		if rev, err = tx.ApplyChangeset(ctx, cs.ID); err != nil {
			return err
		}
		if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil { // high-availability groups change as a whole (D360)
			return err
		}
		if err := s.checkPortsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // another environment took a staged port meanwhile (D98)
			return err
		}
		if err := s.checkHostsAtDeploy(ctx, tx, e, head.Document, rev.Document); err != nil { // another environment took a staged domain meanwhile (D153)
			return err
		}
		if err := tx.Emit(store.NewEvent(ctx, domain.TopicEnv(e.ID), "changeset.updated", cs.ID, (*ChangesetView)(nil))); err != nil {
			return err
		}
		if err := s.emitRevision(ctx, tx, p, e, head.Document, rev); err != nil {
			return err
		}
		if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number,
			Text: fmt.Sprintf("Approved and applied %d change(s) as revision %d", len(cs.Patches), rev.Number), Message: message})); err != nil {
			return err
		}
		if after != nil {
			if err := after(tx, rev); err != nil {
				return err
			}
		}
		if !deploy {
			return nil
		}
		title := message
		if title == "" {
			title = fmt.Sprintf("Revision %d", rev.Number)
		}
		deps, err = s.deployChanges(ctx, tx, e, head.Document, rev, title) // by impact (D74)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	s.index.put(e.ID, rev.Document)
	return rev, deps, nil
}

func init() {
	for _, e := range []notify.EventType{
		{Name: "change_request.opened", Group: "Environments", Title: "Changes wait for approval", Description: "Someone asked to apply changes to a protected environment.", Severity: notify.Warning},
		{Name: "change_request.decided", Group: "Environments", Title: "Change request decided", Description: "Your change request was approved or rejected.", Severity: notify.Info},
	} {
		notify.RegisterEvent(e)
	}
}

// notifyRequest tells the project a request is open, or its author what was decided. Call after commit.
func (s *Server) notifyRequest(ctx context.Context, e *domain.Environment, r *envs.ChangeRequest, who string) {
	if s.p2.notify == nil {
		return
	}
	n := notify.Notification{Event: "change_request.opened", Severity: notify.Warning, ProjectID: e.ProjectID, EnvironmentID: e.ID, Link: "/p/" + e.ProjectID + "/e/" + e.ID,
		Title: fmt.Sprintf("%s asks to apply %d change(s) to %s", orSomeone(who), r.Changes, e.Name), Body: r.Message, DedupKey: "change_request:" + r.ID + ":" + r.State}
	switch r.State {
	case envs.RequestApproved:
		n.Event, n.Severity, n.UserIDs = "change_request.decided", notify.Info, []string{r.AuthorID}
		n.Title = fmt.Sprintf("%s approved your %d change(s) to %s (revision %d)", orSomeone(who), r.Changes, e.Name, r.Revision)
	case envs.RequestRejected:
		n.Event, n.Severity, n.UserIDs, n.Body = "change_request.decided", notify.Info, []string{r.AuthorID}, r.Reason
		n.Title = fmt.Sprintf("%s rejected your %d change(s) to %s", orSomeone(who), r.Changes, e.Name)
	}
	if err := s.p2.notify.Send(ctx, n); err != nil {
		s.log.Warn("change request notification not sent", "request", r.ID, "err", err)
	}
}

func orSomeone(name string) string {
	if strings.TrimSpace(name) == "" {
		return "Someone"
	}
	return name
}
