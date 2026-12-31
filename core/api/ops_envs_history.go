package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/timetravel"
)

// Environment history (docs/17 "Environment history and time travel", P2b:
// view and configuration restore; ops_timetravel.go goes back with the data).
// Read from the revision chain; secret values never leave the server (core/envs/history.go).

// HistoryEntry is one revision on the timeline.
type HistoryEntry struct {
	Number    int64     `json:"number"`
	Message   string    `json:"message,omitempty"`
	AuthorID  string    `json:"authorId,omitempty"`
	Author    string    `json:"author,omitempty" doc:"The author's name; empty for system changes."`
	CreatedAt time.Time `json:"createdAt"`
	Head      bool      `json:"head,omitempty"`
}

// HistoryPage is one page of the timeline, newest first.
type HistoryPage struct {
	Items []HistoryEntry `json:"items"`
	Next  string         `json:"next,omitempty"`
	Head  int64          `json:"head"`
}

// HistoryPoint is the environment as it was at one revision.
type HistoryPoint struct {
	Revision    HistoryEntry                       `json:"revision"`
	Document    *domain.Document                   `json:"document" doc:"Variable values are masked; marks says which differ from the head."`
	Marks       map[string]map[string]envs.VarMark `json:"marks"`
	Positions   map[string]domain.Position         `json:"positions" doc:"Canvas positions (kept per project, not per revision: today's)."`
	Deployments map[string]DeploymentView          `json:"deployments" doc:"Resource id → the newest deployment made from this revision or an earlier one."`
	Diff        domain.DocumentDiff                `json:"diff" doc:"From this revision to the head (what restoring would change), values masked."`
}

// RestorePlan is what restoring a revision would stage.
type RestorePlan struct {
	Revision int64               `json:"revision"`
	Diff     domain.DocumentDiff `json:"diff" doc:"From your draft (or the head) to the revision, values masked."`
	Removes  []string            `json:"removes" doc:"Resources restoring removes, with their data."`
	Swapped  []string            `json:"swapped" nullable:"false" doc:"What gets a volume that it had then and does not have today (or did not have last, when it was deleted), with what is in it: somebody exchanged it, took it off or moved it since, or restored a backup."`
	Empty    []string            `json:"empty" doc:"Databases, volumes and machines that restoring brings back and that may come without their old data: the volume is not in the settings of today, and Kild does not know whether its data is still on the disk, or the disk of the machine is deleted. plan-time-travel says what can come back with its data."`
}

