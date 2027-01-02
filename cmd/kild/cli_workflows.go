package main

// kild workflows: durable workflows and their runs (core/api
// ops_workflows_api.go, D380).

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

	"github.com/spf13/cobra"
)

type apiWorkflowError struct{ Name, Message, Code, Step string }

func (e *apiWorkflowError) String() string {
	if e.Name == "" || e.Name == "Error" {
		return e.Message
	}
	return e.Name + ": " + e.Message
}

type apiWorkflowRun struct {
	ID, EnvironmentID, ServiceID, ServiceName, Workflow string
	Status, Reason, Key, Event, ParentID, OriginID, Now string
	Undo                                                string
	Steps, StepsDone                                    int
	NextAt, StartedAt, EndedAt                          *time.Time
	CreatedAt                                           time.Time
	Error                                               *apiWorkflowError
	Queued                                              bool
	Queue                                               string
}

func (r *apiWorkflowRun) ended() bool { return r.EndedAt != nil }

func (r *apiWorkflowRun) took() string {
	if r.StartedAt == nil {
		return ""
	}
	end := time.Now()
	if r.ended() {
		end = *r.EndedAt
	}
	return workflowTime(end.Sub(*r.StartedAt))
}

// state is the run's status with what it is doing.
func (r *apiWorkflowRun) state() string {
	out := upperFirst(r.Status)
	if r.Queued {
		out += stdout.dot() + "for its turn"
	}
	switch r.Undo {
	case "asking":
		out += stdout.dot() + "asks the app what it had begun, to undo it"
	case "running":
		out += stdout.dot() + "its steps are being undone"
	case "done":
		out += stdout.dot() + "its steps are undone"
	case "partly":
		out += stdout.dot() + "not all of its steps are undone"
	}
	if !r.ended() && r.Now != "" {
		out += stdout.dot() + "at " + strconv.Quote(oneLine(r.Now, 80))
	}
	if !r.ended() && r.NextAt != nil && r.NextAt.After(time.Now()) {
		out += stdout.dot() + "goes on " + r.NextAt.Local().Format("Mon Jan 2 15:04:05")
	}
	if r.Reason != "" {
		out += stdout.dot() + oneLine(r.Reason, 600)
	}
	return out
}

type apiWorkflowTry struct {
	At    time.Time
	Error apiWorkflowError
}

type apiWorkflowStep struct {
	Position, Attempt, Retries, Size int
	Name, Kind, State, Event         string
	Workflow, RunID                  string
	Busy, Late, TakenOver            bool
	DueAt, StartedAt, EndedAt        *time.Time
	Result                           json.RawMessage
	Error                            *apiWorkflowError
	Tries                            []apiWorkflowTry
}

func (x *apiWorkflowStep) took() string {
	if x.StartedAt == nil || x.EndedAt == nil || x.TakenOver {
		return ""
	}
	return workflowTime(x.EndedAt.Sub(*x.StartedAt))
}

func (x *apiWorkflowStep) glyph() glyph {
	switch x.State {
	case "done":
		return gOK
	case "failed":
		return gFail
	case "skipped":
		return gDone
	}
	if x.Busy {
		return gActive
	}
	return gInfo
}

// say is what came of a step, or what it waits for.
func (x *apiWorkflowStep) say() string {
	switch {
	case x.State == "done" && x.TakenOver:
		return "from the run it repeats"
	case x.State == "done" && x.Size > 0 && len(x.Result) == 0:
		return humanBytes(int64(x.Size))
	case x.State == "done":
		return oneLine(string(x.Result), 120)
	case x.Late:
		return "finished after the run had ended"
	case x.State == "skipped":
		return "the run ended without it"
	case x.Error != nil:
		return oneLine(x.Error.String(), 300)
	case x.Busy:
		return "running"
	case x.Kind == "sleep" && x.DueAt != nil:
		return "until " + x.DueAt.Local().Format("Mon Jan 2 15:04:05")
	case x.Kind == "wait":
		out := "waits for the event " + oneLine(x.Event, 80)
		if x.DueAt != nil {
			out += " until " + x.DueAt.Local().Format("Mon Jan 2 15:04:05")
		}
		return out
	case x.Kind == "call":
		return "waits for " + oneLine(x.Workflow, 80) + " " + x.RunID
	case len(x.Tries) > 0:
		return oneLine(x.Tries[len(x.Tries)-1].Error.String(), 300)
	}
	return ""
}

type apiWorkflowRunView struct {
	apiWorkflowRun
	Input, Result    json.RawMessage
	Held             string
	Turn             *apiWorkflowTurn
	Repeats          []string
	Timeline         []apiWorkflowStep
	Version, Current *apiWorkflowVersion
}

// apiWorkflowTurn is why a run waits for its turn.
type apiWorkflowTurn struct {
	Key, By      string
	Most, Before int
	EveryMs      int64
	Running      []string
	NextAt       *time.Time
}

func (t *apiWorkflowTurn) String() string {
	out := "it is about to get its turn"
	switch t.By {
	case "atOnce", "total":
		out = fmt.Sprintf("%d at once is the limit", t.Most)
	case "rate":
		out = fmt.Sprintf("%d every %s is the rate", t.Most, shortFor(time.Duration(t.EveryMs)*time.Millisecond))
	}
	if t.Key != "" && t.By != "total" {
		out += " for " + oneLine(t.Key, 80)
	}
	if t.Before > 0 {
		out += stdout.dot() + plural(t.Before, "run") + " before it"
	}
	if t.NextAt != nil {
		out += stdout.dot() + "the next one begins " + t.NextAt.Local().Format("Mon Jan 2 15:04:05")
	}
	if len(t.Running) > 0 {
		out += stdout.dot() + "now: " + strings.Join(t.Running, ", ")
	}
	return out
}

type apiWorkflowLimit struct {
	AtOnce, Total, Starts int
	EveryMs               int64
	Per, WhenFull         string
}

