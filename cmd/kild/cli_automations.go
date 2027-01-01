package main

// kild automations (core/api/ops_automations.go, D354): an event, a schedule
// or a signed request starts a coding task that opens a pull request. And
// kild agent task: the coding tasks themselves, for scripts and by hand.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
)

type apiTrigger struct {
	ID           string   `json:"id,omitempty"`
	Type         string   `json:"type"`
	Events       []string `json:"events,omitempty"`
	Environments []string `json:"environments,omitempty"`
	Schedule     string   `json:"schedule,omitempty"`
	Timezone     string   `json:"timezone,omitempty"`
	Path         string   `json:"path,omitempty"`
}

type apiAutomationWorkspace struct {
	Repository string `json:"repository"`
	BaseBranch string `json:"baseBranch,omitempty"`
	Source     string `json:"source,omitempty"`
	Image      string `json:"image,omitempty"`
	Setup      string `json:"setup,omitempty"`
}

type apiAutomation struct {
	ID            string                 `json:"id"`
	ProjectID     string                 `json:"projectId"`
	EnvironmentID string                 `json:"environmentId"`
	Name          string                 `json:"name"`
	Enabled       bool                   `json:"enabled"`
	Triggers      []apiTrigger           `json:"triggers"`
	Prompt        string                 `json:"prompt"`
	Workspace     apiAutomationWorkspace `json:"workspace"`
	BudgetUSD     float64                `json:"budgetUsd"`
	Paused        *struct {
		By     string `json:"by"`
		Reason string `json:"reason"`
	} `json:"paused"`
	Month struct {
		CostMicros uint64 `json:"costMicros"`
		Runs       int    `json:"runs"`
	} `json:"month"`
	Skipped struct {
		Busy   int `json:"busy"`
		Hourly int `json:"hourly"`
		Budget int `json:"budget"`
		Own    int `json:"own"`
		Depth  int `json:"depth"`
		Late   int `json:"late"`
	} `json:"skipped"`
	Recent []struct {
		State string `json:"state"`
	} `json:"recent"`
	NextRun *time.Time `json:"nextRun"`
}

type apiAutomationSecret struct {
	Trigger string `json:"trigger"`
	Path    string `json:"path"`
	Secret  string `json:"secret"`
}

type apiAutomationRun struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Asks    bool   `json:"asks"`
	Message string `json:"message"`
	Cause   struct {
		Type  string `json:"type"`
		Event string `json:"event"`
		Title string `json:"title"`
	} `json:"cause"`
	TaskID      string `json:"taskId"`
	PullRequest *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pullRequest"`
	CostMicros uint64    `json:"costMicros"`
	CreatedAt  time.Time `json:"createdAt"`
}

type apiCodingTask struct {
	failed        bool   // the last thing in its transcript is an error
	notOpened     bool   // which says why its pull request did not open
	ID            string `json:"id"`
	EnvironmentID string `json:"environmentId"`
	Title         string `json:"title"`
	Repository    string `json:"repository"`
	Branch        string `json:"branch"`
	State         string `json:"state"`
	Message       string `json:"message"`
	Reason        string `json:"reason"`
	Agent         string `json:"agent"`
	Headless      bool   `json:"headless"`
	PR            *struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"pullRequest"`
	Hold *struct {
		Reason string `json:"reason"`
		Digest string `json:"digest"`
		Files  []struct {
			Path       string `json:"path"`
			Protected  bool   `json:"protected"`
			Deleted    bool   `json:"deleted"`
			Size       int64  `json:"size"`
			Content    string `json:"content"`
			Truncated  bool   `json:"truncated"`
			Binary     bool   `json:"binary"`
			Executable bool   `json:"executable"`
		} `json:"files"`
	} `json:"hold"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// apiAccess are the hosts that a coding task asked for.
type apiAccess struct {
	Items     []apiAsk `json:"items"`
	MayAnswer bool     `json:"mayAnswer"`
	MayAlways bool     `json:"mayAlways"`
}

type apiAsk struct {
	ID        string `json:"id"`
	Host      string `json:"host"`
	Command   string `json:"command"`
	Reason    string `json:"reason"`
	State     string `json:"state"`
	Why       string `json:"why"`
	Always    bool   `json:"always"`
	ByName    string `json:"byName"`
	Checking  bool   `json:"checking"`
	Model     string `json:"model"`
	ModelSaid string `json:"modelSaid"`
	ByModel   bool   `json:"byModel"`
	TakenBack bool   `json:"takenBack"`
}

func (a apiAccess) which(is func(q apiAsk) bool) []apiAsk {
	return slices.DeleteFunc(slices.Clone(a.Items), func(q apiAsk) bool { return !is(q) })
}

// waiting can be answered, and a person has to answer asks: no model looks at those.
func (a apiAccess) waiting() []apiAsk {
	return a.which(func(q apiAsk) bool { return q.State == "waiting" })
}
func (a apiAccess) asks() []apiAsk {
	return a.which(func(q apiAsk) bool { return q.State == "waiting" && !q.Checking })
}

// said is the model's word on it, in quotes: a stranger's text may have steered it.
func (q apiAsk) said() string {
	switch said := oneLine(q.ModelSaid, 300); {
	case said == "":
		return ""
	case q.Model == "":
		return said
	default:
		return oneLine(q.Model, 80) + ": " + strconv.Quote(said)
	}
}

// says is what became of a question, in a line.
func (q apiAsk) says() (glyph, string) {
	host, by := oneLine(q.Host, 260), ""
	if q.ByModel && !q.TakenBack {
		by = ", by " + q.said()
	} else if q.ByName != "" {
		by = ", by " + oneLine(q.ByName, 80)
	}
	switch q.State {
	case "waiting":
		more := oneLine(firstNonEmpty(q.Command, q.Reason), 160)
		if q.Checking {
			return gActive, host + stdout.paint(rDim, stdout.dot()+"a model decides"+stdout.dot()+more)
		}
		if said := q.said(); said != "" {
			more += stdout.dot() + said
		}
		return gWarn, host + stdout.paint(rDim, stdout.dot()+more)
	case "allowed":
		line := "Allowed " + host
		if q.Always {
			line += " for the project"
		}
		return gOK, line + by
	case "denied":
		if q.TakenBack {
			return gDone, "Taken back: " + host + by
		}
		if by == "" && q.Why != "" {
			by = stdout.paint(rDim, stdout.dot()+oneLine(q.Why, 300))
		}
		return gDone, "Not allowed: " + host + by
	case "refused":
		return gDone, "Not allowed: " + host + stdout.paint(rDim, stdout.dot()+oneLine(q.Why, 300))
	}
	return gDone, "Not answered: " + host
}

type apiTaskEvent struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Code    string          `json:"code"`
	Tool    string          `json:"tool"`
	Input   json.RawMessage `json:"input"`
	Result  string          `json:"result"`
	IsError bool            `json:"isError"`
	At      time.Time       `json:"at"`
}

// plainText drops escape sequences and control characters: agents and events
// carry text from strangers, which must not steer the terminal.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}

func oneLine(s string, n int) string {
	return truncate(strings.Join(strings.Fields(plainText(s)), " "), n)
}

func dollars(micros uint64) string { return fmt.Sprintf("$%.2f", float64(micros)/1e6) }

// now is the run's state, or that of a task that asks for a host.
func (r *apiAutomationRun) now() string {
	if r.Asks {
		return "asking"
	}
	return r.State
}

// answer says how to answer a run that asks.
func (r *apiAutomationRun) answer() {
	if r.Asks {
		stdout.step("", gInfo, "Look at it and answer: kild agent task access "+r.TaskID)
	}
}

