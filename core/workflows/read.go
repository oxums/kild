package workflows

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// Workflow is one workflow of a service, with its runs at a glance.
type Workflow struct {
	EnvironmentID string             `json:"environmentId"`
	ServiceID     string             `json:"serviceId"`
	ServiceName   string             `json:"serviceName"`
	Name          string             `json:"name"`
	Old           bool               `json:"old,omitempty" doc:"The version that serves does not have it: it was renamed or removed, or Workflows were turned off. It is listed as long as it has runs that are not over."`
	Events        []string           `json:"events" nullable:"false" doc:"Events that start it."`
	Schedules     []WorkflowSchedule `json:"schedules" nullable:"false"`
	Queues        []WorkflowQueue    `json:"queues" nullable:"false" doc:"Queues whose messages start it."`
	Webhook       *WorkflowHook      `json:"webhook,omitempty" doc:"Set when calls of an address start it."`
	Limit         *WorkflowLimit     `json:"limit,omitempty" doc:"How many of its runs are worked on at once. One that sleeps or waits for something else does not count, unless whenFull is replace or drop."`
	Rate          *WorkflowRate      `json:"rate,omitempty" doc:"How many of its runs begin in a time."`
	Queued        int                `json:"queued" doc:"Runs that wait for their turn because of these. They are in counts.waiting too."`
	Counts        WorkflowCounts     `json:"counts"`
	Last          []WorkflowGlance   `json:"last" nullable:"false" doc:"Its newest runs, the newest first."`
}

// WorkflowSchedule starts a workflow at fixed times.
type WorkflowSchedule struct {
	Cron     string     `json:"cron"`
	Timezone string     `json:"timezone,omitempty" doc:"Empty: UTC."`
	Next     *time.Time `json:"next,omitempty"`
}

// WorkflowQueue is a queue whose messages start a workflow.
type WorkflowQueue struct {
	Name    string `json:"name"`
	ID      string `json:"id,omitempty" doc:"The queue of that name in the environment."`
	Problem string `json:"problem,omitempty" doc:"Why no messages come, or not all of them."`
}

// WorkflowHook is the webhook of a workflow, as far as everybody may see it.
type WorkflowHook struct {
	Check    string `json:"check" enum:"open,secret,github,stripe,standard" doc:"How a call is checked. open: not at all, so anyone with the address can start it."`
	Address  string `json:"address,omitempty" doc:"Where calls go. Only for those who may deploy."`
	NoSecret bool   `json:"noSecret,omitempty" doc:"It refuses every call, because the secret to check them with is missing."`
}

// WorkflowCounts are the kept runs of a workflow by status, without those that are done or cancelled.
type WorkflowCounts struct {
	Running int `json:"running"`
	Waiting int `json:"waiting"`
	Paused  int `json:"paused"`
	Stopped int `json:"stopped"`
	Failed  int `json:"failed"`
}

