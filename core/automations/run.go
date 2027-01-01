package automations

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// change runs fn on an automation and one of its runs under the lock and
// saves both; errKeep from fn leaves them as they are.
func (s *Service) change(ctx context.Context, id string, fn func(tx store.Tx, a *record, run *runRecord) error) (*record, *runRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var a *record
	var run *runRecord
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if run, err = s.loadRun(ctx, tx, id); err != nil {
			return err
		}
		if a, err = s.load(ctx, tx, run.AutomationID); err != nil {
			return err
		}
		if err := fn(tx, a, run); err != nil {
			return err
		}
		if err := s.saveRun(ctx, tx, a, run); err != nil {
			return err
		}
		return s.save(ctx, tx, a)
	})
	return a, run, err
}

// errKeep leaves change without saving.
var errKeep = errors.New("nothing to change")

// launch starts the run in the background: what it asks (permissions,
// providers) must not hold up the event log.
func (s *Service) launch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := s.base
	if ctx.Err() != nil { // the server stops: the next one starts it (reconcile)
		return
	}
	if _, busy := s.launching.LoadOrStore(id, true); busy {
		return
	}
	s.wg.Go(func() {
		defer s.launching.Delete(id)
		if err := s.begin(ctx, id); err != nil && ctx.Err() == nil {
			s.Logger.Warn("automations: a run did not start", "run", id, "err", err)
			_ = s.end(ctx, id, StateFailed, Sentence(err)) // logged there; reconcile finds it
		}
	})
}

// errGone: the person an automation runs as may no longer do what it does.
type errGone struct{ reason string }

func (e errGone) Error() string { return e.reason }

// allowed checks the person an automation runs as, now: the account, the
// role in the environment, and the repository provider ("": not chosen yet).
func (s *Service) allowed(ctx context.Context, a *record, source string) (*domain.Project, error) {
	u, err := s.Store.GetUser(ctx, a.RunAs)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errGone{"The person it runs as has no account here any more."}
	}
	if err != nil {
		return nil, err
	}
	who := firstNonEmpty(u.Name, u.Email)
	if u.DisabledAt != nil {
		return nil, errGone{"It runs as " + who + ", whose account is turned off."}
	}
	p := &auth.Principal{User: u}
	_, pr, err := s.Authz.Env(ctx, p, authz.Edit, a.EnvironmentID)
	switch {
	case errors.Is(err, store.ErrNotFound): // also what someone who may not even see it gets
		if _, gerr := s.Store.GetEnvironment(ctx, a.EnvironmentID); gerr == nil {
			return nil, errGone{"It runs as " + who + ", who may no longer edit this environment."}
		} else if !errors.Is(gerr, store.ErrNotFound) {
			return nil, gerr
		}
		return nil, errGone{"The environment it works in was deleted."}
	case errors.Is(err, authz.ErrForbidden):
		return nil, errGone{"It runs as " + who + ", who may no longer edit this environment."}
	case err != nil:
		return nil, err
	case pr.ID != a.ProjectID:
		return nil, errGone{"The environment it works in belongs to another project."}
	}
	if s.MaySource != nil && source != "" {
		err := s.MaySource(ctx, p, source, pr)
		var said interface{ GetStatus() int }
		if errors.Is(err, authz.ErrForbidden) || errors.Is(err, store.ErrNotFound) || errors.As(err, &said) && said.GetStatus() == http.StatusForbidden {
			return nil, errGone{"It runs as " + who + ", who may not use its repository provider: " + err.Error()}
		}
		if err != nil { // the question failed, which says nothing about the person
			return nil, err
		}
	}
	return pr, nil
}

