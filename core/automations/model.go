package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks"
)

// Record kinds.
const (
	kindAutomation = "automation"        // scope project
	kindRun        = "automation.run"    // scope automation
	kindSeen       = "automation.seen"   // the webhook-ids of incoming requests; scope automation
	kindCursor     = "automation.cursor" // one record
)

// Trigger types.
const (
	TriggerEvent    = "event"
	TriggerSchedule = "schedule"
	TriggerIncoming = "incoming"
	TriggerManual   = "manual" // of runs only: someone pressed Run now
)

// AutomationTrigger is one thing that starts an automation.
type AutomationTrigger struct {
	ID           string   `json:"id,omitempty" doc:"atr_… id. Send it back when you change an automation, so an incoming address keeps its secret."`
	Type         string   `json:"type" enum:"event,schedule,incoming"`
	Events       []string `json:"events,omitempty" maxItems:"50" doc:"event: types (deployment.failed) or groups (deployment.*). See GET /v1/projects/{id}/automations/options."`
	Environments []string `json:"environments,omitempty" maxItems:"200" doc:"event: only in these environments (ids). Empty: in every one."`
	SDKErrors    bool     `json:"sdkErrors,omitempty" doc:"event: also start for errors that an SDK sent (issue.*). Everybody who opens a page with the SDK in it can send those, and every start costs money. The logs' errors start it either way."`
	Schedule     string   `json:"schedule,omitempty" maxLength:"200" doc:"schedule: five cron fields (0 9 * * 1) or @daily, @weekly…"`
	Timezone     string   `json:"timezone,omitempty" maxLength:"64" doc:"schedule: an IANA name, e.g. Europe/Rome. Empty: UTC."`
	Path         string   `json:"path,omitempty" readOnly:"true" doc:"incoming: where to POST, below this server's address."`
}

// AutomationWorkspace is where the agent works.
type AutomationWorkspace struct {
	Repository string `json:"repository" doc:"owner/name"`
	BaseBranch string `json:"baseBranch,omitempty" maxLength:"250" doc:"Empty: the repository's default branch."`
	Source     string `json:"source,omitempty" doc:"The source provider instance (g/*). Empty: the one that can open pull requests."`
	Image      string `json:"image,omitempty" maxLength:"500" doc:"Instead of coding.image."`
	Setup      string `json:"setup,omitempty" maxLength:"4000" doc:"Instead of coding.setup: a command run in the checkout before the agent starts."`
}

