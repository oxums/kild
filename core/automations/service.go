package automations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks"
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{store.ErrInvalid}, a...)...)
}

// AutomationInput creates an automation, or (in Update) changes the fields that are set.
type AutomationInput struct {
	Name          *string              `json:"name,omitempty" minLength:"1" maxLength:"72" doc:"Also the title of its pull requests."`
	EnvironmentID *string              `json:"environmentId,omitempty" doc:"Where its coding tasks and their sandboxes live. You need the editor role there."`
	Enabled       *bool                `json:"enabled,omitempty" doc:"true turns it on; it then runs as you."`
	Triggers      *[]AutomationTrigger `json:"triggers,omitempty" maxItems:"20" doc:"What starts it: any of them does."`
	Prompt        *string              `json:"prompt,omitempty" maxLength:"20000" doc:"What to do, as you would tell a colleague. The event comes along on its own, as data."`
	Workspace     *AutomationWorkspace `json:"workspace,omitempty"`
	BudgetUSD     *float64             `json:"budgetUsd,omitempty" doc:"US dollars per calendar month (UTC), above 0. Default: automations.budget.default_usd."`
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)+$`)

// apply checks in and fills a. The caller already checked that p may edit a's environment.
func (s *Service) apply(a *record, in AutomationInput) error {
	if in.Name != nil {
		a.Name = strings.Join(strings.Fields(clean(*in.Name)), " ")
	}
	if a.Name == "" {
		return invalid("the automation needs a name, e.g. \"Fix a failed deployment\"")
	}
	if len([]rune(a.Name)) > 72 {
		return invalid("the name has %d characters; it is the title of the pull requests, so keep it within 72", len([]rune(a.Name)))
	}
	if in.EnvironmentID != nil {
		a.EnvironmentID = *in.EnvironmentID
	}
	if in.Prompt != nil {
		a.Prompt = strings.TrimSpace(*in.Prompt)
	}
	if a.Prompt == "" {
		return invalid("say what the agent should do (prompt)")
	}
	if in.Workspace != nil {
		w := *in.Workspace
		w.Repository, w.BaseBranch, w.Source, w.Image, w.Setup = strings.TrimSpace(w.Repository), strings.TrimSpace(w.BaseBranch), strings.TrimSpace(w.Source), strings.TrimSpace(w.Image), strings.TrimSpace(w.Setup)
		a.Workspace = w
	}
	if !repoName.MatchString(a.Workspace.Repository) {
		return invalid("workspace.repository %q: give it as owner/name, e.g. acme/web", a.Workspace.Repository)
	}
	if in.BudgetUSD != nil {
		a.BudgetUSD = *in.BudgetUSD
	}
	if !(a.BudgetUSD > 0) || a.BudgetUSD > 1e6 || math.IsNaN(a.BudgetUSD) {
		return invalid("budgetUsd: every automation needs a monthly budget above 0 (US dollars), e.g. 10")
	}
	if in.Triggers != nil {
		return s.applyTriggers(a, *in.Triggers)
	}
	return nil
}

func (s *Service) applyTriggers(a *record, in []AutomationTrigger) error {
	var next []AutomationTrigger
	for i, t := range in {
		at := fmt.Sprintf("triggers[%d]", i)
		old := a.trigger(t.ID)
		if t.ID != "" && (old == nil || slices.ContainsFunc(next, func(x AutomationTrigger) bool { return x.ID == t.ID })) {
			return invalid("%s: this automation has no trigger %s; leave id out for a new one", at, t.ID)
		}
		if old != nil && old.Type != t.Type {
			t.ID = ""
		}
		if t.ID == "" {
			t.ID = domain.NewID("atr")
		}
		t.Path = ""
		switch t.Type {
		case TriggerEvent:
			t.Schedule, t.Timezone = "", ""
			if len(t.Events) == 0 {
				return invalid("%s: choose at least one event, e.g. deployment.failed", at)
			}
			for _, p := range webhooks.CurrentPatterns(t.Events) {
				if p == "*" || !slices.ContainsFunc(Events(), func(e webhooks.WebhookEventType) bool { return notify.Match(p, e.Name) }) {
					return invalid("%s: %q is not an event an automation can start on. See the list with kild automations events", at, p)
				}
			}
		case TriggerSchedule:
			t.Events, t.Environments = nil, nil
			if _, err := parseSchedule(t); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		case TriggerIncoming:
			t.Events, t.Environments, t.Schedule, t.Timezone = nil, nil, "", ""
		default:
			return invalid("%s: type is event, schedule or incoming, not %q", at, t.Type)
		}
		next = append(next, t)
	}
	if len(next) == 0 {
		return invalid("the automation needs at least one trigger: an event, a schedule or an incoming address")
	}
	a.Triggers = next
	for id := range a.Secrets {
		if a.trigger(id) == nil {
			delete(a.Secrets, id)
		}
	}
	for id := range a.Cron {
		if a.trigger(id) == nil {
			delete(a.Cron, id)
		}
	}
	return nil
}

// checked is what every change by a person passes: their right to edit the
// environment, the environments and repository provider named, and, to turn it
// on, everything a run needs.
func (s *Service) checked(ctx context.Context, p *auth.Principal, a *record, in AutomationInput) error {
	_, pr, err := s.Authz.Env(ctx, p, authz.Edit, a.EnvironmentID)
	if errors.Is(err, store.ErrNotFound) || err == nil && pr.ID != a.ProjectID {
		return invalid("environmentId %q is not an environment of this project", a.EnvironmentID)
	}
	if err != nil {
		return err
	}
	if in.Triggers != nil {
		envs, err := s.Store.ListEnvironments(ctx, a.ProjectID)
		if err != nil {
			return err
		}
		for _, t := range a.Triggers {
			for _, id := range t.Environments {
				if !slices.ContainsFunc(envs, func(e *domain.Environment) bool { return e.ID == id }) {
					return invalid("triggers: %s is not an environment of this project", id)
				}
			}
		}
	}
	if src := a.Workspace.Source; src != "" && s.MaySource != nil && in.Workspace != nil {
		if err := s.MaySource(ctx, p, src, pr); err != nil {
			return err
		}
	}
	if in.Enabled != nil && *in.Enabled {
		src, ps := s.problems(ctx, pr, a.EnvironmentID, a.Workspace.Source)
		if len(ps) > 0 {
			return invalid("it cannot be turned on yet. %s", ps[0].Message)
		}
		if s.MaySource != nil {
			return s.MaySource(ctx, p, src, pr)
		}
	}
	return nil
}

// set applies an input by p: whoever decides what it does, or turns it on,
// is who it runs as from then on.
func (s *Service) set(a *record, p *auth.Principal, in AutomationInput) {
	now := s.Now().UTC()
	if in.Triggers != nil || in.Prompt != nil || in.Workspace != nil || in.EnvironmentID != nil || in.BudgetUSD != nil || in.Enabled != nil && *in.Enabled {
		a.RunAs = p.User.ID
	}
	wasOn := a.Enabled
	if in.Enabled != nil {
		a.Enabled, a.Paused = *in.Enabled, nil
		if !a.Enabled && wasOn {
			a.Paused = &AutomationPause{By: "user", Reason: "Turned off by hand.", At: now}
		}
	}
	if a.Enabled && (!wasOn || in.Triggers != nil) { // schedules count from now: nothing is caught up from while it was off
		a.Cron = map[string]time.Time{}
		for _, t := range a.Triggers {
			if t.Type == TriggerSchedule {
				a.Cron[t.ID] = now
			}
		}
	}
	a.Skipped = AutomationSkips{}
	a.Version++
}

// secrets makes the signing secret of every incoming address that has none.
func (s *Service) secrets(ctx context.Context, tx store.Tx, a *record) ([]AutomationSecret, error) {
	out := []AutomationSecret{}
	for _, t := range a.Triggers {
		if t.Type != TriggerIncoming || a.Secrets[t.ID] != "" {
			continue
		}
		secret, err := s.newSecret(ctx, tx, a, t.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, AutomationSecret{Trigger: t.ID, Path: IncomingPath(a.ID, t.ID), Secret: secret})
	}
	return out, nil
}

// draft is a new automation by p, checked as a change by a person is.
func (s *Service) draft(ctx context.Context, p *auth.Principal, pr *domain.Project, in *AutomationInput) (*record, error) {
	a := &record{Automation: Automation{ID: domain.NewID("auto"), ProjectID: pr.ID, CreatedBy: p.User.ID, RunAs: p.User.ID, BudgetUSD: SetBudget.Get(s.Config, s.chain(pr))}}
	if in.Triggers == nil {
		in.Triggers = &[]AutomationTrigger{}
	}
	if in.Workspace == nil {
		in.Workspace = &AutomationWorkspace{}
	}
	if err := s.apply(a, *in); err != nil {
		return nil, err
	}
	return a, s.checked(ctx, p, a, *in)
}

// Check is Create, or with an id Update, without changing anything: what the
// project file's plan asks.
func (s *Service) Check(ctx context.Context, p *auth.Principal, projectID, id string, in AutomationInput) error {
	name := strings.Join(strings.Fields(clean(*in.Name)), " ")
	if name != *in.Name {
		return invalid("write the name without extra spaces or special characters: %q", name)
	}
	if id == "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
		if err != nil {
			return err
		}
		_, err = s.draft(ctx, p, pr, &in)
		return err
	}
	a, err := s.load(ctx, s.Store, id)
	if err != nil {
		return err
	}
	if err := s.apply(a, in); err != nil {
		return err
	}
	return s.checked(ctx, p, a, in)
}

// unnamed refuses a second automation of the same name: the name is its key in the project file.
func unnamed(list []*store.Record, a *record) error {
	for _, rec := range list {
		if o, err := decode(rec); err == nil && o.ID != a.ID && o.Name == a.Name {
			return fmt.Errorf("%w: this project already has an automation named %q: choose another name", store.ErrConflict, a.Name)
		}
	}
	return nil
}

// Create adds an automation to a project. The secrets are those of its new incoming addresses.
func (s *Service) Create(ctx context.Context, p *auth.Principal, projectID string, in AutomationInput) (*Automation, []AutomationSecret, error) {
	pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
	if err != nil {
		return nil, nil, err
	}
	a, err := s.draft(ctx, p, pr, &in)
	if err != nil {
		return nil, nil, err
	}
	s.set(a, p, in)
	var secrets []AutomationSecret
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.Store.Tx(ctx, func(tx store.Tx) error {
		l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindAutomation, Scope: "project", ScopeIDs: []string{pr.ID}}, store.Page{Limit: SetMaxPerProject.Get(s.Config, config.Instance)})
		if err != nil {
			return err
		}
		if most := SetMaxPerProject.Get(s.Config, config.Instance); len(l.Items) >= most {
			return fmt.Errorf("%w: this project has %d automations, the most automations.max_per_project allows: delete one, or raise the setting", store.ErrConflict, most)
		}
		if err := unnamed(l.Items, a); err != nil {
			return err
		}
		if secrets, err = s.secrets(ctx, tx, a); err != nil {
			return err
		}
		return s.save(ctx, tx, a)
	})
	if err != nil {
		return nil, nil, err
	}
	s.poke()
	return a.view(s.Now()), secrets, nil
}

// Update changes an automation. match, when not nil, is the version the caller read.
func (s *Service) Update(ctx context.Context, p *auth.Principal, id string, in AutomationInput, match func(version int) error) (*Automation, []AutomationSecret, error) {
	var a *record
	var secrets []AutomationSecret
	// The checks ask providers, so they run before the lock; the change itself is made again under it.
	draft, err := s.load(ctx, s.Store, id)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err := s.Authz.Env(ctx, p, authz.Edit, draft.EnvironmentID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err // one whose environment is gone can be moved by whoever may edit the new one
	}
	if err := s.apply(draft, in); err != nil {
		return nil, nil, err
	}
	if off := in.Enabled != nil && !*in.Enabled; !off || in.EnvironmentID != nil || in.Workspace != nil || in.Triggers != nil {
		if err := s.checked(ctx, p, draft, in); err != nil {
			return nil, nil, err
		}
	}
	version := draft.Version
	s.mu.Lock()
	defer s.mu.Unlock()
	err = s.Store.Tx(ctx, func(tx store.Tx) error {
		if a, err = s.load(ctx, tx, id); err != nil {
			return err
		}
		if a.Version != version {
			return fmt.Errorf("%w: someone else changed the automation just now: load it again and repeat your change", store.ErrConflict)
		}
		if match != nil {
			if err := match(a.Version); err != nil {
				return err
			}
		}
		was := a.Name
		if err := s.apply(a, in); err != nil {
			return err
		}
		if a.Name != was {
			l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kindAutomation, Scope: "project", ScopeIDs: []string{a.ProjectID}}, store.Page{Limit: SetMaxPerProject.Get(s.Config, config.Instance)})
			if err != nil {
				return err
			}
			if err := unnamed(l.Items, a); err != nil {
				return err
			}
		}
		s.set(a, p, in)
		if err := s.dropWaiting(ctx, tx, a); err != nil {
			return err
		}
		if secrets, err = s.secrets(ctx, tx, a); err != nil {
			return err
		}
		return s.save(ctx, tx, a)
	})
	if err != nil {
		return nil, nil, err
	}
	s.poke()
	return a.view(s.Now()), secrets, nil
}

// Get returns an automation.
func (s *Service) Get(ctx context.Context, id string) (*Automation, error) {
	a, err := s.load(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	return a.view(s.Now()), nil
}

// List returns a project's automations, oldest first (one query).
func (s *Service) List(ctx context.Context, projectID string) ([]*Automation, error) {
	list, err := s.all(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]*Automation, 0, len(list))
	for _, a := range list {
		out = append(out, a.view(s.Now()))
	}
	return out, nil
}

// Runs lists an automation's runs, newest first; next is the following page's after.
func (s *Service) Runs(ctx context.Context, id string, page store.Page) ([]*AutomationRun, string, error) {
	l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: kindRun, Scope: "automation", ScopeIDs: []string{id}, Newest: true}, page)
	if err != nil {
		return nil, "", err
	}
	out := make([]*AutomationRun, 0, len(l.Items))
	for _, rec := range l.Items {
		var r AutomationRun
		if json.Unmarshal(rec.Data, &r) == nil {
			out = append(out, &r)
		}
	}
	return out, l.Next, nil
}

// GetRun returns one run.
func (s *Service) GetRun(ctx context.Context, id string) (*AutomationRun, error) {
	r, err := s.loadRun(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	return &r.AutomationRun, nil
}

// Delete removes an automation, its runs and what they still do. Opened pull requests stay.
func (s *Service) Delete(ctx context.Context, id string) error {
	if _, err := s.load(ctx, s.Store, id); err != nil {
		return err
	}
	return s.remove(ctx, id)
}

func (s *Service) remove(ctx context.Context, id string) error {
	var tasks []string
	s.mu.Lock()
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		a, err := s.load(ctx, tx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, kind := range []string{kindRun, kindSeen} {
			page := store.Page{Limit: 1000}
			for {
				l, err := tx.ListRecords(ctx, store.RecordFilter{Kind: kind, Scope: "automation", ScopeIDs: []string{id}}, page)
				if err != nil {
					return err
				}
				for _, rec := range l.Items {
					var r AutomationRun
					if kind == kindRun && json.Unmarshal(rec.Data, &r) == nil && r.TaskID != "" && !over(r.State) {
						tasks = append(tasks, r.TaskID)
					}
					if err := tx.DeleteRecord(ctx, kind, rec.ID); err != nil {
						return err
					}
				}
				if l.Next == "" {
					break
				}
				page.After = l.Next
			}
		}
		if err := tx.DeleteRecord(ctx, kindAutomation, id); err != nil {
			return err
		}
		return tx.Emit(store.NewEvent(ctx, Topic(a.ProjectID), KindDeleted, id, map[string]string{"id": id, "projectId": a.ProjectID}))
	})
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if _, err := s.Tasks.Cancel(ctx, t); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.Logger.Warn("automations: stopping the task of a deleted automation", "task", t, "err", err)
		}
	}
	return nil
}

// Cancel stops a run, or drops the change of one that waits for a person.
func (s *Service) Cancel(ctx context.Context, id string) (*AutomationRun, error) {
	run, err := s.loadRun(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	if over(run.State) {
		return nil, fmt.Errorf("%w: the run is already over (%s)", store.ErrConflict, run.State)
	}
	if run.TaskID != "" {
		t, err := s.Tasks.Cancel(ctx, run.TaskID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && t.State != coding.StateCancelled && t.Automation != nil { // it was over a moment before, maybe with a pull request
			if err := s.taskChanged(ctx, t); err != nil {
				return nil, err
			}
			if run, err = s.loadRun(ctx, s.Store, id); err != nil {
				return nil, err
			}
			if over(run.State) {
				return nil, fmt.Errorf("%w: the run is already over (%s)", store.ErrConflict, run.State)
			}
		}
	}
	if err := s.end(ctx, id, StateCancelled, "Cancelled."); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, id)
}

// Run starts an automation now, on the latest event that matches one of its
// triggers (p started it; it still runs as RunAs, and off ones run too, so
// they can be tried before they are turned on).
func (s *Service) Run(ctx context.Context, p *auth.Principal, id string) (*AutomationRun, error) {
	a, err := s.load(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	pr, err := s.Store.GetProject(ctx, a.ProjectID)
	if err != nil {
		return nil, err
	}
	if _, ps := s.problems(ctx, pr, a.EnvironmentID, a.Workspace.Source); len(ps) > 0 {
		return nil, invalid("it cannot run yet. %s", ps[0].Message)
	}
	now := s.Now().UTC()
	st := start{automation: id, key: domain.NewID("manual"), at: now, cause: AutomationCause{Type: TriggerManual, By: p.User.ID, Title: "Started by hand", At: now}}
	ev, m, t, err := s.latest(ctx, a)
	if err != nil {
		return nil, err
	}
	if m != nil {
		if st.attachment, err = s.quoteEvent(ctx, s.chain(pr), m); err != nil {
			return nil, err
		}
		st.cause.Event, st.cause.Title, st.cause.Link, st.cause.Seq, st.cause.Trigger = m.Type, m.Title, m.Link, ev.Seq, t.ID
	}
	return s.admit(ctx, st)
}

// latest finds the newest event that would start a, among the project's last
// automations.try.lookback events (nil: none).
func (s *Service) latest(ctx context.Context, a *record) (domain.Event, *webhooks.Mapped, *AutomationTrigger, error) {
	none := domain.Event{}
	if !slices.ContainsFunc(a.Triggers, func(t AutomationTrigger) bool { return t.Type == TriggerEvent }) {
		return none, nil, nil, nil
	}
	envs, err := s.Store.ListEnvironments(ctx, a.ProjectID)
	if err != nil {
		return none, nil, nil, err
	}
	topics := []string{domain.TopicProject(a.ProjectID)}
	for _, e := range envs {
		topics = append(topics, domain.TopicEnv(e.ID))
	}
	head, err := s.Store.HeadSeq(ctx)
	if err != nil {
		return none, nil, nil, err
	}
	n := SetTryLookback.Get(s.Config, config.Instance)
	evs, err := s.Store.EventsAfter(ctx, head-min(head, uint64(n)), topics, n) //nolint:gosec // ranged
	if err != nil {
		return none, nil, nil, err
	}
	for _, ev := range slices.Backward(evs) {
		m := s.Map(ctx, ev)
		if m == nil || noTrigger(m.Type) {
			continue
		}
		t := a.matches(m)
		if t == nil {
			continue
		}
		if _, err := s.origin(ctx, m); errors.Is(err, errForeign) {
			continue
		} else if err != nil {
			return none, nil, nil, err
		}
		return ev, m, t, nil
	}
	return none, nil, nil, nil
}

// AutomationStart is a starting point for a new automation.
type AutomationStart struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Triggers    []AutomationTrigger `json:"triggers" nullable:"false"`
	Prompt      string              `json:"prompt"`
}

// Starts are what a new automation can begin from instead of an empty form.
var Starts = []AutomationStart{
	{ID: "fix-deployment", Name: "Fix a failed deployment", Description: "Reads the build and deploy log, finds the cause and opens a fix.",
		Triggers: []AutomationTrigger{{Type: TriggerEvent, Events: []string{"deployment.failed"}}},
		Prompt: "A deployment failed. Read its log and the code it was built from, find the cause, and fix it in this repository with the smallest change that works. " +
			"Run the build or the tests that failed, if they run here. If the cause is not in this repository (a full disk, a registry that is down, a missing variable), change nothing and say what it is."},
	{ID: "look-at-errors", Name: "Look at a new error", Description: "When your logs show an error they never showed before, looks for the cause in the code.",
		Triggers: []AutomationTrigger{{Type: TriggerEvent, Events: []string{"issue.new"}}},
		Prompt: "A service printed an error it never printed before. Find the code that explains it and fix the cause, with a test that fails without the fix when the project has tests. " +
			"If the event does not say enough to be sure, change nothing and say what to look at next."},
	{ID: "update-dependencies", Name: "Update dependencies", Description: "Every Monday morning: updates what can be updated safely, and runs the tests.",
		Triggers: []AutomationTrigger{{Type: TriggerSchedule, Schedule: "0 9 * * 1"}},
		Prompt: "Update this project's dependencies to their newest compatible versions (patch and minor; no major versions), with the project's own package manager, lockfile included. " +
			"Run the build and the tests, and leave out an update that breaks them. In the summary, list what changed, from which version to which. If everything is up to date, change nothing."},
	{ID: "triage-vulnerability", Name: "Triage a vulnerability", Description: "When a scan of your running images finds a new vulnerability, updates what carries it.",
		Triggers: []AutomationTrigger{{Type: TriggerEvent, Events: []string{"scan.findings.new"}}},
		Prompt: "A scan found new vulnerabilities in images built from this repository. Find which dependency or base image carries each one, and update it to the first version that fixes it. " +
			"Run the build and the tests. In the summary, say for each finding whether this code can reach the vulnerable part. Change nothing for a finding that does not come from this repository."},
}

// AutomationOptions is what a new automation can be made of here.
type AutomationOptions struct {
	Enabled   bool                        `json:"enabled" doc:"automations.enabled in this project."`
	Problems  []AutomationProblem         `json:"problems" nullable:"false" doc:"What keeps automations from running here. Empty: nothing does."`
	Starts    []AutomationStart           `json:"starts" nullable:"false"`
	Events    []webhooks.WebhookEventType `json:"events" nullable:"false" doc:"The events an automation can start on."`
	BudgetUSD float64                     `json:"budgetUsd" doc:"The budget a new one starts with."`
	Image     string                      `json:"image" doc:"The sandbox image when workspace.image is empty."`
	Protected []string                    `json:"protected" nullable:"false" doc:"Files whose changes wait for a person's click (coding.protected_paths)."`
}

// OptionsFor says what a project's automations can be made of, and what is missing.
func (s *Service) OptionsFor(ctx context.Context, pr *domain.Project, envID string) *AutomationOptions {
	chain := s.chain(pr)
	_, ps := s.problems(ctx, pr, envID, "")
	return &AutomationOptions{Enabled: Flag.On(s.Config, chain), Problems: ps, Starts: Starts, Events: Events(), BudgetUSD: SetBudget.Get(s.Config, chain),
		Image: coding.SetImage.Get(s.Config, chain), Protected: coding.Protected(s.Config, chain)}
}