// automationGlyph is a run's or a task's state as a glyph.
func automationGlyph(state string) glyph {
	switch state {
	case "done":
		return gOK
	case "failed":
		return gFail
	case "held", "asking":
		return gWarn
	case "cancelled", "skipped", "nothing":
		return gDone
	case "idle":
		return gInfo
	}
	return gActive
}

// runWord is a run's state as people read it.
func runWord(state string) string {
	switch state {
	case "held", "asking":
		return "waits for you"
	case "nothing":
		return "nothing to change"
	}
	return state
}

// says is a trigger in words: "when deployment.failed in production".
func (t apiTrigger) says(envName func(id string) string) string {
	switch t.Type {
	case "schedule":
		return "at " + t.Schedule + " (" + firstNonEmpty(t.Timezone, "UTC") + ")"
	case "incoming":
		return "when a signed request comes in"
	}
	out := "when " + strings.Join(t.Events, " or ")
	names := make([]string, 0, len(t.Environments))
	for _, id := range t.Environments {
		names = append(names, envName(id))
	}
	if len(names) > 0 {
		out += " in " + strings.Join(names, " or ")
	}
	return out
}

func (s *scope) envName(id string) string { return firstNonEmpty(s.tree.envOf(id).Name, id) }

func automationPath(id, rest string) string { return "/v1/automations/" + url.PathEscape(id) + rest }

func (s *scope) automations() (apiProject, []apiAutomation, json.RawMessage, error) {
	p, err := s.project("")
	if err != nil {
		return p, nil, nil, err
	}
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(p.ID)+"/automations", nil, nil, &raw); err != nil {
		return p, nil, nil, err
	}
	var l struct {
		Items []apiAutomation `json:"items"`
	}
	return p, l.Items, raw, json.Unmarshal(raw, &l)
}

// automation resolves an auto_ id, or a name in the selected or attached project (asks when unclear).
func (s *scope) automation(ref string) (*apiAutomation, json.RawMessage, error) {
	if !strings.HasPrefix(ref, "auto_") {
		_, items, _, err := s.automations()
		if err != nil {
			return nil, nil, err
		}
		a, err := pickFrom("automation", "automation", ref, items, func(a apiAutomation) string { return a.ID }, func(a apiAutomation) string { return a.Name },
			func(a apiAutomation) string { return a.Name }, func(a apiAutomation) string { return a.Workspace.Repository })
		if err != nil {
			return nil, nil, err
		}
		ref = a.ID
	}
	var raw json.RawMessage
	if err := s.c.do(s.cmd.Context(), http.MethodGet, automationPath(ref, ""), nil, nil, &raw); err != nil {
		return nil, nil, err
	}
	var a apiAutomation
	return &a, raw, json.Unmarshal(raw, &a)
}

func (s *scope) triggersSay(a *apiAutomation) string {
	var ts []string
	for _, t := range a.Triggers {
		ts = append(ts, t.says(s.envName))
	}
	return strings.Join(ts, ", or ")
}

func (s *scope) showAutomation(a *apiAutomation) {
	stdout.printf("%s  %s\n", stdout.paint(rBold, a.Name), stdout.paint(rDim, a.ID))
	if a.Enabled {
		stdout.step("state", gOK, "on")
	} else if a.Paused != nil {
		stdout.step("state", gWarn, "off"+stdout.dot()+a.Paused.Reason)
	} else {
		stdout.step("state", gInfo, "off")
	}
	for _, t := range a.Triggers {
		line := upperFirst(t.says(s.envName)) + stdout.paint(rDim, stdout.dot()+t.ID)
		if t.Path != "" {
			line += stdout.dot() + s.c.url(t.Path, nil)
		}
		stdout.step("starts", gNone, line)
	}
	if a.NextRun != nil {
		stdout.step("next", gNone, a.NextRun.Local().Format("Mon Jan 2 15:04"))
	}
	stdout.step("does", gNone, strings.ReplaceAll(plainText(a.Prompt), "\n", " "))
	stdout.step("in", gNone, a.Workspace.Repository+branchSuffix(a.Workspace.BaseBranch)+stdout.dot()+"sandbox in "+s.envName(a.EnvironmentID))
	stdout.step("may", gNone, "Read this repository and open pull requests in it. It cannot merge or deploy.")
	stdout.step("budget", gNone, fmt.Sprintf("%s of $%.2f this month%s%s", dollars(a.Month.CostMicros), a.BudgetUSD, stdout.dot(), plural(a.Month.Runs, "run")))
	k := a.Skipped
	for _, x := range []struct {
		n   int
		why string
	}{{k.Busy, "one was running and one waiting"}, {k.Hourly, "the hourly limit was reached (automations.max_per_hour)"}, {k.Budget, "the month's budget was used up"},
		{k.Own, "it came from its own pull request"}, {k.Depth, "automations set each other off (automations.max_depth)"}, {k.Late, "the time passed while Kild was off"}} {
		if x.n > 0 {
			stdout.step("skipped", gWarn, fmt.Sprintf("%d: %s", x.n, x.why))
		}
	}
}

func (s *scope) showSecrets(secrets []apiAutomationSecret) {
	for _, x := range secrets {
		stderr.step("incoming", gInfo, "POST signed requests (Standard Webhooks) here. Whoever has the secret can start the automation.")
		stdout.printf("%s\n%s\n", s.c.url(x.Path, nil), x.Secret)
	}
}

func (s *scope) showRun(r *apiAutomationRun) {
	stdout.step("run", automationGlyph(r.now()), upperFirst(runWord(r.now()))+stdout.dot()+oneLine(r.Message, 200)+stdout.paint(rDim, stdout.dot()+r.ID))
	r.answer()
	if r.PullRequest != nil {
		stdout.step("pr", gOK, r.PullRequest.URL)
	}
	if r.State == "held" {
		stdout.note("", "Read the change and open its pull request: kild agent task release "+r.TaskID)
	}
}