// begin submits the run's coding task.
func (s *Service) begin(ctx context.Context, id string) error {
	run, err := s.loadRun(ctx, s.Store, id)
	if err != nil {
		return err
	}
	if run.State != StateRunning || run.TaskID != "" {
		return nil
	}
	a, err := s.load(ctx, s.Store, run.AutomationID)
	if err != nil {
		return err
	}
	if !a.Enabled && run.Cause.Type != TriggerManual {
		return s.end(ctx, id, StateCancelled, turnedOff)
	}
	pr, err := s.allowed(ctx, a, "")
	source := a.Workspace.Source
	if err == nil {
		var ps []AutomationProblem
		if source, ps = s.problems(ctx, pr, a.EnvironmentID, source); len(ps) > 0 {
			state := StateFailed
			if ps[0].Code == "off" {
				state = StateCancelled
			}
			return s.end(ctx, id, state, ps[0].Message)
		}
		pr, err = s.allowed(ctx, a, source)
	}
	var gone errGone
	if errors.As(err, &gone) {
		return errors.Join(s.end(ctx, id, StateFailed, gone.reason),
			s.pause(ctx, a.ID, gone.reason+" Someone who may edit it can turn it on again; it then runs as them."))
	}
	if err != nil {
		return err
	}
	_, run, err = s.change(ctx, id, func(_ store.Tx, _ *record, run *runRecord) error { // before its task, which may ask for a host at once (Origin)
		if over(run.State) {
			return errKeep // cancelled meanwhile
		}
		run.RunAs, run.Workspace = a.RunAs, a.Workspace
		run.Workspace.Source = source
		return nil
	})
	if errors.Is(err, errKeep) {
		return nil
	} else if err != nil {
		return err
	}
	env := coding.Env{ID: a.EnvironmentID, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID}
	t, err := s.Tasks.Submit(ctx, env, a.RunAs, coding.NewTask{Prompt: a.Prompt, Repository: a.Workspace.Repository, BaseBranch: a.Workspace.BaseBranch, Source: source,
		Headless: true, Title: a.Name, Origin: s.originOf(pr, a, run)})
	if err != nil {
		return err
	}
	_, _, err = s.change(context.WithoutCancel(ctx), id, func(_ store.Tx, _ *record, run *runRecord) error {
		if over(run.State) || run.TaskID != "" {
			return errKeep // cancelled meanwhile, or the task's own event was faster
		}
		run.TaskID, run.Message = t.ID, "The agent is at work."
		return nil
	})
	if errors.Is(err, errKeep) {
		if run, lerr := s.loadRun(ctx, s.Store, id); lerr == nil && over(run.State) && run.State == StateCancelled {
			_, err = s.Tasks.Cancel(context.WithoutCancel(ctx), t.ID)
			return err
		}
		return nil
	}
	if err != nil { // the task runs: its own events tie it to the run (taskChanged)
		s.Logger.Warn("automations: a started run was not saved", "run", id, "task", t.ID, "err", err)
	}
	return nil
}

// originOf is what run adds to its coding task.
func (s *Service) originOf(pr *domain.Project, a *record, run *runRecord) *coding.Origin {
	chain, id := s.chain(pr), run.ID
	return &coding.Origin{
		TaskAutomation: coding.TaskAutomation{ID: a.ID, Name: a.Name, RunID: id},
		Branch:         coding.SetBranchPrefix.Get(s.Config, chain) + "auto/" + slug(a.Name) + "-" + strings.TrimPrefix(id, "arun_"),
		Attachment:     run.Attachment, Image: run.Workspace.Image, Setup: run.Workspace.Setup, Timeout: SetRunTimeout.Get(s.Config, chain),
		Check: func(ctx context.Context) error { return s.withinBudget(ctx, id) },
		Spent: func(ctx context.Context, am ai.Amount) { s.spent(ctx, id, am) },
	}
}