// limitText is a limit and a rate in few words: 10 at once per customer, 100 every 1h.
func limitText(l, r *apiWorkflowLimit) string {
	var out []string
	per := func(s string) string {
		if s == "" {
			return ""
		}
		return " per " + s[strings.LastIndexByte(s, '.')+1:]
	}
	if l != nil {
		if l.AtOnce > 0 {
			out = append(out, fmt.Sprintf("%d at once%s", l.AtOnce, per(l.Per)))
		}
		if l.Total > 0 {
			out = append(out, fmt.Sprintf("%d in total", l.Total))
		}
	}
	if r != nil {
		out = append(out, fmt.Sprintf("%d every %s%s", r.Starts, shortFor(time.Duration(r.EveryMs)*time.Millisecond), per(r.Per)))
	}
	return strings.Join(out, ", ")
}

type apiWorkflowVersion struct {
	apiIssueDeployment
	Kept string
}

// apiOldVersion is an older version of an app that is kept for its runs.
type apiOldVersion struct {
	apiIssueDeployment
	EnvironmentID, ServiceName, DeploymentID, State, Unreachable string
	Runs, Undecided                                              int
	EndsAt                                                       *time.Time
}

// workflowKept says how a version stands that does not serve any more.
var workflowKept = map[string]string{"serving": "still serves", "finishing": "ends its steps", "asleep": "asleep, for its runs", "waking": "starts, for its runs", "awake": "awake, for its runs", "gone": "gone"}

// workflowTime writes how long something took: 85 ms, 1.2 s, 12 min.
func workflowTime(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%d ms", max(d.Milliseconds(), 0))
	case d < time.Minute:
		return fmt.Sprintf("%.1f s", d.Seconds())
	}
	return shortFor(d)
}

var workflowGlyphs = map[string]glyph{"running": gActive, "waiting": gInfo, "paused": gInfo, "stopped": gWarn, "done": gOK, "failed": gFail, "cancelled": gDone}

func workflowPath(project, run, rest string) string {
	p := "/v1/projects/" + url.PathEscape(project) + "/workflows"
	if run != "" {
		p += "/runs/" + url.PathEscape(run)
	}
	return p + rest
}

// workflowArgs are the project and the runs a verb is about.
func workflowArgs(cmd *cobra.Command, runs ...string) (*scope, apiProject, error) {
	for _, id := range runs {
		if !strings.HasPrefix(id, "run_") {
			return nil, apiProject{}, &cliError{What: oneLine(id, 60) + " is not the id of a run", Why: "Ids start with run_.", Fix: "List them with:", Cmd: "kild workflows runs", Code: "usage"}
		}
	}
	s, err := newScope(cmd)
	if err != nil {
		return nil, apiProject{}, err
	}
	p, err := s.project("")
	return s, p, err
}

// workflowData is the JSON given with --data: itself, @file, or - for standard input.
func workflowData(arg string, in io.Reader) (json.RawMessage, error) {
	var b []byte
	var err error
	file, isFile := strings.CutPrefix(arg, "@")
	switch {
	case arg == "":
		return nil, nil
	case arg == "-":
		b, err = io.ReadAll(in)
	case isFile:
		b, err = os.ReadFile(file)
	default:
		b = []byte(arg)
	}
	if err != nil {
		return nil, &cliError{What: "The data could not be read", Why: err.Error(), Fix: "Check the path after the @.", Code: "usage"}
	}
	if !json.Valid(b) {
		return nil, &cliError{What: "--data is not valid JSON", Why: "It was read as " + strconv.Quote(oneLine(string(b), 80)) + ". Shells take quotes away, PowerShell above all.",
			Fix: "Put it into a file and name that:", Cmd: "--data @data.json", Code: "usage"}
	}
	return b, nil
}

// runsInProgress is for the question before something is deleted: " with 3
// workflow runs in progress", or nothing. keep chooses by environment and service.
func (s *scope) runsInProgress(project string, keep func(env, service string) bool) string {
	var o struct {
		Workflows []struct {
			EnvironmentID, ServiceID string
			Counts                   struct{ Running, Waiting, Paused, Stopped int }
		}
	}
	if err := s.c.do(s.cmd.Context(), http.MethodGet, workflowPath(project, "", ""), nil, nil, &o); err != nil {
		return "" // a server from before workflows, or no right to read them: the server asks again
	}
	n := 0
	for _, w := range o.Workflows {
		if keep(w.EnvironmentID, w.ServiceID) {
			n += w.Counts.Running + w.Counts.Waiting + w.Counts.Paused + w.Counts.Stopped
		}
	}
	if n == 0 {
		return ""
	}
	return " with " + plural(n, "workflow run") + " in progress"
}

func (s *scope) showWorkflowRun(r *apiWorkflowRunView) {
	stdout.printf("%s  %s\n", stdout.paint(rBold, oneLine(r.Workflow, 100)), stdout.paint(rDim, r.ID))
	stdout.step("state", workflowGlyphs[r.Status], r.state())
	if r.Held != "" {
		stdout.step("held", gWarn, oneLine(r.Held, 600))
	}
	if r.Turn != nil {
		stdout.step("turn", gInfo, r.Turn.String())
	}
	if r.Error != nil {
		stdout.step("error", gFail, oneLine(r.Error.String(), 1000))
	}
	from := s.envName(r.EnvironmentID) + "/" + r.ServiceName + stdout.dot() + "started " + ago(r.CreatedAt)
	switch {
	case r.ParentID != "":
		from += " by " + r.ParentID
	case r.OriginID != "":
		from += ", repeats " + r.OriginID
	case r.Event == "schedule":
		from += " by its schedule"
	case r.Event == "queue":
		from += " by a message of " + firstNonEmpty(r.Queue, "its queue")
	case r.Event == "webhook":
		from += " by its webhook"
	case r.Event != "start":
		from += " by the event " + oneLine(r.Event, 80)
	}
	if t := r.took(); t != "" {
		from += stdout.dot() + "took " + t
	}
	stdout.step("from", gNone, from)
	if v := r.Version; v != nil {
		on := v.name() + stdout.paint(rDim, stdout.dot()+v.ID)
		if v.Kept != "" && !r.ended() {
			on += stdout.dot() + workflowKept[v.Kept]
		}
		if c := r.Current; c != nil && c.ID != v.ID && !r.ended() {
			on += stdout.dot() + "new runs begin in " + c.name()
		}
		stdout.step("on", gNone, on)
	}
	if r.Key != "" {
		stdout.step("key", gNone, oneLine(r.Key, 200))
	}
	if len(r.Input) > 0 && string(r.Input) != "null" {
		stdout.step("input", gNone, oneLine(string(r.Input), 300))
	}
	if len(r.Result) > 0 && string(r.Result) != "null" {
		stdout.step("result", gNone, oneLine(string(r.Result), 300))
	}
	if len(r.Timeline) == 0 {
		return
	}
	stdout.blank()
	rows := make([][]string, len(r.Timeline))
	for i := range r.Timeline {
		x := &r.Timeline[i]
		tries := ""
		if x.Attempt > 0 {
			tries = fmt.Sprintf("%d of %d failed", x.Attempt, x.Retries+1)
		}
		rows[i] = []string{stdout.glyph(x.glyph()), strconv.Itoa(x.Position), oneLine(x.Name, 50), x.Kind, x.took(), tries, oneLine(x.say(), 100)}
	}
	table(stdout, []string{"", "", "STEP", "KIND", "TOOK", "TRIES", ""}, rows)
	if r.Status == "failed" && len(r.Repeats) > 0 {
		stdout.note("", "Trying it again also runs these finished steps once more: "+oneLine(strings.Join(r.Repeats, ", "), 300))
	}
}