func (s *Server) registerEnvsHistory() {
	tags := []string{"Environments"}

	type listIn struct {
		ID string    `path:"id"`
		At time.Time `query:"at" doc:"Start at the revision the environment had at this moment (RFC 3339). Leave after empty."`
		PageQuery
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-history", Method: http.MethodGet, Path: "/v1/environments/{id}/history", Tags: tags,
		Summary: "Environment timeline", Description: "Every revision, newest first, with its author's name. Page.after is a revision number."},
		func(ctx context.Context, in *listIn) (*struct{ Body *HistoryPage }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			page := in.page()
			if !in.At.IsZero() {
				rev, err := s.st.RevisionAt(ctx, e.ID, in.At)
				if errors.Is(err, store.ErrNotFound) { // it did not exist yet
					return &struct{ Body *HistoryPage }{&HistoryPage{Items: []HistoryEntry{}, Head: e.HeadRevision}}, nil
				} else if err != nil {
					return nil, s.fail(err)
				}
				page.After = strconv.FormatInt(rev.Number+1, 10)
			}
			list, err := s.st.ListRevisions(ctx, e.ID, page)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &HistoryPage{Items: make([]HistoryEntry, 0, len(list.Items)), Next: list.Next, Head: e.HeadRevision}
			names, err := s.authorNames(ctx, list.Items...)
			if err != nil {
				return nil, s.fail(err)
			}
			for _, r := range list.Items {
				out.Items = append(out.Items, historyEntry(r, names, e.HeadRevision))
			}
			return &struct{ Body *HistoryPage }{out}, nil
		})

	type pointIn struct {
		ID     string `path:"id"`
		Number int64  `path:"number" minimum:"1"`

		Contents bool `query:"contents" default:"true" doc:"false: leave the text of files and the code of functions out of document, and the values out of diff (it still names every field)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-history-point", Method: http.MethodGet, Path: "/v1/environments/{id}/history/{number}", Tags: tags,
		Summary: "The environment at a past revision",
		Description: "Its canvas, settings, variable names (values masked, marked when they differ from today) and the deployments that ran it, " +
			"with the diff to today."},
		func(ctx context.Context, in *pointIn) (*struct{ Body *HistoryPoint }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var out *HistoryPoint
			err = s.st.Read(ctx, func(ops store.Ops) error {
				rev, err := ops.GetRevision(ctx, e.ID, in.Number)
				if err != nil {
					return err
				}
				head, err := ops.GetRevision(ctx, e.ID, 0)
				if err != nil {
					return err
				}
				red := envs.Redact(rev.Document, head.Document)
				names, err := s.authorNames(ctx, rev)
				if err != nil {
					return err
				}
				pos, err := ops.Layout(ctx, e.ProjectID)
				if err != nil {
					return err
				}
				if !in.Contents {
					dropContents(red.Document)
				}
				out = &HistoryPoint{Revision: historyEntry(rev, names, head.Number), Document: red.Document, Marks: red.Marks, Positions: pos,
					Deployments: map[string]DeploymentView{}, Diff: envs.RedactDiff(domain.Diff(rev.Document, head.Document))}
				if !in.Contents {
					dropDiffValues(&out.Diff)
				}
				// shortcut: reads the newest envs.history.deployment_scan deployments; older revisions of a busy environment may show none. Upgrade: a store filter by revision.
				deps, err := ops.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID}, store.Page{Limit: setHistoryDeployScan.Get(s.cfg, config.Instance)})
				if err != nil {
					return err
				}
				for _, d := range deps.Items { // newest first: the first per resource at or before the revision wins
					if _, seen := out.Deployments[d.ResourceID]; !seen && d.Revision <= rev.Number && rev.Document.Resources[d.ResourceID] != nil {
						out.Deployments[d.ResourceID] = deploymentView(d)
					}
				}
				return nil
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *HistoryPoint }{out}, nil
		})

	type cmpIn struct {
		ID   string `path:"id"`
		From int64  `query:"from" required:"true" minimum:"1"`
		To   int64  `query:"to" minimum:"0" doc:"0 = the head."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "compare-history", Method: http.MethodGet, Path: "/v1/environments/{id}/history/compare", Tags: tags,
		Summary: "Compare two revisions", Description: "Resource by resource, field by field; variable values masked."},
		func(ctx context.Context, in *cmpIn) (*struct{ Body domain.DocumentDiff }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var diff domain.DocumentDiff
			err = s.st.Read(ctx, func(ops store.Ops) error {
				a, err := ops.GetRevision(ctx, e.ID, in.From)
				if err != nil {
					return err
				}
				b, err := ops.GetRevision(ctx, e.ID, in.To)
				if err != nil {
					return err
				}
				diff = envs.RedactDiff(domain.Diff(a.Document, b.Document))
				return nil
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body domain.DocumentDiff }{diff}, nil
		})

	type previewIn struct {
		ID     string `path:"id"`
		Number int64  `path:"number" minimum:"1"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "preview-history-restore", Method: http.MethodGet, Path: "/v1/environments/{id}/history/{number}/restore", Tags: tags,
		Summary: "What restoring a revision would stage", Description: "Compared with your draft (or the head)."},
		func(ctx context.Context, in *previewIn) (*struct{ Body *RestorePlan }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var plan *RestorePlan
			err = s.st.Read(ctx, func(ops store.Ops) error {
				plan, _, err = s.restorePlan(ctx, ops, p.User.ID, e, in.Number)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *RestorePlan }{plan}, nil
		})

	type restoreIn struct {
		ID     string `path:"id"`
		Number int64  `path:"number" minimum:"1"`
		Body   struct {
			Confirm string `json:"confirm,omitempty" doc:"The environment's name; required when restoring removes resources."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "restore-history", Method: http.MethodPost, Path: "/v1/environments/{id}/history/{number}/restore", Tags: tags,
		Summary: "Restore configuration to a revision",
		Description: "Stages the difference between your draft (or the head) and that revision into your draft: a normal changeset you review, apply and deploy. " +
			"Nothing changes until then; history is never rewritten. Configuration only: nothing that is in a volume changes, and each resource keeps the volume it has today where going back in time (start-time-travel) took the one of then out of use. One that somebody exchanged or took off since comes back: the preview has the names in swapped, and in empty what may be without its data. To go back with the data, look at plan-time-travel first. Returns the draft (204 when already equal)."},
		func(ctx context.Context, in *restoreIn) (*changesetOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, prj, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var v *ChangesetView
			var plan *RestorePlan
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var patches []domain.Patch
				plan, patches, err = s.restorePlan(ctx, tx, p.User.ID, e, in.Number)
				if err != nil {
					return err
				}
				if len(plan.Removes) > 0 && in.Body.Confirm != e.Name {
					return confirmRequired(fmt.Sprintf("Restoring revision %d removes %s from “%s” once deployed (with their data), which", in.Number, strings.Join(plan.Removes, ", "), e.Name),
						fmt.Sprintf(`"confirm": %q (the environment name)`, e.Name))
				}
				cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
				if err != nil {
					return err
				}
				draft, clash := cs.ID, (*domain.ConflictError)(nil)
				if cs, err = tx.RebaseChangeset(ctx, draft); errors.As(err, &clash) { // nothing of it is left after this anyway
					if err = tx.DiscardChangeset(ctx, draft); err == nil {
						cs, err = tx.OpenChangeset(ctx, e.ID, p.User.ID)
					}
				}
				if err != nil {
					return err
				}
				for _, pt := range patches {
					if cs, err = tx.AddPatch(ctx, cs.ID, pt); err != nil {
						return err
					}
				}
				if len(cs.Patches) == 0 {
					return tx.DiscardChangeset(ctx, cs.ID)
				}
				msg := fmt.Sprintf("Restore configuration to revision %d", in.Number)
				if cs.Message == "" {
					if err := tx.SetChangesetMessage(ctx, cs.ID, msg); err != nil {
						return err
					}
					cs.Message = msg
				}
				if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: "environment.history_restore", EnvironmentID: e.ID,
					Text: fmt.Sprintf("Staged a restore of %s to revision %d", e.Name, in.Number), Message: fmt.Sprintf("%d resources change", len(plan.Diff.Resources))})); err != nil {
					return err
				}
				v, err = s.publishDraft(ctx, tx, e, cs)
				return err
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditQuiet(ctx, audit.Entry{Action: "environment.history_restore_staged", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: prj.WorkspaceID, ProjectID: e.ProjectID, Meta: map[string]any{"revision": in.Number, "removes": plan.Removes}})
			return csOut(v), nil
		})
}

