package ql

import (
	"slices"
	"strings"

	"github.com/oxums/kild/core/telemetry/query"
)

// Ready is a query that has a name (D491): failed_workflows by workflow. It stands where a source does, and takes
// a filter, by, over and offset without the word rollup; stages, arithmetic, compare, ; and & work as everywhere.
// The app's own metrics keep theirs: metric runs is what a service sent as runs, and runs alone is this.
type Ready struct {
	Name    string   `json:"name"`
	Group   string   `json:"group" doc:"The heading it stands under: Workflows."`
	Kind    string   `json:"kind" enum:"counter,updown,histogram"`
	Unit    string   `json:"unit"`
	Doc     string   `json:"doc" doc:"What it counts exactly."`
	Insert  string   `json:"insert" doc:"What a picker writes: a duration comes with | p95."`
	Example string   `json:"example"`
	Fields  []Field  `json:"fields" nullable:"false" doc:"What its filter and by take."`
	Rollups []string `json:"rollups" nullable:"false" doc:"What may be written after rollup, the first one is meant when nothing is. None: it is a count."`

	src   *Source // of its fields, and for what happened (not for what is in progress) where it reads
	field string  // histogram: of what
	what  string  // in progress: of what
}

// The records and metrics of workflows, written by core/api/workflow_signals.go.
const (
	WorkflowStream  = "workflow"                   // the stream label of the records. Only the sources here read it
	WorkflowEvent   = "kild.event"                 // the attribute that says what happened
	WorkflowActive  = "kild_workflow_active"       // the most at the same moment in an interval, by what and level
	WorkflowBusy    = "kild_workflow_busy_seconds" // the time of all of them together in an interval, by what
	LevelService    = "service"
	LevelWorkflow   = "workflow"
	LevelStep       = "step"
	OtherSteps      = "(other)" // the line that step names share past workflows.metrics.max_steps
	stepsTogether   = "W_STEPS_TOGETHER"
	groupWorkflows  = "Workflows"
	unitRuns        = "runs"
	unitSteps       = "steps"
	inProgressWords = " One point is the most there were at the same moment since the point before, so it is a whole number and a short one does not vanish. rollup avg gives how many there were on average, rollup last how many there are at the end."
)

// workflowEvents is a source that reads what happened to workflows.
func workflowEvents(name, doc, count, event string, fields []Field, more ...query.Term) *Source {
	return &Source{Name: name, Doc: doc, Rollups: true, Count: count, Fields: fields,
		base: append([]query.Term{{Key: "stream", Op: "=", Value: WorkflowStream}, {Attr: true, Key: WorkflowEvent, Op: "=", Value: event}}, more...)}
}

func is(attr, value string) query.Term {
	return query.Term{Attr: true, Key: attr, Op: "=", Value: value}
}