// followWorkflow prints a run's steps as they finish, until it ends or cannot go on by itself.
func (s *scope) followWorkflow(ctx context.Context, project, id string, poll time.Duration) (raw json.RawMessage, r *apiWorkflowRunView, err error) {
	sp := stderr.spin("run", "Waiting for its first step…")
	defer func() { sp.end(gNone, "") }()
	told := map[string]bool{}
	tell := func(key, label string, g glyph, text string) {
		if told[key] || flagJSON {
			return
		}
		told[key] = true
		sp.end(gNone, "")
		stdout.step(label, g, text)
		sp = stderr.spin("run", "…")
	}
	for {
		raw, r = nil, &apiWorkflowRunView{}
		if err := s.c.do(ctx, http.MethodGet, workflowPath(project, id, ""), nil, nil, &raw); err != nil {
			if ctx.Err() != nil {
				break
			}
			return nil, nil, err
		}
		if err := json.Unmarshal(raw, r); err != nil {
			return nil, nil, err
		}
		for i := range r.Timeline {
			x := &r.Timeline[i]
			for n, t := range x.Tries {
				if x.State != "failed" || n < len(x.Tries)-1 {
					tell(fmt.Sprintf("%d %d", x.Position, t.At.UnixMilli()), "try", gWarn, oneLine(x.Name, 60)+stdout.dot()+oneLine(t.Error.String(), 300))
				}
			}
			if x.State != "open" {
				text := oneLine(x.Name, 60)
				for _, more := range []string{x.took(), x.say()} {
					if more != "" {
						text += stdout.dot() + more
					}
				}
				tell(fmt.Sprintf("%d %s", x.Position, x.State), "step", x.glyph(), text)
			}
		}
		if r.ended() || r.Status == "stopped" {
			return raw, r, nil
		}
		text := r.state()
		if r.Held != "" {
			text += stdout.dot() + oneLine(r.Held, 300)
		}
		sp.set(text)
		select {
		case <-ctx.Done():
		case <-time.After(poll):
			continue
		}
		break
	}
	sp.end(gNone, "")
	stderr.note("", "Stopped following; the run goes on. Look again: kild workflows show "+id)
	return nil, nil, ctx.Err()
}

// workflowEnd turns how a run ended into the command's answer.
func workflowEnd(r *apiWorkflowRunView) error {
	switch r.Status {
	case "done":
		if text := "In " + firstNonEmpty(r.took(), "0 ms"); !flagJSON {
			if len(r.Result) > 0 && string(r.Result) != "null" {
				text += stdout.dot() + oneLine(string(r.Result), 300)
			}
			stdout.step("done", gOK, text)
		}
	case "failed":
		why := oneLine(r.Reason, 600)
		if r.Error != nil {
			why = oneLine(r.Error.String(), 600)
		}
		if r.Error != nil && r.Reason != "" {
			why += ". Undoing it: " + oneLine(r.Reason, 600)
		}
		if r.Undo != "" {
			return &cliError{What: "The run failed" + map[string]string{"done": ", and its steps are undone", "partly": ", and not all of its steps are undone"}[r.Undo], Why: why, Fix: "Once the cause is gone, or its fix is deployed, run it again from the start:", Cmd: "kild workflows rerun " + r.ID, Code: "run_failed"}
		}
		return &cliError{What: "The run failed", Why: why, Fix: "Once the cause is gone, or its fix is deployed, try the failed step again:", Cmd: "kild workflows retry " + r.ID, Code: "run_failed"}
	case "cancelled":
		return &cliError{What: "The run was cancelled", Why: oneLine(r.Reason, 600), Fix: "Run it again:", Cmd: "kild workflows rerun " + r.ID, Code: "run_cancelled"}
	case "stopped":
		return &cliError{What: "The run stopped", Why: oneLine(r.Reason, 600), Fix: "Fix what it says, then let it go on, or move it to the current version:", Cmd: "kild workflows resume " + r.ID + "\nkild workflows move " + r.ID, Code: "run_stopped"}
	}
	return nil
}

// followToEnd follows a run and answers with how it ended.
func (s *scope) followToEnd(ctx context.Context, project, id string, poll time.Duration) error {
	raw, r, err := s.followWorkflow(ctx, project, id, poll)
	if err != nil {
		return err
	}
	if flagJSON {
		if _, err := os.Stdout.Write(append(raw, '\n')); err != nil {
			return err
		}
	}
	return workflowEnd(r)
}

