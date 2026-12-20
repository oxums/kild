package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Ignore silences one vulnerability id in a project until it expires
// (Dependabot's dismissal: a reason is required; here an expiry too, so an
// ignore is re-judged instead of forgotten).
type Ignore struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Vuln      string    `json:"vuln" doc:"The vulnerability id (CVE-…, GHSA-…)."`
	Reason    string    `json:"reason" enum:"not_used,tolerable_risk,inaccurate,fix_started,no_bandwidth"`
	Note      string    `json:"note,omitempty" maxLength:"280"`
	Expires   time.Time `json:"expires"`
	By        string    `json:"by"`
	ByName    string    `json:"byName,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// Reasons an ignore may give (Dependabot's dismissal reasons).
var Reasons = []string{"not_used", "tolerable_risk", "inaccurate", "fix_started", "no_bandwidth"}

// Active reports whether the ignore still applies at now.
func (i Ignore) Active(now time.Time) bool { return now.Before(i.Expires) }

// Ignores lists a project's ignores (expired ones too, to show them), one query.
func (s *Service) Ignores(ctx context.Context, projectID string) ([]Ignore, error) {
	var out []Ignore
	after := ""
	for {
		l, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: KindIgnore, Scope: "project", ScopeIDs: []string{projectID}}, store.Page{After: after, Limit: 1000})
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var ig Ignore
			if json.Unmarshal(r.Data, &ig) == nil {
				ig.ID = r.ID
				out = append(out, ig)
			}
		}
		if l.Next == "" {
			break
		}
		after = l.Next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Expires.After(out[j].Expires) })
	return out, nil
}

// AddIgnore stores an ignore after checking it.
func (s *Service) AddIgnore(ctx context.Context, ig Ignore) (*Ignore, error) {
	ig.Vuln, ig.Reason, ig.Note = strings.TrimSpace(ig.Vuln), strings.TrimSpace(ig.Reason), strings.TrimSpace(ig.Note)
	now := s.o.Now()
	switch {
	case ig.Vuln == "":
		return nil, &Problem{What: "which vulnerability?", Fix: `send "vuln": the id from the report, such as CVE-2024-1234`}
	case !contains(Reasons, ig.Reason):
		return nil, &Problem{What: "an ignore needs a reason", Why: fmt.Sprintf("%q is not one of %s", ig.Reason, strings.Join(Reasons, ", ")), Fix: `send "reason": one of those`}
	case !ig.Expires.After(now):
		return nil, &Problem{What: "an ignore needs an expiry date in the future", Why: "so it is looked at again instead of forgotten", Fix: `send "expires": a date such as ` + now.AddDate(0, 3, 0).Format(time.DateOnly)}
	case ig.Expires.After(now.AddDate(1, 0, 0)):
		return nil, &Problem{What: "an ignore can last a year at most", Fix: `send an "expires" before ` + now.AddDate(1, 0, 0).Format(time.DateOnly)}
	}
	ig.CreatedAt = now
	raw, _ := json.Marshal(ig)
	r := &store.Record{Kind: KindIgnore, Scope: "project", ScopeID: ig.ProjectID, Data: raw}
	if err := s.o.Store.PutRecord(ctx, r); err != nil {
		return nil, err
	}
	ig.ID = r.ID
	return &ig, nil
}

// RemoveIgnore deletes one of a project's ignores.
func (s *Service) RemoveIgnore(ctx context.Context, projectID, id string) error {
	r, err := s.o.Store.GetRecord(ctx, KindIgnore, id)
	if err != nil {
		return err
	}
	if r.ScopeID != projectID {
		return store.ErrNotFound
	}
	return s.o.Store.DeleteRecord(ctx, KindIgnore, id)
}

// Effective counts a report's findings with a project's active ignores left out.
func Effective(r *Report, ignores []Ignore, now time.Time) (Counts, map[string]Ignore) {
	active := map[string]Ignore{}
	for _, ig := range ignores {
		if ig.Active(now) {
			active[ig.Vuln] = ig
		}
	}
	if len(active) == 0 || r.Vulns == nil {
		return r.Counts, active
	}
	var c Counts
	for id, v := range r.Vulns {
		if _, ok := active[id]; !ok {
			c.add(v.Severity, v.N, v.Fixable)
		}
	}
	return c, active
}

// Verdict is the scan's part of the deploy gate (Gates.Check and the image
// gate at Deploying): with policy block, a deployment waits for its image's
// scan and fails when the image has findings at or above the policy's
// severity. Rollbacks are never blocked: they warn. A scan that cannot run
// never fails a deployment: it says so in the deploy log.
func (s *Service) Verdict(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot) (deploy.GateVerdict, error) {
	if !SetEnabled.Get(s.o.Config, config.Instance) {
		return deploy.GateVerdict{}, nil
	}
	image := imageOf(d, snap)
	if image == "" {
		return deploy.GateVerdict{}, nil // not built yet: asked again at Deploying
	}
	chain := s.chain(ctx, snap.ProjectID)
	pol := SetPolicy.Get(s.o.Config, chain)
	rollback := snap.Trigger == deploy.TriggerRollback
	rep, err := s.Ensure(ctx, d, snap, image, false) // policy ignore still scans: findings are shown, never acted on
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return deploy.GateVerdict{}, err
		}
		s.say(d, "Image scan: not scanned. "+AsProblem(err).Error())
		return deploy.GateVerdict{}, nil
	}
	if pol == PolicyIgnore {
		return deploy.GateVerdict{}, nil
	}
	sev := SetSeverity.Get(s.o.Config, chain)
	switch rep.State {
	case StateQueued, StateScanning:
		if pol != PolicyBlock || rollback {
			return deploy.GateVerdict{}, nil
		}
		limit := SetGateTimeout.Get(s.o.Config, chain)
		if waited := s.o.Now().Sub(rep.QueuedAt); waited > limit {
			if SetGateOnTimeout.Get(s.o.Config, chain) == "block" {
				return deploy.GateVerdict{Fail: fmt.Sprintf("The image scan did not finish within %s, and scan.gate.on_timeout is block. "+
					"Deploy again once the scan finished (see the deployment's Security section), raise scan.gate.timeout, or set scan.gate.on_timeout to allow.", limit)}, nil
			}
			s.say(d, fmt.Sprintf("Warning: the image scan did not finish within %s (scan.gate.timeout); deploying without its result (scan.gate.on_timeout allow).", limit))
			return deploy.GateVerdict{}, nil
		}
		return deploy.GateVerdict{Wait: true, Reason: "Waiting for the image scan (this project's scan policy is block at " + sev + ")"}, nil
	case StateDone:
		ignores, err := s.Ignores(ctx, snap.ProjectID)
		if err != nil {
			return deploy.GateVerdict{}, err
		}
		c, _ := Effective(rep, ignores, s.o.Now())
		n := c.AtOrAbove(sev)
		if n == 0 {
			return deploy.GateVerdict{}, nil
		}
		what := fmt.Sprintf("the image has %s at or above %s (%s)", plural(n, "finding", "findings"), sev, breakdown(c, sev))
		if pol == PolicyBlock && !rollback {
			return deploy.GateVerdict{Fail: "Blocked by the scan policy: " + what + ". Update the affected packages (the Security section lists them with the versions that fix them), " +
				"ignore a finding with a reason and an expiry, or change scan.policy or scan.policy.severity in the project's Security settings."}, nil
		}
		if rollback && pol == PolicyBlock {
			s.say(d, "Warning: "+what+". Rollbacks are never blocked by the scan policy.")
		} else {
			s.say(d, "Warning: "+what+" (scan policy warn).")
		}
	default:
		if rep.Problem != nil {
			s.say(d, "Image scan: "+string(rep.State)+". "+rep.Problem.Error())
		}
	}
	return deploy.GateVerdict{}, nil
}

// breakdown is "2 critical, 3 high" for the severities at or above min.
func breakdown(c Counts, min string) string {
	var parts []string
	for i, v := range []int{c.Critical, c.High, c.Medium, c.Low} {
		if i <= Rank(min) && v > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", v, Severities[i]))
		}
	}
	return strings.Join(parts, ", ")
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
