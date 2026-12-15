package gates

// Approve from GitHub needs the GitHub App permission "checks: write". Apps
// created before Kild asked for it (and their installations) lack it, and
// GitHub's API cannot add a permission to an existing App: its owner adds it
// on the App's permissions page, then every installation accepts it
// (https://docs.github.com/en/apps/maintaining-github-apps/modifying-a-github-app-registration).
// The source provider reports what is granted (GetCapabilities with
// include_access, from GET /app and the App's installations); Kild caches it
// per source instance for gates.github.access_recheck, re-asks at once when
// the forge says it changed (GitHub's installation webhook, action
// new_permissions_accepted:
// https://docs.github.com/en/webhooks/webhook-events-and-payloads#installation)
// or someone presses Check again, and announces every change as
// source.access on the instance topic.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/envs"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

var SetAccessRecheck = config.NewDuration("gates.github.access_recheck", 15*time.Minute, config.GroupOf("Deploy gates"), config.UnitOf("ms"),
	config.Range(10_000, 7*24*3_600_000),
	config.Desc("GitHub: permission re-check", "How long Kild trusts what it last read about each GitHub App's checks: write permission, which approve-from-GitHub needs. "+
		"An installation accepting new permissions (webhook) and Check again re-check at once."))

// Pending steps of SourceAccess.
const (
	PendingApp           = "app"           // the App's owner adds the permission
	PendingInstallations = "installations" // installations accept it
)

// SourceAccess says whether a source provider's forge lets Kild put approval
// checks (Approve and Reject buttons) on commits, and what is left to do.
type SourceAccess struct {
	InstanceID     string               `json:"instanceId"`
	AppName        string               `json:"appName"`
	Permission     string               `json:"permission" doc:"What approval checks need, as the forge names it (GitHub: checks: write)."`
	Ready          bool                 `json:"ready" doc:"Approval checks work: the App has the permission and every active installation accepted it."`
	Pending        string               `json:"pending" enum:"app,installations," doc:"The step left: app (its owner adds the permission on GitHub), installations (each accepts it), or empty."`
	AppGranted     bool                 `json:"appGranted" doc:"Step 1: the App has the permission."`
	AppSettingsURL string               `json:"appSettingsUrl" doc:"Where the App's owner adds the permission (step 1)."`
	Installations  []InstallationAccess `json:"installations" doc:"Step 2, one per installation."`
	Help           string               `json:"help,omitempty" doc:"When not ready: what is wrong, why, and the steps that fix it."`
	Error          string               `json:"error,omitempty" doc:"The forge could not be asked: what happened, why and the fix."`
	CheckedAt      time.Time            `json:"checkedAt"`
}

// InstallationAccess is one account or organization the App is installed on.
type InstallationAccess struct {
	ID           string `json:"id"`
	Account      string `json:"account"`
	Organization bool   `json:"organization"`
	Granted      bool   `json:"granted" doc:"It accepted the permission."`
	Suspended    bool   `json:"suspended" doc:"Suspended installations do not count."`
	SettingsURL  string `json:"settingsUrl" doc:"Where an owner of the account accepts new permissions (step 2)."`
}

type accessEntry struct {
	a  *SourceAccess // nil: the provider reports nothing (assumed fine)
	at time.Time
}

type accessCache struct {
	mu sync.Mutex
	m  map[string]accessEntry
}

func fromProto(inst string, p *sourcev1.ApprovalChecksAccess) *SourceAccess {
	a := &SourceAccess{InstanceID: inst, AppName: p.AppName, Permission: p.Permission, AppGranted: p.AppGranted, AppSettingsURL: p.AppSettingsUrl,
		Error: p.Error, Installations: []InstallationAccess{}, CheckedAt: time.Now().UTC().Truncate(time.Millisecond)}
	for _, in := range p.Installations {
		a.Installations = append(a.Installations, InstallationAccess{ID: in.Id, Account: in.Account, Organization: in.Organization, Granted: in.Granted,
			Suspended: in.Suspended, SettingsURL: in.SettingsUrl})
	}
	switch {
	case a.Error != "":
	case !a.AppGranted:
		a.Pending = PendingApp
	case len(a.waiting()) > 0:
		a.Pending = PendingInstallations
	default:
		a.Ready = true
	}
	a.Help = accessHelp(a)
	return a
}