var (
	wfScope = []Field{
		{Name: "workflow", Kild: "@workflow", Label: true, Doc: "The workflow, by the name it has in the code."},
		scopeLabels[0], scopeLabels[1],
		{Name: "deployment", Kild: "deployment", Label: true, Doc: "The deployment id of the version it ran in."},
	}
	wfCause = Field{Name: "cause", Kild: "@cause", Label: true, Doc: "What started the run: start, schedule, or the name of the event."}
	wfIDs   = []Field{
		{Name: "run_id", Kild: "@run_id", Label: true, Doc: "The run."},
		{Name: "trace_id", Kild: "@trace_id", Label: true, Doc: "The run's trace."},
	}
	wfError  = Field{Name: "error", Kild: "@error", Label: true, Doc: "The first line of the error: error:timeout."}
	wfWaited = Field{Name: "waited", Kild: "@waited_ms", Numeric: true, Unit: "ms", Doc: "Time before it began: until the app first worked on it."}

	runStarted = append(wfScope[:3:3], wfCause,
		Field{Name: "deployment", Missing: "a run gets its version when it begins: use ended_workflows by deployment, or workflow_delay by deployment"})
	runBegan  = append(wfScope[:4:4], wfCause)
	runFields = append(append(wfScope[:4:4], wfCause,
		Field{Name: "status", Kild: "@status", Label: true, Values: []string{"done", "failed", "cancelled"}, Doc: "How the run ended."},
		Field{Name: "duration", Kild: "@duration_ms", Numeric: true, Unit: "ms", Doc: "From its start to its end, with everything it slept and waited."},
		wfWaited,
		Field{Name: "slept", Kild: "@slept_ms", Numeric: true, Unit: "ms", Doc: "Its sleeps and its waits for events together."},
		Field{Name: "steps", Kild: "@steps", Numeric: true, Doc: "Steps the code asked for."},
		wfError), wfIDs...)
	stepKinds  = []string{"run", "sleep", "wait", "call", "start", "send", "undo"}
	stepFields = append(append(wfScope[:4:4],
		Field{Name: "step", Kild: "@step", Label: true, Doc: "The step, by the name it has in the code."},
		Field{Name: "kind", Kild: "@kind", Label: true, Values: stepKinds, Doc: "run: code of the app. sleep, wait, call, start and send: what Kild does for it."},
		Field{Name: "status", Kild: "@status", Label: true, Values: []string{"done", "failed"}, Doc: "How the step ended."},
		Field{Name: "duration", Kild: "@duration_ms", Numeric: true, Unit: "ms", Doc: "From the beginning of its first try to its end, with the time between the tries."},
		wfWaited,
		Field{Name: "attempts", Kild: "@attempts", Numeric: true, Doc: "Tries it took; 0 for a sleep and everything else that is not code."},
		wfCause, wfError), wfIDs...)
	// in progress: metric labels, without the sign of an attribute
	activeRuns  = []Field{{Name: "workflow", Kild: "workflow", Label: true, Doc: wfScope[0].Doc}, scopeLabels[0], scopeLabels[1], noVersion}
	activeSteps = append(activeRuns[:1:1], Field{Name: "step", Kild: "step", Label: true, Doc: "The step, by the name it has in the code."}, scopeLabels[0], scopeLabels[1], noVersion)
	noVersion   = Field{Name: "deployment", Missing: "what is in progress is counted by workflow, step, service and environment, not by deployment"}
)

const (
	evStarted = "run_started"
	evBegan   = "run_began"
	evEnded   = "run_ended"
	evStep    = "step_ended"
	evRetried = "step_retried"
)

var workflowSources = []*Source{
	workflowEvents("workflow_runs", "Runs of workflows that are over, one row each, with how they ended. Counts and times have names of their own, like failed_workflows.", unitRuns, evEnded, runFields),
	workflowEvents("workflow_steps", "Steps of workflows that are over, one row each.", unitSteps, evStep, stepFields),
}