// followTask prints what came to a coding task's transcript after since, as it
// grows, until the task stops moving. Ctrl+C stops following, not the task.
func followTask(ctx context.Context, c *apiClient, id string, poll time.Duration, since time.Time) (*apiCodingTask, error) {
	said := ""
	for {
		var v struct {
			Task   apiCodingTask  `json:"task"`
			Events []apiTaskEvent `json:"events"`
			Access apiAccess      `json:"access"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/coding-tasks/"+url.PathEscape(id), nil, nil, &v); err != nil {
			if ctx.Err() != nil {
				stderr.note("", "Stopped following; the task goes on. Look again: kild agent task show "+id)
			}
			return nil, err
		}
		over := slices.Contains([]string{"held", "idle", "done", "failed", "cancelled"}, v.Task.State) || v.Task.State == "asking" && (!interactive() || !v.Access.MayAnswer)
		n := len(v.Events)
		var last apiTaskEvent
		if n > 0 {
			last = v.Events[n-1]
		}
		if !over && last.Type == "text" || over && last.Type == "error" {
			n-- // a text still grows, so it is printed once it is whole; and how it failed is the command's own answer
		}
		v.Task.failed = over && last.Type == "error"
		v.Task.notOpened = v.Task.failed && last.Code == "pull_request"
		seen := since
		for _, e := range v.Events[:n] {
			if !e.At.After(seen) {
				continue
			}
			since = e.At
			if !flagJSON {
				printTaskEvent(e)
			}
		}
		if m := v.Task.Message; !flagJSON && m != said && m != "" && m != last.Text {
			stderr.step(v.Task.State, automationGlyph(v.Task.State), oneLine(m, 400))
		}
		said = v.Task.Message
		if over {
			return &v.Task, nil
		}
		if open := v.Access.asks(); v.Task.State == "asking" && len(open) > 0 {
			if err := askHost(ctx, c, id, open[0], v.Access.MayAlways); err != nil {
				return nil, err
			}
			continue
		}
		select {
		case <-ctx.Done():
			stderr.note("", "Stopped following; the task goes on. Look again: kild agent task show "+id)
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// revocable is open. One that is still on the list of all tasks has to be taken off that first, and the server says so.
func revocable(q apiAsk) bool { return q.State == "allowed" }

func taskAskPath(task, ask string) string {
	path := "/v1/coding-tasks/" + url.PathEscape(task) + "/access"
	if ask != "" {
		path += "/" + url.PathEscape(ask)
	}
	return path
}

// answerHost answers a question; when somebody was faster it says so, and that is fine.
func answerHost(ctx context.Context, c *apiClient, task string, q apiAsk, answer string) (*apiAsk, error) {
	var a apiAsk
	return &a, c.do(ctx, http.MethodPost, taskAskPath(task, q.ID), nil, map[string]string{"answer": answer}, &a)
}

// askHost puts a question of the agent to whoever follows the task.
func askHost(ctx context.Context, c *apiClient, task string, q apiAsk, always bool) error {
	stderr.step("asks", gWarn, "It wants to reach "+oneLine(q.Host, 260))
	if why := firstNonEmpty(q.Command, q.Reason); why != "" {
		stderr.note("", oneLine(why, 600))
	}
	if said := q.said(); said != "" {
		stderr.note("", said)
	}
	choices := []choice{{key: "deny", label: "Don't allow"}, {key: "allow", label: "Allow", hint: "this host, for this task"}}
	if always {
		choices = append(choices, choice{key: "always", label: "Always for this project"})
	}
	yes, err := pick("", "Allow "+oneLine(q.Host, 260)+"?", choices)
	if err != nil {
		return err
	}
	if _, err = answerHost(ctx, c, task, q, yes.key); err != nil {
		var ae *cliError
		if errors.As(err, &ae) && ae.Code == "conflict" { // the task goes on, or asks again
			stderr.step("", gWarn, oneLine(ae.Error(), 400))
			return nil
		}
	}
	return err
}

func printTaskEvent(e apiTaskEvent) {
	switch e.Type {
	case "text":
		if t := strings.TrimSpace(plainText(e.Text)); t != "" {
			stdout.printf("%s\n", t)
		}
	case "user":
		stdout.printf("%s\n", stdout.paint(rBold, "> "+oneLine(e.Text, 600)))
	case "tool_call":
		stdout.printf("%s %s\n", stdout.paint(rDim, stdout.glyph(gActive)+" "+e.Tool), stdout.paint(rDim, oneLine(string(e.Input), 160)))
	case "tool_result":
		if e.IsError {
			stdout.printf("%s\n", stdout.paint(rDim, "  "+oneLine(e.Result, 240)))
		}
	case "note":
		stderr.note("", oneLine(e.Text, 600))
	case "error":
		stderr.step("", gFail, oneLine(e.Text, 400))
	}
}

// taskEnd turns how a task ended into the command's answer.
func taskEnd(t *apiCodingTask) error {
	switch t.State {
	case "done":
		if t.PR != nil && !flagJSON {
			stdout.printf("%s\n", t.PR.URL)
		}
		return nil
	case "idle":
		if t.notOpened {
			fix, cmd := "Once that is put right, open it again:", "kild agent task pr "+t.ID
			if t.Reason == "no_change" {
				fix, cmd = "Ask for a change first:", "kild agent task send "+t.ID+" \"…\""
			}
			return &cliError{What: "The pull request did not open", Why: oneLine(t.Message, 600), Fix: fix, Cmd: cmd, Code: "task_failed"}
		}
		if t.failed {
			return &cliError{What: "The agent could not go on", Why: oneLine(t.Message, 600), Fix: "The task goes on with your next message:", Cmd: "kild agent task send " + t.ID + " \"Try again.\"", Code: "task_failed"}
		}
		stderr.note("", "Say what comes next: kild agent task send "+t.ID+" \"…\", or open its pull request: kild agent task pr "+t.ID)
		return nil
	case "held":
		stderr.note("", "Read the change, then open its pull request: kild agent task release "+t.ID)
		return nil
	case "asking":
		stderr.note("", "Answer, and it goes on by itself: kild agent task access "+t.ID)
		return nil
	case "failed":
		if t.Reason == "no_change" {
			stderr.note("", "No pull request: "+oneLine(t.Message, 600))
			return nil
		}
		return &cliError{What: "The coding task failed", Why: oneLine(t.Message, 600), Fix: "Its transcript says more:", Cmd: "kild agent task show " + t.ID, Code: "task_failed"}
	case "cancelled":
		return &cliError{What: "The coding task was cancelled", Why: "Someone stopped it.", Fix: "Start it again:", Cmd: "kild agent task run", Code: "cancelled"}
	}
	return nil
}

func readPrompt(p string, in io.Reader) (string, error) {
	if p != "-" {
		return p, nil
	}
	b, err := io.ReadAll(io.LimitReader(in, 64<<10))
	if err != nil {
		return "", fmt.Errorf("read the prompt from standard input: %w", err)
	}
	return string(b), nil
}

// automationFlags are what create and edit share.
type automationFlags struct {
	name, start, prompt, repo, source, image, setup, timezone string
	on, in, every, removeTrigger                              []string
	incoming, enable                                          bool
	budget                                                    float64
}

func (f *automationFlags) register(c *cobra.Command) {
	fl := c.Flags()
	fl.StringSliceVar(&f.on, "on", nil, "events that start it, e.g. deployment.failed or deployment.* (repeatable; see kild automations events)")
	fl.StringSliceVar(&f.in, "in", nil, "only events in these environments (names or ids; repeatable; \"\" for any). Without --on: for the events it has")
	fl.StringArrayVar(&f.every, "every", nil, "a schedule that starts it: five cron fields (\"0 9 * * 1\") or @daily (repeatable)")
	fl.StringVar(&f.timezone, "timezone", "", "time zone of the schedule, e.g. Europe/Rome (default: UTC). Without --every: for the schedules it has")
	fl.BoolVar(&f.incoming, "incoming", false, "make an address that starts it with a signed request")
	fl.StringVar(&f.prompt, "prompt", "", "what the agent does, as you would tell a colleague (- reads standard input)")
	fl.StringVar(&f.repo, "repo", "", "repository, owner/name[@base branch]")
	fl.StringVar(&f.source, "source", "", "source provider instance (default: the one that can open pull requests)")
	fl.StringVar(&f.image, "image", "", "sandbox image (default: coding.image)")
	fl.StringVar(&f.setup, "setup", "", "command run in the checkout before the agent starts (default: coding.setup)")
	fl.Float64Var(&f.budget, "budget", 0, "US dollars per month (default: automations.budget.default_usd)")
}

// input is the request body: only what was given. start is what starts a new
// one when no flag says so (a starting point's triggers).
func (f *automationFlags) input(cmd *cobra.Command, s *scope, old *apiAutomation, start []apiTrigger) (map[string]any, error) {
	body := map[string]any{}
	given := func(n string) bool { return cmd.Flags().Changed(n) }
	triggers := []apiTrigger{}
	if old != nil {
		for _, t := range old.Triggers {
			if !slices.Contains(f.removeTrigger, t.ID) {
				t.Path = ""
				triggers = append(triggers, t)
			}
		}
		if n := len(old.Triggers) - len(triggers); n != len(f.removeTrigger) {
			return nil, &cliError{What: "No such trigger", Why: "This automation does not have every trigger you want removed.", Fix: "See their ids:", Cmd: "kild automations show " + old.ID, Code: "not_found"}
		}
	}
	if old == nil && len(f.on)+len(f.every) == 0 && !f.incoming {
		triggers = slices.Clone(start)
	}
	var in []string
	for _, ref := range f.in {
		if ref == "" {
			continue
		}
		_, e, err := s.env(ref)
		if err != nil {
			return nil, err
		}
		in = append(in, e.ID)
	}
	// Without a new trigger they are about the ones that are there.
	for _, x := range []struct {
		flag, kind, with string
		is               bool
		set              func(t *apiTrigger)
	}{{"in", "event", "--on deployment.failed --in production", given("in") && len(f.on) == 0, func(t *apiTrigger) { t.Environments = in }},
		{"timezone", "schedule", "--every \"0 9 * * 1\" --timezone Europe/Rome", given("timezone") && len(f.every) == 0, func(t *apiTrigger) { t.Timezone = f.timezone }}} {
		if !x.is {
			continue
		}
		found := false
		for i := range triggers {
			if triggers[i].Type == x.kind {
				x.set(&triggers[i])
				found = true
			}
		}
		if !found {
			return nil, &cliError{What: "--" + x.flag + " has nothing to change", Why: "No " + x.kind + " starts this automation.", Fix: "Add one with it:", Cmd: x.with, Code: "usage"}
		}
	}
	if len(f.on) > 0 {
		triggers = append(triggers, apiTrigger{Type: "event", Events: f.on, Environments: in})
	}
	for _, c := range f.every {
		triggers = append(triggers, apiTrigger{Type: "schedule", Schedule: c, Timezone: f.timezone})
	}
	if f.incoming {
		triggers = append(triggers, apiTrigger{Type: "incoming"})
	}
	if old == nil && len(triggers) > 0 || len(f.on)+len(f.every)+len(f.removeTrigger) > 0 || f.incoming || given("in") || given("timezone") {
		body["triggers"] = triggers
	}
	if given("prompt") {
		p, err := readPrompt(f.prompt, cmd.InOrStdin())
		if err != nil {
			return nil, err
		}
		body["prompt"] = p
	}
	w := apiAutomationWorkspace{}
	if old != nil {
		w = old.Workspace
	}
	if given("repo") {
		repo, branch, _ := strings.Cut(f.repo, "@")
		w.Repository, w.BaseBranch = repo, branch
	}
	for n, v := range map[string]struct {
		to   *string
		from string
	}{"source": {&w.Source, f.source}, "image": {&w.Image, f.image}, "setup": {&w.Setup, f.setup}} {
		if given(n) {
			*v.to = v.from
		}
	}
	if old == nil || w != old.Workspace {
		body["workspace"] = w
	}
	if given("budget") {
		body["budgetUsd"] = f.budget
	}
	return body, nil
}

type automationStart struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Triggers    []apiTrigger `json:"triggers"`
	Prompt      string       `json:"prompt"`
}

func (s *scope) automationOptions(projectID string) (starts []automationStart, events []struct{ Name, Group, Description string }, raw json.RawMessage, err error) {
	if err := s.c.do(s.cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(projectID)+"/automations/options", nil, nil, &raw); err != nil {
		return nil, nil, nil, err
	}
	var o struct {
		Starts []automationStart                           `json:"starts"`
		Events []struct{ Name, Group, Description string } `json:"events"`
	}
	err = json.Unmarshal(raw, &o)
	return o.Starts, o.Events, raw, err
}

func init() {
	list := func(cmd *cobra.Command, _ string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		p, items, raw, err := s.automations()
		if err != nil {
			return err
		}
		if printed, err := rawOut(raw, &struct{}{}); printed || err != nil {
			return err
		}
		if len(items) == 0 {
			stdout.step("", gInfo, "No automations in "+p.Name+". One that opens a fix when a deployment fails:")
			stdout.note("", "kild automations create --start fix-deployment --repo owner/name")
			return nil
		}
		rows := [][]string{}
		for i := range items {
			a := &items[i]
			g, state := gOK, "on"
			if !a.Enabled {
				g, state = gInfo, "off"
				if a.Paused != nil && a.Paused.By == "kild" {
					g, state = gWarn, "paused by Kild"
				}
			}
			last := "-"
			if n := len(a.Recent); n > 0 {
				last = runWord(a.Recent[n-1].State)
			}
			rows = append(rows, []string{stdout.glyph(g) + " " + a.Name, state, oneLine(s.triggersSay(a), 60), last,
				fmt.Sprintf("%s of $%.2f", dollars(a.Month.CostMicros), a.BudgetUSD), stdout.paint(rDim, a.ID)})
		}
		table(stdout, []string{"  NAME", "STATE", "STARTS", "LAST RUN", "THIS MONTH", "ID"}, rows)
		return nil
	}
	show := func(cmd *cobra.Command, ref string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		a, raw, err := s.automation(ref)
		if err != nil {
			return err
		}
		if printed, err := rawOut(raw, &struct{}{}); printed || err != nil {
			return err
		}
		s.showAutomation(a)
		return nil
	}

	n := &cobra.Command{
		Use: "automations", Aliases: []string{"automation"},
		Short: "Let events and schedules start an agent that opens a pull request",
		Long: `An automation waits for an event, a time or a signed request. Then an agent works in
a sandbox on one repository and opens a pull request, which you review and merge.
It cannot merge or deploy, sees no secrets of the project, runs with your
permissions and stops at its monthly budget.

A project's automations are off until an instance admin turns on automations.enabled.`,
		Example: `  kild automations
  kild automations create --start fix-deployment --repo acme/web --enable
  kild automations create "Update dependencies" --every "0 9 * * 1" --timezone Europe/Rome \
    --repo acme/web --prompt "Update the dependencies and run the tests."
  kild automations run "Fix a failed deployment"
  kild automations pause "Fix a failed deployment"`,
	}
	root.AddCommand(noun(n, []string{"project"}, list, show, nil))

	one := func(use, short string, run func(cmd *cobra.Command, s *scope, a *apiAutomation) error) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			a, _, err := s.automation(firstOr(args, ""))
			if err != nil {
				return err
			}
			return run(cmd, s, a)
		}}
	}
	type savedAnswer struct {
		Automation apiAutomation         `json:"automation"`
		Secrets    []apiAutomationSecret `json:"secrets"`
	}
	save := func(cmd *cobra.Command, s *scope, method, path string, body map[string]any, done string) error {
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), method, path, nil, body, &raw); err != nil {
			return err
		}
		var out savedAnswer
		if printed, err := rawOut(raw, &out); printed || err != nil {
			return err
		}
		stderr.step("", gOK, done)
		s.showAutomation(&out.Automation)
		s.showSecrets(out.Secrets)
		if !out.Automation.Enabled {
			stderr.note("", "It is off. Try it once: kild automations run "+out.Automation.ID+"   Turn it on: kild automations resume "+out.Automation.ID)
		}
		return nil
	}

	var cf automationFlags
	var env string
	create := &cobra.Command{
		Use: "create [name]", Aliases: []string{"new"}, Short: "Add an automation (off, unless --enable)",
		Long: `Adds an automation. --start begins from one Kild knows: fix-deployment, look-at-errors,
update-dependencies or triage-vulnerability; every other flag changes it.
--env is the environment whose sandboxes it works in (you need the editor role there).`,
		Example: `  kild automations create --start fix-deployment --repo acme/web --enable
  kild automations create "Triage alerts" --on alert.firing --in production --repo acme/web --prompt - < prompt.md
  kild automations create "From CI" --incoming --repo acme/web --prompt "Fix the failing test in the report."`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env(env)
			if err != nil {
				return err
			}
			var st automationStart
			if cf.start != "" {
				starts, _, _, err := s.automationOptions(p.ID)
				if err != nil {
					return err
				}
				st, err = pickFrom("starting point", "start", cf.start, starts, func(x automationStart) string { return x.ID }, func(x automationStart) string { return x.Name },
					func(x automationStart) string { return x.ID }, func(x automationStart) string { return x.Description })
				if err != nil {
					return err
				}
			}
			body, err := cf.input(cmd, s, nil, st.Triggers)
			if err != nil {
				return err
			}
			body["environmentId"], body["enabled"] = e.ID, cf.enable
			if len(args) == 1 {
				body["name"] = args[0]
			}
			for k, v := range map[string]string{"name": st.Name, "prompt": st.Prompt} {
				if _, set := body[k]; !set && v != "" {
					body[k] = v
				}
			}
			for _, need := range []struct{ key, what, flag string }{{"name", "The automation's name", "kild automations create <name>"}, {"triggers", "What starts it", "--on deployment.failed, --every \"0 9 * * 1\" or --incoming"},
				{"prompt", "The prompt", "--prompt \"…\""}} {
				if _, ok := body[need.key]; !ok {
					return needInput(need.what, need.flag)
				}
			}
			if cf.repo == "" {
				return needInput("The repository", "--repo owner/name")
			}
			return save(cmd, s, http.MethodPost, "/v1/projects/"+url.PathEscape(p.ID)+"/automations", body, "Added")
		},
	}
	cf.register(create)
	create.Flags().StringVar(&cf.start, "start", "", "starting point: fix-deployment, look-at-errors, update-dependencies or triage-vulnerability")
	create.Flags().StringVarP(&env, "env", "e", "", "environment it works in: name, project/name or id (default: the attached one)")
	create.Flags().BoolVar(&cf.enable, "enable", false, "turn it on at once")

	var ef automationFlags
	var moveTo string
	edit := one("edit [automation]", "Change an automation; it then runs as you", func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
		body, err := ef.input(cmd, s, a, nil)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("env") { // not KILD_ENV, which says where a person works and would move it unasked
			_, e, err := s.env(moveTo)
			if err != nil {
				return err
			}
			body["environmentId"] = e.ID
		}
		if ef.name != "" {
			body["name"] = ef.name
		}
		if len(body) == 0 {
			return needInput("Something to change", "--prompt \"…\", --budget 20, --on …, --in …, --remove-trigger atr_…, --env …, --name \"…\"")
		}
		return save(cmd, s, http.MethodPatch, automationPath(a.ID, ""), body, "Changed")
	})
	edit.Long = "Changes only what you pass. --on, --every and --incoming add a trigger; --remove-trigger takes one away. --in and --timezone alone change the triggers it has."
	edit.Example = `  kild automations edit "Fix a failed deployment" --budget 25
  kild automations edit auto_01J… --on deployment.crashed --remove-trigger atr_01J…`
	ef.register(edit)
	edit.Flags().StringVar(&ef.name, "name", "", "new name")
	edit.Flags().StringVarP(&moveTo, "env", "e", "", "environment it works in from now on: name, project/name or id")
	edit.Flags().StringSliceVar(&ef.removeTrigger, "remove-trigger", nil, "trigger ids to remove (repeatable)")

	turn := func(use, short, done string, on bool) *cobra.Command {
		return one(use, short, func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPatch, automationPath(a.ID, ""), nil, map[string]any{"enabled": on}, &raw); err != nil {
				return err
			}
			if printed, err := rawOut(raw, &struct{}{}); printed || err != nil {
				return err
			}
			stdout.step("", gOK, a.Name+done)
			return nil
		})
	}

	var noWait bool
	var poll time.Duration
	run := one("run [automation]", "Run it now on the latest matching event, and follow it", func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), http.MethodPost, automationPath(a.ID, "/run"), nil, nil, &raw); err != nil {
			return err
		}
		var r apiAutomationRun
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if !noWait {
			if !flagJSON {
				stderr.step("run", gActive, upperFirst(firstNonEmpty(oneLine(r.Cause.Title, 120), "started"))+stderr.paint(rDim, stderr.dot()+r.ID))
			}
			runPath := "/v1/automation-runs/" + url.PathEscape(r.ID)
			for r.TaskID == "" && slices.Contains([]string{"waiting", "running"}, r.State) {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(poll):
				}
				if err := s.c.do(cmd.Context(), http.MethodGet, runPath, nil, nil, &r); err != nil {
					return err
				}
			}
			if r.TaskID != "" {
				if _, err := followTask(cmd.Context(), s.c, r.TaskID, poll, time.Time{}); err != nil {
					return err
				}
				for i := 0; i < 10; i++ { // the run follows its task a moment later
					raw = nil
					if err := s.c.do(cmd.Context(), http.MethodGet, runPath, nil, nil, &raw); err != nil {
						return err
					}
					var now apiAutomationRun // a field that is not there any more is not as it was
					if err := json.Unmarshal(raw, &now); err != nil {
						return err
					}
					if r = now; r.State != "running" || r.Asks {
						break
					}
					time.Sleep(poll)
				}
			}
		}
		if flagJSON {
			_, err := os.Stdout.Write(append(raw, '\n'))
			return err
		}
		s.showRun(&r)
		if r.State == "failed" {
			return &cliError{What: "The run failed", Why: oneLine(r.Message, 600), Fix: "Fix what it says, then run it again:", Cmd: "kild automations run " + a.ID, Code: "run_failed"}
		}
		return nil
	})
	run.Flags().BoolVar(&noWait, "no-wait", false, "return at once instead of following the run")
	run.Flags().DurationVar(&poll, "poll", time.Second, "how often the run is checked while following it; env KILD_POLL")

	var limit int
	runs := one("runs [automation]", "Its runs, newest first", func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), http.MethodGet, automationPath(a.ID, "/runs"), url.Values{"limit": {fmt.Sprint(limit)}}, nil, &raw); err != nil {
			return err
		}
		var l struct {
			Items []apiAutomationRun `json:"items"`
		}
		if printed, err := rawOut(raw, &l); printed || err != nil {
			return err
		}
		if len(l.Items) == 0 {
			stdout.step("", gInfo, "No runs yet. Try it: kild automations run "+a.ID)
			return nil
		}
		rows := [][]string{}
		for _, r := range l.Items {
			what := r.Message
			if r.PullRequest != nil {
				what = r.PullRequest.URL
			}
			rows = append(rows, []string{stdout.glyph(automationGlyph(r.now())) + " " + runWord(r.now()), ago(r.CreatedAt), firstNonEmpty(r.Cause.Event, r.Cause.Type), dollars(r.CostMicros), oneLine(what, 90), stdout.paint(rDim, r.ID)})
		}
		table(stdout, []string{"  STATE", "WHEN", "STARTED BY", "COST", "", "ID"}, rows)
		for _, r := range l.Items {
			r.answer()
		}
		return nil
	})
	runs.Flags().IntVar(&limit, "limit", 20, "how many")

	cancel := &cobra.Command{Use: "cancel <run>", Short: "Stop a run, or drop the change of one that waits for you", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		path := "/v1/automation-runs/" + url.PathEscape(args[0])
		var r apiAutomationRun
		if err := s.c.do(cmd.Context(), http.MethodGet, path, nil, nil, &r); err != nil {
			return err
		}
		if r.State == "held" {
			if err := confirmDanger("dropping the change of run "+r.ID, r.ID, "kild automations cancel "+r.ID); err != nil {
				return err
			}
		}
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), http.MethodPost, path+"/cancel", nil, nil, &raw); err != nil {
			return err
		}
		if printed, err := rawOut(raw, &r); printed || err != nil {
			return err
		}
		s.showRun(&r)
		return nil
	}}
	del := one("delete [automation]", "Delete an automation and its runs; opened pull requests stay", func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
		if err := confirmDanger("deleting the automation "+a.Name+" and its runs", a.Name, "kild automations delete "+a.ID); err != nil {
			return err
		}
		if err := s.c.do(cmd.Context(), http.MethodDelete, automationPath(a.ID, ""), url.Values{"confirm": {a.Name}}, nil, nil); err != nil {
			return err
		}
		stderr.step("", gOK, "Deleted "+a.Name)
		return nil
	})
	del.Aliases = []string{"rm"}

	events := &cobra.Command{Use: "events", Short: "The events an automation can start on", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		p, err := s.project("")
		if err != nil {
			return err
		}
		_, evs, raw, err := s.automationOptions(p.ID)
		if err != nil {
			return err
		}
		if printed, err := rawOut(raw, &struct{}{}); printed || err != nil {
			return err
		}
		rows := [][]string{}
		for _, e := range evs {
			rows = append(rows, []string{e.Name, e.Group, e.Description})
		}
		table(stdout, []string{"EVENT", "GROUP", ""}, rows)
		return nil
	}}

	var rotate bool
	var trigger string
	secret := one("secret [automation]", "Show the address and signing secret of its incoming trigger, or make a new secret", func(cmd *cobra.Command, s *scope, a *apiAutomation) error {
		var in []apiTrigger
		for _, t := range a.Triggers {
			if t.Type == "incoming" {
				in = append(in, t)
			}
		}
		if len(in) == 0 {
			return &cliError{What: a.Name + " has no incoming address", Why: "Only events or schedules start it.", Fix: "Add one:", Cmd: "kild automations edit " + a.ID + " --incoming", Code: "not_found"}
		}
		t, err := pickFrom("incoming address", "trigger", trigger, in, func(t apiTrigger) string { return t.ID }, func(t apiTrigger) string { return t.ID }, func(t apiTrigger) string { return t.ID }, func(t apiTrigger) string { return t.Path })
		if err != nil {
			return err
		}
		q := url.Values{"confirm": {"true"}}
		if rotate {
			if err := confirmDanger("replacing the secret, so senders that use the old one are refused,", a.Name, "kild automations secret "+a.ID+" --rotate"); err != nil {
				return err
			}
			q.Set("rotate", "true")
		}
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), http.MethodPost, automationPath(a.ID, "/incoming/"+url.PathEscape(t.ID)+"/secret"), q, nil, &raw); err != nil {
			return err
		}
		var out apiAutomationSecret
		if printed, err := rawOut(raw, &out); printed || err != nil {
			return err
		}
		s.showSecrets([]apiAutomationSecret{out})
		return nil
	})
	secret.Flags().BoolVar(&rotate, "rotate", false, "make a new secret; the old one stops working at once")
	secret.Flags().StringVar(&trigger, "trigger", "", "which incoming address (its atr_… id), when there are several")

	for _, c := range []*cobra.Command{
		{Use: "list", Aliases: []string{"ls"}, Short: "A project's automations", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, "") }},
		{Use: "show [automation]", Short: "What it does, what starts it, its budget and what it skipped", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return show(cmd, firstOr(args, "")) }},
		create, edit, run, runs, cancel, turn("pause [automation]", "Turn an automation off; a run that is going finishes", " is off", false),
		turn("resume [automation]", "Turn an automation on; it then runs as you", " is on", true), del, events, secret,
	} {
		n.AddCommand(verb(c))
	}
	for _, c := range root.Commands() {
		if c.Name() == "agent" {
			c.AddCommand(taskCommand())
		}
	}
}