// waiting is the active installations that have not accepted the permission.
func (a *SourceAccess) waiting() []InstallationAccess {
	var out []InstallationAccess
	for _, in := range a.Installations {
		if !in.Granted && !in.Suspended {
			out = append(out, in)
		}
	}
	return out
}

// accessHelp is the message for a missing permission: what, why, and the steps.
func accessHelp(a *SourceAccess) string {
	if a.Pending == "" {
		return ""
	}
	name := a.AppName
	if name == "" {
		name = "Kild's GitHub App"
	} else {
		name = "the GitHub App “" + name + "”"
	}
	accept := []string{}
	for _, in := range a.waiting() {
		accept = append(accept, fmt.Sprintf("%s at %s", in.Account, in.SettingsURL))
	}
	acceptText := "each account it is installed on accepts the new permission (its settings page under Settings › Applications › Installed GitHub Apps; GitHub also e-mails its owners a request)"
	if len(accept) > 0 {
		acceptText = "an owner of each account it is installed on accepts the new permission: " + strings.Join(accept, "; ")
	}
	again := " Then press Check again in Settings › Sources, or run `kild sources --check`; the buttons appear on waiting commits by themselves. Meanwhile deploys still wait for approval in Kild (Change requests, or `kild approve <request id>`)."
	if a.Pending == PendingApp {
		return fmt.Sprintf("GitHub can't show Approve and Reject buttons: %s lacks the %q permission. Why: Apps created before Kild added approve-from-GitHub don't have it, and GitHub's API can't add a permission to an existing App. "+
			"Fix, on GitHub: 1. The App's owner opens %s, sets Repository permissions › Checks to “Read and write” and saves. 2. Then %s.%s",
			name, a.Permission, a.AppSettingsURL, acceptText, again)
	}
	return fmt.Sprintf("GitHub can't show Approve and Reject buttons yet: %s has the %q permission, but not every installation accepted it (new permissions only take effect once accepted). "+
		"Fix, on GitHub: %s.%s", name, a.Permission, acceptText, again)
}

// Access is what a source instance's forge granted for approval checks:
// cached for gates.github.access_recheck unless refresh. nil, nil: the
// provider does not do approval checks or cannot tell (assume they work).
func (g *Gates) Access(ctx context.Context, inst string, refresh bool) (*SourceAccess, error) {
	if !refresh {
		g.acc.mu.Lock()
		e, ok := g.acc.m[inst]
		g.acc.mu.Unlock()
		if ok && time.Since(e.at) < SetAccessRecheck.Get(g.o.Config, config.Instance) {
			return e.a, nil
		}
	}
	if g.o.Source == nil {
		return nil, nil
	}
	c, err := g.o.Source(inst)
	if err != nil {
		return nil, err
	}
	res, err := c.GetCapabilities(ctx, connect.NewRequest(&sourcev1.GetCapabilitiesRequest{IncludeAccess: true}))
	if err != nil {
		return nil, err
	}
	var a *SourceAccess
	if p := res.Msg.GetApprovalChecksAccess(); p != nil && res.Msg.GetCapabilities().GetApprovalChecks() {
		a = fromProto(inst, p)
	}
	g.acc.mu.Lock()
	prev, had := g.acc.m[inst]
	if g.acc.m == nil {
		g.acc.m = map[string]accessEntry{}
	}
	g.acc.m[inst] = accessEntry{a: a, at: time.Now()}
	g.acc.mu.Unlock()
	if a == nil || had && sameAccess(prev.a, a) {
		return a, nil
	}
	if err := g.o.Store.Tx(ctx, func(tx store.Tx) error {
		return tx.Emit(store.NewEvent(ctx, domain.TopicInstance, "source.access", inst, a))
	}); err != nil {
		g.log.Warn("announcing a source's approval-check access", "source", inst, "err", err)
	}
	if a.Ready && had && prev.a != nil && !prev.a.Ready {
		g.reReport(ctx, inst)
	}
	return a, nil
}

