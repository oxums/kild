package api

// Probes (D218, D285): `kild probe run` somewhere else pulls a project's
// uptime checks with a probe token, runs them with core/monitors/checks and
// posts results; the monitor combines them with its own (probe.quorum). The
// token travels in X-Kild-Probe-Token, never Authorization, which the API
// reads as a user's token. Only the token's SHA-256 is stored.
// Live: probe.created|updated|deleted and probe.results on project.<id>.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/monitors/probe"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

const (
	kindProbe       = "probe"        // id prb_…, scope project
	kindProbeResult = "probe.result" // id <probe>.<monitor>, scope monitor
)

// probeRecord is a stored probe.
type probeRecord struct {
	ID         string    `json:"id"`
	ProjectID  string    `json:"projectId"`
	Name       string    `json:"name"`
	TokenHash  string    `json:"tokenHash"`
	Fallback   []string  `json:"fallback,omitempty"`
	Monitors   []string  `json:"monitors,omitempty"`
	CreatedBy  string    `json:"createdBy,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt,omitzero"`
}

// ProbeView is a probe as the API shows it.
type ProbeView struct {
	ID         string     `json:"id"`
	ProjectID  string     `json:"projectId"`
	Name       string     `json:"name"`
	Fallback   []string   `json:"fallback" doc:"The fallback webhooks, host only: their paths are secrets."`
	Monitors   []string   `json:"monitors" doc:"Monitor ids it runs; empty: every enabled uptime monitor of the project."`
	CreatedBy  string     `json:"createdBy,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastSeenAt *time.Time `json:"lastSeenAt,omitempty"`
	Reporting  bool       `json:"reporting" doc:"It asked for its checks within three poll intervals. A silent probe is not reporting, never down."`
	Token      string     `json:"token,omitempty" doc:"Only when created or given a new token: copy it now, it is not shown again."`
	Command    string     `json:"command,omitempty" doc:"With the token: the command that starts the probe."`
}

func redactURL(u string) string {
	if i := strings.Index(u, "://"); i >= 0 {
		if j := strings.IndexByte(u[i+3:], '/'); j >= 0 {
			return u[:i+3+j] + "/…"
		}
	}
	return u
}

func (s *Server) probeView(p *probeRecord, token string) ProbeView {
	v := ProbeView{ID: p.ID, ProjectID: p.ProjectID, Name: p.Name, Fallback: []string{}, Monitors: p.Monitors, CreatedBy: p.CreatedBy, CreatedAt: p.CreatedAt}
	if v.Monitors == nil {
		v.Monitors = []string{}
	}
	for _, f := range p.Fallback {
		v.Fallback = append(v.Fallback, redactURL(f))
	}
	if !p.LastSeenAt.IsZero() {
		t := p.LastSeenAt
		v.LastSeenAt = &t
		v.Reporting = time.Since(t) < 3*monitors.SetProbePoll.Get(s.cfg, config.Instance)
	}
	if token != "" {
		base := s.publicURL()
		if base == "" {
			base = "https://<this server>"
		}
		v.Token, v.Command = token, "KILD_PROBE_TOKEN="+token+" kild probe run --server "+base
	}
	return v
}

func newProbeToken(id string) (string, string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := "kpr_" + id + "." + hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(tok))
	return tok, hex.EncodeToString(sum[:])
}

func probeRevoked() error {
	return problem(http.StatusUnauthorized, "probe_revoked", "Probe token revoked",
		"This probe was deleted or given a new token. Create a probe (or a new token) in Monitors › Probes, then run kild probe run --token <the new token>.")
}

// probeByToken checks a probe token: the id inside it names the record, the
// hash must match in constant time.
func (s *Server) probeByToken(ctx context.Context, tok string) (*probeRecord, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(tok), "kpr_")
	id, _, ok2 := strings.Cut(rest, ".")
	if !ok || !ok2 || id == "" {
		return nil, problem(http.StatusUnauthorized, "probe_token_missing", "No probe token",
			"Send the probe's token in the X-Kild-Probe-Token header (kild probe run --token kpr_…). Create one in Monitors › Probes.")
	}
	r, err := s.st.GetRecord(ctx, kindProbe, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, probeRevoked()
	}
	if err != nil {
		return nil, err
	}
	var p probeRecord
	if err := json.Unmarshal(r.Data, &p); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(p.TokenHash)) != 1 {
		return nil, probeRevoked()
	}
	if !monitors.Flag.OnFor(s.cfg, p.ProjectID) {
		return nil, problem(http.StatusForbidden, "uptime_off", "Probes are off", "An admin turns them on with the uptime flag in Settings › Features (flags.uptime).")
	}
	return &p, nil
}

func (s *Server) putProbe(ctx context.Context, p *probeRecord) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.st.PutRecord(ctx, &store.Record{Kind: kindProbe, ID: p.ID, Scope: "project", ScopeID: p.ProjectID, Data: b})
}

func (s *Server) projectProbes(ctx context.Context, projectID string) ([]*probeRecord, error) {
	var out []*probeRecord
	page := store.Page{Limit: 500}
	for {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindProbe, Scope: "project", ScopeIDs: []string{projectID}}, page)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var p probeRecord
			if json.Unmarshal(r.Data, &p) == nil {
				out = append(out, &p)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		page.After = l.Next
	}
}

// checkProbeInput validates the fallback URLs and the monitors.
func (s *Server) checkProbeInput(ctx context.Context, projectID string, fallback, mons []string) error {
	for _, f := range fallback {
		if _, err := outbound.CheckURL(f, false); err != nil {
			return problem(http.StatusUnprocessableEntity, "bad_fallback", "A fallback webhook is not valid", fmt.Sprintf("%s: %v. Use a Slack, Discord or other https:// webhook URL.", redactURL(f), err))
		}
	}
	if len(mons) == 0 {
		return nil
	}
	all, err := s.obs2.monitors.List(ctx, projectID)
	if err != nil {
		return err
	}
	for _, id := range mons {
		if !slices.ContainsFunc(all, func(m *monitors.Monitor) bool { return m.ID == id && m.Kind == "uptime" }) {
			return problem(http.StatusUnprocessableEntity, "bad_monitor", "Not an uptime monitor of this project",
				"monitor "+id+" is not an uptime monitor of this project (it may have been deleted). Leave monitors empty to run every uptime monitor.")
		}
	}
	return nil
}

// probeResults is what the project's probes last posted for a monitor, for
// the monitor's verdict (monitors.Service.ProbeResults). Two queries.
func (s *Server) probeResults(ctx context.Context, m *monitors.Monitor) []monitors.ProbeResult {
	if !monitors.Flag.OnFor(s.cfg, m.ProjectID) {
		return nil
	}
	ps, err := s.projectProbes(ctx, m.ProjectID)
	if err != nil || len(ps) == 0 {
		return nil
	}
	names := map[string]string{}
	for _, p := range ps {
		if len(p.Monitors) == 0 || slices.Contains(p.Monitors, m.ID) {
			names[p.ID] = p.Name
		}
	}
	l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindProbeResult, Scope: "monitor", ScopeIDs: []string{m.ID}}, store.Page{Limit: 500})
	if err != nil {
		return nil
	}
	var out []monitors.ProbeResult
	for _, r := range l.Items {
		var pr monitors.ProbeResult
		if json.Unmarshal(r.Data, &pr) == nil && names[pr.ProbeID] != "" {
			pr.ProbeName = names[pr.ProbeID]
			out = append(out, pr)
		}
	}
	return out
}

var probePruned atomic.Int64

func (s *Server) registerProbes() {
	if s.obs2 == nil || s.obs2.monitors == nil {
		return
	}
	s.obs2.monitors.ProbeResults = s.probeResults
	tags := []string{"Probes"}

	type probeListIn struct {
		ID string `path:"id" doc:"Project id."`
	}
	type probeListOut struct {
		Body struct {
			Items []ProbeView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-probes", Method: http.MethodGet, Path: "/v1/projects/{id}/probes", Tags: tags,
		Summary: "List probes", Description: "The project's external probes (kild probe run), with whether each is reporting."},
		func(ctx context.Context, in *probeListIn) (*probeListOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Read, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			ps, err := s.projectProbes(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &probeListOut{}
			out.Body.Items = []ProbeView{}
			for _, p := range ps {
				out.Body.Items = append(out.Body.Items, s.probeView(p, ""))
			}
			slices.SortFunc(out.Body.Items, func(a, b ProbeView) int { return strings.Compare(a.Name, b.Name) })
			return out, nil
		})

	type probeCreateIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			Name     string   `json:"name" minLength:"1" maxLength:"60" doc:"Where it runs, like eu-west or office."`
			Fallback []string `json:"fallback,omitempty" maxItems:"10" doc:"https:// webhooks (Slack, Discord, anything) the probe posts to by itself when this instance stops answering for probe.down_after."`
			Monitors []string `json:"monitors,omitempty" maxItems:"500" doc:"Uptime monitor ids to run; empty: every enabled uptime monitor of the project."`
		}
	}
	type probeOut struct{ Body ProbeView }
	huma.Register(s.api, huma.Operation{OperationID: "create-probe", Method: http.MethodPost, Path: "/v1/projects/{id}/probes", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Create a probe", Description: "Answers the probe token once, with the command that starts the probe."},
		func(ctx context.Context, in *probeCreateIn) (*probeOut, error) {
			pr, _, err := s.projectScope(ctx, authz.Edit, in.ID, "")
			if err != nil {
				return nil, s.fail(err)
			}
			if !monitors.Flag.OnFor(s.cfg, in.ID) {
				return nil, problem(http.StatusForbidden, "uptime_off", "Probes are off", "An admin turns them on with the uptime flag in Settings › Features (flags.uptime).")
			}
			if err := s.checkProbeInput(ctx, in.ID, in.Body.Fallback, in.Body.Monitors); err != nil {
				return nil, s.fail(err)
			}
			p := &probeRecord{ID: domain.NewID("prb"), ProjectID: in.ID, Name: strings.TrimSpace(in.Body.Name), Fallback: in.Body.Fallback, Monitors: in.Body.Monitors,
				CreatedBy: pr.User.ID, CreatedAt: time.Now().UTC()}
			tok, hash := newProbeToken(p.ID)
			p.TokenHash = hash
			if err := s.putProbe(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "probe.created", "probe", p.ID, p.Name, in.ID, nil)
			v := s.probeView(p, tok)
			s.obs2.monitors.Emit(ctx, in.ID, "probe.created", p.ID, s.probeView(p, ""))
			return &probeOut{Body: v}, nil
		})

	type probeUpdateIn struct {
		ID      string `path:"id" doc:"Project id."`
		ProbeID string `path:"probeId"`
		Body    struct {
			Name     string    `json:"name,omitempty" maxLength:"60" doc:"Empty keeps it."`
			Fallback *[]string `json:"fallback,omitempty" maxItems:"10" doc:"Replaces the fallback webhooks; omitted keeps them (they are only shown redacted)."`
			Monitors *[]string `json:"monitors,omitempty" maxItems:"500" doc:"Replaces the monitors; omitted keeps them, [] is every uptime monitor."`
			NewToken bool      `json:"newToken,omitempty" doc:"Replace the token: the running probe stops with the reason, start it again with the new one."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-probe", Method: http.MethodPut, Path: "/v1/projects/{id}/probes/{probeId}", Tags: tags,
		Summary: "Change a probe", Description: "Rename it, change its fallback webhooks or monitors, or give it a new token (answered once)."},
		func(ctx context.Context, in *probeUpdateIn) (*probeOut, error) {
			if _, _, err := s.projectScope(ctx, authz.Edit, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			p, err := s.probeIn(ctx, in.ID, in.ProbeID)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			var fb, mons []string
			if b.Fallback != nil {
				fb = *b.Fallback
			}
			if b.Monitors != nil {
				mons = *b.Monitors
			}
			if err := s.checkProbeInput(ctx, in.ID, fb, mons); err != nil {
				return nil, s.fail(err)
			}
			if n := strings.TrimSpace(b.Name); n != "" {
				p.Name = n
			}
			if b.Fallback != nil {
				p.Fallback = fb
			}
			if b.Monitors != nil {
				p.Monitors = mons
			}
			tok := ""
			if b.NewToken {
				tok, p.TokenHash = newProbeToken(p.ID)
			}
			if err := s.putProbe(ctx, p); err != nil {
				return nil, s.fail(err)
			}
			if b.NewToken {
				s.auditObs(ctx, "probe.token_replaced", "probe", p.ID, p.Name, in.ID, nil)
			}
			s.obs2.monitors.Emit(ctx, in.ID, "probe.updated", p.ID, s.probeView(p, ""))
			return &probeOut{Body: s.probeView(p, tok)}, nil
		})

	type probeDeleteIn struct {
		ID      string `path:"id" doc:"Project id."`
		ProbeID string `path:"probeId"`
		Confirm string `query:"confirm" doc:"The probe's name."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-probe", Method: http.MethodDelete, Path: "/v1/projects/{id}/probes/{probeId}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Delete a probe", Description: "Revokes its token at once: the running probe stops with the reason. Pass ?confirm=<probe name>."},
		func(ctx context.Context, in *probeDeleteIn) (*struct{}, error) {
			if _, _, err := s.projectScope(ctx, authz.Edit, in.ID, ""); err != nil {
				return nil, s.fail(err)
			}
			p, err := s.probeIn(ctx, in.ID, in.ProbeID)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Confirm != p.Name {
				return nil, confirmRequired("Deleting probe “"+p.Name+"” revokes its token", "?confirm="+p.Name+" (the probe name)")
			}
			if err := s.st.DeleteRecord(ctx, kindProbe, p.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "probe.deleted", "probe", p.ID, p.Name, in.ID, nil)
			s.obs2.monitors.Emit(ctx, in.ID, "probe.deleted", p.ID, map[string]string{"id": p.ID})
			return nil, nil
		})

	type probeChecksIn struct {
		Token string `header:"X-Kild-Probe-Token" doc:"The probe token (kpr_…)."`
	}
	type probeChecksOut struct{ Body probe.Plan }
	huma.Register(s.api, huma.Operation{OperationID: "probe-checks", Method: http.MethodGet, Path: probe.PathChecks, Tags: tags, Security: public,
		Summary:     "A probe's checks (probe token)",
		Description: "What kild probe run runs: the project's enabled uptime monitors (or the probe's chosen ones), how often to poll, and the fallback webhooks. Authenticate with X-Kild-Probe-Token. 401 probe_revoked: the probe was deleted or given a new token."},
		func(ctx context.Context, in *probeChecksIn) (*probeChecksOut, error) {
			p, err := s.probeByToken(ctx, in.Token)
			if err != nil {
				return nil, s.fail(err)
			}
			p.LastSeenAt = time.Now().UTC()
			if err := s.putProbe(ctx, p); err != nil {
				s.log.Warn("probe: saving last seen", "probe", p.ID, "err", err)
			}
			plan, err := s.probePlan(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			return &probeChecksOut{Body: *plan}, nil
		})

	type probeResultsIn struct {
		Token string `header:"X-Kild-Probe-Token" doc:"The probe token (kpr_…)."`
		Body  probe.Results
	}
	type probeResultsOut struct {
		Body struct {
			Accepted int      `json:"accepted"`
			Ignored  []string `json:"ignored" doc:"Monitor ids not in this probe's checks any more (deleted, disabled or unassigned)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "probe-results", Method: http.MethodPost, Path: probe.PathResults, Tags: tags, Security: public,
		Summary:     "Post a probe's results (probe token)",
		Description: "Keeps each monitor's latest result from this probe; the monitor combines it with its own check (probe.quorum). A result for a monitor the probe does not run is ignored."},
		func(ctx context.Context, in *probeResultsIn) (*probeResultsOut, error) {
			p, err := s.probeByToken(ctx, in.Token)
			if err != nil {
				return nil, s.fail(err)
			}
			plan, err := s.probePlan(ctx, p)
			if err != nil {
				return nil, s.fail(err)
			}
			allowed := map[string]bool{}
			for _, c := range plan.Checks {
				allowed[c.MonitorID] = true
			}
			out := &probeResultsOut{}
			out.Body.Ignored = []string{}
			now := time.Now().UTC()
			for _, r := range in.Body.Results {
				if !allowed[r.MonitorID] {
					out.Body.Ignored = append(out.Body.Ignored, r.MonitorID)
					continue
				}
				at := r.At.UTC()
				if at.IsZero() || at.After(now) || now.Sub(at) > time.Hour { // the probe's clock is not trusted
					at = now
				}
				b, _ := json.Marshal(monitors.ProbeResult{ProbeID: p.ID, Up: r.Up, Value: r.Value, Message: clipText(r.Message, 1000), At: at})
				if err := s.st.PutRecord(ctx, &store.Record{Kind: kindProbeResult, ID: p.ID + "." + r.MonitorID, Scope: "monitor", ScopeID: r.MonitorID, Data: b}); err != nil {
					return nil, s.fail(err)
				}
				out.Body.Accepted++
			}
			if out.Body.Accepted > 0 {
				s.obs2.monitors.Emit(ctx, p.ProjectID, "probe.results", p.ID, map[string]any{"probe": p.ID, "results": in.Body.Results})
			}
			if last := probePruned.Load(); time.Since(time.Unix(last, 0)) > time.Hour && probePruned.CompareAndSwap(last, time.Now().Unix()) {
				_, _ = s.st.PruneRecords(ctx, kindProbeResult, now.Add(-7*24*time.Hour))
			}
			return out, nil
		})
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (s *Server) probeIn(ctx context.Context, projectID, id string) (*probeRecord, error) {
	r, err := s.st.GetRecord(ctx, kindProbe, id)
	if err == nil {
		var p probeRecord
		if json.Unmarshal(r.Data, &p) == nil && p.ProjectID == projectID {
			return &p, nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return nil, problem(http.StatusNotFound, "not_found", "Not found", "probe "+id+" is not in this project (it may have been deleted)")
}

// probePlan is the checks a probe runs: one monitor list per call.
func (s *Server) probePlan(ctx context.Context, p *probeRecord) (*probe.Plan, error) {
	all, err := s.obs2.monitors.List(ctx, p.ProjectID)
	if err != nil {
		return nil, err
	}
	plan := &probe.Plan{ProbeID: p.ID, ProbeName: p.Name, Checks: []probe.Check{}, Fallback: p.Fallback,
		PollSeconds:      int(monitors.SetProbePoll.Get(s.cfg, config.Instance) / time.Second),
		DownAfterSeconds: int(monitors.SetProbeDownAfter.Get(s.cfg, config.Instance) / time.Second)}
	if plan.Fallback == nil {
		plan.Fallback = []string{}
	}
	for _, m := range all {
		if m.Kind != "uptime" || !m.Enabled || len(p.Monitors) > 0 && !slices.Contains(p.Monitors, m.ID) {
			continue
		}
		plan.Checks = append(plan.Checks, probe.Check{MonitorID: m.ID, Name: m.Name, IntervalSeconds: int(s.obs2.monitors.Interval(m) / time.Second), Spec: s.obs2.monitors.Spec(m)})
	}
	return plan, nil
}