// Origin is originOf for a task that goes on after somebody answered it: the person it runs as may have lost their rights since.
func (s *Service) Origin(ctx context.Context, id string) (*coding.Origin, error) {
	run, err := s.loadRun(ctx, s.Store, id)
	if err != nil {
		return nil, err
	}
	a, err := s.load(ctx, s.Store, run.AutomationID)
	if err != nil {
		return nil, err
	}
	as := *a
	as.RunAs = run.RunAs // who changed the automation since has no part in it
	pr, err := s.allowed(ctx, &as, run.Workspace.Source)
	if err != nil {
		return nil, err
	}
	return s.originOf(pr, a, run), nil
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(t string) string {
	t = strings.Trim(notSlug.ReplaceAllString(strings.ToLower(t), "-"), "-")
	return firstNonEmpty(strings.Trim(t[:min(len(t), 40)], "-"), "run")
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// ---- the budget ----

func (r *record) overBudget(now time.Time) string {
	next := now.UTC().AddDate(0, 1, 1-now.UTC().Day())
	return fmt.Sprintf("automation %q used %s of its $%.2f for this month. Raise its budget, or wait until %s (UTC)", r.Name, money(r.used(now)), r.BudgetUSD, next.Format("Jan 2"))
}

// withinBudget is asked before every model turn.
func (s *Service) withinBudget(ctx context.Context, id string) error {
	run, err := s.loadRun(ctx, s.Store, id)
	if err != nil {
		return err
	}
	a, err := s.load(ctx, s.Store, run.AutomationID)
	if err != nil {
		return err
	}
	pr, err := s.Store.GetProject(ctx, a.ProjectID)
	if err != nil {
		return err
	}
	if chain := s.chain(pr); !Flag.On(s.Config, chain) || !coding.Enabled(s.Config, chain) {
		return fmt.Errorf("it was stopped: an admin turned automations or coding tasks off here while it ran (%s, %s)", SetEnabled.Key, coding.SetEnabled.Key)
	}
	if run.Unpriced != "" {
		return fmt.Errorf("%w: %s", coding.ErrBudget, run.Unpriced)
	}
	if now := s.Now(); a.used(now) >= a.budget() {
		return fmt.Errorf("%w: %s", coding.ErrBudget, a.overBudget(now))
	}
	return nil
}

// spent adds what one model turn cost.
func (s *Service) spent(ctx context.Context, id string, am ai.Amount) {
	_, _, err := s.change(ctx, id, func(_ store.Tx, a *record, run *runRecord) error {
		if am.CostMicros == 0 && am.Unpriced == 0 {
			return errKeep
		}
		run.CostMicros += am.CostMicros
		a.thisMonth(s.Now()).CostMicros += am.CostMicros
		if am.Unpriced > 0 {
			run.Unpriced = "what the model costs is not known, so it cannot be held to a budget: it has no price, or its provider did not say how many tokens it used. Set a price in Settings → AI → Spend → Prices, or choose another model"
		}
		return nil
	})
	if err != nil && !errors.Is(err, errKeep) {
		s.Logger.Warn("automations: a run's cost was not counted", "run", id, "err", err)
	}
}

// ---- how runs end ----

// end finishes a run that has no task to finish it.
func (s *Service) end(ctx context.Context, id, state, message string) error {
	return s.settle(context.WithoutCancel(ctx), id, func(run *runRecord) bool {
		run.State, run.Message = state, message
		return true
	})
}

// settle changes a run with fn (false: nothing to change), frees its place
// when it no longer runs, and starts the one that waits.
func (s *Service) settle(ctx context.Context, id string, fn func(run *runRecord) bool) error {
	next := ""
	before := ""
	a, run, err := s.change(ctx, id, func(tx store.Tx, a *record, run *runRecord) error {
		before = run.State
		if over(run.State) || !fn(run) {
			return errKeep
		}
		now := s.Now().UTC()
		if over(run.State) {
			run.FinishedAt, run.Attachment, run.Asks = &now, "", false
		}
		if run.State == StateRunning {
			return nil
		}
		if a.WaitingRun == id && run.State != StateWaiting {
			a.WaitingRun = ""
		}
		if a.ActiveRun == id {
			a.ActiveRun = ""
			if a.WaitingRun != "" {
				w, err := s.loadRun(ctx, tx, a.WaitingRun)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if a.WaitingRun = ""; w != nil {
					next, a.ActiveRun = w.ID, w.ID
					w.State, w.Message, w.StartedAt = StateRunning, "Starting.", &now
					return s.saveRun(ctx, tx, a, w)
				}
			}
		}
		return nil
	})
	if errors.Is(err, errKeep) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		s.Logger.Warn("automations: a run's end was not saved", "run", id, "err", err)
		return fmt.Errorf("run %s: its end was not saved: %w", id, err)
	}
	if next != "" {
		s.launch(next)
	}
	if run.State == before {
		return nil
	}
	switch run.State {
	case StateDone:
		if run.PullRequest != nil {
			s.tell(ctx, a, EventOpened, fmt.Sprintf("%s opened pull request #%d", a.Name, run.PullRequest.Number), run.PullRequest.URL, "opened:"+id, nil)
		}
	case StateHeld:
		s.tell(ctx, a, EventNeedsReview, a.Name+" waits for you", run.Message, "held:"+id, []string{run.RunAs})
	}
	return nil
}

// taskChanged follows a run's coding task.
func (s *Service) taskChanged(ctx context.Context, t *coding.CodingTask) error {
	id := t.Automation.RunID
	retry := false
	err := s.settle(ctx, id, func(run *runRecord) bool {
		if run.TaskID != "" && run.TaskID != t.ID || run.Before == t.ID {
			return false // an earlier attempt
		}
		fresh := run.TaskID == ""
		asked := run.Asks
		run.TaskID, run.Asks = t.ID, t.State == coding.StateAsking
		switch t.State {
		case coding.StateDone:
			run.State, run.Message, run.PullRequest = StateDone, t.Message, t.PR
		case coding.StateHeld:
			if run.State == StateHeld && run.Message == t.Message {
				return false
			}
			run.State, run.Message = StateHeld, t.Message
		case coding.StateCancelled:
			run.State, run.Message = StateCancelled, "Cancelled."
		case coding.StateFailed:
			switch {
			case t.Reason == coding.ReasonNoChange:
				run.State, run.Message = StateNothing, "The agent found nothing to change. Its transcript says why."
			case t.Reason == coding.ReasonInterrupted && run.Attempt == 1:
				run.TaskID, run.Before, run.Attempt, run.State, run.Message, retry = "", t.ID, 2, StateRunning, "Kild restarted while it ran: trying once more.", true
			case run.Attempt > 1 && strings.Contains(t.Message, "already exists"):
				run.State, run.Message = StateFailed, "Kild restarted during the first attempt, and its branch "+t.Branch+" is on the forge already: its pull request probably opened just before. Look for it there."
			default:
				run.State, run.Message = StateFailed, t.Message
			}
		default:
			if !fresh && run.Asks == asked && (!run.Asks || run.Message == t.Message) {
				return false
			}
			if run.Message = "The agent is at work."; run.Asks {
				run.Message = t.Message
			}
		}
		return true
	})
	if err == nil && retry {
		s.launch(id)
	}
	return err
}

// open is the runs of an automation that are not over, as far as its record knows.
func (r *record) open() []string {
	var out []string
	for _, id := range []string{r.WaitingRun, r.ActiveRun} { // the waiting one first: it must not start when the active one ends
		if id != "" {
			out = append(out, id)
		}
	}
	for _, d := range r.Recent {
		if d.State == StateHeld {
			out = append(out, d.ID)
		}
	}
	return out
}

// taskDeleted ends the run of a task someone deleted.
func (s *Service) taskDeleted(ctx context.Context, taskID string) error {
	list, err := s.all(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		for _, id := range a.open() {
			if run, err := s.loadRun(ctx, s.Store, id); err == nil && run.TaskID == taskID {
				errs = append(errs, s.end(ctx, id, StateCancelled, "Its coding task was deleted."))
			}
		}
	}
	return errors.Join(errs...)
}

// reconcile picks up runs that a stop of the server, or a write that failed,
// left open: one whose task never started is started, one whose task ended is ended.
func (s *Service) reconcile(ctx context.Context) {
	list, err := s.all(ctx)
	if err != nil {
		s.Logger.Warn("automations: looking for interrupted runs", "err", err)
		return
	}
	for _, a := range list {
		if a.ActiveRun == "" {
			continue
		}
		run, err := s.loadRun(ctx, s.Store, a.ActiveRun)
		if err != nil {
			s.Logger.Warn("automations: an open run is not readable", "automation", a.ID, "run", a.ActiveRun, "err", err)
			s.free(ctx, a.ID, a.ActiveRun)
			continue
		}
		if run.TaskID == "" {
			s.launch(run.ID)
			continue
		}
		t, _, err := s.Tasks.Get(ctx, run.TaskID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			_ = s.end(ctx, run.ID, StateCancelled, "Its coding task was deleted.") // logged there, like taskChanged: the next look tries again
		case err == nil && t.Automation != nil:
			_ = s.taskChanged(ctx, t)
		}
	}
}

// free empties the place of a run whose record is gone.
func (s *Service) free(ctx context.Context, id, run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Store.Tx(ctx, func(tx store.Tx) error {
		a, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if a.ActiveRun == run {
			a.ActiveRun = ""
		}
		return s.save(ctx, tx, a)
	}); err != nil {
		s.Logger.Warn("automations: freeing a lost run", "automation", id, "err", err)
	}
}

// ---- pausing ----

// pause turns an automation off for a reason of Kild's own and tells the project's admins.
func (s *Service) pause(ctx context.Context, id, reason string) error {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	var a *record
	err := s.Store.Tx(ctx, func(tx store.Tx) error {
		var err error
		if a, err = s.load(ctx, tx, id); err != nil {
			return err
		}
		if !a.Enabled {
			return errKeep
		}
		a.Enabled, a.Paused = false, &AutomationPause{By: "kild", Reason: reason, At: s.Now().UTC()}
		if err := s.dropWaiting(ctx, tx, a); err != nil {
			return err
		}
		return s.save(ctx, tx, a)
	})
	s.mu.Unlock()
	if errors.Is(err, errKeep) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("pausing automation %s: %w", id, err)
	}
	s.tell(ctx, a, EventPaused, "\""+a.Name+"\" is paused", reason, "paused:"+a.Paused.At.Format("20060102T150405"), s.admins(ctx, a.ProjectID))
	return nil
}