// AllAccess is Access for every source instance that reports it.
func (g *Gates) AllAccess(ctx context.Context, refresh bool) []*SourceAccess {
	out := []*SourceAccess{}
	if g == nil || g.o.Sources == nil {
		return out
	}
	insts, err := g.o.Sources(ctx)
	if err != nil {
		return out
	}
	for _, inst := range insts {
		a, err := g.Access(ctx, inst, refresh)
		if err != nil {
			g.log.Debug("source access not read", "source", inst, "err", err)
			continue
		}
		if a != nil {
			out = append(out, a)
		}
	}
	return out
}

// AccessChanged handles EVENT_TYPE_ACCESS_CHANGED: read the forge again now.
func (g *Gates) AccessChanged(ctx context.Context, inst string, _ *sourcev1.SourceEvent) error {
	_, err := g.Access(ctx, inst, true)
	return err
}

func sameAccess(a, b *SourceAccess) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.CheckedAt, y.CheckedAt = time.Time{}, time.Time{}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

// reReport puts the approval checks of open deploy approvals from inst back
// once its permission arrived (their earlier reports were refused). One query
// for the waiting deployments, then one per environment: it runs only when
// access changes.
func (g *Gates) reReport(ctx context.Context, inst string) {
	l, err := g.o.Store.ListDeployments(ctx, store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployWaiting}},
		store.Page{Limit: SetRecheckBatch.Get(g.o.Config, config.Instance)})
	if err != nil {
		g.log.Warn("re-reporting approval checks", "source", inst, "err", err)
		return
	}
	seen := map[string]bool{}
	for _, d := range l.Items {
		if seen[d.EnvironmentID] {
			continue
		}
		seen[d.EnvironmentID] = true
		e, err := g.o.Store.GetEnvironment(ctx, d.EnvironmentID)
		if err != nil {
			continue
		}
		proj, err := g.o.Store.GetProject(ctx, e.ProjectID)
		if err != nil || !SetGitHubApprovals.Get(g.o.Config, chainOf(e, proj.WorkspaceID)) {
			continue
		}
		list, err := envs.ListRequests(ctx, g.o.Store, e.ID, envs.RequestOpen)
		if err != nil {
			continue
		}
		for _, r := range list {
			if r.Kind != envs.KindDeploy || r.Source != inst {
				continue
			}
			if _, err := jobs.Enqueue(ctx, g.o.Store, g.o.Config, JobReport, reportArgs{RequestID: r.ID}, jobs.UniqueKey("gates.report:"+r.ID+":access")); err != nil {
				g.log.Warn("re-reporting an approval check", "request", r.ID, "err", err)
			}
		}
	}
}

// GitHubApprovalsAnywhere reports whether approve-from-GitHub
// (gates.github.approvals) is on for any project, so the doctor warns about a
// missing permission only when someone uses it. Every project page, then one
// query for all their overrides.
func (g *Gates) GitHubApprovalsAnywhere(ctx context.Context) (bool, error) {
	var projects []*domain.Project
	for after := ""; ; {
		page, err := g.o.Store.ListProjects(ctx, store.ProjectFilter{}, store.Page{After: after, Limit: 500})
		if err != nil {
			return false, err
		}
		projects = append(projects, page.Items...)
		if after = page.Next; after == "" {
			break
		}
	}
	chain := func(p *domain.Project) config.Chain {
		c := config.Chain{{Scope: config.ScopeInstance}}
		if p.WorkspaceID != "" {
			c = append(c, config.Ref{Scope: config.ScopeWorkspace, ID: p.WorkspaceID})
		}
		return append(c, config.Ref{Scope: config.ScopeProject, ID: p.ID})
	}
	refs := []config.Ref{{Scope: config.ScopeInstance}}
	for _, p := range projects {
		refs = append(refs, chain(p)[1:]...)
	}
	g.o.Config.Warm(refs)
	for _, p := range projects {
		if SetGitHubApprovals.Get(g.o.Config, chain(p)) {
			return true, nil
		}
	}
	return false, nil
}