// WorkflowGlance is a run in a small space.
type WorkflowGlance struct {
	ID        string     `json:"id"`
	Status    Status     `json:"status"`
	CreatedAt time.Time  `json:"createdAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
}

// WorkflowApp is what a service said when it was asked for its workflows, and whether it can be reached.
type WorkflowApp struct {
	EnvironmentID string     `json:"environmentId"`
	ServiceID     string     `json:"serviceId"`
	ServiceName   string     `json:"serviceName"`
	DeploymentID  string     `json:"deploymentId,omitempty"`
	AskedAt       *time.Time `json:"askedAt,omitempty"`
	SDK           string     `json:"sdk,omitempty" doc:"The SDK and its version."`
	Problem       string     `json:"problem,omitempty" doc:"Why its workflows are not known, and what to do."`
	Unreachable   string     `json:"unreachable,omitempty" doc:"Why its runs wait right now, and what to do. They use up no tries."`
	Since         *time.Time `json:"since,omitempty" doc:"Unreachable since."`
	Again         *time.Time `json:"again,omitempty" doc:"The next try to reach it."`
}

// WorkflowOldVersion is a version of a service that does not serve any more and has runs that are not over.
type WorkflowOldVersion struct {
	EnvironmentID string     `json:"environmentId"`
	ServiceID     string     `json:"serviceId"`
	ServiceName   string     `json:"serviceName"`
	DeploymentID  string     `json:"deploymentId"`
	Title         string     `json:"title,omitempty"`
	CommitSha     string     `json:"commitSha,omitempty"`
	CreatedAt     *time.Time `json:"createdAt,omitempty" doc:"When it was deployed."`
	State         string     `json:"state" enum:"serving,finishing,asleep,waking,awake,gone" doc:"serving: it still gets requests, as during a stepwise release. finishing: it was replaced just now and ends the steps that run in it. asleep: it is kept, and starts when one of its runs goes on. gone: its runs stop or move when they go on (workflows.versions.on_gone)."`
	Runs          int        `json:"runs" doc:"Its runs that are not over."`
	Undecided     int        `json:"undecided" doc:"Of them, the ones that are paused or stopped."`
	EndsAt        *time.Time `json:"endsAt,omitempty" doc:"When it stops being kept if nobody goes on with its runs (workflows.versions.max_age). Absent while one of them goes on by itself."`
	Unreachable   string     `json:"unreachable,omitempty" doc:"Why its runs wait right now, and what to do."`
	Since         *time.Time `json:"since,omitempty" doc:"Unreachable since."`
	Again         *time.Time `json:"again,omitempty" doc:"The next try to reach it."`
}

// Overview is a project's workflows.
type Overview struct {
	Workflows []Workflow           `json:"workflows" nullable:"false"`
	Apps      []WorkflowApp        `json:"apps" nullable:"false" doc:"The services that have Workflows turned on."`
	Versions  []WorkflowOldVersion `json:"versions" nullable:"false" doc:"Older versions that runs still belong to, the newest first."`
	Paused    []PausedEnv          `json:"paused" nullable:"false" doc:"Environments whose runs wait until someone continues them."`
	Problems  []EnvProblem         `json:"problems" nullable:"false" doc:"What cannot be stored or read right now, and what to do."`
	HasRuns   bool                 `json:"hasRuns" doc:"There are runs, also if they are over and nothing has their workflow any more."`
}

// PausedEnv is an environment whose workflows are held.
type PausedEnv struct {
	EnvironmentID string    `json:"environmentId"`
	Reason        string    `json:"reason"`
	At            time.Time `json:"at"`
	ByKild        bool      `json:"byKild,omitempty" doc:"Kild holds it itself, for example during a restore, and lets it go on when that is done."`
}

// EnvProblem is something about the storage of an environment's workflows.
type EnvProblem struct {
	EnvironmentID string `json:"environmentId"`
	Problem       string `json:"problem"`
}

// WorkflowRun is one run of a workflow.
type WorkflowRun struct {
	ID            string     `json:"id"`
	EnvironmentID string     `json:"environmentId"`
	ServiceID     string     `json:"serviceId"`
	ServiceName   string     `json:"serviceName"`
	Workflow      string     `json:"workflow"`
	Status        Status     `json:"status" enum:"running,waiting,paused,stopped,done,failed,cancelled" doc:"waiting: for a time, an event, another run or its turn. stopped: it cannot go on until someone decides, see reason."`
	Reason        string     `json:"reason,omitempty" doc:"Why it is stopped, paused or cancelled."`
	DeploymentID  string     `json:"deploymentId,omitempty" doc:"The version it runs on. Empty until that is asked for the first time."`
	Key           string     `json:"key,omitempty"`
	Event         string     `json:"event" doc:"What started it: start, schedule or the event's name."`
	ParentID      string     `json:"parentId,omitempty" doc:"The run that started it."`
	OriginID      string     `json:"originId,omitempty" doc:"The run it repeats."`
	Steps         int        `json:"steps" doc:"Steps the code has asked for so far."`
	StepsDone     int        `json:"stepsDone"`
	Now           string     `json:"now,omitempty" doc:"The step it is at."`
	NextAt        *time.Time `json:"nextAt,omitempty" doc:"When it goes on by itself."`
	Queued        bool       `json:"queued,omitempty" doc:"It waits for its turn, because its workflow has a limit."`
	CreatedAt     time.Time  `json:"createdAt"`
	StartedAt     *time.Time `json:"startedAt,omitempty"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	EndedAt       *time.Time `json:"endedAt,omitempty"`
	Error         *Error     `json:"error,omitempty"`
	Undo          string     `json:"undo,omitempty" enum:"asking,running,done,partly" doc:"What its steps did is taken back, because it failed or was cancelled. asking: first Kild asks the app whether it has begun a step that nobody has heard of. running: the run is not over until that is done. partly: somebody ended it before."`
}

