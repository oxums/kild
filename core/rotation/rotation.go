// Package rotation rotates sealed variables (D205, docs/30-p3b-build.md
// "rotation"): a new value is made, installed where it is checked, tested,
// switched into the environment, rolled out to every dependent in
// dependency order, and only then is the old one retired.
//
// A run is a record and every step a job that can run twice, after AWS
// Secrets Manager's four rotation steps createSecret, setSecret, testSecret
// and finishSecret
// (https://docs.aws.amazon.com/secretsmanager/latest/userguide/rotate-secrets_lambda-functions.html):
// the new value is kept sealed in the record as the pending one (AWSPENDING)
// so a step run again finds it, set and test act on it, and the old value is
// kept until finish. Kild adds switch (a system changeset that sets the
// variable, applied as a new revision, with the first wave of redeploys in
// the same transaction) and verify (every wave of dependents healthy before
// the next starts) between test and finish:
//
//	create → set → test → switch → verify (wave by wave) → finish
//	   └── any failure before switch: undo (nothing changed) ──┘
//	                     any failure after switch: rollback (old value back)
//
// Crash safety: a step's effects and the record that says it happened
// commit together where they are in Kild's store (switch, each wave's
// deployments); where they are outside (the database, a hook) the step is
// written so running it again does no harm: Postgres and copied-grant logins
// are set to the same password again, a MySQL dual password is set only when
// the pending one does not log in yet (a second RETAIN CURRENT PASSWORD
// would push the old password out), and hooks get the same idempotency key
// for the same run and step. Every save is versioned, so two runners never
// both move a run on, and the scheduler's tick books a lost job again.
//
// Database logins alternate between two users (AWS's alternating-users
// strategy, https://docs.aws.amazon.com/secretsmanager/latest/userguide/tutorials_rotation-alternating.html;
// core/dbx/rotate.go has the SQL). Like Vault's static roles
// (https://developer.hashicorp.com/vault/docs/secrets/databases) the login
// is Kild's to change while rotation is on; like Doppler's rotated secrets
// (https://docs.doppler.com/docs/secrets-rotation), an edit by hand during a
// run stops it.
package rotation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// RecordKind is the store record kind of runs (scope "environment").
const RecordKind = "secret.rotation"

// Steps.
const (
	StepCreate   = "create"
	StepSet      = "set"
	StepTest     = "test"
	StepSwitch   = "switch"
	StepVerify   = "verify"
	StepFinish   = "finish"
	StepUndo     = "undo"     // a failure before switch: take back what set did
	StepRollback = "rollback" // a failure after switch: the old value back
	StepDone     = "done"
)

// States.
const (
	StateRunning    = "running"
	StateWaiting    = "waiting"
	StateSucceeded  = "succeeded"
	StateFailed     = "failed"
	StateRolledBack = "rolled-back"
	StateCancelled  = "cancelled"
)

// Triggers.
const (
	TriggerManual   = "manual"
	TriggerSchedule = "schedule"
)