// taskCommand is kild agent task: coding tasks without the dashboard.
func taskCommand() *cobra.Command {
	path := func(id, rest string) string { return "/v1/coding-tasks/" + url.PathEscape(id) + rest }
	show := func(cmd *cobra.Command, id string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		var raw json.RawMessage
		if err := c.do(cmd.Context(), http.MethodGet, path(id, ""), nil, nil, &raw); err != nil {
			return err
		}
		var v struct {
			Task   apiCodingTask  `json:"task"`
			Events []apiTaskEvent `json:"events"`
			Queue  []struct {
				Text string `json:"text"`
			} `json:"queue"`
			Access apiAccess `json:"access"`
		}
		if printed, err := rawOut(raw, &v); printed || err != nil {
			return err
		}
		for _, e := range v.Events {
			printTaskEvent(e)
		}
		for _, q := range v.Access.Items {
			g, line := q.says()
			stdout.step("host", g, line)
		}
		t := v.Task
		waits := "not read"
		if slices.Contains([]string{"done", "failed", "cancelled"}, t.State) {
			waits = "not sent"
		}
		for _, m := range v.Queue {
			stdout.step(waits, gNone, oneLine(m.Text, 200))
		}
		more := stdout.dot() + t.Repository + branchSuffix(t.Branch)
		if t.Agent != "" {
			more += stdout.dot() + oneLine(t.Agent, 40)
		}
		stdout.step(t.State, automationGlyph(t.State), oneLine(firstNonEmpty(t.Message, t.Title), 400)+stdout.paint(rDim, more))
		if t.PR != nil {
			stdout.step("pr", gOK, t.PR.URL)
		}
		if t.State == "held" {
			stdout.note("", "Read the change and open its pull request: kild agent task release "+t.ID)
		}
		if t.State == "asking" {
			stdout.note("", "Answer, and it goes on by itself: kild agent task allow "+t.ID+" (or deny)")
		}
		return nil
	}
	// follow prints what a task does after since, and answers with how that ended.
	follow := func(cmd *cobra.Command, c *apiClient, id string, poll time.Duration, since time.Time) error {
		t, err := followTask(cmd.Context(), c, id, poll, since)
		if err != nil {
			return err
		}
		if flagJSON {
			if err := printJSON(t); err != nil {
				return err
			}
		}
		return taskEnd(t)
	}
	// post does something to a task and reads the task it answers with.
	post := func(cmd *cobra.Command, id, rest string, body any) (*apiClient, *apiCodingTask, json.RawMessage, error) {
		c, err := newClient(cmd, true)
		if err != nil {
			return nil, nil, nil, err
		}
		var raw json.RawMessage
		if err := c.do(cmd.Context(), http.MethodPost, path(id, rest), nil, body, &raw); err != nil {
			return nil, nil, nil, err
		}
		var t apiCodingTask
		return c, &t, raw, json.Unmarshal(raw, &t)
	}
	list := func(cmd *cobra.Command, _ string) error {
		s, err := newScope(cmd)
		if err != nil {
			return err
		}
		_, e, err := s.env("")
		if err != nil {
			return err
		}
		var raw json.RawMessage
		if err := s.c.do(cmd.Context(), http.MethodGet, envPath(e.ID, "/coding-tasks"), nil, nil, &raw); err != nil {
			return err
		}
		var l struct {
			Items []apiCodingTask `json:"items"`
		}
		if printed, err := rawOut(raw, &l); printed || err != nil {
			return err
		}
		if len(l.Items) == 0 {
			stdout.step("", gInfo, "No coding tasks in "+s.envLabel(e)+". Start one: kild agent task run --repo owner/name \"…\"")
			return nil
		}
		rows := [][]string{}
		for _, t := range l.Items {
			rows = append(rows, []string{stdout.glyph(automationGlyph(t.State)) + " " + oneLine(t.Title, 60), runWord(t.State), t.Repository, ago(t.CreatedAt), stdout.paint(rDim, t.ID)})
		}
		table(stdout, []string{"  TASK", "STATE", "REPOSITORY", "STARTED", "ID"}, rows)
		return nil
	}
	task := noun(&cobra.Command{
		Use: "task", Aliases: []string{"tasks"}, Short: "Coding tasks: an agent changes a repository and opens a pull request",
		Long: `An agent works on a repository in a sandbox of the environment, unattended, and opens
a pull request; or you talk it through with it first (--chat). Nothing is pushed from
the sandbox, and it holds none of your credentials.`,
		Example: `  kild agent task run --repo acme/web "Fix the failing test in the payments package"
  kild agent task run --repo acme/web --chat "How does the login work?"
  kild agent task
  kild agent task show code_01J…`,
	}, []string{"project", "env"}, list, show, nil)

	var repo, base, source, title string
	var noWait, chat bool
	var poll time.Duration
	run := &cobra.Command{
		Use: "run <prompt>", Short: "Start a coding task and follow it to its pull request",
		Long: `Starts an agent on a repository and prints its transcript until the pull request is
open; its address is the last line on standard output. Ctrl+C stops following, not
the task. The prompt - reads standard input. With --chat the agent answers and waits:
go on with kild agent task send, and open the pull request with kild agent task pr.`,
		Example: `  kild agent task run --repo acme/web "Fix the failing test in the payments package"
  kild agent task run --repo acme/web@develop - < task.md
  kild agent task run --repo acme/web --chat "How does the login work?"
  kild agent task run --repo acme/web --no-wait --json "Update the README"`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if repo == "" {
				return needInput("The repository", "--repo owner/name")
			}
			prompt, err := readPrompt(strings.Join(args, " "), cmd.InOrStdin())
			if err != nil {
				return err
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env("")
			if err != nil {
				return err
			}
			name, branch := repoAt(repo)
			body := map[string]any{"prompt": prompt, "repository": name, "baseBranch": firstNonEmpty(base, branch), "source": source, "title": title, "headless": !chat}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/coding-tasks"), nil, body, &raw); err != nil {
				return err
			}
			var t apiCodingTask
			if err := json.Unmarshal(raw, &t); err != nil {
				return err
			}
			if noWait {
				if printed, err := rawOut(raw, &t); printed || err != nil {
					return err
				}
				stdout.printf("%s\n", t.ID)
				return nil
			}
			return follow(cmd, s.c, t.ID, poll, time.Time{})
		},
	}
	f := run.Flags()
	f.StringVar(&repo, "repo", "", "repository, owner/name[@base branch]")
	f.StringVar(&base, "base", "", "branch to start from and open the pull request against (default: the repository's default branch)")
	f.StringVar(&source, "source", "", "source provider instance (default: the one that can open pull requests)")
	f.StringVar(&title, "title", "", "pull request title (default: the prompt's first line)")
	f.BoolVar(&chat, "chat", false, "a workspace to talk to: it answers, then waits for your messages")
	f.BoolVar(&noWait, "no-wait", false, "print the task's id and return at once")
	f.DurationVar(&poll, "poll", time.Second, "how often the task is checked while following it; env KILD_POLL")

	var now, dontWait bool
	var look time.Duration
	send := &cobra.Command{
		Use: "send <task> <message>", Short: "Say something to a task you chat with, and follow the answer",
		Long: `Sends a message to a workspace (kild agent task run --chat, or Run unattended off in
the dashboard) and prints what its agent does until it has answered. An agent at work
reads the message at its next step, and goes on with it in mind. With --now it stops
what it does and reads the message at once, with others that wait; alone, --now has it
read those. The message - reads standard input.`,
		Example: `  kild agent task send code_01J… "Also add a test for an empty cart"
  kild agent task send code_01J… --now "Leave the API as it is"
  kild agent task send code_01J… - < review.md`,
		Args: func(cmd *cobra.Command, args []string) error {
			if now {
				return cobra.MinimumNArgs(1)(cmd, args)
			}
			return cobra.MinimumNArgs(2)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			text, err := readPrompt(strings.Join(args[1:], " "), cmd.InOrStdin())
			if err != nil {
				return err
			}
			c, t, raw, err := post(cmd, args[0], "/messages", map[string]any{"text": text, "now": now})
			if err != nil {
				return err
			}
			if !dontWait {
				return follow(cmd, c, t.ID, look, t.UpdatedAt)
			}
			if printed, err := rawOut(raw, t); printed || err != nil {
				return err
			}
			stderr.step("", gOK, "Sent. Read the answer: kild agent task show "+t.ID)
			return nil
		},
	}
	send.Flags().BoolVar(&now, "now", false, "do not wait for its next step: stop what the agent does")
	send.Flags().BoolVar(&dontWait, "no-wait", false, "return as soon as the message is there")
	send.Flags().DurationVar(&look, "poll", time.Second, "how often the task is checked while following it; env KILD_POLL")
	stop := &cobra.Command{
		Use: "stop <task>", Short: "Stop what the agent does now; the task goes on",
		Long: `Ends the answer the agent of a workspace is giving. Its files stay as they are and it
waits for your next message; what it has not read waits too. To end the task, cancel it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, t, raw, err := post(cmd, args[0], "/stop", nil)
			if err != nil {
				return err
			}
			if printed, err := rawOut(raw, t); printed || err != nil {
				return err
			}
			did := "The agent stops."
			if t.State == "idle" {
				did = "The agent waits already."
			}
			stderr.step("", gOK, did+" Say what comes next: kild agent task send "+t.ID+" \"…\"")
			return nil
		},
	}
	pr := &cobra.Command{
		Use: "pr <task>", Short: "Open the pull request of a task you chat with",
		Long: `Commits what the agent of a workspace changed and opens the pull request; its address
is the last line on standard output. An open pull request ends the workspace.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, t, _, err := post(cmd, args[0], "/propose", nil)
			if err != nil {
				return err
			}
			return follow(cmd, c, t.ID, time.Second, t.UpdatedAt)
		},
	}

	var digest string
	release := &cobra.Command{
		Use: "release <task>", Short: "Read a change that waits for you, then open its pull request",
		Long: `An automation that changes files such as your CI's, or whose budget ended before it was
done, waits for a person. This prints the change and asks. Without a terminal, read
it with kild agent task show <task> --json and pass its hold.digest back.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var v struct {
				Task apiCodingTask `json:"task"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, path(args[0], ""), nil, nil, &v); err != nil {
				return err
			}
			h := v.Task.Hold
			if h == nil {
				return &cliError{What: "No change waits for you", Why: "The task is " + v.Task.State + ".", Fix: "See what became of it:", Cmd: "kild agent task show " + args[0], Code: "conflict"}
			}
			if digest == "" {
				for _, f := range h.Files {
					mark := ""
					if f.Protected {
						mark = stdout.paint(rBold, "  needs your eyes")
					}
					if f.Executable {
						mark += stdout.paint(rBold, "  executable")
					}
					if f.Deleted {
						stdout.printf("\n%s\n", stdout.paint(rBold, "deleted: "+oneLine(f.Path, 500))+mark)
						continue
					}
					stdout.printf("\n%s\n%s\n", stdout.paint(rBold, oneLine(f.Path, 500))+stdout.paint(rDim, stdout.dot()+humanBytes(f.Size))+mark, plainText(f.Content))
					if f.Binary {
						stdout.printf("%s\n", stdout.paint(rDim, "(a binary file: look at it in the pull request before you merge)"))
					} else if f.Truncated {
						stdout.printf("%s\n", stdout.paint(rDim, "(not shown in full: longer than coding.hold.preview_bytes)"))
					}
				}
				if !interactive() {
					return &cliError{What: "This needs someone who read the change", Why: "There is no terminal to ask in (or --yes or --json is on).", Fix: "Read it, then name the change you read:", Cmd: "kild agent task release " + args[0] + " --digest " + h.Digest, Code: "confirmation_required"}
				}
				yes, err := pick("", "Open a pull request with this change?", []choice{{key: "no", label: "Not now"}, {key: "yes", label: "Open the pull request"}})
				if err != nil {
					return err
				}
				if yes.key != "yes" {
					return &cliError{What: "Nothing changed", Why: "The change still waits.", Code: "cancelled"}
				}
				digest = h.Digest
			}
			if err := c.do(cmd.Context(), http.MethodPost, path(args[0], "/release"), nil, map[string]string{"digest": digest}, nil); err != nil {
				return err
			}
			return follow(cmd, c, args[0], time.Second, time.Time{})
		},
	}
	release.Flags().StringVar(&digest, "digest", "", "the change you read (hold.digest); skips the question")
	access := &cobra.Command{
		Use: "access <task>", Short: "Hosts a coding task asked for",
		Long: `The sandbox of a coding task reaches the hosts in coding.egress.allow. For another one the
agent asks, and waits until somebody answers: kild agent task allow, or deny. With
coding.access.mode set to model, a model decides first, and its reason stands here.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := c.do(cmd.Context(), http.MethodGet, taskAskPath(args[0], ""), nil, nil, &raw); err != nil {
				return err
			}
			var v apiAccess
			if printed, err := rawOut(raw, &v); printed || err != nil {
				return err
			}
			if len(v.Items) == 0 {
				stdout.step("", gInfo, "It asked for no host.")
				return nil
			}
			for _, q := range v.Items {
				g, line := q.says()
				stdout.step(q.State, g, line)
			}
			if open := v.waiting(); len(open) > 0 {
				stdout.note("", "Allow one: kild agent task allow "+args[0]+" "+open[0].Host)
			}
			if mine := v.which(revocable); len(mine) > 0 {
				stdout.note("", "Take one back: kild agent task revoke "+args[0]+" "+mine[0].Host)
			}
			return nil
		},
	}
	// answers makes the commands that answer: about the hosts that are named, or the only one there is to answer.
	answers := func(use, short, long, answer string) *cobra.Command {
		var always bool
		cmd := &cobra.Command{Use: use + " <task> [host…]", Short: short, Long: long, Args: cobra.MinimumNArgs(1)}
		if answer == "allow" {
			cmd.Flags().BoolVar(&always, "always", false, "for every coding task of the project (adds it to coding.egress.allow)")
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var v apiAccess
			if err := c.do(cmd.Context(), http.MethodGet, taskAskPath(args[0], ""), nil, nil, &v); err != nil {
				return err
			}
			open := v.waiting()
			hosts := args[1:]
			if answer == "revoke" {
				open = v.which(revocable)
			}
			switch {
			case len(open) == 0 && answer == "revoke":
				return &cliError{What: "Nothing to take back", Why: "Nothing that this task asked for is open.", Fix: "See what it asked for:", Cmd: "kild agent task access " + args[0], Code: "conflict"}
			case len(open) == 0:
				return &cliError{What: "Nothing waits for an answer", Why: "This task asks for no host now.", Fix: "See what it asked for:", Cmd: "kild agent task access " + args[0], Code: "conflict"}
			case len(hosts) == 0 && len(open) > 1:
				names := make([]string, len(open))
				for i, q := range open {
					names[i] = q.Host
				}
				return &cliError{What: "Which host?", Why: "There are " + strings.Join(names, ", ") + ".", Fix: "Name it:", Cmd: "kild agent task " + use + " " + args[0] + " " + names[0], Code: "input_required"}
			case len(hosts) == 0:
				hosts = []string{open[0].Host}
			}
			said := []*apiAsk{}
			for _, host := range hosts {
				i := slices.IndexFunc(open, func(q apiAsk) bool { return strings.EqualFold(q.Host, host) })
				if i < 0 && answer == "revoke" {
					return &cliError{What: oneLine(host, 260) + " was not allowed for this task", Why: "Only a host that the task asked for and that is open can be taken back.", Fix: "See what it asked for:", Cmd: "kild agent task access " + args[0], Code: "not_found"}
				} else if i < 0 {
					return &cliError{What: "It does not ask for " + oneLine(host, 260), Why: "Only what waits can be answered.", Fix: "See what it asks for:", Cmd: "kild agent task access " + args[0], Code: "not_found"}
				}
				how := answer
				if always {
					how = "always"
				}
				a, err := answerHost(cmd.Context(), c, args[0], open[i], how)
				if err != nil {
					return err
				}
				said = append(said, a)
				if !flagJSON {
					g, line := a.says()
					stderr.step("", g, line)
				}
			}
			if flagJSON {
				return printJSON(said)
			}
			return nil
		}
		return cmd
	}
	cancel := &cobra.Command{Use: "cancel <task>", Short: "End a coding task for good", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClient(cmd, true)
		if err != nil {
			return err
		}
		if err := c.do(cmd.Context(), http.MethodPost, path(args[0], "/cancel"), nil, nil, nil); err != nil {
			return err
		}
		stderr.step("", gOK, "Ended "+args[0])
		return nil
	}}
	for _, c := range []*cobra.Command{
		{Use: "list", Aliases: []string{"ls"}, Short: "An environment's coding tasks", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, "") }},
		{Use: "show <task>", Short: "A task's transcript and pull request", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return show(cmd, args[0]) }},
		run, send, stop, pr, release, access,
		answers("allow", "Let a coding task reach a host it asks for", `The host is open at once, for this task alone, and the agent goes on by itself. Without a
host it is the one that waits. --always is for the whole project, and needs the right to
change coding.egress.allow. The project then has a copy of the whole list.`, "allow"),
		answers("deny", "Tell a coding task to do without a host", `The agent goes on without the host. It may ask again after your next message.`, "deny"),
		answers("revoke", "Take back a host that a coding task was allowed", `The host is shut at once, also for connections that are open. It does not matter whether a
person or a model had allowed it (coding.access.mode). A model decides about no other host
of the task after you took back what one had allowed. One that is on the list of all tasks
(coding.egress.allow) is taken off that first.`, "revoke"),
		cancel,
	} {
		task.AddCommand(verb(c))
	}
	return task
}

// repoAt splits owner/name@branch; the repository may be a URL with an @ of its own (git@host:owner/name).
func repoAt(s string) (repo, branch string) {
	from := strings.Index(s, "://") + 1
	if from > 0 {
		from += 2
	}
	from += max(strings.Index(s[from:], "/"), 0)
	if i := strings.Index(s[from:], "@"); i >= 0 {
		return s[:from+i], s[from+i+1:]
	}
	return s, ""
}