var ready = []*Ready{
	// What is in progress.
	active("running_workflows", "runs", activeRuns, unitRuns, "Runs an app is working on right now. Runs that sleep, wait, are paused or stopped are not among them."),
	active("running_steps", "steps", activeSteps, unitSteps, "Steps an app is working on right now: code of a step that is running, not sleeps and waits."),
	active("sleeping_workflows", "sleeping", activeRuns, unitRuns, "Runs that sleep and do nothing else."),
	active("waiting_workflows", "waiting", activeRuns, unitRuns, "Runs that wait for an event, for another run, for their turn, for their next try, or for an app that cannot be reached."),
	active("queued_workflows", "queued", activeRuns, unitRuns, "Runs that wait for their turn, because their workflow has a limit or a rate. They are in waiting_workflows too."),
	active("paused_workflows", "paused", activeRuns, unitRuns, "Runs that a person paused, and all runs of an environment that is paused."),
	active("stopped_workflows", "stopped", activeRuns, unitRuns, "Runs that cannot go on until somebody decides, for example because their code has changed."),
	// What happened.
	counted("runs", unitRuns, evStarted, runStarted, "Runs that were started, each once, when it started. Trying a failed run again is no new run; running it again from a step is one."),
	counted("ended_workflows", unitRuns, evEnded, runFields, "Runs that ended: succeeded, failed and cancelled ones together."),
	counted("succeeded_workflows", unitRuns, evEnded, runFields, "Runs that ended with a result.", is("status", "done")),
	counted("failed_workflows", unitRuns, evEnded, runFields, "Runs that ended as failed. A run that fails, is tried again by somebody and then succeeds counts once here and once in succeeded_workflows, each at its time.", is("status", "failed")),
	counted("cancelled_workflows", unitRuns, evEnded, runFields, "Runs that somebody, another run or the deletion of their service ended.", is("status", "cancelled")),
	counted("steps", unitSteps, evStep, stepFields, "Steps that ended, of every kind: also sleeps, waits and started workflows. Only code: steps{kind=run}."),
	counted("succeeded_steps", unitSteps, evStep, stepFields, "Steps that ended with a result.", is("status", "done")),
	counted("failed_steps", unitSteps, evStep, stepFields, "Steps that gave up after their last try. Failed tries before that are in retried_steps.", is("status", "failed")),
	counted("retried_steps", unitSteps, evRetried, stepFields, "Failed tries that are followed by another one, each of them. The last try of a step that gives up is in failed_steps."),
	// How long it took.
	timed("workflow_duration", unitRuns, evEnded, "duration", runFields, "How long runs took from their start to their end, with what they slept and waited, by the time they ended. Without cancelled ones.", query.Term{Attr: true, Key: "status", Op: "!=", Value: "cancelled"}),
	timed("step_duration", unitSteps, evStep, "duration", stepFields, "How long the code of a step took from its first try to its end, with the time between tries. Sleeps and waits are not in it.", is("kind", "run")),
	timed("workflow_delay", unitRuns, evBegan, "waited", append(runBegan, wfWaited), "How long runs waited before they began: for their turn, or for their app to start."),
}

func active(name, what string, fields []Field, unit, doc string) *Ready {
	return &Ready{Name: name, Group: groupWorkflows, Kind: KindUpDown, Unit: unit, Doc: doc + inProgressWords, Insert: name, Example: name + " by workflow", Rollups: []string{"max", "avg", "last"},
		what: what, src: &Source{Name: name, Fields: fields}}
}

func counted(name, unit, event string, fields []Field, doc string, more ...query.Term) *Ready {
	return &Ready{Name: name, Group: groupWorkflows, Kind: KindCounter, Unit: unit, Doc: doc, Insert: name, Example: name + " by workflow", Rollups: []string{},
		src: workflowEvents(name, doc, unit, event, fields, more...)}
}

func timed(name, unit, event, field string, fields []Field, doc string, more ...query.Term) *Ready {
	return &Ready{Name: name, Group: groupWorkflows, Kind: KindHistogram, Unit: "ms", Doc: doc, Insert: name + " | p95", Example: name + " by workflow | p95", Rollups: []string{"histogram", "avg", "min", "max", "sum", "count"},
		field: field, src: workflowEvents(name, doc, unit, event, fields, more...)}
}

func init() {
	for _, r := range ready {
		r.Fields = slices.DeleteFunc(slices.Clone(r.src.Fields), func(f Field) bool { return f.Missing != "" })
	}
	sources = append(sources, workflowSources...)
}

func readyByName(n string) *Ready {
	for _, r := range ready {
		if r.Name == n {
			return r
		}
	}
	return nil
}

func readyNames() (out []string) {
	for _, r := range ready {
		out = append(out, r.Name)
	}
	return out
}