// WorkflowStep is one step of a run.
type WorkflowStep struct {
	Position  int             `json:"position" doc:"In the order the code asked for them. 1 is the first."`
	Name      string          `json:"name"`
	Kind      string          `json:"kind" enum:"run,sleep,wait,start,call,send,undo"`
	State     string          `json:"state" enum:"open,done,failed,skipped" doc:"skipped: the run ended without it."`
	Busy      bool            `json:"busy,omitempty" doc:"The app works on it right now."`
	Late      bool            `json:"late,omitempty" doc:"It finished after the end of the run."`
	TakenOver bool            `json:"takenOver,omitempty" doc:"Its result comes from the run that this one repeats."`
	Attempt   int             `json:"attempt" doc:"Failed tries so far."`
	Retries   int             `json:"retries" doc:"Tries after the first."`
	TimeoutMs int64           `json:"timeoutMs,omitempty"`
	DueAt     *time.Time      `json:"dueAt,omitempty" doc:"The next try, the end of a sleep, or when waiting for an event ends."`
	Event     string          `json:"event,omitempty"`
	Match     string          `json:"match,omitempty"`
	Workflow  string          `json:"workflow,omitempty"`
	RunID     string          `json:"runId,omitempty" doc:"The run it started."`
	RunStatus Status          `json:"runStatus,omitempty"`
	AskedAt   time.Time       `json:"askedAt"`
	StartedAt *time.Time      `json:"startedAt,omitempty"`
	EndedAt   *time.Time      `json:"endedAt,omitempty"`
	Result    json.RawMessage `json:"result,omitempty" doc:"Left out when it is larger than workflows.show.max_bytes: load the step."`
	Size      int             `json:"size" doc:"Of the result, in bytes."`
	Error     *Error          `json:"error,omitempty"`
	Undo      bool            `json:"undo,omitempty" doc:"The code can undo it."`
	Lost      bool            `json:"lost,omitempty" doc:"It may have begun: its answer got lost, or Kild or the app ended in the middle."`
	Undoes    int             `json:"undoes,omitempty" doc:"undo: the position of the step that it takes back."`
	Tries     []WorkflowTry   `json:"tries" nullable:"false" doc:"Failed tries, the oldest first."`
}

// WorkflowTry is one failed try.
type WorkflowTry struct {
	At    time.Time `json:"at"`
	Ms    int64     `json:"ms"`
	Error Error     `json:"error"`
}

// WorkflowRunDetail is a run with its steps.
type WorkflowRunDetail struct {
	WorkflowRun
	Input      json.RawMessage `json:"input" doc:"The data of the event that started it."`
	InputSize  int             `json:"inputSize"`
	Queue      string          `json:"queue,omitempty" doc:"The queue whose message started it."`
	Result     json.RawMessage `json:"result,omitempty"`
	ResultSize int             `json:"resultSize"`
	Bytes      int64           `json:"bytes" doc:"Everything it holds, of workflows.run.max_state."`
	Attempt    int             `json:"attempt" doc:"Failed tries in a row of the code between the steps."`
	Busy       bool            `json:"busy" doc:"The app works on it right now."`
	Lost       bool            `json:"lost,omitempty" doc:"An answer got lost, so the app may have done one more step that nobody has heard of. The next answer names it."`
	Held       string          `json:"held,omitempty" doc:"Why it does not go on although it is due: the app cannot be reached, the environment is paused."`
	Turn       *WorkflowTurn   `json:"turn,omitempty" doc:"Why it waits for its turn."`
	Repeats    []string        `json:"repeats" nullable:"false" doc:"Finished steps that Retry runs once more, because the code asked for them after it had seen the failure. Everything else that finished stays done."`
	TraceID    string          `json:"traceId,omitempty" doc:"Its trace: the run, its steps, their tries, and what the app sends (workflows.traces)."`
	Timeline   []WorkflowStep  `json:"timeline" nullable:"false"`
}

func at(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func maybe(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := at(ms)
	return &t
}

func in(n int) string { return "(?" + strings.Repeat(", ?", max(n-1, 0)) + ")" }

func args(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	if len(out) == 0 {
		out = append(out, "") // in(0) has one place
	}
	return out
}

func each(rows *sql.Rows, err error, fn func() error) error {
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }() // rows.Err says what went wrong
	for rows.Next() {
		if err := fn(); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Overview lists the workflows of these environments, each with its newest runs. A file that cannot be
// read is a problem of its environment and hides nothing else.
func (e *Engine) Overview(ctx context.Context, project string, envs []string, last int) (Overview, error) {
	out := Overview{Workflows: []Workflow{}, Apps: []WorkflowApp{}, Versions: []WorkflowOldVersion{}, Paused: []PausedEnv{}, Problems: []EnvProblem{}}
	for _, env := range envs {
		u := e.have(project, env)
		if u == nil {
			continue
		}
		problems := u.wrong(true)
		if err := u.overview(ctx, last, &out); err != nil && !errors.Is(err, sql.ErrNoRows) {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			problems = append(problems, "The workflows of this environment could not be read: "+err.Error()+".")
		}
		for _, text := range problems {
			out.Problems = append(out.Problems, EnvProblem{EnvironmentID: env, Problem: text})
		}
	}
	slices.SortStableFunc(out.Workflows, func(a, b Workflow) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ServiceID, b.ServiceID))
	})
	return out, nil
}