// AutomationPause says why an automation is off.
type AutomationPause struct {
	By     string    `json:"by" enum:"user,kild"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// AutomationMonth is what an automation used this calendar month (UTC).
type AutomationMonth struct {
	Month      string `json:"month" doc:"2026-12"`
	CostMicros uint64 `json:"costMicros" doc:"US dollars × 1,000,000."`
	Runs       int    `json:"runs"`
}

// AutomationDot is one past run in an automation's row.
type AutomationDot struct {
	ID    string    `json:"id"`
	State string    `json:"state" enum:"waiting,running,held,done,nothing,failed,cancelled,skipped"`
	Asks  bool      `json:"asks,omitempty" doc:"It waits for an answer about a host."`
	At    time.Time `json:"at"`
}

// AutomationSkips count what did not start a run, since the last reset (a change of the automation).
type AutomationSkips struct {
	Busy   int        `json:"busy,omitempty" doc:"One was running and one waiting."`
	Hourly int        `json:"hourly,omitempty" doc:"automations.max_per_hour was reached."`
	Budget int        `json:"budget,omitempty" doc:"The month's budget was used up."`
	Own    int        `json:"own,omitempty" doc:"The event came from its own pull request."`
	Depth  int        `json:"depth,omitempty" doc:"The chain reached automations.max_depth."`
	Late   int        `json:"late,omitempty" doc:"Scheduled times that passed while Kild was off."`
	Last   *time.Time `json:"last,omitempty"`
}

// Automation is one automation of a project.
type Automation struct {
	ID            string              `json:"id" doc:"auto_… id."`
	ProjectID     string              `json:"projectId"`
	EnvironmentID string              `json:"environmentId" doc:"Where its coding tasks and their sandboxes live."`
	Name          string              `json:"name"`
	Enabled       bool                `json:"enabled"`
	Triggers      []AutomationTrigger `json:"triggers" nullable:"false"`
	Prompt        string              `json:"prompt"`
	Workspace     AutomationWorkspace `json:"workspace"`
	BudgetUSD     float64             `json:"budgetUsd" doc:"US dollars per calendar month (UTC)."`
	RunAs         string              `json:"runAs" doc:"The person whose permissions it has: whoever last decided what it does or turned it on."`
	CreatedBy     string              `json:"createdBy"`
	Paused        *AutomationPause    `json:"paused,omitempty" doc:"Why it is off, when it is."`
	Month         AutomationMonth     `json:"month"`
	Skipped       AutomationSkips     `json:"skipped"`
	Recent        []AutomationDot     `json:"recent" nullable:"false" doc:"Past runs, oldest first."`
	ActiveRun     string              `json:"activeRun,omitempty"`
	WaitingRun    string              `json:"waitingRun,omitempty"`
	NextRun       *time.Time          `json:"nextRun,omitempty" doc:"The next scheduled time."`
	Version       int                 `json:"version" doc:"Goes up with every change a person makes; the ETag."`
	CreatedAt     time.Time           `json:"createdAt"`
	UpdatedAt     time.Time           `json:"updatedAt"`
}

// record is an automation as stored.
type record struct {
	Automation
	Secrets  map[string]string    `json:"secrets,omitempty"`  // trigger id → sealed signing secret
	Cron     map[string]time.Time `json:"cron,omitempty"`     // trigger id → the last scheduled time dealt with
	Admitted []time.Time          `json:"admitted,omitempty"` // runs of the last hour
}

// States of a run.
const (
	StateWaiting   = "waiting" // another run of the automation is not done
	StateRunning   = "running"
	StateHeld      = "held" // its change waits for a person
	StateDone      = "done" // the pull request is open
	StateNothing   = "nothing"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
	StateSkipped   = "skipped"
)

// AutomationCause is what started a run.
type AutomationCause struct {
	Type    string    `json:"type" enum:"event,schedule,incoming,manual"`
	Trigger string    `json:"trigger,omitempty" doc:"The trigger's id."`
	Event   string    `json:"event,omitempty" doc:"The event's type."`
	Title   string    `json:"title,omitempty" doc:"The event in one line. Text from outside."`
	Link    string    `json:"link,omitempty"`
	Seq     uint64    `json:"seq,omitempty" doc:"The event's place in the event log."`
	By      string    `json:"by,omitempty" doc:"manual: who."`
	At      time.Time `json:"at"`
}

// AutomationRun is one run.
type AutomationRun struct {
	ID            string           `json:"id" doc:"arun_… id; also in the branch and commit of its pull request."`
	AutomationID  string           `json:"automationId"`
	Name          string           `json:"name" doc:"The automation's name when it ran."`
	ProjectID     string           `json:"projectId"`
	EnvironmentID string           `json:"environmentId"`
	State         string           `json:"state" enum:"waiting,running,held,done,nothing,failed,cancelled,skipped" doc:"held: the change waits for a person. nothing: the agent found nothing to change."`
	Asks          bool             `json:"asks,omitempty" doc:"Of one that runs: it waits until somebody allows or denies a host that its sandbox wants to reach. The question is in its coding task."`
	Message       string           `json:"message,omitempty"`
	Cause         AutomationCause  `json:"cause"`
	RunAs         string           `json:"runAs"`
	TaskID        string           `json:"taskId,omitempty" doc:"Its coding task, with the transcript."`
	Attempt       int              `json:"attempt" doc:"2: tried again after a restart cut it off."`
	Depth         int              `json:"depth" doc:"How many automations led to this one."`
	Parent        string           `json:"parent,omitempty" doc:"The run whose pull request set this one off."`
	PullRequest   *coding.OpenedPR `json:"pullRequest,omitempty"`
	CostMicros    uint64           `json:"costMicros"`
	CreatedAt     time.Time        `json:"createdAt"`
	StartedAt     *time.Time       `json:"startedAt,omitempty"`
	FinishedAt    *time.Time       `json:"finishedAt,omitempty"`
}

// runRecord is a run as stored.
type runRecord struct {
	AutomationRun
	Attachment string `json:"attachment,omitempty"` // the event, quoted (quote.go)
	// Workspace is its automation's as it began, with the source that was chosen: what somebody makes of that meanwhile is for the next run.
	Workspace AutomationWorkspace `json:"workspace,omitzero"`
	Unpriced   string `json:"unpriced,omitempty"`   // a turn's cost is not known, and why
	Before     string `json:"before,omitempty"`     // the task of the attempt a restart cut off
}

// over reports a run nothing moves on from.
func over(state string) bool {
	return !slices.Contains([]string{StateWaiting, StateRunning, StateHeld}, state)
}

// Live event kinds on project.<id>.automations.
const (
	KindUpdated    = "automation.updated"     // payload: Automation
	KindDeleted    = "automation.deleted"     // subject: the id
	KindRunUpdated = "automation.run.updated" // payload: AutomationRun
)

// Topic is where a project's automations are live.
func Topic(projectID string) string { return domain.TopicProject(projectID) + ".automations" }

func (r *record) trigger(id string) *AutomationTrigger {
	for i := range r.Triggers {
		if r.Triggers[i].ID == id {
			return &r.Triggers[i]
		}
	}
	return nil
}

func (r *record) view(now time.Time) *Automation {
	v := r.Automation
	if v.Month.Month != month(now) {
		v.Month = AutomationMonth{Month: month(now)}
	}
	v.Triggers = slices.Clone(r.Triggers)
	for i := range v.Triggers {
		if v.Triggers[i].Type == TriggerIncoming {
			v.Triggers[i].Path = IncomingPath(v.ID, v.Triggers[i].ID)
		}
	}
	if v.Recent == nil {
		v.Recent = []AutomationDot{}
	}
	v.NextRun = nil
	if v.Enabled {
		for _, t := range v.Triggers {
			if n, err := nextRun(t, now); err == nil && t.Type == TriggerSchedule && (v.NextRun == nil || n.Before(*v.NextRun)) {
				v.NextRun = &n
			}
		}
	}
	return &v
}

func month(t time.Time) string { return t.UTC().Format("2006-01") }

func (r *record) budget() uint64 { return uint64(max(r.BudgetUSD, 0) * 1e6) }

// used is this month's cost.
func (r *record) used(now time.Time) uint64 {
	if r.Month.Month != month(now) {
		return 0
	}
	return r.Month.CostMicros
}

func (r *record) thisMonth(now time.Time) *AutomationMonth {
	if r.Month.Month != month(now) {
		r.Month = AutomationMonth{Month: month(now)}
	}
	return &r.Month
}

func (s *Service) load(ctx context.Context, ops store.Ops, id string) (*record, error) {
	rec, err := ops.GetRecord(ctx, kindAutomation, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: no automation %s (it may have been deleted): kild automations list", store.ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	return decode(rec)
}

func decode(rec *store.Record) (*record, error) {
	var r record
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, fmt.Errorf("automation %s: what is stored is not readable: %w", rec.ID, err)
	}
	r.ID, r.ProjectID, r.CreatedAt, r.UpdatedAt = rec.ID, rec.ScopeID, rec.CreatedAt, rec.UpdatedAt
	for i := range r.Triggers {
		webhooks.CurrentPatterns(r.Triggers[i].Events)
	}
	return &r, nil
}

// save stores r and tells the project's live clients.
func (s *Service) save(ctx context.Context, tx store.Tx, r *record) error {
	r.UpdatedAt = s.Now().UTC()
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	rec := &store.Record{Kind: kindAutomation, ID: r.ID, Scope: "project", ScopeID: r.ProjectID, Data: data, CreatedAt: r.CreatedAt}
	if err := tx.PutRecord(ctx, rec); err != nil {
		return err
	}
	r.CreatedAt, r.UpdatedAt = rec.CreatedAt, rec.UpdatedAt
	return tx.Emit(store.NewEvent(ctx, Topic(r.ProjectID), KindUpdated, r.ID, r.view(s.Now())))
}

func (s *Service) loadRun(ctx context.Context, ops store.Ops, id string) (*runRecord, error) {
	rec, err := ops.GetRecord(ctx, kindRun, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: no automation run %s (runs are kept for automations.history.keep)", store.ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var r runRecord
	if err := json.Unmarshal(rec.Data, &r); err != nil {
		return nil, fmt.Errorf("automation run %s: what is stored is not readable: %w", id, err)
	}
	return &r, nil
}

// saveRun stores run, its dot on a and tells live clients; the caller saves a.
func (s *Service) saveRun(ctx context.Context, tx store.Tx, a *record, run *runRecord) error {
	if a != nil && run.State != StateSkipped {
		i := slices.IndexFunc(a.Recent, func(d AutomationDot) bool { return d.ID == run.ID })
		if i < 0 {
			a.Recent = append(a.Recent, AutomationDot{ID: run.ID, At: run.CreatedAt})
			i = len(a.Recent) - 1
		}
		a.Recent[i].State, a.Recent[i].Asks = run.State, run.Asks
		if n := SetRecent.Get(s.Config, config.Instance); len(a.Recent) > n {
			a.Recent = slices.Clone(a.Recent[len(a.Recent)-n:])
		}
	}
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}
	if err := tx.PutRecord(ctx, &store.Record{Kind: kindRun, ID: run.ID, Scope: "automation", ScopeID: run.AutomationID, Data: data, CreatedAt: run.CreatedAt}); err != nil {
		return err
	}
	return tx.Emit(store.NewEvent(ctx, Topic(run.ProjectID), KindRunUpdated, run.ID, run.AutomationRun))
}

// all lists the automations of the projects (none: of every project).
func (s *Service) all(ctx context.Context, projectIDs ...string) ([]*record, error) {
	var out []*record
	p := store.Page{Limit: 1000}
	for {
		l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: kindAutomation, Scope: "project", ScopeIDs: projectIDs}, p)
		if err != nil {
			return nil, err
		}
		for _, rec := range l.Items {
			r, err := decode(rec)
			if err != nil {
				s.Logger.Warn("skipping an unreadable automation", "err", err)
				continue
			}
			out = append(out, r)
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func money(m uint64) string { return ai.Money(m) }