func listWorkflows(cmd *cobra.Command, _ []string) error {
	s, p, err := workflowArgs(cmd)
	if err != nil {
		return err
	}
	in := ""
	if flagStr(cmd, "env") != "" {
		_, e, err := s.env("")
		if err != nil {
			return err
		}
		in = e.ID
	}
	var raw json.RawMessage
	if err := s.c.do(cmd.Context(), http.MethodGet, workflowPath(p.ID, "", ""), nil, nil, &raw); err != nil {
		return err
	}
	var o struct {
		Enabled   bool
		Problems  []struct{ EnvironmentID, Problem string }
		Workflows []struct {
			EnvironmentID, ServiceName, Name string
			Old                              bool
			Events                           []string
			Schedules                        []struct{ Cron, Timezone string }
			Queues                           []struct{ Name, Problem string }
			Webhook                          *struct {
				Check    string
				NoSecret bool
			}
			Counts      struct{ Running, Waiting, Paused, Stopped, Failed int }
			Last        []struct{ CreatedAt time.Time }
			Limit, Rate *apiWorkflowLimit
			Queued      int
		}
		Apps []struct {
			EnvironmentID, ServiceName, Problem, Unreachable string
		}
		Versions []apiOldVersion
		Paused   []struct {
			EnvironmentID, Reason string
			At                    time.Time
			ByKild                bool
		}
	}
	if done, err := rawOut(raw, &o); done || err != nil {
		return err
	}
	if !o.Enabled {
		stderr.step("off", gWarn, "Workflows are turned off on this server: none runs. An admin turns them on: kild config set workflows.enabled true")
	}
	for _, x := range o.Problems {
		if in == "" || in == x.EnvironmentID {
			stderr.step("problem", gWarn, s.envName(x.EnvironmentID)+stdout.dot()+oneLine(x.Problem, 600))
		}
	}
	for _, e := range o.Paused {
		if in != "" && in != e.EnvironmentID {
			continue
		}
		next := ". Continue: kild workflows resume-environment --env " + quoteArg(s.envName(e.EnvironmentID))
		if e.ByKild {
			next = ". Kild lets them go on when that is done. Only if it broke off: kild workflows resume-environment --force --env " + quoteArg(s.envName(e.EnvironmentID))
		}
		stderr.step("paused", gWarn, s.envName(e.EnvironmentID)+stdout.dot()+oneLine(e.Reason, 200)+", "+ago(e.At)+next)
	}
	for _, a := range o.Apps {
		if why := firstNonEmpty(a.Unreachable, a.Problem); why != "" && (in == "" || in == a.EnvironmentID) {
			stderr.step("problem", gWarn, s.envName(a.EnvironmentID)+"/"+a.ServiceName+stdout.dot()+oneLine(why, 600))
		}
	}
	var rows [][]string
	head, limited := []string{"WORKFLOW", "SERVICE", "STARTS WITH", "IN PROGRESS", "STOPPED", "FAILED", "LAST RUN"}, false
	for _, w := range o.Workflows {
		limited = limited || w.Limit != nil || w.Rate != nil
	}
	if limited {
		head = append(head, "LIMIT")
	}
	for _, w := range o.Workflows {
		if in != "" && in != w.EnvironmentID {
			continue
		}
		starts := slices.Clone(w.Events)
		for _, c := range w.Schedules {
			starts = append(starts, strings.TrimSpace(c.Cron+" "+c.Timezone))
		}
		where := s.envName(w.EnvironmentID) + "/" + w.ServiceName
		for _, q := range w.Queues {
			if starts = append(starts, "queue "+q.Name); q.Problem != "" {
				stderr.step("problem", gWarn, where+stdout.dot()+w.Name+stdout.dot()+oneLine(q.Problem, 600))
			}
		}
		if h := w.Webhook; h != nil {
			if starts = append(starts, "webhook"); h.NoSecret {
				stderr.step("problem", gWarn, where+stdout.dot()+w.Name+stdout.dot()+"its webhook refuses every call, because the secret to check them with is missing: kild workflows webhook "+quoteArg(w.Name)+" --service "+quoteArg(where)+" --secret-stdin")
			}
		}
		if w.Old {
			starts = []string{"only an older version has it"}
		}
		last := "never"
		if len(w.Last) > 0 {
			last = ago(w.Last[0].CreatedAt)
		}
		stopped := ""
		if w.Counts.Stopped > 0 {
			stopped = strconv.Itoa(w.Counts.Stopped)
		}
		rows = append(rows, []string{w.Name, where, oneLine(strings.Join(starts, ", "), 60),
			strconv.Itoa(w.Counts.Running + w.Counts.Waiting + w.Counts.Paused + w.Counts.Stopped), stopped, strconv.Itoa(w.Counts.Failed), last})
		if limited {
			limit := limitText(w.Limit, w.Rate)
			if w.Queued > 0 {
				limit += fmt.Sprintf(", %d waiting", w.Queued)
			}
			rows[len(rows)-1] = append(rows[len(rows)-1], limit)
		}
	}
	old := slices.DeleteFunc(o.Versions, func(v apiOldVersion) bool { return in != "" && in != v.EnvironmentID })
	if len(rows) > 0 {
		table(stdout, head, rows)
	} else if len(old) == 0 {
		stdout.step("none", gInfo, "No workflows here yet. Write one with the Workflows SDK, turn on Workflows in the service's settings and deploy it")
	}
	s.showOldVersions(old)
	return nil
}

// showOldVersions lists what is kept for runs that began before the last deployment.
func (s *scope) showOldVersions(l []apiOldVersion) {
	if len(l) == 0 {
		return
	}
	rows := make([][]string, 0, len(l))
	for _, v := range l {
		if v.Unreachable != "" {
			stderr.step("problem", gWarn, s.envName(v.EnvironmentID)+"/"+v.ServiceName+stdout.dot()+firstNonEmpty(v.name(), v.DeploymentID)+stdout.dot()+oneLine(v.Unreachable, 600))
		}
		state := workflowKept[v.State]
		if v.EndsAt != nil {
			state += ", until " + v.EndsAt.Local().Format("Mon Jan 2 15:04")
		}
		left := plural(v.Runs, "run")
		if v.Undecided > 0 {
			left += fmt.Sprintf(", %d paused or stopped", v.Undecided)
		}
		rows = append(rows, []string{firstNonEmpty(v.name(), "deleted"), s.envName(v.EnvironmentID) + "/" + v.ServiceName, left, state, stdout.paint(rDim, v.DeploymentID)})
	}
	stdout.blank()
	table(stdout, []string{"OLDER VERSION", "SERVICE", "IN PROGRESS", "STATE", "ID"}, rows)
	stdout.note("", "A version stays until its runs are done. To end one now, take them along: kild workflows move --all --deployment <id>")
}

// workflowPageMost is the largest page of runs the API gives.
const workflowPageMost = 200

