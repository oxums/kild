// Package pgupgrade moves a Postgres database to a newer major version with
// its data (D364): a check, a rehearsal on a copy, a comparison, the switch,
// and a way back for a while.
//
// The live volume is never written to. Everything happens on a second volume;
// only when that one answers every question like the old one does the resource
// point at it, in one transaction, and the old volume is kept until the time
// to go back is over. The order of the switch, and what a crash between two
// lines of it does, is in switch.go.
//
// Every rehearsal, upgrade and way back is a restore record of purpose
// "upgrade" (core/backup): its job, its log and its events are a restore's.
package pgupgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Host is what the server does for an upgrade: deployments and the project.
type Host interface {
	// Stop makes the resource's running deployment a paused one. It does
	// nothing when it is paused already.
	Stop(ctx context.Context, envID, resID string) error
	// Start starts deployment depID ("": the paused one) and waits until it
	// serves. ErrNotStarted: it ended without serving.
	Start(ctx context.Context, envID, resID, depID string) error
	// Switch points the resource at another volume and image and deploys it,
	// in one transaction with onTx. ErrChanged: the resource is not what sw expects.
	Switch(ctx context.Context, sw Switch, onTx func(tx store.Tx, revision int64, deploymentID string) error) error
	// DropVolume takes a volume nobody uses out of the project. ErrInUse: somebody does.
	DropVolume(ctx context.Context, envID, volID string) error
	// ImagesFor lists images of a Postgres major version that have an extension.
	ImagesFor(ext string, major int) []string
}

// Errors of a Host.
var (
	ErrNotStarted = errors.New("it did not start")
	ErrChanged    = errors.New("the database was changed meanwhile")
	ErrInUse      = errors.New("something uses the volume")
)

// Switch is what the resource looks like afterwards.
type Switch struct {
	EnvironmentID, ResourceID string
	FromVolume, ToVolume      string // volume resources
	FromImage, ToImage        string // as the project names them; FromImage has to be right
	Suffix                    string // names the new volume; "": ToVolume exists already
	SetPGData, UnsetPGData    string // value the variable PGDATA gets, or had
	Rollback                  string // deployment to run again as it was; "": what the project says
	By, Message               string
}

// Group is a database of several servers (D360).
type Group struct {
	Members []string
	Order   string // in which to upgrade them, in words
}

// Options wire a Manager.
type Options struct {
	Store   store.Store
	Config  *config.Resolver
	Backups *backup.Service
	Host    Host
	Logger  *slog.Logger
	Notify  func(ctx context.Context, n backup.Notice)
	// Flush lets a continuous archive catch up (core/pitr); nil: there is none.
	Flush func(ctx context.Context, envID, resID string, at time.Time)
	// Group says that a database is one of several (high availability, D360,
	// which is not built yet); nil: none is.
	Group func(ctx context.Context, envID, resID string) (*Group, error)
}

// Manager runs upgrades.
type Manager struct {
	Options
	mu    sync.Mutex
	stops map[string]context.CancelCauseFunc // what runs in this process, by record
	crash func(at string) error              // tests: stop here as if the server had died
}

// New builds the manager and connects it to the backup service. Call it before the job runner starts.
func New(o Options) *Manager {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	o.Logger = o.Logger.With("area", "pgupgrade")
	m := &Manager{Options: o, stops: map[string]context.CancelCauseFunc{}}
	o.Backups.SetUpgrader(m)
	o.Store.AfterCommit(func(c store.Commit) {
		if slices.ContainsFunc(c.Events, func(e domain.Event) bool { return e.Kind == "environment.deleted" || e.Kind == "project.deleted" }) {
			go m.stopGone(context.Background()) // a hook must not wait
		}
	})
	return m
}

// stopGone stops what runs here for an environment that was deleted. A run that
// nobody told, because Kild was down, finds out by itself when it goes on (lost).
func (m *Manager) stopGone(ctx context.Context) {
	m.mu.Lock()
	ids := slices.Collect(maps.Keys(m.stops))
	m.mu.Unlock()
	for _, id := range ids {
		r, err := m.Store.GetRestore(ctx, id)
		if err != nil {
			continue
		}
		if _, err := m.Store.GetEnvironment(ctx, r.TargetEnvironmentID); !errors.Is(err, store.ErrNotFound) {
			continue
		}
		m.mu.Lock()
		if stop := m.stops[id]; stop != nil {
			stop(errGone)
		}
		m.mu.Unlock()
	}
}