func (u *unit) overview(ctx context.Context, last int, out *Overview) error {
	idx := map[[2]string]int{}
	find := func(service, name string) *Workflow {
		if i, ok := idx[[2]string{service, name}]; ok {
			return &out.Workflows[i]
		}
		return nil
	}
	add := func(w Workflow) *Workflow {
		w.EnvironmentID, w.Events, w.Schedules, w.Queues, w.Last = u.env, []string{}, []WorkflowSchedule{}, []WorkflowQueue{}, []WorkflowGlance{}
		idx[[2]string{w.ServiceID, w.Name}] = len(out.Workflows)
		out.Workflows = append(out.Workflows, w)
		return &out.Workflows[len(out.Workflows)-1]
	}
	apps, versions := len(out.Apps), len(out.Versions)
	lim := u.limits()
	err := u.read(ctx, func(q projdb.Querier) error {
		if err := u.remember(ctx, q); err != nil {
			return err
		}
		var a, b, c, d string
		var n int
		var x, y sql.NullInt64
		if !out.HasRuns {
			if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM runs)`).Scan(&out.HasRuns); err != nil {
				return err
			}
		}
		rows, err := q.QueryContext(ctx, `SELECT service, name, limits FROM definitions`)
		if err := each(rows, err, func() error {
			if err := rows.Scan(&a, &b, &c); err != nil {
				return err
			}
			w := Workflow{ServiceID: a, Name: b}
			if lim, err := readRules(c); err != nil {
				return err
			} else if lim != nil {
				w.Limit, w.Rate = lim.Limit, lim.Rate
			}
			add(w)
			return nil
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT service, name, event, cron, tz, queue, webhook, next FROM triggers ORDER BY event, cron, queue`)
		if err := each(rows, err, func() error {
			var tz, queue, hook string
			if err := rows.Scan(&a, &b, &c, &d, &tz, &queue, &hook, &x); err != nil {
				return err
			}
			w := find(a, b)
			switch {
			case w == nil:
			case c != "":
				w.Events = append(w.Events, c)
			case queue != "":
				w.Queues = append(w.Queues, WorkflowQueue{Name: queue})
			case hook != "":
				w.Webhook = &WorkflowHook{Check: hook}
			default:
				w.Schedules = append(w.Schedules, WorkflowSchedule{Cron: d, Timezone: tz, Next: maybe(x.Int64)})
			}
			return nil
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT service, name, status, count(*) FROM runs WHERE status IN ('running', 'waiting', 'paused', 'stopped', 'failed')
		    GROUP BY status, service, name ORDER BY status = 'failed'`)
		if err := each(rows, err, func() error {
			if err := rows.Scan(&a, &b, &c, &n); err != nil {
				return err
			}
			w := find(a, b)
			if w == nil && Status(c) != Failed {
				w = add(Workflow{ServiceID: a, Name: b, Old: true})
			}
			if w != nil {
				*map[Status]*int{Running: &w.Counts.Running, Waiting: &w.Counts.Waiting, Paused: &w.Counts.Paused, Stopped: &w.Counts.Stopped, Failed: &w.Counts.Failed}[Status(c)] = n
			}
			return nil
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT service, name, count(*) FROM turns WHERE state = 'waits' GROUP BY 1, 2`)
		if err := each(rows, err, func() error {
			err := rows.Scan(&a, &b, &n)
			if w := find(a, b); w != nil {
				w.Queued = n
			}
			return err
		}); err != nil {
			return err
		}
		names, err := json.Marshal(slices.Collect(maps.Keys(idx)))
		if err != nil {
			return err
		}
		// A CROSS JOIN is done in this order: SQLite does not read all runs for each name.
		rows, err = q.QueryContext(ctx, `SELECT r.service, r.name, r.id, r.status, r.created, r.ended FROM json_each(?) w CROSS JOIN runs r
		    WHERE r.id IN (SELECT id FROM runs WHERE service = w.value ->> 0 AND name = w.value ->> 1 ORDER BY id DESC LIMIT ?) ORDER BY r.id DESC`, string(names), last)
		if err := each(rows, err, func() error {
			if err := rows.Scan(&a, &b, &c, &d, &x, &y); err != nil {
				return err
			}
			if w := find(a, b); w != nil {
				w.Last = append(w.Last, WorkflowGlance{ID: c, Status: Status(d), CreatedAt: at(x.Int64), EndedAt: maybe(y.Int64)})
			}
			return nil
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT service, deployment, at, sdk, problem FROM apps ORDER BY service`)
		if err := each(rows, err, func() error {
			app := WorkflowApp{EnvironmentID: u.env}
			err := rows.Scan(&app.ServiceID, &app.DeploymentID, &x, &app.SDK, &app.Problem)
			app.AskedAt = maybe(x.Int64)
			out.Apps = append(out.Apps, app)
			return err
		}); err != nil {
			return err
		}
		rows, err = q.QueryContext(ctx, `SELECT service, deployment, count(*), sum(status IN ('paused', 'stopped')), max(updated), sum(status = 'waiting') FROM runs WHERE ended IS NULL AND deployment <> '' GROUP BY deployment ORDER BY deployment DESC`)
		if err := each(rows, err, func() error {
			v := WorkflowOldVersion{EnvironmentID: u.env}
			var last, waiting int64
			err := rows.Scan(&v.ServiceID, &v.DeploymentID, &v.Runs, &v.Undecided, &last, &waiting)
			if v.Undecided == v.Runs || !lim.keepWaiting && int64(v.Undecided)+waiting == int64(v.Runs) {
				v.EndsAt = maybe(last + lim.versionAge.Milliseconds())
			}
			out.Versions = append(out.Versions, v)
			return err
		}); err != nil {
			return err
		}
		p, err := pausedBy(ctx, q)
		if p != nil {
			p.EnvironmentID = u.env
			out.Paused = append(out.Paused, *p)
		}
		return err
	})
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := range out.Apps[apps:] {
		a := &out.Apps[apps+i]
		a.Unreachable, a.Since, a.Again = u.lanes[a.ServiceID].trouble()
	}
	old := slices.DeleteFunc(out.Versions[versions:], func(v WorkflowOldVersion) bool { return v.DeploymentID == u.current[v.ServiceID] })
	for i := range old {
		v := &old[i]
		v.Unreachable, v.Since, v.Again = u.lanes[u.laneName(v.ServiceID, v.DeploymentID)].trouble()
	}
	out.Versions = out.Versions[:versions+len(old)]
	return err
}

// trouble is why a lane waits, since when, and when it tries again.
func (l *lane) trouble() (why string, since, again *time.Time) {
	if l == nil || l.fails == 0 {
		return "", nil, nil
	}
	from, until := l.since.UTC(), l.until.UTC()
	if l.planned { // then since is when it was asked last
		return l.reason, nil, &until
	}
	return l.reason, &from, &until
}

// pausedBy says who holds the environment and why, or nil. If a person and Kild do, it is Kild: that is what has to end first.
func pausedBy(ctx context.Context, q projdb.Querier) (*PausedEnv, error) {
	var p PausedEnv
	var ms int64
	err := q.QueryRowContext(ctx, `SELECT reason, at, owner = 'kild' FROM pauses ORDER BY owner = 'kild' DESC LIMIT 1`).Scan(&p.Reason, &ms, &p.ByKild)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	p.At = at(ms)
	return &p, err
}

// Filter chooses runs.
type Filter struct {
	Envs       []string // the ones the asker may see
	IDs        []string // only these. nil: all
	Service    string
	Deployment string // the version they are in
	Name       string
	Per        string // the value that its limit or its rate counts it under. Only runs in progress have one
	Status     []Status
	Q          string // the beginning of a run's id, or a key
	Before     string // runs older than this id
	Limit      int
	// Action keeps those it fits, for an action on many.
	Action string
}

func (f *Filter) where() (string, []any) {
	w, a := `true`, []any(nil)
	add := func(s string, v ...any) { w, a = w+" AND "+s, append(a, v...) }
	if f.IDs != nil {
		add(`id IN `+in(len(f.IDs)), args(f.IDs)...)
	}
	if f.Service != "" {
		add(`service = ?`, f.Service)
	}
	if f.Deployment != "" {
		add(`deployment = ?`, f.Deployment)
	}
	if f.Name != "" {
		add(`name = ?`, f.Name)
	}
	if f.Per != "" { // under what Line counts it: a customer may be named like a plan
		add(`id IN (SELECT t.run FROM turns t JOIN definitions d ON d.service = t.service AND d.name = t.name WHERE CASE WHEN coalesce(json_extract(nullif(d.limits, ''), '$.limit.per'), '') = '' AND coalesce(json_extract(nullif(d.limits, ''), '$.rate.per'), '') <> '' THEN t.rate ELSE t.key END = ?)`, f.Per)
	}
	st := f.Status
	if fits := map[string][]Status{Cancel: Active, Pause: {Running, Waiting}, Resume: {Paused, Stopped}, Retry: {Failed, Stopped}, Move: Active}[f.Action]; fits != nil {
		if len(st) == 0 {
			st = fits
		} else {
			st = slices.DeleteFunc(slices.Clone(st), func(s Status) bool { return !slices.Contains(fits, s) })
			if len(st) == 0 {
				st = []Status{"none"}
			}
		}
	}
	if f.Action == Retry {
		add(`(ended IS NULL OR undo = '')`)
	}
	if len(st) > 0 {
		l := make([]string, len(st))
		for i, s := range st {
			l[i] = string(s)
		}
		add(`status IN `+in(len(l)), args(l)...)
	}
	if f.Q != "" {
		if n := len(f.Q); n >= 4 && !strings.HasPrefix(f.Q, "run_") { // lists show the end of an id. No index has that, but only a person types it
			add(`(id >= ? AND id < ? OR key = ? OR substr(id, ?) = ?)`, f.Q, f.Q+"\U0010FFFF", f.Q, -n, f.Q)
		} else {
			add(`(id >= ? AND id < ? OR key = ?)`, f.Q, f.Q+"\U0010FFFF", f.Q)
		}
	}
	if f.Before != "" {
		add(`id < ?`, f.Before)
	}
	return w, a
}

const rowCols = `id, service, name, status, reason, deployment, key, cause, parent, origin,
  CASE WHEN undo = '' THEN steps ELSE (SELECT count(*) FROM steps s WHERE s.run = runs.id AND s.kind <> 'undo') END,
  CASE WHEN undo = '' THEN seq ELSE (SELECT count(*) FROM steps s WHERE s.run = runs.id AND s.kind <> 'undo' AND s.seq > 0) END, created, began, updated, coalesce(ended, 0), error, undo,
  CASE WHEN ended IS NULL THEN (SELECT s.id FROM steps s WHERE s.run = runs.id AND s.state = 'open' ORDER BY pos DESC LIMIT 1) END,
  (SELECT min(due) FROM todo t WHERE t.run = runs.id), EXISTS (SELECT 1 FROM turns t WHERE t.run = runs.id AND t.state = 'waits')`

func scanRow(sc interface{ Scan(...any) error }) (r WorkflowRun, err error) {
	var created, began, updated, ended int64
	var e, now sql.NullString
	var next sql.NullInt64
	var undo string
	if err := sc.Scan(&r.ID, &r.ServiceID, &r.Workflow, &r.Status, &r.Reason, &r.DeploymentID, &r.Key, &r.Event, &r.ParentID, &r.OriginID, &r.Steps, &r.StepsDone,
		&created, &began, &updated, &ended, &e, &undo, &now, &next, &r.Queued); err != nil {
		return r, err
	}
	r.CreatedAt, r.StartedAt, r.UpdatedAt, r.EndedAt, r.Now, r.NextAt = at(created), maybe(began), at(updated), maybe(ended), now.String, maybe(next.Int64)
	if undo != "" {
		var u undoing
		_ = json.Unmarshal([]byte(undo), &u) // it says more about the run, and nothing else
		switch {
		case u.Look:
			r.Undo = "asking"
		case !u.Over:
			r.Undo = "running"
		case u.Left:
			r.Undo = "partly"
		default:
			r.Undo = "done"
		}
	}
	if e.Valid {
		r.Error = &Error{}
		err = json.Unmarshal([]byte(e.String), r.Error)
	}
	return r, err
}

// Runs lists runs of the filter's environments, the newest first. An environment that cannot be read is
// left out, and Overview says why; if it is the only one, that is the answer.
func (e *Engine) Runs(ctx context.Context, project string, f Filter) ([]WorkflowRun, error) {
	out := []WorkflowRun{}
	w, a := f.where()
	for _, env := range f.Envs {
		u := e.have(project, env)
		first := len(out)
		err := u.read(ctx, func(q projdb.Querier) error {
			rows, err := q.QueryContext(ctx, `SELECT `+rowCols+` FROM runs WHERE `+w+` ORDER BY id DESC LIMIT ?`, append(slices.Clone(a), f.Limit)...)
			return each(rows, err, func() error {
				r, err := scanRow(rows)
				r.EnvironmentID = env
				out = append(out, r)
				return err
			})
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			if len(f.Envs) == 1 || ctx.Err() != nil {
				return nil, err
			}
			out = out[:first]
			continue
		}
		if u != nil {
			u.mu.Lock()
			for i := range out[first:] {
				r := &out[first+i]
				if f := u.busy[item{r.ID, 0}]; f != nil && f.step != "" && r.EndedAt == nil {
					r.Now = f.step
				}
			}
			u.mu.Unlock()
		}
	}
	slices.SortStableFunc(out, func(a, b WorkflowRun) int { return strings.Compare(b.ID, a.ID) })
	return out[:min(len(out), f.Limit)], nil
}

// Matching gives the runs an action on a filter would change by their environment, the oldest first, and how many there are.
func (e *Engine) Matching(ctx context.Context, project string, f Filter) (ids map[string][]string, n int, err error) {
	w, a := f.where()
	type one struct{ id, env string }
	var all []one
	for _, env := range f.Envs {
		if err := e.have(project, env).read(ctx, func(q projdb.Querier) error {
			var k int
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE `+w, a...).Scan(&k); err != nil {
				return err
			}
			n += k
			rows, err := q.QueryContext(ctx, `SELECT id FROM runs WHERE `+w+` ORDER BY id LIMIT ?`, append(slices.Clone(a), f.Limit)...)
			return each(rows, err, func() error {
				x := one{env: env}
				err := rows.Scan(&x.id)
				all = append(all, x)
				return err
			})
		}); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
	}
	slices.SortFunc(all, func(a, b one) int { return strings.Compare(a.id, b.id) })
	ids = map[string][]string{}
	for _, x := range all[:min(len(all), f.Limit)] {
		ids[x.env] = append(ids[x.env], x.id)
	}
	return ids, n, nil
}

