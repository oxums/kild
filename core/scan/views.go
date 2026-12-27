package scan

import (
	"context"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// StateNone means the deployment's image was never scanned (scanning was
// off, or it never reached Deploying). Never shown as clean.
const StateNone State = "none"

// DeploymentScan is a deployment's Security section.
type DeploymentScan struct {
	Enabled   bool              `json:"enabled" doc:"scan.enabled."`
	Policy    string            `json:"policy" enum:"ignore,warn,block" doc:"scan.policy for the project."`
	Severity  string            `json:"severity" enum:"critical,high,medium,low" doc:"scan.policy.severity for the project."`
	State     State             `json:"state" enum:"none,queued,scanning,done,empty,unavailable,skipped,failed"`
	Problem   *Problem          `json:"problem,omitempty" doc:"Why there is no result: what, why, the fix."`
	Report    *Report           `json:"report,omitempty"`
	Effective Counts            `json:"effective" doc:"Counts with the project's active ignores left out."`
	Flagged   int               `json:"flagged" doc:"Findings at or above the policy severity, after ignores."`
	Ignored   map[string]Ignore `json:"ignored" doc:"Active ignores by vulnerability id."`
	DBStale   bool              `json:"dbStale" doc:"The database it was matched against is older than scan.db.max_age_warn."`
}

// View is deployment d's scan, as its Security section shows it.
func (s *Service) View(ctx context.Context, d *domain.Deployment, projectID string) (*DeploymentScan, error) {
	chain := s.chain(ctx, projectID)
	v := &DeploymentScan{Enabled: SetEnabled.Get(s.o.Config, config.Instance), Policy: SetPolicy.Get(s.o.Config, chain),
		Severity: SetSeverity.Get(s.o.Config, chain), State: StateNone, Ignored: map[string]Ignore{}}
	if v.Problem = machine(d); v.Problem != nil {
		return v, nil
	}
	u, err := s.UseOf(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		v.Problem = &Problem{What: "this image was not scanned", Why: "scanning was off, or the deployment did not get as far as deploying",
			Fix: "turn on scanning (Settings › Image scanning, or kild config set scan.enabled true), then: kild scan run " + d.ID}
		if v.Enabled {
			v.Problem.Fix = "kild scan run " + d.ID
		}
		return v, nil
	}
	rep, err := s.Get(ctx, u.ReportID)
	if err != nil || rep == nil {
		return v, err
	}
	ignores, err := s.Ignores(ctx, projectID)
	if err != nil {
		return nil, err
	}
	now := s.o.Now()
	v.Effective, v.Ignored = Effective(rep, ignores, now)
	v.Flagged = v.Effective.AtOrAbove(v.Severity)
	v.State, v.Problem = rep.State, rep.Problem
	v.DBStale = !rep.DBBuilt.IsZero() && now.Sub(rep.DBBuilt) > SetDBMaxAge.Get(s.o.Config, config.Instance)
	for id := range v.Ignored {
		if _, ok := rep.Vulns[id]; !ok {
			delete(v.Ignored, id) // only the ignores this report needs
		}
	}
	rep.Vulns = nil // the per-id totals only feed the counts above
	v.Report = rep
	return v, nil
}

// ServiceScan is a service card's shield.
type ServiceScan struct {
	ResourceID   string `json:"resourceId"`
	DeploymentID string `json:"deploymentId"`
	State        State  `json:"state" enum:"none,queued,scanning,done,empty,unavailable,skipped,failed"`
	Counts       Counts `json:"counts" doc:"After the project's active ignores."`
	Flagged      int    `json:"flagged" doc:"Findings at or above the policy severity after ignores: the card shows a shield above 0."`
}

// EnvironmentScan is the scan state of everything an environment runs.
type EnvironmentScan struct {
	Enabled  bool          `json:"enabled"`
	Policy   string        `json:"policy" enum:"ignore,warn,block"`
	Severity string        `json:"severity" enum:"critical,high,medium,low"`
	Services []ServiceScan `json:"services"`
}

// Environment summarizes what environment envID runs, in four queries
// (deployments, uses, reports, ignores) whatever the number of services.
func (s *Service) Environment(ctx context.Context, envID, projectID string) (*EnvironmentScan, error) {
	chain := s.chain(ctx, projectID)
	out := &EnvironmentScan{Enabled: SetEnabled.Get(s.o.Config, config.Instance), Policy: SetPolicy.Get(s.o.Config, chain),
		Severity: SetSeverity.Get(s.o.Config, chain), Services: []ServiceScan{}}
	l, err := s.o.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping, domain.DeployPaused}}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(l.Items))
	for i, d := range l.Items {
		ids[i] = d.ID
	}
	uses, err := s.UsesOf(ctx, ids)
	if err != nil {
		return nil, err
	}
	var repIDs []string
	for _, u := range uses {
		repIDs = append(repIDs, u.ReportID)
	}
	reps, err := s.Reports(ctx, repIDs)
	if err != nil {
		return nil, err
	}
	ignores, err := s.Ignores(ctx, projectID)
	if err != nil {
		return nil, err
	}
	now := s.o.Now()
	seen := map[string]bool{}
	for _, d := range l.Items { // newest first: one row per service
		if seen[d.ResourceID] || machine(d) != nil {
			continue
		}
		seen[d.ResourceID] = true
		row := ServiceScan{ResourceID: d.ResourceID, DeploymentID: d.ID, State: StateNone}
		if u := uses[d.ID]; u != nil {
			if r := reps[u.ReportID]; r != nil {
				row.State = r.State
				row.Counts, _ = Effective(r, ignores, now)
				row.Flagged = row.Counts.AtOrAbove(out.Severity)
			}
		}
		out.Services = append(out.Services, row)
	}
	return out, nil
}