// workflowRuns loads as many runs as were asked for, page by page. 0: one page as large as the server makes it.
// next is where the following ones begin, if there are any.
func (s *scope) workflowRuns(ctx context.Context, project string, q url.Values, limit int) (items []json.RawMessage, next string, err error) {
	items = []json.RawMessage{}
	for {
		if limit > 0 {
			q.Set("limit", strconv.Itoa(min(limit-len(items), workflowPageMost)))
		}
		var pg struct {
			Items []json.RawMessage
			Next  string
		}
		if err := s.c.do(ctx, http.MethodGet, workflowPath(project, "", "/runs"), q, nil, &pg); err != nil {
			return nil, "", err
		}
		items = append(items, pg.Items...)
		if pg.Next == "" || len(pg.Items) == 0 || len(items) >= limit {
			return items, pg.Next, nil
		}
		q.Set("before", pg.Next)
	}
}

// workflowFilter are the flags that choose runs.
type workflowFilter struct {
	workflow, service, deployment, search, per string
	status                                     []string
}

func (f *workflowFilter) register(c *cobra.Command) {
	c.Flags().StringVarP(&f.workflow, "workflow", "w", "", "only this workflow")
	c.Flags().StringVarP(&f.service, "service", "s", "", "only this service: name, env/name or id")
	c.Flags().StringVar(&f.deployment, "deployment", "", "only runs in this version of the app (dep_…)")
	c.Flags().StringSliceVar(&f.status, "status", nil, "running, waiting, paused, stopped, done, failed or cancelled (repeatable)")
	c.Flags().StringVarP(&f.search, "query", "q", "", "the beginning of a run's id, its end (4 characters or more), or a whole key")
	c.Flags().StringVar(&f.per, "per", "", "only runs in progress that a limit counts under this value, such as one customer")
	_ = c.RegisterFlagCompletionFunc("service", completeServices)
}

func (f *workflowFilter) set() bool {
	return f.workflow != "" || f.service != "" || f.deployment != "" || f.search != "" || f.per != "" || len(f.status) > 0
}

// read turns the flags into the API's fields, and says where the runs are. The id of a service or a deployment is enough
// to find the project: messages name such commands.
func (f *workflowFilter) read(cmd *cobra.Command) (s *scope, p apiProject, q map[string]any, where string, err error) {
	if s, err = newScope(cmd); err != nil {
		return
	}
	q = map[string]any{"workflow": f.workflow, "deployment": f.deployment, "q": f.search, "per": f.per}
	if len(f.status) > 0 {
		q["status"] = f.status
	}
	var e apiEnv
	switch {
	case f.service != "":
		var r treeRes
		if p, e, r, err = s.service(f.service); err == nil {
			q["service"], q["environment"], where = r.ID, e.ID, s.envLabel(e)+"/"+r.Name
		}
	case flagStr(cmd, "env") != "":
		if p, e, err = s.env(""); err == nil {
			q["environment"], where = e.ID, s.envLabel(e)
		}
	case f.deployment != "" && flagStr(cmd, "project") == "":
		var d struct {
			Deployment struct{ EnvironmentID string }
		}
		if err = s.c.do(cmd.Context(), http.MethodGet, "/v1/deployments/"+url.PathEscape(f.deployment), nil, nil, &d); err == nil {
			p, e, err = s.env(d.Deployment.EnvironmentID)
			where = s.envLabel(e)
		}
	default:
		p, err = s.project("")
		where = p.Name
	}
	return
}