// maxHomes is of how many runs the environment is remembered.
const maxHomes = 10_000

// EnvOf finds the environment of a run among these, and its service. A file that cannot be read is an error: the run may be in it.
// shortcut: it looks into one file after the other the first time somebody asks for a run; with hundreds of environments, put the environment into the run's id.
func (e *Engine) EnvOf(ctx context.Context, project string, envs []string, id string) (env, service string, err error) {
	e.mu.Lock()
	home := e.homes[id]
	e.mu.Unlock()
	if slices.Contains(envs, home) { // else it is looked for, and not found
		envs = append([]string{home}, envs...)
	}
	for _, env := range envs {
		one := e.have(project, env).read(ctx, func(q projdb.Querier) error {
			return q.QueryRowContext(ctx, `SELECT service FROM runs WHERE id = ?`, id).Scan(&service)
		})
		if one == nil {
			e.mu.Lock()
			if len(e.homes) >= maxHomes {
				clear(e.homes)
			}
			e.homes[id] = env
			e.mu.Unlock()
			return env, service, nil
		}
		if !errors.Is(one, sql.ErrNoRows) {
			err = one
		}
	}
	if err == nil {
		err = ErrNotFound
	}
	return "", "", err
}

// Detail is a run with its steps.
func (e *Engine) Detail(ctx context.Context, project, env, id string) (*WorkflowRunDetail, error) {
	u := e.have(project, env)
	show := SetPreview.Get(e.o.Config, instance)
	var out WorkflowRunDetail
	var held *PausedEnv
	err := u.read(ctx, func(q projdb.Querier) error {
		var err error
		if out.WorkflowRun, err = scanRow(q.QueryRowContext(ctx, `SELECT `+rowCols+` FROM runs WHERE id = ?`, id)); err != nil {
			return err
		}
		out.EnvironmentID = env
		r, err := getRun(ctx, q, id)
		if err != nil {
			return err
		}
		var ev Event
		if err := json.Unmarshal([]byte(r.Event), &ev); err != nil {
			return err
		}
		out.Queue = ev.Queue
		out.Input, out.InputSize, out.ResultSize, out.Bytes, out.Attempt = ev.Data, len(ev.Data), len(r.Result), r.Bytes, r.Attempt
		out.Lost = r.Lost && !r.over()
		if out.InputSize > show {
			out.Input = nil
		}
		if len(r.Result) <= show {
			out.Result = r.Result
		}
		if held, err = pausedBy(ctx, q); err != nil {
			return err
		}
		if out.Queued {
			if out.Turn, err = turnView(ctx, q, r, e.o.Now().UnixMilli()); err != nil {
				return err
			}
		}
		if out.Repeats = []string{}; r.Status == Failed && out.Error != nil && out.Error.Step != "" {
			rows, err := q.QueryContext(ctx, `SELECT id FROM steps WHERE run = ?1 AND state = 'done' AND base >= (SELECT max(seq) FROM steps WHERE run = ?1 AND id = ?2 AND state = 'failed') ORDER BY pos`, id, out.Error.Step)
			if err := each(rows, err, func() error {
				var name string
				err := rows.Scan(&name)
				out.Repeats = append(out.Repeats, name)
				return err
			}); err != nil {
				return err
			}
		}
		child := map[string]Status{}
		rows, err := q.QueryContext(ctx, `SELECT id, status FROM runs WHERE parent = ? AND parent <> ''`, id)
		if err := each(rows, err, func() error {
			var id string
			var st Status
			err := rows.Scan(&id, &st)
			child[id] = st
			return err
		}); err != nil {
			return err
		}
		// Large results are not even read.
		cols := strings.Replace(stepCols, " result,", " CASE WHEN length(result) <= ? THEN result END,", 1)
		out.Timeline = []WorkflowStep{}
		rows, err = q.QueryContext(ctx, `SELECT `+cols+`, coalesce(length(result), 0) FROM steps WHERE run = ? ORDER BY pos`, show, id)
		return each(rows, err, func() error {
			var s step
			var size int
			if err := rows.Scan(append(s.fields(), &size)...); err != nil {
				return err
			}
			x, err := s.view(r, size)
			x.RunStatus = child[x.RunID]
			out.Timeline = append(out.Timeline, x)
			return err
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if u.limits().traced(id) {
		out.TraceID = TraceID(id)
	}
	wrong := u.wrong(false)
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.busy[item{id, 0}]
	out.Busy = now != nil
	last := 0
	for i := range out.Timeline {
		x := &out.Timeline[i]
		if last = x.Position; u.busy[item{id, x.Position}] != nil && x.State == StepOpen {
			x.Busy, out.Busy = true, true
		}
		if now != nil && now.step == x.Name {
			now = nil // its answer has just been stored
		}
	}
	if now != nil && now.step != "" { // the app does it right away, and names it because it takes long
		since := now.at.UTC()
		out.Timeline = append(out.Timeline, WorkflowStep{Position: last + 1, Name: now.step, Kind: KindRun, State: StepOpen, Busy: true, Undo: now.undo, AskedAt: since, StartedAt: &since, Tries: []WorkflowTry{}})
		if out.EndedAt == nil {
			out.Now = now.step
		}
	}
	switch why, _, _ := u.lanes[u.laneName(out.ServiceID, out.DeploymentID)].trouble(); {
	case out.EndedAt != nil:
	case held != nil:
		out.Held = "The workflows of this environment are paused (" + held.Reason + ")."
	case why != "" && out.Status == Running && !out.Busy:
		out.Held = why
	case len(wrong) > 0:
		out.Held = strings.Join(wrong, " ")
	}
	return &out, nil
}

func (s *step) view(r *run, size int) (WorkflowStep, error) {
	if err := s.read(); err != nil {
		return WorkflowStep{}, err
	}
	x := WorkflowStep{Position: s.Pos, Name: s.ID, Kind: s.Kind, State: s.State, Late: s.Late, Attempt: s.Attempt, Retries: s.Retries, TimeoutMs: s.Timeout,
		Event: s.Detail.Event, Match: s.Detail.Match, Workflow: s.Detail.Workflow, RunID: s.Detail.Run, AskedAt: at(s.Asked), StartedAt: maybe(s.Began), EndedAt: maybe(s.Ended),
		Result: s.Result, Size: size, Undo: s.Detail.Undo, Lost: s.Detail.Lost && s.Began == 0 && !s.Late, Undoes: s.Detail.Of, Tries: []WorkflowTry{}, TakenOver: r.Origin != "" && s.Ended > 0 && s.Ended < r.Created}
	if s.State == StepOpen {
		x.DueAt = maybe(s.Due.Int64)
	}
	if s.Kind == KindUndo && s.State == StepOpen && s.Error.Valid { // open for whoever continues the run
		x.State = StepFailed
	}
	if s.Error.Valid {
		x.Error = &Error{}
		if err := json.Unmarshal([]byte(s.Error.String), x.Error); err != nil {
			return x, err
		}
	}
	if s.Tries.Valid {
		var l []Try
		if err := json.Unmarshal([]byte(s.Tries.String), &l); err != nil {
			return x, err
		}
		for _, t := range l {
			x.Tries = append(x.Tries, WorkflowTry{At: at(t.At), Ms: t.Ms, Error: *t.Error})
		}
	}
	return x, nil
}

// Step is one step with its whole result. Position 0 is the run itself: its input and its result.
func (e *Engine) Step(ctx context.Context, project, env, id string, pos int) (ev Event, s WorkflowStep, err error) {
	err = e.have(project, env).read(ctx, func(q projdb.Querier) error {
		r, err := getRun(ctx, q, id)
		if err != nil {
			return err
		}
		if pos == 0 {
			err := json.Unmarshal([]byte(r.Event), &ev)
			s = WorkflowStep{Result: r.Result, Size: len(r.Result), Tries: []WorkflowTry{}}
			return err
		}
		x, err := getStep(ctx, q, `run = ? AND pos = ?`, id, pos)
		if err != nil {
			return err
		}
		s, err = x.view(r, len(x.Result))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return ev, s, err
}

// Knows reports whether a service was asked for its workflows before.
func (e *Engine) Knows(ctx context.Context, project, env, service string) bool {
	yes := false
	_ = e.have(project, env).read(ctx, func(q projdb.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM apps WHERE service = ?)`, service).Scan(&yes)
	})
	return yes
}

// Environments are the ones of a project that have a file, to find those that are gone.
func (e *Engine) Environments(project string) (out []string) {
	for _, u := range e.all(project) {
		out = append(out, u.env)
	}
	return out
}

// Services are the ones an environment's file knows, to find those that are gone.
func (e *Engine) Services(ctx context.Context, project, env string) (out []string, err error) {
	err = e.have(project, env).read(ctx, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT service FROM runs UNION SELECT service FROM apps`)
		return each(rows, err, func() error {
			var service string
			err := rows.Scan(&service)
			out = append(out, service)
			return err
		})
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return out, err
}