const turnedOff = "The automation was turned off before this run started."

// dropWaiting cancels the run that waits when a was turned off; one a person started stays. The caller saves a.
func (s *Service) dropWaiting(ctx context.Context, tx store.Tx, a *record) error {
	if a.Enabled || a.WaitingRun == "" {
		return nil
	}
	w, err := s.loadRun(ctx, tx, a.WaitingRun)
	if errors.Is(err, store.ErrNotFound) {
		a.WaitingRun = ""
		return nil
	}
	if err != nil || w.Cause.Type == TriggerManual {
		return err
	}
	now := s.Now().UTC()
	a.WaitingRun = ""
	w.State, w.Message, w.FinishedAt, w.Attachment = StateCancelled, turnedOff, &now, ""
	return s.saveRun(ctx, tx, a, w)
}

// admins are the people who look after a project: its owners and its workspace's.
func (s *Service) admins(ctx context.Context, projectID string) []string {
	var out []string
	add := func(scope domain.MemberScope, id, role string) {
		ms, err := s.Store.ListMemberships(ctx, store.MembershipFilter{Scope: scope, ScopeID: id})
		if err != nil {
			s.Logger.Warn("automations: whom to tell", "err", err)
		}
		for _, m := range ms {
			if m.Role == role {
				out = append(out, m.UserID)
			}
		}
	}
	add(domain.MemberOfProject, projectID, string(domain.ProjectOwner))
	if pr, err := s.Store.GetProject(ctx, projectID); err == nil && pr.WorkspaceID != "" {
		add(domain.MemberOfWorkspace, pr.WorkspaceID, string(domain.WorkspaceAdmin))
	}
	return out
}