func init() {
	var poll time.Duration
	pollFlag := func(c *cobra.Command) {
		c.Flags().DurationVar(&poll, "poll", time.Second, "how often the run is checked while following it; env KILD_POLL")
	}

	cmd := &cobra.Command{
		Use: "workflows", Aliases: []string{"workflow", "wf"},
		Short: "Durable workflows: what runs, waits and failed, and how to go on",
		Long: "A workflow is code in one of your services that Kild runs step by step and never loses: after a crash or a deployment it goes on at the step it was at. " +
			"This lists the workflows of the attached project.",
		Example: `  kild workflows
  kild workflows runs --status failed
  kild workflows start signup --data '{"email":"ada@example.com"}' --follow
  kild workflows show run_01jx
  kild workflows retry run_01jx`,
		Args: cobra.NoArgs, RunE: listWorkflows}
	list := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "The workflows of the project", Args: cobra.NoArgs, RunE: listWorkflows}

	var chosen workflowFilter
	var limit int
	runs := &cobra.Command{Use: "runs", Short: "Runs of workflows, the newest first",
		Example: "  kild workflows runs --workflow signup\n  kild workflows runs --status failed --status stopped --env production", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, p, f, where, err := chosen.read(cmd)
			if err != nil {
				return err
			}
			q := url.Values{}
			for k, v := range f {
				switch v := v.(type) {
				case string:
					if v != "" {
						q.Set(k, v)
					}
				case []string:
					q.Set(k, strings.Join(v, ","))
				}
			}
			raw, more, err := s.workflowRuns(cmd.Context(), p.ID, q, limit)
			if err != nil {
				return err
			}
			if flagJSON {
				out := map[string]any{"items": raw}
				if more != "" {
					out["next"] = more
				}
				return printJSON(out)
			}
			if len(raw) == 0 {
				stdout.step("none", gInfo, "No such runs in "+where)
				return nil
			}
			rows := make([][]string, len(raw))
			for i := range raw {
				var r apiWorkflowRun
				if err := json.Unmarshal(raw[i], &r); err != nil {
					return err
				}
				at := r.Now
				if r.Error != nil {
					at = r.Error.String()
				} else if r.Status == "stopped" {
					at = r.Reason
				} else if r.Queued {
					at = "waits for its turn"
				}
				rows[i] = []string{r.ID, r.Workflow, s.envName(r.EnvironmentID) + "/" + r.ServiceName, stdout.glyph(workflowGlyphs[r.Status]) + " " + r.Status,
					fmt.Sprintf("%d/%d", r.StepsDone, r.Steps), r.took(), ago(r.CreatedAt), oneLine(at, 60)}
			}
			table(stdout, []string{"ID", "WORKFLOW", "SERVICE", "STATUS", "STEPS", "TOOK", "STARTED", "AT"}, rows)
			if more != "" {
				stdout.note("", fmt.Sprintf("There are more: --limit %d shows twice as many", 2*len(raw)))
			}
			return nil
		}}
	chosen.register(runs)
	runs.Flags().IntVarP(&limit, "limit", "n", 0, "how many (default: workflows.page.size)")

	var follow bool
	var step string
	show := &cobra.Command{Use: "show <run>", Short: "One run: its steps, what they returned and what it waits for",
		Example: "  kild workflows show run_01jx\n  kild workflows show run_01jx --follow\n  kild workflows show run_01jx --step \"load user\" | jq .", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := workflowArgs(cmd, args...)
			if err != nil {
				return err
			}
			if follow {
				return s.followToEnd(cmd.Context(), p.ID, args[0], poll)
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, workflowPath(p.ID, args[0], ""), nil, nil, &raw); err != nil {
				return err
			}
			var r apiWorkflowRunView
			if step == "" {
				if done, err := rawOut(raw, &r); done || err != nil {
					return err
				}
				s.showWorkflowRun(&r)
				return nil
			}
			if err := json.Unmarshal(raw, &r); err != nil {
				return err
			}
			n, err := r.position(step)
			if err != nil {
				return err
			}
			raw = nil
			if err := s.c.do(cmd.Context(), http.MethodGet, workflowPath(p.ID, args[0], "/steps/"+strconv.Itoa(n)), nil, nil, &raw); err != nil {
				return err
			}
			var x apiWorkflowStep
			if done, err := rawOut(raw, &x); done || err != nil {
				return err
			}
			if x.Error != nil {
				return &cliError{What: "The step failed", Why: oneLine(x.Error.String(), 2000), Fix: "Once the cause is gone, or its fix is deployed, try it again:", Cmd: "kild workflows retry " + args[0], Code: "step_failed"}
			}
			if len(x.Result) == 0 {
				stderr.step("step", gInfo, oneLine(x.Name, 80)+" has no result yet: "+firstNonEmpty(x.say(), x.State))
				return nil
			}
			_, err = os.Stdout.Write(append(x.Result, '\n'))
			return err
		}}
	show.Flags().BoolVarP(&follow, "follow", "f", false, "print its steps as they finish, until it ends")
	show.Flags().StringVar(&step, "step", "", "print the whole result of this step (its name or number)")
	pollFlag(show)

	var data, key, service string
	var wait bool
	start := &cobra.Command{Use: "start <workflow>", Short: "Start a workflow",
		Example: "  kild workflows start signup --data '{\"email\":\"ada@example.com\"}'\n  kild workflows start report --data @report.json --follow\n  kild workflows start charge --key order-1042   # twice with this key is once",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := workflowData(data, cmd.InOrStdin())
			if err != nil {
				return err
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			p, e, err := s.env("")
			if err != nil {
				return err
			}
			body := map[string]any{"workflow": args[0], "service": service, "key": key}
			if d != nil {
				body["data"] = d
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(e.ID)+"/workflows/runs", nil, body, &raw); err != nil {
				return err
			}
			var out struct {
				ID      string
				Created bool
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return err
			}
			if wait {
				if !out.Created {
					stderr.step("start", gInfo, "This key was used before. Following the run it started then: "+out.ID)
				}
				return s.followToEnd(cmd.Context(), p.ID, out.ID, poll)
			}
			if flagJSON {
				return printJSONLine(raw)
			}
			if out.Created {
				stdout.step("start", gOK, args[0]+" runs in "+s.envLabel(e)+stdout.paint(rDim, stdout.dot()+out.ID))
			} else {
				stdout.step("start", gInfo, "Nothing started: the key "+oneLine(key, 80)+" was used before, by "+out.ID)
			}
			stdout.note("", "Watch it: kild workflows show "+out.ID+" --follow")
			return nil
		}}
	start.Flags().StringVarP(&data, "data", "d", "", "what the code gets as event.data: JSON, @file or - for standard input")
	start.Flags().StringVarP(&key, "key", "k", "", "starting again with this key gives the run there is")
	start.Flags().StringVarP(&service, "service", "s", "", "the service that has it, by name or id (needed when several have one of this name)")
	start.Flags().BoolVarP(&wait, "follow", "f", false, "print its steps as they finish; fails when the run does")
	pollFlag(start)

	var eventData, match, eventID string
	send := &cobra.Command{Use: "send <event>", Short: "Send an event: it starts workflows, and runs that wait for it go on",
		Example: "  kild workflows send user.confirmed --match user-17 --data '{\"by\":\"mail\"}'", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := workflowData(eventData, cmd.InOrStdin())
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
			body := map[string]any{"name": args[0], "match": match, "id": eventID}
			if d != nil {
				body["data"] = d
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(e.ID)+"/workflows/events", nil, body, &raw); err != nil {
				return err
			}
			var out struct {
				Started []string
				Woken   int
				Again   bool
			}
			if done, err := rawOut(raw, &out); done || err != nil {
				return err
			}
			switch {
			case out.Again:
				stdout.step("sent", gInfo, "An event with this name and id came before, so nothing was done")
			case len(out.Started) == 0 && out.Woken == 0:
				stdout.step("sent", gOK, "Nothing starts with "+args[0]+" or waits for it yet. A run that is in progress now still gets it when it waits for it")
			default:
				stdout.step("sent", gOK, plural(len(out.Started), "run")+" started, "+plural(out.Woken, "waiting run")+" went on")
			}
			for _, id := range out.Started {
				stdout.note("", id)
			}
			return nil
		}}
	send.Flags().StringVarP(&eventData, "data", "d", "", "the event's data: JSON, @file or - for standard input")
	send.Flags().StringVar(&match, "match", "", "only runs that wait for it with the same match go on, and those that name none")
	send.Flags().StringVar(&eventID, "id", "", "an event with the same name and id is taken once (workflows.event.keep)")

	var from string
	rerun := &cobra.Command{Use: "rerun <run>", Short: "Run it again as a new run with the same input, whole or from a step on",
		Example: "  kild workflows rerun run_01jx\n  kild workflows rerun run_01jx --from \"send mail\"", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, p, err := workflowArgs(cmd, args...)
			if err != nil {
				return err
			}
			q := url.Values{}
			if from != "" {
				var r apiWorkflowRunView
				if err := s.c.do(cmd.Context(), http.MethodGet, workflowPath(p.ID, args[0], ""), nil, nil, &r); err != nil {
					return err
				}
				n, err := r.position(from)
				if err != nil {
					return err
				}
				q.Set("step", strconv.Itoa(n))
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, workflowPath(p.ID, args[0], "/rerun"), q, nil, &raw); err != nil {
				return err
			}
			var r apiWorkflowRunView
			if done, err := rawOut(raw, &r); done || err != nil {
				return err
			}
			stdout.step("rerun", gOK, r.Workflow+" runs again"+stdout.paint(rDim, stdout.dot()+r.ID))
			stdout.note("", "Watch it: kild workflows show "+r.ID+" --follow")
			return nil
		}}
	rerun.Flags().StringVar(&from, "from", "", "the step from which it is done again (name or number); the results before it are taken over")

	verbs := []*cobra.Command{list, runs, show, start, send, rerun}
	undo := false
	for _, v := range []struct {
		name, short, past, ask string
	}{
		{"cancel", "End runs now, or with --undo once what they did is taken back", "cancelled", "They can't go on after that, only be run again."},
		{"pause", "Hold runs: nothing more is asked of the app for them until they are resumed", "paused", ""},
		{"resume", "Let runs go on that are paused or stopped", "resumed", ""},
		{"retry", "Try the step that failed again, in the version that runs now; finished steps stay done", "tried again", ""},
		{"move", "Move runs to the version of the app that is current now", "moved to the current version", ""},
	} {
		f, all := &workflowFilter{}, false
		c := &cobra.Command{Use: v.name + " [run...]", Short: v.short,
			Example: "  kild workflows " + v.name + " run_01jx\n  kild workflows " + v.name + " --all --workflow signup --env production",
			RunE: func(cmd *cobra.Command, args []string) error {
				if all == (len(args) > 0) || f.set() && !all {
					return &cliError{What: "Which runs?", Why: "Name them, or choose them with --all and the filters --workflow, --service, --deployment, --env, --status, --per and --query.", Fix: "For example:", Cmd: "kild workflows " + v.name + " --all --workflow signup", Code: "usage"}
				}
				if len(args) > 0 {
					if _, _, err := workflowArgs(cmd, args...); err != nil {
						return err
					}
				}
				s, p, q, where, err := f.read(cmd)
				if err != nil {
					return err
				}
				if all && f.workflow != "" {
					where = f.workflow + " in " + where
				}
				q["action"] = v.name
				var with url.Values
				ask := v.ask
				if undo && v.name == "cancel" {
					q["undo"], with = true, url.Values{"undo": {"true"}}
					ask = "First their finished steps are undone, as far as the code says how. " + ask
				}
				n := len(args)
				if !all {
					q["ids"] = args
				}
				var found struct{ Count, Undo, Undoing int }
				if all || v.name == "cancel" {
					q["dryRun"] = true
					if err := s.c.do(cmd.Context(), http.MethodPost, workflowPath(p.ID, "", "/runs/bulk"), nil, q, &found); err != nil {
						return err
					}
					if n = found.Count; all && n == 0 {
						stdout.step(v.name, gInfo, "There are no runs to "+v.name+" of "+where)
						return nil
					}
					n = max(n, len(args))
					delete(q, "dryRun")
				}
				if !undo && found.Undo > 0 {
					ask = "What the steps of " + plural(found.Undo, "run") + " did stays as it is; --undo takes it back first. " + ask
				}
				if !undo && found.Undoing > 0 {
					ask = "Undoing " + plural(found.Undoing, "run") + " is under way and ends where it is. " + ask
				}
				if all || v.ask != "" {
					title := upperFirst(v.name) + " " + plural(n, "run")
					if all {
						title += " of " + where
					}
					if ok, err := mustConfirm(v.name, strings.TrimSpace(title+"? "+ask), commandLine()); err != nil || !ok {
						return err
					}
				}
				var raw json.RawMessage
				if len(args) == 1 { // says why when it does not fit
					if err := s.c.do(cmd.Context(), http.MethodPost, workflowPath(p.ID, args[0], "/"+v.name), with, nil, &raw); err != nil {
						return err
					}
					var r apiWorkflowRunView
					if done, err := rawOut(raw, &r); done || err != nil {
						return err
					}
					stdout.step(v.name, workflowGlyphs[r.Status], r.Workflow+stdout.dot()+r.state()+stdout.paint(rDim, stdout.dot()+r.ID))
					return nil
				}
				if err := s.c.do(cmd.Context(), http.MethodPost, workflowPath(p.ID, "", "/runs/bulk"), nil, q, &raw); err != nil {
					return err
				}
				var out struct{ Count, Changed int }
				if done, err := rawOut(raw, &out); done || err != nil {
					return err
				}
				stdout.step(v.name, gOK, plural(out.Changed, "run")+" "+v.past)
				if left := max(out.Count, n) - out.Changed; left > 0 {
					stdout.note("", fmt.Sprintf("%d were left as they are: the action does not fit them, or there are more than workflows.bulk.max at once", left))
				}
				return nil
			}}
		f.register(c)
		c.Flags().BoolVar(&all, "all", false, "all runs that fit the filters; says how many and asks first")
		if v.name == "cancel" {
			c.Flags().BoolVar(&undo, "undo", false, "first undo what their steps have done, the last one first")
		}
		verbs = append(verbs, c)
	}

	var force bool
	hold := func(action, done string) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, err := s.env("")
			if err != nil {
				return err
			}
			var body any
			if len(args) > 0 {
				body = map[string]any{"reason": strings.Join(args, " ")}
			}
			if force && action == "resume" {
				title := "Let the workflows of " + s.envLabel(e) + " go on, also if Kild holds them itself? While a restore still runs, they would change the data it brings back."
				if ok, err := mustConfirm(action, title, commandLine()); err != nil || !ok {
					return err
				}
				body = map[string]any{"force": true}
			}
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/environments/"+url.PathEscape(e.ID)+"/workflows/"+action, nil, body, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"environmentId": e.ID, "paused": action == "pause"})
			}
			stdout.step(action, gOK, "The workflows of "+s.envLabel(e)+" "+done)
			return nil
		}
	}
	resumeEnv := &cobra.Command{Use: "resume-environment", Aliases: []string{"resume-env"}, Short: "Let the workflows of an environment go on", Args: cobra.NoArgs, RunE: hold("resume", "go on")}
	resumeEnv.Flags().BoolVar(&force, "force", false, "also if Kild itself holds them, for example for a restore that broke off; asks first")
	verbs = append(verbs, resumeEnv,
		&cobra.Command{Use: "pause-environment [reason]", Aliases: []string{"pause-env"}, Short: "Hold all workflows of an environment: new runs can start, and wait",
			Example: "  kild workflows pause-environment --env production \"the mail provider is down\"", RunE: hold("pause", "are held. Steps that run at this moment finish")})

	refresh := &cobra.Command{Use: "refresh [service]", Short: "Ask a service now which workflows it has, and say what is wrong with its handler", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			if err := patient(s.c); err != nil { // it may sleep, and is woken first
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(r.ID)+"/workflows/refresh", nil, nil, &raw); err != nil {
				return err
			}
			var o struct {
				Workflows []struct{ Name string }
				Apps      []struct{ SDK, Problem, Unreachable string }
			}
			if done, err := rawOut(raw, &o); done || err != nil {
				return err
			}
			for _, a := range o.Apps {
				if why := firstNonEmpty(a.Unreachable, a.Problem); why != "" {
					return &cliError{What: "The workflows of " + r.Name + " are not known", Why: oneLine(why, 1000), Fix: "Then ask again:", Cmd: "kild workflows refresh " + quoteArg(s.envLabel(e)+"/"+r.Name), Code: "workflows_unknown"}
				}
			}
			names := make([]string, len(o.Workflows))
			for i, w := range o.Workflows {
				names[i] = w.Name
			}
			stdout.step("ok", gOK, r.Name+" has "+plural(len(names), "workflow")+": "+oneLine(strings.Join(names, ", "), 600))
			return nil
		}}
	waiting := &cobra.Command{Use: "waiting <workflow>", Short: "Who waits for whom in a workflow with a limit",
		Long:    "Shows how many runs have a place and how many wait for their turn, by the value the limit counts apart, such as customers.",
		Example: "  kild workflows waiting import --service api\n  kild workflows cancel --all --workflow import --per acme", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(flagStr(cmd, "service"))
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(r.ID)+"/workflows/"+url.PathEscape(args[0])+"/waiting", nil, nil, &raw); err != nil {
				return err
			}
			var o struct {
				Limit, Rate            *apiWorkflowLimit
				Running, Waiting, More int
				Keys                   []struct {
					Key, By          string
					Running, Waiting int
					Since, NextAt    *time.Time
					Runs             []string
				}
			}
			if done, err := rawOut(raw, &o); done || err != nil {
				return err
			}
			if o.Limit == nil && o.Rate == nil {
				stdout.step("none", gInfo, args[0]+" has no limit, so none of its runs waits for a turn. Give it one in the code: workflow(\"…\", { limit: { atOnce: 10 } }, …)")
				return nil
			}
			stdout.step("limit", gNone, fmt.Sprintf("%s%s%d running, %d waiting", limitText(o.Limit, o.Rate), stdout.dot(), o.Running, o.Waiting))
			if len(o.Keys) == 0 {
				return nil
			}
			stdout.blank()
			rows := make([][]string, len(o.Keys))
			for i, k := range o.Keys {
				since := ""
				if k.Since != nil {
					since = ago(*k.Since)
				}
				by := map[string]string{"atOnce": "its runs at once", "total": "all runs at once", "rate": "the rate"}[k.By]
				if k.NextAt != nil {
					by += " until " + k.NextAt.Local().Format("15:04:05")
				}
				rows[i] = []string{oneLine(firstNonEmpty(k.Key, "(all)"), 60), strconv.Itoa(k.Running), strconv.Itoa(k.Waiting), since, by, oneLine(strings.Join(k.Runs, ", "), 80)}
			}
			table(stdout, []string{"KEY", "RUNNING", "WAITING", "SINCE", "HELD BY", "RUNS"}, rows)
			if o.More > 0 {
				stdout.note("", fmt.Sprintf("%d more are not listed (workflows.limit.keys_shown)", o.More))
			}
			return nil
		}}
	waiting.Flags().StringP("service", "s", "", "the service that has the workflow: name, env/name or id")
	_ = waiting.RegisterFlagCompletionFunc("service", completeServices)

	var redeploy bool
	rotate := &cobra.Command{Use: "rotate-token [service]", Short: "Make the token invalid with which a service starts workflows; the next deployment brings a new one", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, e, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			if err := confirmDanger("rotate the workflow token of "+r.Name+": until it is deployed again it cannot start workflows or send events", r.Name, commandLine()); err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(r.ID)+"/workflows/rotate-token", nil, map[string]any{"confirm": r.Name, "redeploy": redeploy}, &raw); err != nil {
				return err
			}
			if flagJSON {
				return printJSONLine(raw)
			}
			if redeploy {
				stdout.step("rotate", gOK, "The old token is invalid. "+r.Name+" is deployed again and gets the new one")
			} else {
				stdout.step("rotate", gOK, "The old token is invalid. Deploy "+r.Name+" to give it the new one: kild service redeploy "+quoteArg(s.envLabel(e)+"/"+r.Name))
			}
			return nil
		}}
	rotate.Flags().BoolVar(&redeploy, "redeploy", false, "deploy the service again right away")

	envRefFlags(cmd)
	for _, c := range append(verbs, waiting, webhookCommand(), refresh, rotate) {
		cmd.AddCommand(verb(c))
	}
	root.AddCommand(cli(clientFlags(cmd)))
}

// commandLine is this call as it was typed, to be repeated with --yes.
func commandLine() string {
	out := "kild"
	for _, a := range os.Args[1:] {
		out += " " + quoteArg(a)
	}
	return out
}

// position is the number of a step that was given by its name or number.
func (r *apiWorkflowRunView) position(step string) (int, error) {
	for _, x := range r.Timeline {
		if x.Name == step {
			return x.Position, nil
		}
	}
	if n, err := strconv.Atoi(step); err == nil && (n == 0 || slices.ContainsFunc(r.Timeline, func(x apiWorkflowStep) bool { return x.Position == n })) {
		return n, nil // after a retry the numbers have holes
	}
	names := make([]string, len(r.Timeline))
	for i, x := range r.Timeline {
		names[i] = strconv.Itoa(x.Position) + " " + x.Name
	}
	if len(names) == 0 {
		return 0, errors.New("the run has no steps yet")
	}
	return 0, &cliError{What: "The run has no step " + strconv.Quote(oneLine(step, 60)), Why: "It has: " + oneLine(strings.Join(names, ", "), 600), Fix: "Name one of them, or its number.", Code: "usage"}
}