// Modes of a record.
const (
	ModeRehearsal = "rehearsal"
	ModeRun       = "run"
	ModeRevert    = "revert"
)

// Steps.
const (
	stepCheck   = "check"
	stepCopy    = "copy"
	stepUpgrade = "upgrade"
	stepCompare = "compare"
	stepSwitch  = "switch"
	stepSave    = "save"
)

var stepsOf = map[string][]string{
	ModeRehearsal: {stepCheck, stepCopy, stepUpgrade, stepCompare},
	ModeRun:       {stepCheck, stepCopy, stepUpgrade, stepCompare, stepSwitch},
	ModeRevert:    {stepCheck, stepSave, stepSwitch},
}

// work is the private state of a record. Nothing secret goes in here.
type work struct {
	Run       string `json:"run"` // whose it is: a run that finds another one's name here stops
	Mode      string `json:"mode"`
	By        string `json:"by,omitempty"`
	FromImage string `json:"fromImage"` // what runs, by digest when known
	FromTag   string `json:"fromTag"`   // as the project names it
	ToImage   string `json:"toImage"`
	From      int    `json:"from"`
	To        int    `json:"to"`
	Want      string `json:"want,omitempty"` // the method someone chose
	Method    string `json:"method,omitempty"`
	Why       string `json:"why,omitempty"`

	DeploymentID string `json:"deploymentId"` // that ran before
	OldVolume    string `json:"oldVolume"`    // volume resources
	NewVolume    string `json:"newVolume,omitempty"`
	OldRel       string `json:"oldRel"` // the data directory in the volume
	NewRel       string `json:"newRel"`
	SetPGData    string `json:"setPgdata,omitempty"`

	// Where its helpers and its copy are, to find them when the environment is deleted.
	On *backup.Backends `json:"on,omitempty"`

	// What the check found out and a later step needs, also after a restart.
	Super string            `json:"super,omitempty"`
	Boot  map[string]string `json:"boot,omitempty"` // settings a server of this data does not start without
	Probe *probeInfo        `json:"probe,omitempty"`
	Size  int64             `json:"size,omitempty"`
	Need  int64             `json:"need,omitempty"`

	Began      *time.Time `json:"began,omitempty"`
	StopIntent bool       `json:"stopIntent,omitempty"` // from here on the database may be stopped
	StoppedAt  *time.Time `json:"stoppedAt,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	Holder     string     `json:"holder,omitempty"` // of the live volume when it was copied
	Generation uint64     `json:"generation,omitempty"`

	NewDeploymentID string `json:"newDeploymentId,omitempty"` // set in the switch's own transaction
	Revision        int64  `json:"revision,omitempty"`
	Follow          string `json:"follow,omitempty"` // a newer deployment that took the place of that one before it served
	Down            bool   `json:"down,omitempty"`   // revert: the new version had crashed, nothing ran before

	Stop     bool               `json:"stop,omitempty"` // someone asked to
	Undo     bool               `json:"undo,omitempty"` // decided: back to what was
	UndoWhy  *store.BackupError `json:"undoWhy,omitempty"`
	Undone   string             `json:"undone,omitempty"` // the deployment that puts back what was, once it exists
	BackID   string             `json:"backId,omitempty"` // revert: the deployment that ran before the upgrade
	Findings []Finding          `json:"findings,omitempty"`
	Compared *Compared          `json:"compared,omitempty"`

	EstimateMs    int64 `json:"estimateMs,omitempty"`
	EstimateMaxMs int64 `json:"estimateMaxMs,omitempty"`
	Unrehearsed   bool  `json:"unrehearsed,omitempty"` // run: somebody chose to do without

	// The volume that is not used any more, and until when it is kept.
	Spare      string              `json:"spare,omitempty"`
	SpareUntil *time.Time          `json:"spareUntil,omitempty"`
	Baseline   map[string][]string `json:"baseline,omitempty"` // database -> rows changed so far, and since when that is counted
	Of         string              `json:"of,omitempty"`       // revert: the upgrade it takes back
	Reverted   string              `json:"reverted,omitempty"` // upgrade: the revert that took it back
	SaveFirst  bool                `json:"saveFirst,omitempty"`
	Harm       bool                `json:"harm,omitempty"` // it failed and the old state is not back
}

func marshal(w *work) json.RawMessage {
	b, _ := json.Marshal(w)
	return b
}

func workOf(r *store.Restore) *work {
	w := &work{}
	_ = json.Unmarshal(r.Work, w)
	return w
}

var (
	errGivenUp = errors.New("another run of this upgrade took over")
	errStopped = &backup.Problem{Code: "stopped", What: "Stopped", Why: "Someone stopped it.", Fix: "Start it again whenever you like."}
	errGone    = &backup.Problem{Code: "target_gone", What: "The database is gone", Why: "Its environment was deleted.", Fix: "Nothing to do: its helper container and its copy are removed."}
)

func open(r *store.Restore) bool { return !r.Terminal() && r.State != store.RestoreFailed }

// each calls do for every upgrade record of an environment ("": all), newest first, until it returns false.
func each(ctx context.Context, st store.Ops, envID string, do func(*store.Restore) bool) error {
	for after := ""; ; {
		page, err := st.ListRestores(ctx, store.RestoreFilter{EnvironmentID: envID, Purpose: backup.PurposeUpgrade}, store.Page{After: after, Limit: 500})
		if err != nil {
			return err
		}
		for _, r := range page.Items {
			if !do(r) {
				return nil
			}
		}
		if page.Next == "" {
			return nil
		}
		after = page.Next
	}
}

// running is the open run of a database that fits. nil: none.
func running(ctx context.Context, st store.Ops, envID, resID string, fits func(*work) bool) (*store.Restore, error) {
	var busy *store.Restore
	err := each(ctx, st, envID, func(r *store.Restore) bool {
		if r.TargetResourceID == resID && open(r) && fits(workOf(r)) {
			busy = r
		}
		return busy == nil
	})
	return busy, err
}

// Busy is the open run that has stopped, or is about to stop, a database:
// until it ends nobody else may start it. nil: none.
func (m *Manager) Busy(ctx context.Context, st store.Ops, envID, resID string) (*store.Restore, error) {
	return running(ctx, st, envID, resID, func(w *work) bool { return w.StopIntent })
}

// Changing refuses to put other data in a database's place while it goes to
// another version or back. A rehearsal changes nothing.
func (m *Manager) Changing(ctx context.Context, st store.Ops, envID, resID string) error {
	r, err := running(ctx, st, envID, resID, func(w *work) bool { return w.Mode != ModeRehearsal })
	if err != nil || r == nil {
		return err
	}
	return backup.NewProblem("upgrade_running", r.TargetResourceName+" is being upgraded", "Run "+r.ID+" takes it to another Postgres version, and data restored now would be made for the version before.",
		"Wait for it, or stop it: kild db upgrade "+r.TargetResourceName+" --stop. Then try again.", store.ErrConflict)
}

// change reads a record again and changes it in the same write.
func (m *Manager) change(ctx context.Context, id string, f func(tx store.Tx, r *store.Restore, w *work) error) error {
	return m.Store.Tx(ctx, func(tx store.Tx) error {
		r, err := tx.GetRestore(ctx, id)
		if err != nil {
			return err
		}
		w := workOf(r)
		if err := f(tx, r, w); err != nil {
			return err
		}
		r.Work = marshal(w)
		return tx.UpdateRestore(ctx, r)
	})
}

// job is one run of a record.
type job struct {
	*Manager
	r    *store.Restore
	w    *work
	set  config.Chain
	log  func(string, ...any)
	live *backup.Live
	step int

	// What the old server on the copy said. Of this run only: one that starts
	// again copies again.
	info  *liveInfo
	dbs   []database
	old   facts
	conf  []line
	pub   map[string]string // database -> SQL that makes its public schema what it was
	libs  map[string]bool   // database -> the libraries of its extensions load
	sorts bool              // text sorts differently in the new image
	new   *backup.Workload
}

// save writes the record, unless another run took it over.
func (j *job) save(ctx context.Context) error {
	return j.Store.Tx(ctx, func(tx store.Tx) error { return j.saveTx(ctx, tx) })
}

func (j *job) saveTx(ctx context.Context, tx store.Tx) error {
	cur, err := tx.GetRestore(ctx, j.r.ID)
	if err != nil {
		return err
	}
	has := workOf(cur)
	if has.Run != j.w.Run || !open(cur) {
		return errGivenUp
	}
	if has.NewDeploymentID != j.w.NewDeploymentID && has.NewDeploymentID != "" || has.Undone != j.w.Undone && has.Undone != "" {
		return errUnsure // the switch did happen: never write over that
	}
	j.w.Stop = j.w.Stop || has.Stop
	j.r.Work = marshal(j.w)
	return tx.UpdateRestore(ctx, j.r)
}

// RunUpgrade runs a record to its end. What interrupts it is tried again from
// where it can go on, soon and as long as Kild runs: the job runner would wait
// up to an hour, and a database may be stopped meanwhile.
func (m *Manager) RunUpgrade(ctx context.Context, id string) error {
	for wait := time.Second; ; wait = min(2*wait, setRetry.Get(m.Config, config.Instance)) {
		err := m.once(ctx, id)
		if err == nil || ctx.Err() != nil || errors.Is(err, errCrash) {
			return err
		}
		stopped, done := m.listen(ctx, id)
		select {
		case <-stopped.Done(): // Kild stops, or someone stopped the run: at once
		case <-time.After(wait):
		}
		done()
		if ctx.Err() != nil {
			return err
		}
	}
}

// listen returns a context that ends when someone stops the run.
func (m *Manager) listen(ctx context.Context, id string) (context.Context, func()) {
	rctx, cancel := context.WithCancelCause(ctx)
	m.mu.Lock()
	m.stops[id] = cancel
	m.mu.Unlock()
	return rctx, func() {
		m.mu.Lock()
		delete(m.stops, id)
		m.mu.Unlock()
		cancel(nil)
	}
}

// once is one try. An error means: again, from where it can go on.
func (m *Manager) once(ctx context.Context, id string) error {
	j := &job{Manager: m, log: m.Backups.Logf(id)}
	err := m.change(ctx, id, func(_ store.Tx, r *store.Restore, w *work) error {
		if !open(r) {
			return errGivenUp
		}
		w.Run = domain.NewID("run")
		if w.Began == nil {
			now := time.Now().UTC()
			w.Began = &now
		}
		j.r, j.w = r, w
		return nil
	})
	if errors.Is(err, errGivenUp) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if env, err := m.Store.GetEnvironment(ctx, j.r.TargetEnvironmentID); err == nil {
		j.set, _ = m.Backups.Chain(ctx, env.ProjectID, env.ID)
	}
	rctx, done := m.listen(ctx, id) // before the look at the environment: one deleted after it is heard of
	defer done()
	if j.live, err = m.Backups.LiveOf(ctx, j.r.TargetEnvironmentID, j.r.TargetResourceID, j.w.DeploymentID); errors.Is(err, store.ErrNotFound) {
		return m.lost(ctx, j, err)
	} else if err != nil {
		return err
	}
	on := j.live.Backends()
	j.w.On = &on // saved with the first step, before anything is made there
	if j.w.Mode == ModeRehearsal {
		err = j.rehearse(ctx, rctx)
	} else {
		err = j.run(ctx, rctx)
	}
	if errors.Is(err, errGivenUp) {
		return nil
	}
	if err != nil && ctx.Err() == nil {
		j.log("Interrupted: %s. It goes on by itself.", scrub(err.Error()))
	}
	return err
}

// lost ends a record whose environment or deployment is gone: there is nothing
// to put back, only what the run made to remove. An error means: again later,
// because its machine does not answer now.
func (m *Manager) lost(ctx context.Context, j *job, err error) error {
	e := store.BackupError{Code: errGone.Code, What: errGone.What, Why: scrub(err.Error()), Fix: errGone.Fix}
	if j.w.On == nil { // it had made nothing, or it began before Kild kept this
		e.Fix = "Nothing to do."
	} else {
		j.live = m.gone(j.r, j.w)
		if err := j.discard(ctx); errors.Is(err, component.ErrNotFound) {
			e.Fix = "The machine or the backend that it ran on was removed from Kild. If that machine still exists, remove the containers named " + helperID(j.r.ID, "old") + " and " + helperID(j.r.ID, "new") + " there."
		} else if err != nil {
			return err
		}
	}
	return j.fail(ctx, &e, false)
}

func (m *Manager) gone(r *store.Restore, w *work) *backup.Live {
	return m.Backups.LiveGone(r.TargetEnvironmentID, r.TargetResourceID, r.TargetResourceName, *w.On)
}

// interrupted says whether err comes from Kild stopping, not from the work.
func interrupted(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, errGivenUp) || errors.Is(err, errUnsure) || errors.Is(err, errCrash)
}

var errCrash = errors.New("crashed here (test)")

func (j *job) at(point string) error {
	if j.crash == nil {
		return nil
	}
	return j.crash(point)
}

// begin starts a step, and whatever came after it is not done any more.
func (j *job) begin(ctx context.Context, name string) error {
	now := time.Now().UTC()
	j.step = slices.IndexFunc(j.r.Steps, func(s store.RestoreStep) bool { return s.Name == name })
	for i := range j.r.Steps {
		if i == j.step {
			j.r.Steps[i] = store.RestoreStep{Name: name, State: store.StepRunning, StartedAt: &now}
		} else if i > j.step {
			j.r.Steps[i] = store.RestoreStep{Name: j.r.Steps[i].Name, State: store.StepPending}
		}
	}
	j.r.State = map[string]string{stepCheck: store.RestorePreparing, stepSave: store.RestorePreparing, stepCopy: store.RestorePreparing, stepUpgrade: store.RestoreRestoring}[name]
	if j.r.State == "" {
		j.r.State = store.RestoreVerifying
	}
	j.log("%s", stepWords[name])
	return j.save(ctx)
}

var stepWords = map[string]string{stepCheck: "Checking", stepCopy: "Copying the data", stepUpgrade: "Upgrading the copy", stepCompare: "Comparing the copy with the original", stepSwitch: "Switching", stepSave: "Saving what was written since the upgrade"}

func (j *job) end(ctx context.Context, msg string) error {
	now := time.Now().UTC()
	s := &j.r.Steps[j.step]
	s.State, s.FinishedAt, s.Message = store.StepDone, &now, msg
	j.log("Done in %s. %s", now.Sub(*s.StartedAt).Round(time.Millisecond), msg)
	return j.save(ctx)
}

// say shows what a step is doing. A database with many tables says it often: that is still few writes.
func (j *job) say(ctx context.Context, format string, a ...any) error {
	msg := fmt.Sprintf(format, a...)
	j.log("%s", msg)
	j.r.Steps[j.step].Message = msg
	return j.save(ctx)
}

// fail ends a record. What was there before runs again, or never stopped, unless harm.
func (j *job) fail(ctx context.Context, e *store.BackupError, harm bool) error {
	now := time.Now().UTC()
	for i := range j.r.Steps {
		if j.r.Steps[i].State == store.StepRunning {
			j.r.Steps[i].State, j.r.Steps[i].FinishedAt, j.r.Steps[i].Message = store.StepFailed, &now, e.What
		}
	}
	j.r.State, j.r.Error, j.w.Harm = store.RestoreFailed, e, harm
	j.log("FAILED: %s. %s %s", e.What, e.Why, e.Fix)
	if err := j.save(ctx); err != nil {
		return err
	}
	if e.Code != errStopped.Code && e.Code != errGone.Code {
		j.tell(ctx, "pgupgrade.failed", e.What, e.Why+" "+e.Fix, map[bool]string{true: "error", false: "warning"}[harm])
	}
	return nil
}

func (j *job) tell(ctx context.Context, kind, title, body, severity string) {
	if j.Notify != nil && j.w.Mode != ModeRehearsal {
		j.Notify(ctx, backup.Notice{ProjectID: j.live.ProjectID, EnvironmentID: j.r.TargetEnvironmentID, ResourceID: j.r.TargetResourceID, Kind: kind, Title: j.r.TargetResourceName + ": " + title, Body: body, Severity: severity})
	}
}

// caused is err, or the reason why ctx ended when that is why it failed.
func caused(ctx context.Context, err error) error {
	var p *backup.Problem
	if err != nil && ctx.Err() != nil && errors.As(context.Cause(ctx), &p) {
		return p
	}
	return err
}

// why turns a failure into what people read. ctx is the run's own: it knows why it ended.
func why(ctx context.Context, err error) *store.BackupError {
	var p *backup.Problem
	if err = caused(ctx, err); !errors.As(err, &p) {
		p = backup.AsProblem(err, "upgrade_failed", "The upgrade failed")
		if p.Code == "upgrade_failed" {
			p = &backup.Problem{Code: p.Code, What: p.What, Why: p.Why, Fix: "Look at its log for the full output, fix the cause and start it again."}
		}
	}
	return &store.BackupError{Code: p.Code, What: p.What, Why: scrub(p.Why), Fix: p.Fix}
}

// ---- commands ----

// Postgres prints the statement that failed, and that can be ALTER ROLE with a
// password. So those lines go, and so does everything that looks like one.
var (
	rePassword = regexp.MustCompile(`(?i)(password\s*[=:]?\s*)'(?:[^']|'')*'|(password\s*[=:]\s*)[^\s'"]+`)
	reHash     = regexp.MustCompile(`(SCRAM-SHA-256\$[^\s'"]+|md5[0-9a-f]{32})`)
	reTool     = regexp.MustCompile(`^(?:pg_\w+|psql|vacuumdb|initdb|postgres|ERROR|FATAL|PANIC|WARNING|DETAIL|HINT)\b`)
	reQuery    = regexp.MustCompile(`(?i)(command was|query was|statement|query): |^LINE \d+: `)
)