// AutomationProblem is something that keeps automations of a project from running.
type AutomationProblem struct {
	Code    string `json:"code" enum:"off,coding,price"`
	Message string `json:"message" doc:"What is missing and how to fix it."`
	Setting string `json:"setting,omitempty" doc:"Where: a setting's key."`
}

// problems is the check before an automation is switched on, and again before
// every run. It returns the source provider too: the one given, or the one tasks pick.
func (s *Service) problems(ctx context.Context, pr *domain.Project, envID, source string) (string, []AutomationProblem) {
	out := []AutomationProblem{}
	chain := s.chain(pr)
	if !Flag.On(s.Config, chain) {
		out = append(out, AutomationProblem{Code: "off", Setting: SetEnabled.Key,
			Message: "Automations are off for this project. An instance admin can turn on automations.enabled in Settings → Automations (kild config set automations.enabled true --scope project --id " + pr.ID + ")."})
	}
	source, err := s.Tasks.Ready(ctx, coding.Env{ID: envID, ProjectID: pr.ID, WorkspaceID: pr.WorkspaceID}, source)
	if err != nil {
		out = append(out, AutomationProblem{Code: "coding", Message: Sentence(err)})
	} else if s.Priced != nil {
		unpriced := func(whose, model, instance string) {
			out = append(out, AutomationProblem{Code: "price", Message: fmt.Sprintf(
				"Kild knows no price for the model %s (%s on %s), so it cannot hold an automation to its budget. Set one in Settings → AI → Spend → Prices, or choose another model.", whose, firstNonEmpty(model, "the default"), instance)})
		}
		instance, model, priced, err := s.Priced(ctx, &ai.Loop{Chain: chain, Coding: true})
		if err != nil {
			out = append(out, AutomationProblem{Code: "coding", Message: Sentence(err)})
		} else if !priced {
			unpriced("coding tasks ask", model, instance)
		} else if l := coding.Judge(s.Config, chain); l != nil { // one that cannot be asked allows nothing, and keeps nobody from working
			if instance, model, priced, err := s.Priced(ctx, l); err == nil && !priced {
				unpriced("that decides about hosts", model, instance)
			}
		}
	}
	return source, out
}

// Sentence is an error as a sentence for people.
func Sentence(err error) string {
	m := strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")
	if m == "" {
		return m
	}
	if m = strings.ToUpper(m[:1]) + m[1:]; !strings.HasSuffix(m, ".") {
		m += "."
	}
	return m
}