// restorePlan compares what the caller sees (their draft on the head, else the
// head) with a revision, and returns the patches that make it so. What data
// there is, the head says: what a draft deletes is still there.
func (s *Server) restorePlan(ctx context.Context, ops store.Ops, userID string, e *domain.Environment, number int64) (*RestorePlan, []domain.Patch, error) {
	old, err := ops.GetRevision(ctx, e.ID, number)
	if err != nil {
		return nil, nil, err
	}
	head, err := ops.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, nil, err
	}
	target := head.Document
	drafts, err := ops.ListChangesets(ctx, e.ID, domain.ChangesetDraft)
	if err != nil {
		return nil, nil, err
	}
	for _, cs := range drafts {
		if cs.AuthorID != userID || len(cs.Patches) == 0 {
			continue
		}
		base, err := ops.GetRevision(ctx, e.ID, cs.BaseRevision)
		if err != nil {
			return nil, nil, err
		}
		var clash *domain.ConflictError
		if target, err = domain.Rebase(base.Document, head.Document, head.Number, cs.Patches); errors.As(err, &clash) {
			target = head.Document
		} else if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
		}
	}
	doc, swapped, err := timetravel.Restore(ctx, ops, e.ID, old, head.Document)
	if err != nil {
		return nil, nil, err
	}
	doc.KeepTokens(target) // the store would (AppendRevision); the draft shows no change that does not happen
	diff := domain.Diff(target, doc)
	plan := &RestorePlan{Revision: number, Diff: envs.RedactDiff(diff), Removes: []string{}, Swapped: swapped, Empty: []string{}}
	for _, r := range diff.Resources {
		if r.Change == domain.ResourceAdded && r.Kind == domain.KindVM {
			lost, err := s.deploy.VMLost(ctx, ops, e.ID, r.ID)
			if err != nil {
				return nil, nil, err
			}
			if lost {
				plan.Empty = append(plan.Empty, r.Name)
			}
			continue
		}
		switch {
		case r.Change == domain.ResourceRemoved:
			plan.Removes = append(plan.Removes, r.Name)
		case r.Change == domain.ResourceAdded && (r.Kind == domain.KindDatabase && !hasData(head.Document, doc.Resources[r.ID]) || r.Kind == domain.KindVolume && head.Document.Resources[r.ID] == nil):
			plan.Empty = append(plan.Empty, r.Name)
		}
	}
	sort.Strings(plan.Removes)
	sort.Strings(plan.Empty)
	return plan, domain.PatchesBetween(target, doc), nil
}