type scrubber struct{ hiding bool }

// line returns what may be shown of a line, and false for nothing.
func (s *scrubber) line(l string) (string, bool) {
	if reQuery.MatchString(l) {
		s.hiding = true
		return "", false
	}
	if s.hiding && !reTool.MatchString(l) {
		return "", false
	}
	s.hiding = false
	return reHash.ReplaceAllString(rePassword.ReplaceAllString(l, "${1}${2}***"), "***"), true
}

func scrub(text string) string {
	var s scrubber
	var out []string
	for l := range strings.Lines(text) {
		if l, ok := s.line(strings.TrimRight(l, "\r\n")); ok {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// sh runs a script in a helper. What it prints on stderr goes into the log, scrubbed.
func (j *job) sh(ctx context.Context, w *backup.Workload, what, script string, env map[string]string, in string) ([]byte, error) {
	var out bytes.Buffer
	var s scrubber
	var stdin io.Reader
	if in != "" {
		stdin = strings.NewReader(in)
	}
	code, stderr, err := w.Exec(ctx, script, env, stdin, &out, func(l string) {
		if l, ok := s.line(l); ok {
			j.log("  %s", l)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if code != 0 {
		return nil, failed(what, code, stderr)
	}
	return out.Bytes(), nil
}

func failed(what string, code int32, stderr string) *backup.Problem {
	said := strings.TrimSpace(scrub(stderr))
	if ls := strings.Split(said, "\n"); len(ls) > 6 {
		said = strings.Join(ls[len(ls)-6:], "\n")
	}
	if said == "" {
		said = fmt.Sprintf("It ended with code %d and said nothing.", code)
	}
	p := backup.NewProblem("command_failed", what+" failed", said, "The log has everything it printed. Fix what it says in the running database and start again.", nil)
	switch low := strings.ToLower(stderr); {
	case strings.Contains(low, "no space left on device") || strings.Contains(low, "disk quota exceeded"):
		p.Code, p.What, p.Fix = "disk_full", what+" ran out of disk space", "Free space on the machine, or give the volume a larger size, then start again."
	case code == 137:
		p.Why = strings.TrimSpace("It was killed, most likely because the machine ran out of memory. " + strings.TrimPrefix(said, fmt.Sprintf("It ended with code %d and said nothing.", code)))
		p.Fix = "Lower pgupgrade.memory or pgupgrade.jobs, or stop something else on the machine, then start again."
	}
	return p
}

func (j *job) jobs() string {
	n := setJobs.Get(j.Config, j.set)
	if n == 0 {
		n = min(max(runtime.NumCPU()/2, 1), 4)
	}
	return strconv.Itoa(int(n))
}

func (j *job) wait() string {
	return strconv.Itoa(int(setStart.Get(j.Config, j.set).Seconds()))
}

func (j *job) memKB() string { return strconv.FormatInt(int64(setMemory.Get(j.Config, j.set))>>10, 10) }

// server is a private server in a helper.
type server struct {
	j          *job
	w          *backup.Workload
	dir, super string
	major      int
	opts       string // for every session
}

// settings are what a server of this data needs, and what keeps it quiet.
func (j *job) settings(major int, extra ...string) string {
	s := []string{"shared_buffers=" + j.memKB() + "kB"}
	for _, n := range slices.Sorted(maps.Keys(j.w.Boot)) {
		s = append(s, n+"="+j.w.Boot[n])
	}
	if major >= 17 {
		s = append(s, "event_triggers=off")
	}
	return strings.Join(append(s, extra...), "\n")
}

func (j *job) start(ctx context.Context, w *backup.Workload, what, dir, super string, major int, hba bool, extra ...string) (*server, error) {
	env := map[string]string{"KILD_DIR": dir, "KILD_USER": super, "KILD_SET": j.settings(major, extra...), "KILD_WAIT": j.wait(), "KILD_HBA": ""}
	if hba {
		env["KILD_HBA"] = "1"
	}
	if _, err := j.sh(ctx, w, "Starting "+what, scriptStart, env, ""); err != nil {
		return nil, err
	}
	return &server{j: j, w: w, dir: dir, super: super, major: major}, nil
}

func (s *server) stop(ctx context.Context, what string) error {
	_, err := s.j.sh(ctx, s.w, "Stopping "+what, scriptStop, map[string]string{"KILD_DIR": s.dir, "KILD_WAIT": s.j.wait()}, "")
	return err
}

func (s *server) sql(ctx context.Context, what, db, sql string) ([]line, error) {
	out, err := s.j.sh(ctx, s.w, what, scriptSQL, map[string]string{"KILD_DB": db, "KILD_USER": s.super, "KILD_MEM": s.j.memKB(), "KILD_OPTS": s.opts}, sql)
	if err != nil {
		return nil, err
	}
	return readLines(out)
}

func helperID(rec, kind string) string { return "kpu-" + strings.ToLower(rec) + "-" + kind }

func (j *job) key(vol string) string { return deploy.VolumeKey(j.r.TargetEnvironmentID, vol) }

// helper starts one, in place of any that is left from before.
func (j *job) helper(ctx context.Context, kind, image string, mounts ...backup.HelperMount) (*backup.Workload, error) {
	id := helperID(j.r.ID, kind)
	if err := j.live.DropHelper(ctx, j.r.ID, id); err != nil {
		return nil, err
	}
	return j.live.Helper(ctx, j.r.ID, id, image, mounts)
}

// discard ends the helpers and deletes the copy, as long as nothing was switched
// to it. A database may wait stopped for this, so a copy that can't be deleted
// now is left to Expire: it holds nobody up.
func (j *job) discard(ctx context.Context) error {
	if err := j.again(ctx, func() error { return j.clean(ctx, false) }); err != nil {
		return err
	}
	if j.w.NewVolume == "" || j.w.NewDeploymentID != "" || j.w.Mode == ModeRevert {
		return nil
	}
	if err := j.live.DeleteVolume(ctx, j.w.NewVolume); err != nil {
		if ctx.Err() != nil {
			return err
		}
		now := time.Now().UTC()
		j.w.Spare, j.w.SpareUntil = j.w.NewVolume, &now
		j.log("The copy could not be deleted now, so Kild tries again later: %s", scrub(err.Error()))
		return nil
	}
	j.r.StagedVolumeID = ""
	return nil
}

// clean removes the helpers and lets go of what they held. drop also deletes
// the copy, as long as nothing was switched to it.
func (j *job) clean(ctx context.Context, drop bool) error {
	if err := j.live.DropHelper(ctx, j.r.ID, ""); err != nil {
		return err
	}
	for _, v := range []string{j.w.OldVolume, j.w.NewVolume} {
		if v == "" || v == j.w.OldVolume && j.w.Mode == ModeRehearsal {
			continue
		}
		for _, k := range []string{"old", "new"} {
			if err := j.live.Release(ctx, j.key(v), helperID(j.r.ID, k)); err != nil {
				return err
			}
		}
	}
	if drop && j.w.NewVolume != "" && j.w.NewDeploymentID == "" && j.w.Mode != ModeRevert {
		if err := j.live.DeleteVolume(ctx, j.w.NewVolume); err != nil {
			return err
		}
		j.r.StagedVolumeID = ""
	}
	return nil
}