// rollupOf is the rollup of a name, with what it means where nothing is written.
func (rd *Ready) rollupOf(pl *Pipeline) (*Rollup, error) {
	r := &Rollup{Pos: pl.Pos, End: pl.End, FnPos: pl.Pos}
	if pl.Rollup != nil {
		*r = *pl.Rollup
	}
	if r.Field != nil {
		return nil, errf("E_SYNTAX", r.Field.Pos, r.Field.End, "Leave the field out.", "%s already says what it reads", rd.Name)
	}
	switch fns := rd.Rollups; {
	case rd.Kind == KindCounter && (r.Fn == "" || r.Fn == "count"):
		r.Fn = "count"
	case rd.Kind == KindCounter:
		return nil, &Error{Diags: []Diagnostic{diag("E_ROLLUP_ON_COUNTER", r.FnPos, r.FnPos+len(r.Fn), rd.Name+" is a count already", "Leave rollup "+r.Fn+" out, and write stages after a |: "+rd.Name+" | rate per 1h.")}}
	case r.Fn == "":
		r.Fn = fns[0]
	case !slices.Contains(fns, r.Fn):
		return nil, errf("E_STAGE_TYPE", r.FnPos, r.FnPos+len(r.Fn), "Use "+strings.Join(fns, ", ")+".", "rollup %s does not fit %s", r.Fn, rd.Name)
	}
	if rd.field != "" && r.Fn != "count" {
		r.Field = &FieldRef{Name: rd.field, Pos: pl.Pos, End: pl.Pos + len(rd.Name)}
	}
	return r, nil
}

// takeBy lets | sum by workflow right after a name mean the same as by workflow: a name has no other labels to add up.
func takeBy(s *Staged) {
	pl, ok := s.X.(*Pipeline)
	if !ok || readyByName(pl.Source) == nil || len(s.Stages) == 0 || len(s.Stages[0].By) == 0 || pl.Rollup != nil && len(pl.Rollup.By) > 0 {
		return
	}
	switch s.Stages[0].Name {
	case "sum", "avg", "min", "max", "merge":
	default:
		return
	}
	r := Rollup{Pos: pl.Pos, End: pl.End, FnPos: pl.Pos}
	if pl.Rollup != nil {
		r = *pl.Rollup
	}
	r.By, r.ByPos = s.Stages[0].By, s.Stages[0].By[0].Pos-1
	pl.Rollup = &r
}

// activeLeaf reads how many are in progress. The peak of a service is not the sum of the peaks of its workflows,
// which need not be at the same moment, so each level has its own.
func (c *compiler) activeLeaf(l *leaf, rd *Ready) (cnode, error) {
	pl := l.pl
	r, err := rd.rollupOf(pl)
	if err != nil {
		return nil, err
	}
	l.ready, l.fn, l.overMs, l.offsetMs = rd, r.Fn, r.OverMs, r.OffsetMs
	level := LevelService
	narrow := func(field string) {
		if field == LevelStep || field == LevelWorkflow && level == LevelService {
			level = field
		}
	}
	for _, f := range []string{LevelWorkflow, LevelStep} {
		if pl.Filter != nil && compares(pl.Filter, f) {
			narrow(f)
		}
	}
	for _, b := range r.By {
		if _, _, err := c.fieldOf(b, rd.src, true); err != nil {
			return nil, err
		}
		narrow(b.Name)
		l.by = append(l.by, b.Name)
	}
	if pl.Filter != nil {
		if l.filter, err = c.lower(pl.Filter, rd.src, l); err != nil {
			return nil, err
		}
	}
	label := func(k, v string) query.Term { return query.Term{Key: k, Op: "=", Value: v} }
	l.metric = Metric{Name: rd.Name, Kind: rd.Kind, stored: WorkflowActive}
	l.overTime = r.Fn
	terms := []query.Term{label("what", rd.what)}
	if r.Fn == "avg" {
		l.metric.stored, l.metric.overWindow, l.overTime = WorkflowBusy, true, "sum"
	} else {
		terms = append(terms, label("level", level))
	}
	l.filter = append(terms, l.filter...)
	l.t = typ{kind: KindUpDown, unit: countUnit(rd.Unit), labels: append([]string{}, l.by...), known: true}
	return l, nil
}