// hasData says that all volumes of what comes back are still in now: only the resource was deleted.
func hasData(now *domain.Document, r *domain.Resource) bool {
	return len(r.Volumes) > 0 && !slices.ContainsFunc(r.Volumes, func(v domain.VolumeAttachment) bool { return now.Resources[v.Volume] == nil })
}

func historyEntry(r *domain.Revision, names map[string]string, head int64) HistoryEntry {
	return HistoryEntry{Number: r.Number, Message: r.Message, AuthorID: r.AuthorID, Author: names[r.AuthorID], CreatedAt: r.CreatedAt, Head: r.Number == head}
}

// authorNames resolves revision authors in one query.
func (s *Server) authorNames(ctx context.Context, revs ...*domain.Revision) (map[string]string, error) {
	var ids []string
	for _, r := range revs {
		if r.AuthorID != "" {
			ids = append(ids, r.AuthorID)
		}
	}
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	users, err := s.st.GetUsers(ctx, ids)
	if err != nil {
		return nil, err
	}
	for id, u := range users {
		out[id] = u.Name
	}
	return out, nil
}

// dropDiffValues leaves the names of the changed fields.
func dropDiffValues(d *domain.DocumentDiff) {
	drop := func(l []domain.FieldChange) {
		for i := range l {
			l[i].Before, l[i].After = nil, nil
		}
	}
	for i := range d.Resources {
		drop(d.Resources[i].Fields)
	}
	drop(d.Fields)
}

// dropContents takes the text of files and the code of functions out of doc, which is a copy of the caller's own.
func dropContents(doc *domain.Document) {
	for _, r := range doc.Resources {
		for i := range r.Files {
			r.Files[i].Content = ""
		}
		if r.Kind == domain.KindFunction {
			sp := functions.Of(r)
			for i := range sp.Files {
				sp.Files[i].Content = ""
			}
			_ = functions.Put(r, sp) // it was read from r, so it can be written there
		}
	}
	for name, f := range doc.SharedFiles {
		f.Content = ""
		doc.SharedFiles[name] = f
	}
}
