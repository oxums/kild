package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/activity"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/store"
)

// Changes by impact (D74, impact.go): staging a change that needs nothing
// applies it at once, and applying deploys only what needs it.

var (
	changeScopes = config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	setInstantApply = config.NewBool("envs.changes.instant_apply", true, changeScopes, config.GroupOf("Changes"),
		config.Desc("Apply instant changes at once", "Changes that need no restart (a service's icon, a name that keeps its hostname, router rules, update and CI options) are applied as soon as they are staged, as a revision of their own. Off: they wait in the draft like every other change."))
	setInstantSkipsApproval = config.NewBool("envs.changes.instant_skips_approval", false, changeScopes, config.GroupOf("Changes"), config.IsDangerous(),
		config.Desc("Instant changes skip approval", "On environments that require approval, changes that need no restart are applied at once too, without a change request. Off: they wait for approval like the rest (members who manage the environment still apply them at once)."))
)

// instantApply reports whether none-impact changes p stages in e apply at once.
func (s *Server) instantApply(ctx context.Context, p *auth.Principal, e *domain.Environment) bool {
	if !authz.CanApply(p) { // stage-only credentials never apply anything (D99)
		return false
	}
	ch := s.envChain(ctx, e)
	if !setInstantApply.Get(s.cfg, ch) {
		return false
	}
	if !envs.NeedsApproval(e) || setInstantSkipsApproval.Get(s.cfg, ch) {
		return true
	}
	return s.approvalGate(ctx, p, e) == nil // members who manage it apply directly anyway
}

// stageInstant applies the draft's none-impact fields as a revision of their
// own, then moves the draft onto that revision (or, when someone else's change
// clashes with it, takes the applied fields out of the draft). A field
// someone else changed since the draft's base stays staged: apply reports
// the conflict. Returns the new revision, nil when nothing was applied.
func (s *Server) stageInstant(ctx context.Context, tx store.Tx, p *auth.Principal, e *domain.Environment, cs *domain.Changeset) (*domain.Changeset, *domain.Revision, error) {
	base, err := tx.GetRevision(ctx, e.ID, cs.BaseRevision)
	if err != nil {
		return nil, nil, err
	}
	draft, err := domain.ApplyPatches(base.Document, cs.Patches)
	if err != nil {
		return nil, nil, err
	}
	head, err := tx.GetRevision(ctx, e.ID, 0)
	if err != nil {
		return nil, nil, err
	}
	doc := head.Document.Clone()
	applied := map[string][]string{} // resource id → pointers applied
	var what []string
	for _, rd := range domain.Diff(base.Document, draft).Resources {
		hr := head.Document.Resources[rd.ID]
		if rd.Change != domain.ResourceChanged || hr == nil {
			continue
		}
		bj, dj, hj := jsonValue(base.Document.Resources[rd.ID]), jsonValue(draft.Resources[rd.ID]), jsonValue(hr)
		for _, f := range rd.Fields {
			ui, ptr := uiPathOf(f.Path)
			if slices.Contains(applied[rd.ID], ptr) || fieldImpact(base.Document, draft, rd.ID, ui) != ImpactNone {
				continue
			}
			bv, _ := atPointer(bj, ptr)
			hv, _ := atPointer(hj, ptr)
			dv, set := atPointer(dj, ptr)
			if !reflect.DeepEqual(bv, hv) && !reflect.DeepEqual(hv, dv) {
				continue // changed meanwhile: left for apply to report
			}
			if name, ok := dv.(string); ui == "name" && ok && uniqueName(head.Document, name, rd.ID) != nil {
				continue
			}
			setAt(hj, ptr, dv, set)
			applied[rd.ID] = append(applied[rd.ID], ptr)
			what = append(what, rd.Name+": "+summarize(ui, bv, dv))
		}
		if len(applied[rd.ID]) > 0 {
			var r domain.Resource
			if err := json.Unmarshal(mustJSON(hj), &r); err != nil {
				return nil, nil, err
			}
			doc.Resources[rd.ID] = &r
		}
	}
	if len(what) == 0 {
		return cs, nil, nil
	}
	msg := "Applied at once: " + strings.Join(what, "; ")
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:199]) + "…"
	}
	rev, err := tx.AppendRevision(ctx, e.ID, head.Number, doc, msg)
	if err != nil {
		return nil, nil, err
	}
	if rev, err = s.haEdited(ctx, tx, e.ID, head.Document, rev); err != nil { // D360
		return nil, nil, err
	}
	if err := s.emitRevision(ctx, tx, p, e, head.Document, rev); err != nil {
		return nil, nil, err
	}
	if err := tx.Emit(activity.Event(ctx, e.ProjectID, activity.Entry{Kind: activity.ChangesApplied, EnvironmentID: e.ID, Revision: rev.Number,
		Text: fmt.Sprintf("Applied %d change(s) that need no restart at once, as revision %d", len(what), rev.Number), Message: msg})); err != nil {
		return nil, nil, err
	}
	// Move the draft onto the new head, so its base already holds what was
	// applied: otherwise a later delete or edit of the same resource would
	// clash with this revision at apply (a change of our own).
	if rebased, err := tx.RebaseChangeset(ctx, cs.ID); err == nil {
		return rebased, rev, nil
	} else if ce := (*domain.ConflictError)(nil); !errors.As(err, &ce) {
		return nil, nil, err
	}
	// Someone else's change clashes with the draft: keep its base and take
	// the applied fields out of it (back to their base values).
	for _, id := range sortedKeys(applied) {
		bj, dj := jsonValue(base.Document.Resources[id]), jsonValue(draft.Resources[id])
		for _, ptr := range applied[id] {
			bv, ok := atPointer(bj, ptr)
			setAt(dj, ptr, bv, ok)
		}
		if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: id, Op: domain.PatchPut, Value: mustJSON(dj)}); err != nil {
			return nil, nil, err
		}
	}
	return cs, rev, nil
}