// StepLog is one line of a run's progress (the stepper).
type StepLog struct {
	Step    string    `json:"step"`
	State   string    `json:"state" enum:"done,failed,waiting,info"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

// RunView is what the API shows of a run: everything but the values.
type RunView struct {
	ID             string            `json:"id"`
	ProjectID      string            `json:"projectId"`
	EnvironmentID  string            `json:"environmentId"`
	Owner          string            `json:"owner" doc:"The resource the variable belongs to, or \"shared\"."`
	OwnerName      string            `json:"ownerName"`
	Name           string            `json:"name" doc:"The variable."`
	Rotator        string            `json:"rotator" enum:"random,database,hook"`
	Trigger        string            `json:"trigger" enum:"manual,schedule"`
	By             string            `json:"by" doc:"Who asked: a user id, or system."`
	State          string            `json:"state" enum:"running,waiting,succeeded,failed,rolled-back,cancelled"`
	Step           string            `json:"step" enum:"create,set,test,switch,verify,finish,undo,rollback,done"`
	Waiting        string            `json:"waiting,omitempty" doc:"Why it waits, and what lets it go on."`
	Error          string            `json:"error,omitempty" doc:"Why it failed: what happened, why, and how to fix it."`
	Warnings       []string          `json:"warnings,omitempty"`
	CancelAsked    bool              `json:"cancelAsked,omitempty"`
	Database       string            `json:"database,omitempty" doc:"database: the database resource."`
	Engine         string            `json:"engine,omitempty"`
	Strategy       string            `json:"strategy,omitempty" enum:"alternate,dual,copy,single," doc:"database: how the login rotates (core/dbx/rotate.go)."`
	UserVar        string            `json:"userVar,omitempty"`
	Login          string            `json:"login,omitempty" doc:"database: the login services used before."`
	NewLogin       string            `json:"newLogin,omitempty" doc:"database: the login they use after."`
	SwitchRevision int64             `json:"switchRevision,omitempty" doc:"The revision that switched the value."`
	Dependents     []string          `json:"dependents" doc:"Resources whose environment holds the value."`
	Skipped        []string          `json:"skipped,omitempty" doc:"Dependents not redeployed: a database that reads the login only at its first start."`
	Waves          [][]string        `json:"waves" doc:"Redeploy order: each wave runs healthy before the next starts."`
	Wave           int               `json:"wave"`
	Deployments    map[string]string `json:"deployments,omitempty" doc:"Resource id → the deployment this rotation started for it."`
	WaveAt         time.Time         `json:"waveAt,omitzero"`
	SwitchedAt     time.Time         `json:"switchedAt,omitzero"`
	GraceUntil     time.Time         `json:"graceUntil,omitzero" doc:"The old value is retired no earlier than this."`
	OldUsers       []string          `json:"oldUsers,omitempty" doc:"Resources still running with the old value: finish waits for them."`
	Steps          []StepLog         `json:"steps"`
	CreatedAt      time.Time         `json:"createdAt"`
	UpdatedAt      time.Time         `json:"updatedAt"`
	FinishedAt     *time.Time        `json:"finishedAt,omitempty"`
}

// Run is one rotation, as stored. The sealed values never leave the record.
type Run struct {
	RunView
	Version       int        `json:"version"`
	Base          string     `json:"base,omitempty"`          // the variable's stored value at create: an edit by hand changes it
	Pending       string     `json:"pending,omitempty"`       // the new value, sealed to this run; wiped at the end
	Previous      string     `json:"previous,omitempty"`      // the old value, sealed to this run, for rollback; wiped at the end
	SwitchedValue string     `json:"switchedValue,omitempty"` // the stored value switch wrote
	PrevRotated   *time.Time `json:"prevRotated,omitempty"`
	BaseLogin     string     `json:"baseLogin,omitempty"`
	Clone         string     `json:"clone,omitempty"`
	CloneMine     bool       `json:"cloneMine,omitempty"` // this run decided to make Clone (edge case 11)
	SetStarted    bool       `json:"setStarted,omitempty"`
	Length        int        `json:"length,omitempty"`
	Hook          string     `json:"hook,omitempty"`
	HookSecret    string     `json:"hookSecret,omitempty"` // as the document has it (sealed)
	Undo          string     `json:"undo,omitempty"`       // the end state after undo: failed or cancelled
	Warned        bool       `json:"warned,omitempty"`
	Tries         int        `json:"tries,omitempty"` // failed attempts of undo, rollback or retire
}

// View drops the values.
func (r *Run) View() RunView {
	v := r.RunView
	v.Steps = slices.Clone(v.Steps)
	return v
}

// Terminal reports whether the run ended.
func (r *Run) Terminal() bool { return r.Step == StepDone }

// Key names the variable: "<owner>/<NAME>".
func (r *Run) Key() string { return r.Owner + "/" + r.Name }

func (r *Run) log(now time.Time, step, state, msg string) {
	r.Steps = append(r.Steps, StepLog{Step: step, State: state, Message: msg, At: now})
}

// Health of a dependent during verify.
type Health struct {
	State   string // ok, waiting (held by a gate or an approval), running, failed
	Message string
}

// DB is an administrator's connection to the database a login belongs to
// (core/dbx through the API; a fake in tests).
type DB interface {
	Engine() string // dbx.Postgres or dbx.MySQL
	Admin() string  // the login Kild connects as
	Version(ctx context.Context) (string, error)
	Exists(ctx context.Context, login string) (bool, error)
	Set(ctx context.Context, strategy, base, login, password string) error
	Restore(ctx context.Context, strategy, login, old string) error
	Retire(ctx context.Context, strategy, login string) error
	Close() error
}

// Host is what the engine needs from the rest of Kild (core/api ops_rotation_host.go).
type Host interface {
	Tx(ctx context.Context, fn func(ctx context.Context, tx store.Tx) error) error
	Load(ctx context.Context, id string) (*Run, error)
	// SaveTx stores run if its Version is the stored one (store.ErrConflict
	// otherwise), bumps it, publishes rotation.updated and, at a non-zero
	// time, books the run's next step.
	SaveTx(ctx context.Context, tx store.Tx, run *Run, next time.Time) error
	// Book books the run's next step without saving (unique per version).
	Book(ctx context.Context, run *Run, at time.Time) error
	// Runs lists runs newest first: of one environment, or "" every one; active only.
	Runs(ctx context.Context, envID string, active bool) ([]*Run, error)
	Head(ctx context.Context, envID string) (*domain.Environment, *domain.Revision, error)
	Revision(ctx context.Context, envID string, n int64) (*domain.Revision, error)
	// Environments lists every environment with its head revision.
	Environments(ctx context.Context) ([]*domain.Environment, map[string]*domain.Revision, error)

	// Seal and Open bind a value to (environment, owner, name) like vars.Seal.
	Seal(ctx context.Context, projectID, envID, owner, name, plaintext string) (string, error)
	Open(ctx context.Context, projectID, envID, owner, name, sealed string) (string, error)

	// Busy says why ids may not be rotated now: a deployment in progress or a running release.
	// Without ids only what holds the whole environment: it goes back in time (D379).
	Busy(ctx context.Context, envID string, ids []string) (string, error)
	// Gate asks the deploy windows (freezes) whether a rotation may start now.
	Gate(ctx context.Context, envID string) error
	// Switch sets the variable to value (and the login variable to login,
	// when not empty, and the rotation metadata) in a system changeset and
	// applies it, if the variable's stored value is still expect
	// (store.ErrConflict otherwise). commit runs in the same transaction.
	Switch(ctx context.Context, run *Run, value, login, expect string, meta *domain.VariableRotation,
		commit func(ctx context.Context, tx store.Tx, rev *domain.Revision) error) error
	// Deploy redeploys ids from the head revision (inside tx) and returns the
	// deployments made; resources with nothing serving or paused by hand are left.
	Deploy(ctx context.Context, tx store.Tx, run *Run, ids []string) (map[string]string, error)
	Health(ctx context.Context, run *Run, ids []string) (map[string]Health, error)
	// OldUsers names the resources of ids whose serving, sleeping or paused
	// deployment came from a revision before rev.
	OldUsers(ctx context.Context, envID string, ids []string, rev int64) ([]string, error)
	// OpenDB connects to run.Database as its administrator; alt, when set,
	// is tried as the administrator's password if the stored one fails.
	OpenDB(ctx context.Context, run *Run, alt string) (DB, error)
	// Login connects to run.Database as user and says who the session acts as.
	Login(ctx context.Context, run *Run, user, password string) (string, error)
	// Invoke calls a function of the environment (fn: hooks).
	Invoke(ctx context.Context, run *Run, fnID string, header http.Header, body []byte) (status int, resp []byte, err error)
	Notify(ctx context.Context, run *Run, event, severity, title, body, dedup string)
	Audit(ctx context.Context, run *Run, action string, meta map[string]string)
}

// Engine runs rotations. Safe for concurrent use.
type Engine struct {
	host Host
	cfg  *config.Resolver
	log  *slog.Logger
	// HTTP sends webhook hooks: core/webhooks/outbound's guarded client.
	HTTP  *http.Client
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration)

	locks sync.Map // run id → *sync.Mutex: one step of a run at a time in this process

	mu       sync.Mutex
	books    map[string]*AgeBook // environment id → ages
	deferred map[string]string   // env/owner/name → why a due schedule waits
}

// New makes an engine.
func New(host Host, cfg *config.Resolver, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Engine{host: host, cfg: cfg, log: log.With("component", "rotation"), HTTP: http.DefaultClient,
		Now: time.Now, Sleep: sleepCtx, books: map[string]*AgeBook{}, deferred: map[string]string{}}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Chain is the config chain settings of envID are read with.
func Chain(projectID, envID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}}
}

func (e *Engine) chain(r *Run) config.Chain { return Chain(r.ProjectID, r.EnvironmentID) }

// ErrBusy: a rotation of the same variable is already running.
var ErrBusy = errors.New("a rotation of this variable is already running")

// StartRequest asks for a rotation.
type StartRequest struct {
	EnvironmentID string
	Owner         string // resource id, or "shared"
	Name          string
	Rotator       string // used when the variable sets none
	Trigger       string
	By            string
}

// lookup finds a sealed variable in doc.
func lookup(doc *domain.Document, owner, name string) (domain.Variable, string, error) {
	if owner == SharedOwner {
		v, ok := doc.SharedVariables[name]
		if !ok {
			return v, "", fmt.Errorf("%w: there is no shared variable %s in this environment", store.ErrNotFound, name)
		}
		return v, "shared", nil
	}
	r := doc.Resources[owner]
	if r == nil {
		return domain.Variable{}, "", fmt.Errorf("%w: resource %s is not in this environment", store.ErrNotFound, owner)
	}
	v, ok := r.Variables[name]
	if !ok {
		return v, r.Name, fmt.Errorf("%w: %s has no variable %s", store.ErrNotFound, r.Name, name)
	}
	return v, r.Name, nil
}

// Start creates a run and books its first step.
func (e *Engine) Start(ctx context.Context, req StartRequest) (*Run, error) {
	env, head, err := e.host.Head(ctx, req.EnvironmentID)
	if err != nil {
		return nil, err
	}
	v, ownerName, err := lookup(head.Document, req.Owner, req.Name)
	if err != nil {
		return nil, err
	}
	if !vars.IsSealed(v) {
		return nil, fmt.Errorf("%w: %s is not sealed; seal it first (variable menu › Seal), then rotate it", store.ErrInvalid, req.Name)
	}
	meta := domain.VariableRotation{}
	if v.Rotation != nil {
		meta = *v.Rotation
	}
	rotator := meta.Rotator
	if rotator == "" {
		rotator = req.Rotator
	}
	if err := checkRotator(rotator, req.Owner, meta); err != nil {
		return nil, err
	}
	active, err := e.host.Runs(ctx, env.ID, true)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if a.Owner == req.Owner && a.Name == req.Name {
			return a, fmt.Errorf("%w (%s, now at %s)", ErrBusy, a.ID, a.Step)
		}
	}
	now := e.Now().UTC()
	r := &Run{RunView: RunView{ProjectID: env.ProjectID, EnvironmentID: env.ID, Owner: req.Owner, OwnerName: ownerName, Name: req.Name,
		Rotator: rotator, Trigger: req.Trigger, By: req.By, State: StateRunning, Step: StepCreate, Dependents: []string{}, Waves: [][]string{},
		CreatedAt: now}, Length: meta.Length, Hook: meta.Hook, HookSecret: meta.HookSecret, BaseLogin: meta.BaseLogin, Clone: meta.Clone,
		PrevRotated: meta.RotatedAt}
	r.UserVar = meta.UserVar
	if rotator == domain.RotatorDatabase {
		r.Database = meta.Database
		if r.Database == "" {
			r.Database = req.Owner
		}
	}
	r.log(now, StepCreate, "info", map[bool]string{true: "Started by its schedule", false: "Rotation asked for"}[req.Trigger == TriggerSchedule])
	if err := e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error { return e.host.SaveTx(ctx, tx, r, now) }); err != nil {
		return nil, err
	}
	e.host.Audit(ctx, r, "secret.rotation.start", map[string]string{"rotator": rotator, "trigger": req.Trigger})
	return r, nil
}

// checkRotator refuses settings that cannot work, naming the fix.
func checkRotator(rotator, owner string, meta domain.VariableRotation) error {
	switch rotator {
	case domain.RotatorRandom:
	case domain.RotatorDatabase:
		if owner == SharedOwner && meta.Database == "" {
			return fmt.Errorf("%w: a shared variable rotated by the database rotator needs its database set (rotation › database)", store.ErrInvalid)
		}
	case domain.RotatorHook:
		if meta.Hook == "" {
			return fmt.Errorf("%w: the hook rotator needs a hook: an https:// URL or fn:<function id> (rotation › hook)", store.ErrInvalid)
		}
	case "":
		return fmt.Errorf("%w: choose how a new value is made: random, database or hook (Schedule… in the variable's menu, or rotator in the request)", store.ErrInvalid)
	default:
		return fmt.Errorf("%w: unknown rotator %q: use random, database or hook", store.ErrInvalid, rotator)
	}
	return nil
}

// Cancel asks a run to stop. Before switch nothing changes; during verify
// the old value is put back; while finish waits, the old value is left valid.
func (e *Engine) Cancel(ctx context.Context, id string) (*Run, error) {
	mu := e.lock(id)
	mu.Lock()
	defer mu.Unlock()
	r, err := e.host.Load(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Terminal() {
		return r, fmt.Errorf("%w: rotation %s already ended (%s)", store.ErrConflict, id, r.State)
	}
	if r.Step == StepUndo || r.Step == StepRollback {
		return r, fmt.Errorf("%w: rotation %s is already undoing itself", store.ErrConflict, id)
	}
	r.CancelAsked = true
	r.log(e.Now().UTC(), r.Step, "info", "Cancel asked for")
	err = e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error { return e.host.SaveTx(ctx, tx, r, e.Now()) })
	return r, err
}

func (e *Engine) lock(id string) *sync.Mutex {
	m, _ := e.locks.LoadOrStore(id, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// Advance runs the current step of a run (the job handler). An error retries
// the job; a lost version race is not an error (the winner moved it on).
func (e *Engine) Advance(ctx context.Context, id string) error {
	mu := e.lock(id)
	mu.Lock()
	defer mu.Unlock()
	r, err := e.host.Load(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || r.Terminal() {
		return err
	}
	err = e.step(ctx, r)
	if errors.Is(err, store.ErrConflict) {
		return nil
	}
	if r.Terminal() {
		e.locks.Delete(id)
	}
	return err
}

func (e *Engine) step(ctx context.Context, r *Run) error {
	if r.CancelAsked {
		switch r.Step {
		case StepCreate, StepSet, StepTest, StepSwitch:
			return e.fail(ctx, r, StateCancelled, "Cancelled before the value was switched: nothing changed.")
		case StepVerify:
			return e.toRollback(ctx, r, "Cancelled during the redeploy: the old value is put back.")
		}
	}
	switch r.Step {
	case StepCreate:
		return e.create(ctx, r)
	case StepSet:
		return e.set(ctx, r)
	case StepTest:
		return e.test(ctx, r)
	case StepSwitch:
		return e.doSwitch(ctx, r)
	case StepVerify:
		return e.verify(ctx, r)
	case StepFinish:
		return e.finish(ctx, r)
	case StepUndo:
		return e.undo(ctx, r)
	case StepRollback:
		return e.rollback(ctx, r)
	}
	return nil
}

// save stores r and books its next step.
func (e *Engine) save(ctx context.Context, r *Run, next time.Time) error {
	r.UpdatedAt = e.Now().UTC()
	return e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error { return e.host.SaveTx(ctx, tx, r, next) })
}

func (e *Engine) poll(r *Run) time.Time { return e.Now().Add(SetPoll.Get(e.cfg, e.chain(r))) }

// wait parks the run with a reason and checks again at next.
func (e *Engine) wait(ctx context.Context, r *Run, why string, next time.Time) error {
	if r.State != StateWaiting || r.Waiting != why {
		r.log(e.Now().UTC(), r.Step, "waiting", why)
	}
	r.State, r.Waiting = StateWaiting, why
	return e.save(ctx, r, next)
}

// advanceTo moves the run to step and books it now.
func (e *Engine) advanceTo(ctx context.Context, r *Run, step, msg string) error {
	if msg != "" {
		r.log(e.Now().UTC(), r.Step, "done", msg)
	}
	r.Step, r.State, r.Waiting, r.Tries = step, StateRunning, "", 0
	return e.save(ctx, r, e.Now())
}

func (e *Engine) seal(ctx context.Context, r *Run, plaintext string) (string, error) {
	return e.host.Seal(ctx, r.ProjectID, r.EnvironmentID, "rotation:"+r.ID, r.Name, plaintext)
}

func (e *Engine) open(ctx context.Context, r *Run, sealed string) (string, error) {
	return e.host.Open(ctx, r.ProjectID, r.EnvironmentID, "rotation:"+r.ID, r.Name, sealed)
}

// ---- create ----

// lockedBy finds an older unfinished run on the same variable or database.
func lockedBy(r *Run, active []*Run) *Run {
	var first *Run
	for _, a := range active {
		sameDB := r.Database != "" && a.Database == r.Database
		if a.ID == r.ID || a.Key() != r.Key() && !sameDB {
			continue
		}
		if a.CreatedAt.Before(r.CreatedAt) || a.CreatedAt.Equal(r.CreatedAt) && a.ID < r.ID {
			if first == nil || a.CreatedAt.Before(first.CreatedAt) {
				first = a
			}
		}
	}
	return first
}

func (e *Engine) create(ctx context.Context, r *Run) error {
	active, err := e.host.Runs(ctx, r.EnvironmentID, true)
	if err != nil {
		return err
	}
	if a := lockedBy(r, active); a != nil {
		what := "the same variable"
		if a.Database == r.Database && r.Database != "" {
			what = "the same database"
		}
		return e.wait(ctx, r, fmt.Sprintf("Waits for rotation %s of %s (%s) to finish: one rotation per database at a time.", a.ID, a.Name, what), e.poll(r))
	}
	_, head, err := e.host.Head(ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	v, _, err := lookup(head.Document, r.Owner, r.Name)
	if err != nil {
		return e.fail(ctx, r, StateFailed, "The variable is gone: "+err.Error())
	}
	deps := Dependents(e.withFiles(ctx, r.ProjectID, r.EnvironmentID, head.Document), r.Owner, r.Name)
	if r.Database != "" && !slices.Contains(deps, r.Database) {
		deps = append(deps, r.Database)
	}
	if why, err := e.host.Busy(ctx, r.EnvironmentID, deps); err != nil {
		return err
	} else if why != "" {
		return e.wait(ctx, r, why+" A rotation waits until it is done.", e.poll(r))
	}
	if r.Pending == "" {
		r.Base = v.Value
		old, err := e.host.Open(ctx, r.ProjectID, r.EnvironmentID, r.Owner, r.Name, v.Value)
		if err != nil {
			return e.fail(ctx, r, StateFailed, "The current value could not be read ("+err.Error()+"). Set the variable again, then rotate.")
		}
		if r.Previous, err = e.seal(ctx, r, old); err != nil {
			return err
		}
		var value string
		switch r.Rotator {
		case domain.RotatorRandom:
			value, err = e.password(r)
		case domain.RotatorDatabase:
			value, err = e.createDatabase(ctx, r, head.Document)
		case domain.RotatorHook:
			value, err = e.callHook(ctx, r, StepCreate, "", "")
		}
		if err != nil {
			var f failure
			if errors.As(err, &f) {
				return e.fail(ctx, r, StateFailed, f.msg)
			}
			return err
		}
		if r.Pending, err = e.seal(ctx, r, value); err != nil {
			return err
		}
	}
	return e.advanceTo(ctx, r, StepSet, "New value made")
}

// failure is a step outcome that ends the run (not worth retrying the job).
type failure struct{ msg string }

func (f failure) Error() string { return f.msg }

func failf(format string, a ...any) error { return failure{fmt.Sprintf(format, a...)} }

func (e *Engine) password(r *Run) (string, error) {
	c := e.chain(r)
	n := r.Length
	if n <= 0 {
		n = SetPasswordLength.Get(e.cfg, c)
	}
	alpha := SetAlphabet.Get(e.cfg, c)
	if err := CheckAlphabet(alpha); err != nil {
		return "", failf("rotation.password.alphabet is not usable (%v): fix it in Settings › Secret rotation", err)
	}
	return Password(n, alpha)
}

// UserVarFor is the variable that holds the login next to a password
// variable, or a fixed login ("root" for *_ROOT_PASSWORD).
func UserVarFor(name string) (userVar, fixed string) {
	switch {
	case strings.HasSuffix(name, "_ROOT_PASSWORD"):
		return "", "root"
	case strings.HasSuffix(name, "PASSWORD"):
		return strings.TrimSuffix(name, "PASSWORD") + "USER", ""
	}
	return "", ""
}

// currentLogin reads the login services use now.
func (e *Engine) currentLogin(ctx context.Context, r *Run, doc *domain.Document, engine string) (string, error) {
	uv, fixed := r.UserVar, ""
	if uv == "" {
		uv, fixed = UserVarFor(r.Name)
	}
	if uv != "" {
		var m map[string]domain.Variable
		if r.Owner == SharedOwner {
			m = doc.SharedVariables
		} else if res := doc.Resources[r.Owner]; res != nil {
			m = res.Variables
		}
		if v, ok := m[uv]; ok {
			r.UserVar = uv
			if vars.IsSealed(v) {
				return e.host.Open(ctx, r.ProjectID, r.EnvironmentID, r.Owner, uv, v.Value)
			}
			if len(vars.Parse(v.Value)) > 0 {
				return "", failf("the login variable %s holds a reference (%s): Kild can't change it during a rotation. Give it the login name itself, or set rotation › login variable", uv, v.Value)
			}
			return v.Value, nil
		}
		if r.UserVar != "" {
			return "", failf("the login variable %s is not set next to %s: add it, or choose another in rotation › login variable", r.UserVar, r.Name)
		}
		r.UserVar = ""
	}
	if fixed != "" {
		return fixed, nil
	}
	if engine == string(dbx.Postgres) {
		return "postgres", nil // the image's default superuser
	}
	return "", failf("Kild can't tell which login %s belongs to: set rotation › login variable to the variable that holds it", r.Name)
}

func (e *Engine) createDatabase(ctx context.Context, r *Run, doc *domain.Document) (string, error) {
	if doc.Resources[r.Database] == nil {
		return "", failf("the database %s is not in this environment: choose another in rotation › database", r.Database)
	}
	db, err := e.host.OpenDB(ctx, r, "")
	if err != nil {
		return "", failf("can't reach the database, so nothing was changed: %v", err)
	}
	defer func() { _ = db.Close() }()
	r.Engine = db.Engine()
	login, err := e.currentLogin(ctx, r, doc, r.Engine)
	if err != nil {
		return "", err
	}
	if err := dbx.CheckLogin(dbx.Engine(r.Engine), login); err != nil {
		return "", failure{err.Error()}
	}
	ver, err := db.Version(ctx)
	if err != nil {
		return "", failf("can't read the database's version, so nothing was changed: %v", err)
	}
	r.Strategy = dbx.RotationStrategy(dbx.Engine(r.Engine), ver, login == db.Admin())
	if r.Strategy == "" {
		return "", failf("%s logins can't be rotated by Kild (only Postgres, MySQL and MariaDB): rotate it with a hook, or rely on the age warning", r.Engine)
	}
	r.Login, r.NewLogin = login, login
	if r.Strategy == dbx.StrategyAlternate || r.Strategy == dbx.StrategyCopy {
		if r.BaseLogin == "" || (login != r.BaseLogin && login != r.Clone) { // first rotation, or the login was changed by hand
			r.BaseLogin, r.Clone = login, ""
		}
		clone := r.Clone
		if clone == "" {
			clone = dbx.CloneName(dbx.Engine(r.Engine), r.BaseLogin, SetCloneSuffix.Get(e.cfg, e.chain(r)))
		}
		if login == clone {
			r.NewLogin = r.BaseLogin
		} else {
			r.NewLogin = clone
			if r.Clone != clone { // not made by Kild before: it must not exist (edge case 11)
				exists, err := db.Exists(ctx, clone)
				if err != nil {
					return "", failf("can't check the login %s, so nothing was changed: %v", clone, err)
				}
				if exists && !r.CloneMine {
					return "", failf("a login named %s already exists in the database and Kild did not make it, so it won't take it over. Rename or drop that login, or change rotation.database.clone_suffix", clone)
				}
				r.Clone, r.CloneMine = clone, true
			}
		}
	}
	if r.Strategy == dbx.StrategySingle {
		r.Warnings = append(r.Warnings, "This is the administrator's own login: its password changes at once, so new connections with the old one fail until each dependent is redeployed (seconds to minutes).")
	}
	return e.password(r)
}

// ---- set and test ----

func (e *Engine) set(ctx context.Context, r *Run) error {
	pending, err := e.open(ctx, r, r.Pending)
	if err != nil {
		return err
	}
	switch r.Rotator {
	case domain.RotatorDatabase:
		if !r.SetStarted { // written first, so an undo after a crash knows the database may have changed
			r.SetStarted = true
			if err := e.save(ctx, r, e.poll(r)); err != nil {
				return err
			}
		}
		if r.Strategy == dbx.StrategyDual {
			if _, err := e.host.Login(ctx, r, r.NewLogin, pending); err == nil {
				return e.advanceTo(ctx, r, StepTest, "The database already takes the new password")
			}
		}
		db, err := e.host.OpenDB(ctx, r, e.altAdmin(r, pending))
		if err != nil {
			return e.fail(ctx, r, StateFailed, "Can't reach the database to set the new password: "+err.Error())
		}
		defer func() { _ = db.Close() }()
		if err := db.Set(ctx, r.Strategy, r.BaseLogin, r.NewLogin, pending); err != nil {
			return e.fail(ctx, r, StateFailed, "The database refused the new password ("+err.Error()+"). Check that the administrator Kild logs in as may change logins (CREATEROLE in Postgres, CREATE USER and APPLICATION_PASSWORD_ADMIN in MySQL).")
		}
		return e.advanceTo(ctx, r, StepTest, "New password set in the database ("+r.Strategy+")")
	case domain.RotatorHook:
		if _, err := e.callHook(ctx, r, StepSet, pending, ""); err != nil {
			return e.hookFailed(ctx, r, err)
		}
		return e.advanceTo(ctx, r, StepTest, "The hook installed the new value")
	}
	return e.advanceTo(ctx, r, StepTest, "")
}

// altAdmin is the administrator password to try when the stored one fails:
// the pending one, when this run changes the administrator's own password.
func (e *Engine) altAdmin(r *Run, pending string) string {
	if r.Strategy == dbx.StrategySingle {
		return pending
	}
	return ""
}

func (e *Engine) hookFailed(ctx context.Context, r *Run, err error) error {
	var f failure
	if errors.As(err, &f) {
		return e.fail(ctx, r, StateFailed, f.msg)
	}
	return err
}

func (e *Engine) test(ctx context.Context, r *Run) error {
	pending, err := e.open(ctx, r, r.Pending)
	if err != nil {
		return err
	}
	switch r.Rotator {
	case domain.RotatorDatabase:
		who, err := e.host.Login(ctx, r, r.NewLogin, pending)
		if err != nil {
			return e.fail(ctx, r, StateFailed, "Logging in with the new password failed ("+err.Error()+"), so nothing was switched.")
		}
		if r.Strategy == dbx.StrategyAlternate && who != r.BaseLogin {
			return e.fail(ctx, r, StateFailed, fmt.Sprintf("%s logs in but acts as %s, not %s, so objects it makes would get another owner. Nothing was switched. Check `ALTER ROLE %s SET role = '%s'` is allowed.", r.NewLogin, who, r.BaseLogin, r.NewLogin, r.BaseLogin))
		}
		return e.advanceTo(ctx, r, StepSwitch, "Logged in with the new password")
	case domain.RotatorHook:
		if _, err := e.callHook(ctx, r, StepTest, pending, ""); err != nil {
			return e.hookFailed(ctx, r, err)
		}
		return e.advanceTo(ctx, r, StepSwitch, "The hook confirmed the new value works")
	}
	return e.advanceTo(ctx, r, StepSwitch, "")
}

// withFiles is doc with the files of its services, for who holds a secret.
func (e *Engine) withFiles(ctx context.Context, projectID, envID string, doc *domain.Document) *domain.Document {
	return deploy.WithFiles(ctx, func(ctx context.Context, owner, name, sealed string) (string, error) {
		return e.host.Open(ctx, projectID, envID, owner, name, sealed)
	}, doc)
}

// ---- switch ----

func (e *Engine) doSwitch(ctx context.Context, r *Run) error {
	_, head, err := e.host.Head(ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	deps := Dependents(e.withFiles(ctx, r.ProjectID, r.EnvironmentID, head.Document), r.Owner, r.Name)
	if why, err := e.host.Busy(ctx, r.EnvironmentID, deps); err != nil {
		return err
	} else if why != "" {
		return e.wait(ctx, r, why+" The switch waits until it is done; the old value keeps working.", e.poll(r))
	}
	if err := e.host.Gate(ctx, r.EnvironmentID); err != nil {
		return e.wait(ctx, r, "Held by a deploy window: "+err.Error(), e.poll(r))
	}
	pending, err := e.open(ctx, r, r.Pending)
	if err != nil {
		return err
	}
	login := ""
	if r.UserVar != "" && r.NewLogin != r.Login {
		login = r.NewLogin
	}
	now := e.Now().UTC()
	meta := &domain.VariableRotation{RotatedAt: &now}
	if r.Strategy == dbx.StrategyAlternate || r.Strategy == dbx.StrategyCopy {
		meta.BaseLogin, meta.Clone = r.BaseLogin, r.Clone
	}
	err = e.host.Switch(ctx, r, pending, login, r.Base, meta, func(ctx context.Context, tx store.Tx, rev *domain.Revision) error {
		v, _, err := lookup(rev.Document, r.Owner, r.Name)
		if err != nil {
			return err
		}
		r.SwitchRevision, r.SwitchedValue, r.SwitchedAt = rev.Number, v.Value, now
		doc := e.withFiles(ctx, r.ProjectID, r.EnvironmentID, rev.Document)
		r.Dependents = Dependents(doc, r.Owner, r.Name)
		r.Skipped = nil
		if e.skipOwner(r) {
			r.Skipped = []string{r.Database}
		}
		var redeploy []string
		for _, id := range r.Dependents {
			if !slices.Contains(r.Skipped, id) {
				redeploy = append(redeploy, id)
			}
		}
		r.Waves, r.Wave = Waves(doc, redeploy), 0
		if r.Waves == nil {
			r.Waves = [][]string{}
		}
		r.log(now, StepSwitch, "done", fmt.Sprintf("Switched in revision %d", rev.Number))
		r.Step, r.State, r.Waiting, r.Tries = StepVerify, StateRunning, "", 0
		return e.deployWave(ctx, tx, r, now)
	})
	if errors.Is(err, store.ErrConflict) {
		return e.fail(ctx, r, StateFailed, r.Name+" was changed by hand during the rotation, so the rotation stopped and its new value was dropped. Rotate again once the edit is applied.")
	}
	if err != nil {
		return err
	}
	e.host.Audit(ctx, r, "secret.rotation.switch", map[string]string{"revision": fmt.Sprint(r.SwitchRevision), "dependents": strings.Join(r.Dependents, ",")})
	return nil
}

// skipOwner: a database whose own variable holds a login other than its
// administrator's reads it only when its data directory is first made, so
// restarting it would only interrupt every dependent.
func (e *Engine) skipOwner(r *Run) bool {
	return r.Rotator == domain.RotatorDatabase && r.Owner == r.Database && r.Strategy != dbx.StrategySingle && r.Strategy != dbx.StrategyDual
}

// deployWave starts the current wave inside tx and saves the run.
func (e *Engine) deployWave(ctx context.Context, tx store.Tx, r *Run, now time.Time) error {
	r.Deployments = map[string]string{}
	for ; r.Wave < len(r.Waves); r.Wave++ {
		made, err := e.host.Deploy(ctx, tx, r, r.Waves[r.Wave])
		if err != nil {
			return err
		}
		if len(made) > 0 {
			r.Deployments, r.WaveAt = made, now
			r.log(now, StepVerify, "info", fmt.Sprintf("Redeploying wave %d of %d", r.Wave+1, len(r.Waves)))
			return e.host.SaveTx(ctx, tx, r, now.Add(SetPoll.Get(e.cfg, e.chain(r))))
		}
	}
	return e.toFinishTx(ctx, tx, r, now) // nothing (more) running to redeploy
}

func (e *Engine) toFinishTx(ctx context.Context, tx store.Tx, r *Run, now time.Time) error {
	r.Deployments = nil
	r.GraceUntil = now.Add(SetGrace.Get(e.cfg, e.chain(r)))
	r.log(now, StepVerify, "done", "Every dependent runs with the new value")
	r.Step, r.State, r.Waiting = StepFinish, StateRunning, ""
	r.UpdatedAt = now
	return e.host.SaveTx(ctx, tx, r, r.GraceUntil)
}

// ---- verify ----

func (e *Engine) verify(ctx context.Context, r *Run) error {
	now := e.Now().UTC()
	ids := make([]string, 0, len(r.Deployments))
	for id := range r.Deployments {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	h, err := e.host.Health(ctx, r, ids)
	if err != nil {
		return err
	}
	done, held := true, false
	for _, id := range ids {
		switch h[id].State {
		case "failed":
			return e.toRollback(ctx, r, fmt.Sprintf("%s did not run healthy with the new value (%s), so the old value is put back.", e.name(ctx, r, id), h[id].Message))
		case "waiting":
			held, done = true, false
		case "ok":
		default:
			done = false
		}
	}
	if held { // an approval or a window holds a deployment: its time doesn't count
		r.WaveAt = now
	}
	if !done {
		if limit := SetVerifyTimeout.Get(e.cfg, e.chain(r)); now.Sub(r.WaveAt) > limit {
			return e.toRollback(ctx, r, fmt.Sprintf("The redeploy did not run healthy within rotation.verify.timeout (%s), so the old value is put back. See the deployments' logs; raise the timeout for slow starts.", limit))
		}
		return e.save(ctx, r, e.poll(r))
	}
	r.log(now, StepVerify, "done", fmt.Sprintf("Wave %d of %d healthy", r.Wave+1, len(r.Waves)))
	r.Wave++
	return e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error { return e.deployWave(ctx, tx, r, now) })
}

func (e *Engine) name(ctx context.Context, r *Run, id string) string {
	if _, head, err := e.host.Head(ctx, r.EnvironmentID); err == nil {
		if res := head.Document.Resources[id]; res != nil {
			return res.Name
		}
	}
	return id
}

// ---- finish ----

func (e *Engine) finish(ctx context.Context, r *Run) error {
	now := e.Now().UTC()
	if r.CancelAsked {
		r.Warnings = append(r.Warnings, "Cancelled before the old value was retired: it keeps working until the next rotation.")
		return e.end(ctx, r, StateSucceeded, "Cancelled while waiting to retire the old value: every dependent uses the new value; the old one still works.")
	}
	if now.Before(r.GraceUntil) {
		return e.wait(ctx, r, "Keeps the old value working until "+r.GraceUntil.Format(time.RFC3339)+" (rotation.grace).", r.GraceUntil)
	}
	if why, err := e.host.Busy(ctx, r.EnvironmentID, nil); err != nil {
		return err
	} else if why != "" {
		return e.wait(ctx, r, why+" The old value is retired after that.", e.poll(r))
	}
	_, head, err := e.host.Head(ctx, r.EnvironmentID)
	if err != nil {
		return err
	}
	// Set by hand, taken back in the history, or the environment went back in time (D379): what
	// would be retired may be what services log in with again.
	if v, _, err := lookup(head.Document, r.Owner, r.Name); err != nil || v.Value != r.SwitchedValue {
		r.Warnings = append(r.Warnings, r.Name+" was changed after that, by hand or because earlier settings came back. What the rotation replaced may be in use again, so it was not retired. Rotate it again to retire it.")
		return e.end(ctx, r, StateSucceeded, r.Name+" was changed since, so the old value was not retired")
	}
	users := slices.DeleteFunc(slices.Clone(r.Dependents), func(id string) bool { return slices.Contains(r.Skipped, id) })
	old, err := e.host.OldUsers(ctx, r.EnvironmentID, users, r.SwitchRevision)
	if err != nil {
		return err
	}
	if len(old) > 0 {
		names := make([]string, len(old))
		for i, id := range old {
			names[i] = e.name(ctx, r, id)
		}
		r.OldUsers = names
		max := SetGraceMaxWait.Get(e.cfg, e.chain(r))
		if now.Sub(r.GraceUntil) > max && !r.Warned {
			r.Warned = true
			e.host.Notify(ctx, r, EventWaiting, "warning", "Old value of "+r.Name+" still in use",
				fmt.Sprintf("%s still run with the old value of %s, %s after the rotation. It stays valid until they stop: redeploy or resume them, or remove them. An older version that is kept for its workflow runs ends with them: `kild workflows` lists it, and `kild workflows move --all --deployment <id>` takes the runs to the current version.", strings.Join(names, ", "), r.Name, max),
				"rotation.waiting:"+r.ID)
		}
		return e.wait(ctx, r, strings.Join(names, ", ")+" still run with the old value (paused, not redeployed, or an older version that is kept for its workflow runs). The old value is retired once they are redeployed or removed, and those runs are over or moved (kild workflows).",
			e.Now().Add(SetTick.Get(e.cfg, config.Instance)))
	}
	r.OldUsers = nil
	switch r.Rotator {
	case domain.RotatorDatabase:
		if r.Strategy != dbx.StrategySingle {
			pending, err := e.open(ctx, r, r.Pending)
			if err != nil {
				return err
			}
			db, err := e.host.OpenDB(ctx, r, e.altAdmin(r, pending))
			if err == nil {
				retire := r.Login
				if r.Strategy == dbx.StrategyDual {
					retire = r.NewLogin // the same login: its secondary password goes
				}
				err = db.Retire(ctx, r.Strategy, retire)
				_ = db.Close()
			}
			if err != nil {
				return e.retry(ctx, r, "Retiring the old login failed ("+err.Error()+"); it still works. Kild tries again.")
			}
		}
	case domain.RotatorHook:
		previous, err := e.open(ctx, r, r.Previous)
		if err != nil {
			return err
		}
		if _, err := e.callHook(ctx, r, StepFinish, "", previous); err != nil {
			r.Warnings = append(r.Warnings, "The hook did not confirm retiring the old value ("+err.Error()+"): retire it by hand where it is checked.")
		}
	}
	return e.end(ctx, r, StateSucceeded, "Old value retired")
}

// retry parks a cleanup step that must not be skipped, warning once.
func (e *Engine) retry(ctx context.Context, r *Run, why string) error {
	r.Tries++
	if r.Tries == 3 {
		e.host.Notify(ctx, r, EventFailed, "critical", "Rotation of "+r.Name+" needs help", why, "rotation.retry:"+r.ID+":"+r.Step)
	}
	return e.wait(ctx, r, why, e.poll(r))
}

// ---- endings ----

// fail ends a run before switch: undo whatever set changed, then end.
func (e *Engine) fail(ctx context.Context, r *Run, state, msg string) error {
	if r.SwitchRevision != 0 {
		return e.toRollback(ctx, r, msg)
	}
	r.Error, r.Undo = msg, state
	if state == StateCancelled {
		r.Error = ""
	}
	r.log(e.Now().UTC(), r.Step, map[bool]string{true: "info", false: "failed"}[state == StateCancelled], msg)
	r.Step, r.State, r.Waiting, r.Tries = StepUndo, StateRunning, "", 0
	return e.save(ctx, r, e.Now())
}

func (e *Engine) undo(ctx context.Context, r *Run) error {
	if r.Pending != "" {
		pending, err := e.open(ctx, r, r.Pending)
		if err != nil {
			return err
		}
		switch r.Rotator {
		case domain.RotatorDatabase:
			if r.SetStarted {
				previous, err := e.open(ctx, r, r.Previous)
				if err != nil {
					return err
				}
				if err := e.undoDatabase(ctx, r, pending, previous); err != nil {
					return e.retry(ctx, r, "Taking back the new password failed ("+err.Error()+"). Services still use the old one; Kild tries again.")
				}
			}
		case domain.RotatorHook: // the hook made a value (Pending is set): tell it to drop it
			if _, err := e.callHook(ctx, r, StepRollback, pending, ""); err != nil {
				r.Warnings = append(r.Warnings, "The hook did not confirm dropping the new value ("+err.Error()+").")
			}
		}
	}
	return e.end(ctx, r, cmpOr(r.Undo, StateFailed), "")
}

func (e *Engine) undoDatabase(ctx context.Context, r *Run, pending, previous string) error {
	db, err := e.host.OpenDB(ctx, r, e.altAdmin(r, pending))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	switch r.Strategy {
	case dbx.StrategySingle:
		return db.Restore(ctx, r.Strategy, r.Login, previous)
	case dbx.StrategyDual:
		if err := db.Restore(ctx, r.Strategy, r.Login, previous); err != nil {
			return err
		}
		return db.Retire(ctx, r.Strategy, r.Login) // the new password was secondary now: gone
	default: // alternate, copy: the login not in use (Kild's: create refused anyone else's) loses the new password
		if ok, err := db.Exists(ctx, r.NewLogin); err != nil || !ok {
			return err
		}
		return db.Retire(ctx, r.Strategy, r.NewLogin)
	}
}

func (e *Engine) toRollback(ctx context.Context, r *Run, msg string) error {
	r.Error = msg
	r.log(e.Now().UTC(), r.Step, "failed", msg)
	r.Step, r.State, r.Waiting, r.Tries = StepRollback, StateRunning, "", 0
	return e.save(ctx, r, e.Now())
}

// rollback puts the old value back after switch: in the database first (so
// it works again), then in the environment, redeploying every dependent.
func (e *Engine) rollback(ctx context.Context, r *Run) error {
	previous, err := e.open(ctx, r, r.Previous)
	if err != nil {
		return err
	}
	pending, err := e.open(ctx, r, r.Pending)
	if err != nil {
		return err
	}
	if r.Rotator == domain.RotatorDatabase && (r.Strategy == dbx.StrategySingle || r.Strategy == dbx.StrategyDual) {
		db, err := e.host.OpenDB(ctx, r, e.altAdmin(r, pending))
		if err == nil {
			err = db.Restore(ctx, r.Strategy, r.Login, previous)
			_ = db.Close()
		}
		if err != nil {
			return e.retry(ctx, r, "Putting the old password back in the database failed ("+err.Error()+"). Kild tries again.")
		}
	}
	login := ""
	if r.UserVar != "" && r.NewLogin != r.Login {
		login = r.Login
	}
	if r.Strategy == dbx.StrategyAlternate || r.Strategy == dbx.StrategyCopy {
		// shortcut: not retired here, since a dependent already moved to it keeps working until its redeploy; the next rotation sets it anew
		if w := "The login " + r.NewLogin + " keeps the new password until the next rotation replaces it."; !slices.Contains(r.Warnings, w) {
			r.Warnings = append(r.Warnings, w)
		}
	}
	now := e.Now().UTC()
	meta := &domain.VariableRotation{RotatedAt: r.PrevRotated}
	ids := slices.DeleteFunc(slices.Clone(r.Dependents), func(id string) bool { return slices.Contains(r.Skipped, id) })
	err = e.host.Switch(ctx, r, previous, login, r.SwitchedValue, meta, func(ctx context.Context, tx store.Tx, rev *domain.Revision) error {
		if _, err := e.host.Deploy(ctx, tx, r, ids); err != nil {
			return err
		}
		return e.endTx(ctx, tx, r, StateRolledBack, fmt.Sprintf("The old value is back in revision %d and every dependent is redeployed with it.", rev.Number), now)
	})
	if errors.Is(err, store.ErrConflict) {
		r.Warnings = append(r.Warnings, r.Name+" was changed by hand after the switch, so the rollback left that value in place.")
		err = e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
			return e.endTx(ctx, tx, r, StateRolledBack, "The value was edited by hand meanwhile; that edit is kept.", now)
		})
	}
	if err != nil {
		return err
	}
	if r.Rotator == domain.RotatorHook {
		if _, err := e.callHook(ctx, r, StepRollback, pending, ""); err != nil {
			e.log.Info("rotation hook did not confirm the rollback", "run", r.ID, "err", err)
		}
	}
	e.announce(ctx, r)
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// end finishes a run: values wiped, notified and audited.
func (e *Engine) end(ctx context.Context, r *Run, state, msg string) error {
	now := e.Now().UTC()
	if err := e.host.Tx(ctx, func(ctx context.Context, tx store.Tx) error { return e.endTx(ctx, tx, r, state, msg, now) }); err != nil {
		return err
	}
	e.announce(ctx, r)
	return nil
}

func (e *Engine) endTx(ctx context.Context, tx store.Tx, r *Run, state, msg string, now time.Time) error {
	r.Pending, r.Previous, r.Base, r.SwitchedValue = "", "", "", "" // no value, even sealed, outlives the run (edge case 17)
	r.State, r.Step, r.Waiting, r.FinishedAt, r.UpdatedAt = state, StepDone, "", &now, now
	if msg != "" {
		r.log(now, StepDone, map[bool]string{true: "done", false: "failed"}[state == StateSucceeded], msg)
	}
	return e.host.SaveTx(ctx, tx, r, time.Time{})
}

// announce notifies and audits how a run ended (after it is stored).
func (e *Engine) announce(ctx context.Context, r *Run) {
	switch r.State {
	case StateSucceeded:
		e.host.Notify(ctx, r, EventRotated, "info", r.Name+" rotated", r.OwnerName+": "+r.Name+" has a new value and every dependent uses it."+warnText(r), "")
	case StateCancelled:
		e.host.Notify(ctx, r, EventFailed, "info", "Rotation of "+r.Name+" cancelled", "Nothing changed.", "")
	default:
		e.host.Notify(ctx, r, EventFailed, "critical", "Rotation of "+r.Name+" "+map[bool]string{true: "rolled back", false: "failed"}[r.State == StateRolledBack], r.Error, "")
	}
	e.host.Audit(ctx, r, "secret.rotation."+strings.ReplaceAll(r.State, "-", "_"), map[string]string{"error": r.Error})
}

func warnText(r *Run) string {
	if len(r.Warnings) == 0 {
		return ""
	}
	return " " + strings.Join(r.Warnings, " ")
}

// Notification events.
const (
	EventRotated  = "secret.rotated"
	EventFailed   = "secret.rotation_failed"
	EventWaiting  = "secret.rotation_waiting"
	EventDeferred = "secret.rotation_deferred"
	EventAge      = "secret.age"
)
