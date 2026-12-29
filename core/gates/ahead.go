package gates

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Asked before instead of while. A Postgres upgrade (D364) stops the database
// first and deploys then, and so does going back in time (D379): a deployment
// that waits for an approval or for a window to open would keep it stopped for
// hours. So the gates are asked before anything stops (Ahead), and what is
// deployed afterwards does not ask (Let).

// Ahead says whether p may start work in e now whose deployment, by hand, may
// not wait. destructive: it deletes resources. An error is a problem that says
// what holds it and what to do.
func (g *Gates) Ahead(ctx context.Context, p *auth.Principal, e *domain.Environment, proj *domain.Project, destructive bool) error {
	if g == nil {
		return nil // servers built without routes (unit tests)
	}
	if err := g.MayStart(ctx, e.ID, deploy.TriggerManual); err != nil {
		return err
	}
	pol, err := g.policies(ctx, g.o.Store, e, proj.WorkspaceID)
	if err != nil {
		return err
	}
	a := pol.Approval
	if !a.Needs(deploy.TriggerManual) || a.DestructiveOnly && !destructive {
		return nil
	}
	ok, self, err := g.CanDecide(ctx, p, e, proj)
	if err != nil || ok && self && a.required() == 1 {
		return err
	}
	return problem(http.StatusConflict, "approval_required", "Deploys here need approval",
		fmt.Sprintf("“%s” asks for approval of deploys, and this can't wait for one: what it stops would be down all the while. "+
			"Someone who may approve can start it when Deploy gates › Approval lets people approve their own deploys and one approval is enough. Change that for as long as this takes.", e.Name))
}

// Let lets a deployment go past approvals, windows and dependencies, which
// Ahead asked for or which it had before. Call it in the transaction that makes it.
func (g *Gates) Let(ctx context.Context, tx store.Tx, envID, depID, by, reason string) error {
	raw, err := json.Marshal(Override{DeploymentID: depID, UserID: by, Reason: reason, At: time.Now().UTC(), Dependencies: true})
	if err != nil {
		return err
	}
	return tx.PutRecord(ctx, &store.Record{Kind: KindOverride, ID: depID, Scope: "environment", ScopeID: envID, Data: raw})
}