// setAt sets the value at ptr in a decoded JSON object, or removes it when !set.
func setAt(v any, ptr string, val any, set bool) {
	m, _ := v.(map[string]any)
	parts := strings.Split(strings.TrimPrefix(ptr, "/"), "/")
	for i, p := range parts {
		if m == nil {
			return
		}
		p = strings.NewReplacer("~1", "/", "~0", "~").Replace(p)
		if i == len(parts)-1 {
			if set {
				m[p] = val
			} else {
				delete(m, p)
			}
			return
		}
		next, _ := m[p].(map[string]any)
		if next == nil && set {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
}

// deployChanges starts what a revision changed, by impact: removed resources
// stop, changes that need nothing start nothing, changes that need only new
// processes run the serving image again with the new settings (no build),
// the rest deploy. One query for the serving deployments, only when needed.
func (s *Server) deployChanges(ctx context.Context, tx store.Tx, e *domain.Environment, before *domain.Document, rev *domain.Revision, title string) ([]DeploymentView, error) {
	out := []DeploymentView{}
	var serving map[string]*domain.Deployment
	diff := deployDiff(before, rev.Document).Resources // + services mounting a changed shared file
	var deleted []string
	for _, rd := range diff {
		if rd.Change == domain.ResourceRemoved && rd.Kind != domain.KindVolume && (before.Resources[rd.ID].HA == nil || before.Resources[rd.ID].HA.Of == "") { // what a group is made of goes with its database
			deleted = append(deleted, rd.Name)
		}
	}
	for _, rd := range diff {
		r := rev.Document.Resources[rd.ID]
		switch {
		case rd.Change == domain.ResourceRemoved:
			if err := s.deploy.Teardown(ctx, tx, e.ID, rd.ID); err != nil {
				return nil, err
			}
		case r != nil && deployable(r.Kind):
			impact := resourceImpact(domain.HARunning(before), domain.HARunning(rev.Document), rd)
			if impact == ImpactNone || (rd.Change == domain.ResourceAdded && staticAwaitsUpload(r)) {
				continue
			}
			req := deploy.Request{Env: e, Doc: rev.Document, Revision: rev.Number, Resource: rd.ID, Title: title, Deleted: deleted}
			if impact == ImpactRestart {
				if serving == nil {
					var err error
					if serving, err = tx.ServingDeployments(ctx, e.ID); err != nil {
						return nil, err
					}
				}
				req.Reuse = serving[rd.ID] // nil (nothing serving): a full deploy
			}
			if r.InHA() && s.pgha != nil { // its members start anew one after the other
				if rest, err := s.pgha.Roll(ctx, tx, rev.Document, []string{rd.ID}); err != nil {
					return nil, err
				} else if len(rest) == 0 {
					continue
				}
			}
			d, err := s.deployRequest(ctx, tx, req)
			if err != nil {
				return nil, err
			}
			out = append(out, deploymentView(d))
		}
	}
	return out, nil
}
