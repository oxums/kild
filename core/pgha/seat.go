package pgha

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/dbx"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// Kinds of operations.
const (
	OpConvert = "convert"    // a single Postgres becomes a group
	OpArrange = "arrange"    // the same group on other machines, with other voters or another image
	OpSwitch  = "switchover" // another member becomes the primary, planned
	OpPromote = "promote"    // the same without the old primary
	OpRestore = "restore"    // every member starts from a restored volume
	OpRevert  = "revert"     // a group becomes a single Postgres
	OpDelete  = "delete"     // the database is not in the project any more: what is left of its group goes
)

// Steps. Each one can be repeated: a server that stopped in the middle of one
// starts it again. What it deployed is written down in the transaction that
// deployed it.
const (
	stepBackup = "backup"
	stepCheck  = "check"
	stepVoters = "voters" // the new voters start; the database serves
	stepStop   = "stop"   // the members stop, and it is proven that nothing is lost
	stepStart  = "start"  // the seed takes the lead in the new cluster, and the address goes there
	stepCopy   = "copy"   // the others follow it
	stepMove   = "move"   // the group moves its lead itself
	stepClean  = "clean"  // Patroni's files go
	stepSingle = "single" // the database starts alone
	stepUndo   = "undo"   // back to the single Postgres there was
	stepGone   = "gone"   // nothing of it runs, and its volumes are deleted
)

var stepsOf = map[string][]string{
	OpConvert: {stepBackup, stepCheck, stepVoters, stepStop, stepStart, stepCopy},
	OpArrange: {stepVoters, stepStop, stepStart, stepCopy},
	OpSwitch:  {stepVoters, stepStop, stepStart, stepCopy},
	OpPromote: {stepVoters, stepStop, stepStart, stepCopy},
	OpRestore: {stepVoters, stepStop, stepStart, stepCopy},
	OpRevert:  {stepStop, stepClean, stepSingle},
	OpDelete:  {stepGone},
}

// Op is one change of a group, running or done.
type Op struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	By        string    `json:"by,omitempty"`
	From      string    `json:"from,omitempty"` // the primary when it began, a member's resource
	To        string    `json:"to,omitempty"`   // the member that becomes it
	Steps     []string  `json:"steps"`
	Step      string    `json:"step"`
	StartedAt time.Time `json:"startedAt"`
	StepAt    time.Time `json:"stepAt"`
	DoneAt    time.Time `json:"doneAt,omitzero"`
	// Deployments are what this step started, by resource; nil: nothing yet.
	Deployments map[string]string  `json:"deployments,omitempty"`
	Proven      bool               `json:"proven,omitempty"`  // stop: nobody but the target can have more. move: it was asked for
	Message     string             `json:"message,omitempty"` // how far this step is
	Trouble     string             `json:"trouble,omitempty"` // why it is tried again
	Failed      string             `json:"failed,omitempty"`  // the step that did not work
	Undo        bool               `json:"undo,omitempty"`    // on the way back to what was
	Error       *store.BackupError `json:"error,omitempty"`
	Was         *Shape             `json:"was,omitempty"`     // before the seed was started
	Volume      *domain.Resource   `json:"volume,omitempty"`  // restore: the volume the seed starts from
	Restore     string             `json:"restore,omitempty"` // and the restore it comes from
	Force       bool               `json:"force,omitempty"`   // promote inside a group that still has its voters
	Off         bool               `json:"off,omitempty"`     // promote: a person made sure that the old primary's machine is off
	Served      bool               `json:"served,omitempty"`  // the address went to a seed, so somebody may have written there
	Tries       int                `json:"tries,omitempty"`   // undo: how often the database did not start
	Over        bool               `json:"over,omitempty"`    // it did not work, and only what finish does is left
}

func newOp(kind, by string) *Op {
	now := time.Now().UTC()
	return &Op{ID: domain.NewID("hao"), Kind: kind, By: by, Steps: stepsOf[kind], Step: stepsOf[kind][0], StartedAt: now, StepAt: now}
}

// drive runs an operation to its end.
func (m *Manager) drive(ctx context.Context, resID string) {
	here := time.Now() // a step's time does not run while Kild is away
	for ctx.Err() == nil {
		g, err := m.get(ctx, m.Store, resID)
		if err != nil {
			m.Logger.Error("a group's record could not be read", "resource", resID, "err", err)
			pause(ctx, 5*time.Second)
			continue
		}
		if g == nil || g.Op == nil {
			return
		}
		limit, began := m.limit(ctx, g), g.Op.StepAt
		if here.After(began) {
			began = here
		}
		sctx, cancel := context.WithDeadline(ctx, began.Add(limit+time.Minute))
		done := false
		switch {
		case g.Op.Kind != OpDelete && m.orphaned(ctx, g):
			err = errGone
		case g.Op.Over:
			err = m.finish(ctx, g)
		default:
			done, err = m.step(sctx, g)
		}
		cancel()
		var no refusal
		late := time.Since(began) > limit
		switch {
		case errors.Is(err, errCrashed):
			return
		case ctx.Err() != nil:
			return
		case errors.Is(err, errGone), errors.Is(err, store.ErrNotFound) && m.orphaned(ctx, g): // the database was deleted, or all of its environment
			m.Logger.Warn("a group's operation ends with its database", "resource", resID)
			_ = m.Store.Tx(ctx, func(tx store.Tx) error { return m.Forget(ctx, tx, resID) })
			return
		case g.Op.Over: // finish is tried until it works
		case err == nil && done:
			err = m.next(ctx, g)
		case g.Op.Step == stepUndo: // never given up: the database is stopped
		case errors.As(err, &no):
			err = m.failed(ctx, g, no.Problem)
		case late:
			why := "It did not finish within " + limit.String() + "."
			if last := g.Op.Message; err != nil {
				why += " Last: " + err.Error()
			} else if last != "" {
				why += " Last: " + last + "."
			}
			err = m.failed(ctx, g, m.lateProblem(g, why))
		}
		if errors.Is(err, errCrashed) {
			return
		}
		trouble := ""
		if err != nil {
			trouble = err.Error()
		}
		if trouble != g.Op.Trouble {
			_ = m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Trouble = trouble })
		}
		m.publish(ctx, resID)
		if !done && !pause(ctx, setPoll.Get(m.Config, nil)/3) {
			return
		}
	}
}

// orphaned says that a group's environment was deleted, with everything in it.
func (m *Manager) orphaned(ctx context.Context, g *Group) bool {
	_, err := m.Store.GetEnvironment(ctx, g.EnvironmentID)
	return errors.Is(err, store.ErrNotFound)
}

var errCrashed = errors.New("crash") // tests

// refusal is a problem that trying again does not solve.
type refusal struct{ *backup.Problem }

func (r refusal) Unwrap() error { return r.Problem }

func refuse(code, what, why, fix string, err error) error {
	return refusal{backup.NewProblem(code, what, why, fix, err)}
}

func (m *Manager) limit(ctx context.Context, g *Group) time.Duration {
	c := m.chainOf(ctx, g)
	start, stop := setStart.Get(m.Config, c), setStop.Get(m.Config, c)
	switch g.Op.Step {
	case stepBackup, stepUndo, stepGone:
		return 10 * 365 * 24 * time.Hour // the backup has limits of its own, and what a deleted group left on a machine that is away goes when that is back
	case stepStop:
		return start + stop // a helper may have to pull the image
	case stepCopy:
		return setCopy.Get(m.Config, c)
	case stepMove:
		return 2*tuning(m.Config, c).TTL + 2*time.Minute
	}
	return start
}

func (m *Manager) lateProblem(g *Group, why string) *backup.Problem {
	what := map[string]string{stepCheck: "The check did not finish", stepVoters: "The voters did not start", stepStop: "The database did not stop in time", stepStart: "The primary did not start", stepCopy: "No replica has caught up",
		stepMove: "The group did not switch over", stepClean: "Patroni's files could not be removed", stepSingle: "The database did not start"}[g.Op.Step]
	fix := "Look at the deployment logs of the parts of " + g.Name + " (kild db ha " + g.Host + " lists them), then try again."
	if g.Op.Step == stepCopy {
		fix = "The database serves. The copy goes on; look at the replica's log. Large databases need a longer pgha.copy_timeout."
	}
	return backup.NewProblem("ha_"+g.Op.Step+"_failed", what, why, fix, nil)
}

// edit changes the running operation, unless it is another one by now.
func (m *Manager) edit(ctx context.Context, g *Group, f func(tx store.Tx, op *Op)) error {
	n, err := m.change(ctx, g.ResourceID, func(tx store.Tx, cur *Group) (bool, error) {
		if cur.Op == nil || cur.Op.ID != g.Op.ID {
			return false, fmt.Errorf("%w: the operation is over", store.ErrConflict)
		}
		f(tx, cur.Op)
		return true, nil
	})
	if err == nil {
		*g = *n
	}
	return err
}

// next goes on to the following step, or ends the operation.
func (m *Manager) next(ctx context.Context, g *Group) error {
	op := g.Op
	at := slices.Index(op.Steps, op.Step)
	if op.Step == stepUndo || at == len(op.Steps)-1 {
		return m.finish(ctx, g)
	}
	if err := m.at("after " + op.Step); err != nil {
		return err
	}
	return m.edit(ctx, g, func(_ store.Tx, op *Op) {
		op.Step, op.StepAt = op.Steps[at+1], time.Now().UTC()
		op.Deployments, op.Proven, op.Message, op.Trouble = nil, false, "", ""
	})
}

func (m *Manager) at(where string) error {
	if m.crash != nil {
		return m.crash(where)
	}
	return nil
}

func (m *Manager) step(ctx context.Context, g *Group) (bool, error) {
	switch g.Op.Step {
	case stepBackup:
		return m.backup(ctx, g)
	case stepCheck:
		return m.check(ctx, g)
	case stepVoters:
		return m.voters(ctx, g)
	case stepStop:
		if g.Next == nil {
			return m.halt(ctx, g, g.Op.From)
		}
		return m.halt(ctx, g, g.Next.Seed)
	case stepStart:
		return m.lead(ctx, g)
	case stepCopy:
		return m.follow(ctx, g)
	case stepMove:
		return m.move(ctx, g)
	case stepClean:
		return m.clean(ctx, g, *g.member(g.Op.From))
	case stepSingle:
		return m.single(ctx, g)
	case stepUndo:
		return m.undo(ctx, g)
	case stepGone:
		return m.removed(ctx, g)
	}
	return false, fmt.Errorf("unknown step %q", g.Op.Step)
}

func (m *Manager) backup(ctx context.Context, g *Group) (bool, error) {
	id, done, err := m.World.Backup(ctx, g.EnvironmentID, g.ResourceID, g.BackupID)
	if id != "" && id != g.BackupID {
		if _, cerr := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) { cur.BackupID = id; return true, nil }); cerr != nil {
			return false, cerr
		}
	}
	return done, err
}

// check looks again, now into the image too: the backup may have taken hours.
func (m *Manager) check(ctx context.Context, g *Group) (bool, error) {
	f, err := m.World.Facts(ctx, g.EnvironmentID, g.ResourceID)
	if err != nil {
		return false, err
	}
	img, err := m.World.Image(ctx, g.EnvironmentID, g.ResourceID, g.Next.Image, f)
	if err != nil {
		return false, err
	}
	if err := firstBlock(judge(f, img, g.Next.Image, len(g.Next.Members)-1)); err != nil {
		return false, err
	}
	mb, err := keep(f)
	if err != nil {
		return false, err
	}
	_, err = m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
		cur.FromDeployment = f.DeploymentID
		n := cur.Next
		n.Params, n.DataDir, n.User, n.Major = f.params(mb), f.DataDir, f.User, f.major()
		n.Slots = nil
		for _, s := range f.Slots { // the continuous archive's goes on on every primary
			if s.Type == "physical" {
				n.Slots = append(n.Slots, s.Name)
			}
		}
		return true, nil
	})
	return err == nil, err
}

// composerFor is what writes shape s into the project.
func (m *Manager) composerFor(ctx context.Context, tx store.Ops, g *Group, s *Shape) (*composer, error) {
	k, err := m.open(ctx, m.Store, g, s)
	if err != nil {
		return nil, err
	}
	c := m.chainOf(ctx, g)
	return &composer{g: g, s: s, k: k, t: tuning(m.Config, c), now: time.Now(), life: setCert.Get(m.Config, c), seal: func(owner, name, text string) (string, error) {
		return vars.Seal(ctx, m.Store.Sealer(), tx, g.ProjectID, g.EnvironmentID, owner, name, text)
	}}, nil
}

func (m *Manager) voters(ctx context.Context, g *Group) (bool, error) {
	if g.Op.Deployments == nil {
		var ids []string
		for _, v := range g.Next.Voters {
			ids = append(ids, v.ID)
		}
		c := Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": new voters"}
		if !g.Ready {
			ids = append(ids, g.Reader)
		}
		c.Deploy = ids
		c.Edit = func(tx store.Tx, doc *domain.Document) error {
			w, err := m.composerFor(ctx, tx, g, g.Next)
			if err != nil {
				return err
			}
			if g.Op.Volume != nil && doc.Resources[g.Next.member(g.ResourceID).Volume] == nil {
				doc.Resources[g.Next.member(g.ResourceID).Volume] = g.Op.Volume
			}
			return w.ahead(doc)
		}
		if err := m.commit(ctx, g, c, nil); err != nil {
			return false, err
		}
	}
	if err := m.deployed(ctx, g, g.Next.Voters); err != nil {
		return false, err
	}
	l, err := m.line(ctx, g, g.Next)
	if err != nil {
		return false, err
	}
	var mu sync.Mutex
	up := 0
	each(g.Next.Voters, func(v Part) {
		if code, _, err := l.ask(ctx, v, beatPort, http.MethodGet, "/health", nil); err == nil && code == http.StatusOK {
			mu.Lock()
			up++
			mu.Unlock()
		}
	})
	return up == len(g.Next.Voters), m.say(ctx, g, fmt.Sprintf("%d of %d ready", up, len(g.Next.Voters)))
}

// commit is Host.Commit that also writes down what was deployed, and what else changes with it.
func (m *Manager) commit(ctx context.Context, g *Group, c Change, also func(tx store.Tx, cur *Group) error) error {
	err := m.at("before commit of " + g.Op.Step)
	if err != nil {
		return err
	}
	var out *Group
	c.After = func(tx store.Tx, ids map[string]string) error {
		cur, err := m.get(ctx, tx, g.ResourceID)
		if err != nil {
			return err
		}
		if cur == nil || cur.Op == nil || cur.Op.ID != g.Op.ID || cur.Op.Step != g.Op.Step {
			return errGone
		}
		if ids == nil {
			ids = map[string]string{}
		}
		if len(ids) == 0 {
			ids[""] = "" // it was committed; there was nothing to deploy
		}
		cur.Op.Deployments = ids
		if also != nil {
			if err := also(tx, cur); err != nil {
				return err
			}
		}
		out = cur
		return put(ctx, tx, cur)
	}
	if err := m.Host.Commit(ctx, c); err != nil {
		return err
	}
	*g = *out
	return m.at("after commit of " + g.Op.Step)
}

// deployed fails when a deployment of this step did not go well.
func (m *Manager) deployed(ctx context.Context, g *Group, parts []Part) error {
	for _, p := range parts {
		id := g.Op.Deployments[p.ID]
		if id == "" {
			continue
		}
		d, err := m.Store.GetDeployment(ctx, id)
		if err != nil {
			return err
		}
		switch d.State {
		case domain.DeployFailed, domain.DeployCrashed, domain.DeployCancelled, domain.DeploySkipped:
			return refuse("ha_"+g.Op.Step+"_failed", p.Name+" did not start", "Its deployment "+d.ID+" is "+string(d.State)+": "+d.Message, "Look at its deployment log, fix that, then try again.", nil)
		}
	}
	return nil
}

func (m *Manager) say(ctx context.Context, g *Group, msg string) error {
	if g.Op.Message == msg {
		return nil
	}
	return m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Message = msg })
}

func each[T any](list []T, f func(T)) {
	var wg sync.WaitGroup
	for _, x := range list {
		wg.Add(1)
		go func() { defer wg.Done(); f(x) }()
	}
	wg.Wait()
}

// gone says that nobody can reach a machine.
func (m *Manager) gone(node string) bool {
	return slices.ContainsFunc(m.Host.Nodes(), func(n placement.Node) bool { return n.ID == node && n.Gone })
}

// halt stops the members of what runs now. seed goes on afterwards.
//
// The replicas stop first, so that none of them takes over, then the primary,
// which has everything. In a planned switchover the primary stops first: a server that
// stops cleanly sends its last log to every replica that listens, and the
// target has to have the end of it.
//
// The group may have failed over since the operation was asked for, so who the
// primary is gets asked again before the first stop, and once more when only it is left.
func (m *Manager) halt(ctx context.Context, g *Group, seed string) (bool, error) {
	op := g.Op
	stop := func(id string) error {
		if m.starts(id) {
			return errors.New(cmpName(g, id) + " is just being started: it is stopped after that")
		}
		away := false
		if p := g.member(id); p != nil && m.gone(p.Node) {
			if away = true; id == op.From && !op.Off {
				return m.stillOn(g, p)
			}
		}
		if err := m.Host.Stop(ctx, g.EnvironmentID, id); err != nil || away {
			return err // away: paused in the project, so it is stopped before anything else there when the machine is back
		}
		return m.World.Gone(ctx, g.EnvironmentID, id)
	}
	if !g.Ready {
		_, _ = m.World.SQL(ctx, g.EnvironmentID, g.ResourceID, "CHECKPOINT;") // the long part of a clean stop, while it still serves
		hctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		if hurry, err := m.World.Hurry(ctx, g.EnvironmentID, g.ResourceID, g.Next.DataDir); err == nil { // stopped already, or the stop only takes longer
			wg.Go(func() { hurry(hctx) })
		}
		err := stop(g.ResourceID)
		cancel()
		wg.Wait()
		return m.did(err)
	}
	sure := op.Proven || op.Undo // on the way back only the member that failed has run since
	if !sure {
		if ok, err := m.leads(ctx, g); err != nil || !ok {
			return false, err
		}
		op = g.Op
	}
	if op.Kind == OpSwitch && seed != op.From && !sure {
		if p := g.member(op.From); p != nil && m.gone(p.Node) {
			return false, refuse("primary_unreachable", "The primary's machine stopped answering", "A planned switchover waits until the primary has stopped, so that nothing is lost.", "Bring its machine back, or promote "+g.member(seed).Name+" without it: kild db ha "+g.Host+" --promote (it says what that may lose).", nil)
		}
		_, _ = m.World.SQL(ctx, g.EnvironmentID, op.From, "CHECKPOINT;") // the long part of a clean stop, while it still serves
		if err := stop(op.From); err != nil {
			return false, err
		}
		out, err := m.World.Volume(ctx, g.EnvironmentID, *g.member(op.From), g.Image, scriptState, map[string]string{"KILD_DATA": m.dataDir(ctx, g, op.From)})
		if err != nil {
			return false, err
		}
		end, err := readLeft(out)
		if err != nil {
			return false, err
		}
		if end.State != "shut down" { // killed: where its log ends is not known
			return false, refuse("unclean_stop", "The primary did not stop cleanly", fmt.Sprintf("Postgres says that it is %q, so nobody can tell whether %s has everything. The group goes on as it was.", end.State, g.member(seed).Name),
				"Give it more time to stop, then try again: kild config set deploy.stop.grace 2m.", nil)
		}
		got, err := m.World.SQL(ctx, g.EnvironmentID, seed, "SELECT coalesce(pg_last_wal_receive_lsn(), pg_last_wal_replay_lsn());")
		if err != nil {
			return false, err
		}
		if lsn(got) <= end.Checkpoint {
			return false, m.say(ctx, g, fmt.Sprintf("%s still lacks %s of the log", g.member(seed).Name, backup.HumanBytes(int64(end.Checkpoint-lsn(got)))))
		}
		if err := m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Proven = true }); err != nil {
			return false, err
		}
	}
	halted := func(ps []Part) error {
		var errs []error
		var mu sync.Mutex
		each(ps, func(p Part) {
			if err := stop(p.ID); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
		return errors.Join(errs...)
	}
	if err := halted(slices.DeleteFunc(slices.Clone(g.Members), func(p Part) bool { return p.ID == op.From })); err != nil {
		return false, err
	}
	if op.Kind == OpArrange || op.Kind == OpRevert {
		if !sure { // whoever leads now has everything, and nobody that Kild stopped can take over any more
			now := time.Now()
			s := m.look(ctx, g)
			if s != nil && s.at.Before(now) { // what was seen before the others stopped proves nothing
				s = nil
			}
			if s != nil && s.primary == "" && time.Since(s.since) > tuning(m.Config, m.chainOf(ctx, g)).TTL {
				return false, conflict("no_primary", "The primary stopped answering", "It went away while the others were being stopped, so nobody can tell whether it has everything.", "The members start again as they were. Look at the logs of "+cmpName(g, op.From)+", then try again.")
			}
			if s == nil || s.primary != op.From {
				return false, m.say(ctx, g, "Waiting for the primary")
			}
			if err := m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Proven = true }); err != nil {
				return false, err
			}
		}
	}
	if err := m.sees(g); err != nil { // a machine may have gone since the first look
		return false, err
	}
	if slices.ContainsFunc(g.Members, func(p Part) bool { return m.gone(p.Node) }) { // that one could take over: without votes it can't
		if err := halted(slices.DeleteFunc(slices.Clone(g.Voters), func(p Part) bool { return m.gone(p.Node) })); err != nil {
			return false, err
		}
	}
	return m.did(stop(op.From))
}

// island is a member that could lead where Kild sees nothing of it: its machine
// can't be reached, and neither can as many voters as it takes.
func (m *Manager) island(g *Group) *Part {
	votes := 0
	for _, v := range g.Voters {
		if m.gone(v.Node) {
			votes++
		}
	}
	if at := slices.IndexFunc(g.Members, func(p Part) bool { return m.gone(p.Node) }); at >= 0 && votes >= g.needed() {
		return &g.Members[at]
	}
	return nil
}

// sees refuses to stop anything while an island is possible. A person can say that it is off.
func (m *Manager) sees(g *Group) error {
	op, p := g.Op, m.island(g)
	switch {
	case p == nil, op.Off, op.Undo, op.Kind == OpSwitch: // a switchover looks at the primary's machine itself
		return nil
	case op.Kind == OpPromote:
		return m.stillOn(g, p)
	}
	return m.unseen(g, p)
}

func (m *Manager) unseen(g *Group, p *Part) error {
	return conflict("machines_away", "Too much of the group can't be reached", "The machine of "+p.Name+" and those of most voters do not answer Kild. If they run and reach each other, "+p.Name+" takes over as soon as the primary stops, and what it takes then would be lost.",
		"Repair the connection to those machines (kild nodes list), then try again. If they are gone for good, the primary has stopped taking writes: kild db ha "+g.Host+" --promote --machine-is-off starts it again without them.")
}

// leads makes sure, before anything is stopped, that the operation still fits
// the group: what it leaves out or gives up must not be what took the last writes.
func (m *Manager) leads(ctx context.Context, g *Group) (bool, error) {
	op, now := g.Op, time.Now()
	if err := m.sees(g); err != nil {
		return false, err
	}
	s := m.look(ctx, g)
	if s == nil || s.at.Before(now) {
		return false, nil
	}
	led := cmp.Or(s.primary, s.hidden)
	switch op.Kind {
	case OpPromote:
		if p := g.member(led); p != nil {
			return false, m.answers(g, s, p)
		}
		if p := g.further(s, op.To, op.From); p != nil {
			return false, isFurther(g, p, g.member(op.To))
		}
	case OpRestore: // the one that goes on in the project as the older data has to be the newest
		if s.primary == "" && s.hidden != "" { // it goes on taking writes where Kild can't stop it
			return false, m.stillOn(g, g.member(s.hidden))
		}
		from := s.primary
		if p := g.further(s, op.From, ""); from == "" && p != nil {
			from = p.ID
		}
		if from != "" && from != op.From {
			return true, m.edit(ctx, g, func(_ store.Tx, op *Op) { op.From = from })
		}
	default:
		if p := g.member(led); p != nil && p.ID != op.From {
			return false, conflict("primary_moved", p.Name+" took over meanwhile", "This began while "+cmpName(g, op.From)+" was the primary. Going on would lose what "+p.Name+" has written since.",
				"Start it again: it begins from "+p.Name+" then. The group goes on as it was.")
		}
		if s.primary == "" && op.Kind != OpSwitch { // a switchover proves it on the stopped primary itself
			return false, m.say(ctx, g, "Waiting for a primary")
		}
	}
	for _, p := range g.Members { // the one that takes over, and the one it goes back to
		if p.ID != op.From && (g.Next == nil || p.ID != g.Next.Seed) {
			continue
		}
		if why, err := m.Host.StartsEmpty(ctx, g.EnvironmentID, p.ID); err != nil {
			return false, err
		} else if why != "" {
			return false, conflict("volume_elsewhere", p.Name+" would not start again", why, "The group goes on as it was. Go back as the first way says, then try again.")
		}
	}
	return true, nil
}

// further is a member that has seen a later failover than member id; besides is not asked.
func (g *Group) further(s *sight, id, besides string) *Part {
	var out *Part
	most := 0
	if x := s.members[id]; x != nil {
		most = x.timeline
	}
	for i, p := range g.Members {
		if x := s.members[p.ID]; p.ID != besides && x != nil && x.timeline > most {
			out, most = &g.Members[i], x.timeline
		}
	}
	return out
}

func isFurther(g *Group, p, to *Part) error {
	return conflict("member_further", p.Name+" has newer data than "+to.Name, "The group failed over to it once more than Kild knew, so it has writes that "+to.Name+" never got.", "Promote that one: kild db ha "+g.Host+" --promote --to "+p.Name+".")
}

// away are the machines with a copy that nobody can reach, and the members on them.
func (m *Manager) away(g *Group) (machines, members []string) {
	all := m.Host.Nodes()
	for _, p := range g.Members {
		if !m.gone(p.Node) {
			continue
		}
		members = append(members, p.Name)
		if n := nodeLabel(all, p.Node); !slices.Contains(machines, n) {
			machines = append(machines, n)
		}
	}
	return machines, members
}

// names are "a", "a and b", "a, b and c".
func names(list []string) string {
	if n := len(list); n > 1 {
		return strings.Join(list[:n-1], ", ") + " and " + list[n-1]
	}
	return strings.Join(list, "")
}

// stillOn asks for what only a person can know: that a primary Kild can't reach
// does not run on. With several machines out of sight, any of their members
// could be one, so the question is about all of them.
func (m *Manager) stillOn(g *Group, p *Part) error {
	if machines, members := m.away(g); len(machines) > 1 {
		return conflict("still_on", "Are "+names(machines)+" really off?", "Kild can't reach them. If they run on behind a broken line, one of "+names(members)+" goes on taking writes from what is on those machines, and those would be lost.",
			"Bring the machines back. If they are gone for good, switch every one of them off or cut its power, then confirm that: kild db ha "+g.Host+" --promote --machine-is-off.")
	}
	return conflict("still_on", "Is "+nodeLabel(m.Host.Nodes(), p.Node)+" really off?", "Kild can't reach it. If it runs on behind a broken line, "+p.Name+" goes on taking writes from what is on that machine, and those would be lost.",
		"Bring the machine back. If it is gone for good, switch it off or cut its power, then confirm that: kild db ha "+g.Host+" --promote --machine-is-off.")
}

func (m *Manager) did(err error) (bool, error) { return err == nil, err }

// dataDir is a member's data directory.
func (m *Manager) dataDir(ctx context.Context, g *Group, id string) string {
	mount := ""
	if head, err := m.Store.GetRevision(ctx, g.EnvironmentID, 0); err == nil {
		if r := head.Document.Resources[g.ResourceID]; r != nil && len(r.Volumes) > 0 {
			mount = r.Volumes[0].MountPath
		}
	}
	return dataDirOf(&g.Shape, g.ResourceID, id, mount)
}

// lead writes the new shape into the project, starts the seed, waits until it
// is the primary there, and then starts the address.
func (m *Manager) lead(ctx context.Context, g *Group) (bool, error) {
	if g.Op.Deployments == nil {
		s, reader, unmet := g.Next, "", map[string]*Unmet{}
		c := Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": " + title(g.Op), Deploy: []string{s.Seed}}
		c.Edit = func(tx store.Tx, doc *domain.Document) error {
			w, err := m.composerFor(ctx, tx, g, s)
			if err != nil {
				return err
			}
			unmet = g.strangers(s, func(v string) bool { return doc.Resources[v] != nil })
			if err := w.compose(doc); err != nil {
				return err
			}
			reader = doc.Resources[g.Reader].Hostname
			return nil
		}
		until := time.Now().Add(setCert.Get(m.Config, m.chainOf(ctx, g))).UTC()
		if err := m.commit(ctx, g, c, func(tx store.Tx, cur *Group) error {
			head, err := tx.GetRevision(ctx, g.EnvironmentID, 0)
			if err != nil {
				return err
			}
			if cur.Ready && !cur.Op.Undo {
				was := cur.Shape
				cur.Op.Was = &was
			}
			cur.Shape, cur.Next, cur.Primary, cur.Timeline, cur.Sent, cur.Revision = *cur.Next, nil, "", 0, "", head.Number
			cur.CertsUntil, cur.ReadHost, cur.Pending, cur.Renew = until, reader, nil, false // everything starts anew
			cur.Unmet = unmet
			return nil
		}); err != nil {
			return false, err
		}
	}
	seed := *g.member(g.Seed)
	if err := m.begin(ctx, g, seed.ID); err != nil {
		return false, err
	}
	if g.Primary == "" {
		began := m.primary(ctx, g, seed)
		if began == 0 {
			if derr := m.deployed(ctx, g, []Part{seed}); derr != nil {
				return false, derr
			}
			return false, m.say(ctx, g, seed.Name+" starts")
		}
		if err := m.settled(ctx, g, seed.ID); err != nil {
			return false, err
		}
		if had := g.Op.Deployments; had[g.Proxy] == "" { // the engine starts them at once, and then anybody may write to the seed (back)
			if err := m.commit(ctx, g, Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": the address goes to " + seed.Name, Deploy: []string{g.Proxy, g.Reader}}, func(_ store.Tx, cur *Group) error {
				maps.Copy(cur.Op.Deployments, had)
				cur.Op.Served = true
				return nil
			}); err != nil {
				return false, err
			}
		}
		for _, id := range []string{g.Proxy, g.Reader} {
			if err := m.begin(ctx, g, id); err != nil {
				return false, err
			}
		}
		window := setWindow.Get(m.Config, m.chainOf(ctx, g))
		n, err := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
			now := time.Now().UTC()
			cur.Primary, cur.MovedAt = seed.ID, now
			cur.began(began)
			if !cur.Ready {
				cur.Ready, cur.ConvertedAt = true, now
				if window > 0 {
					u := now.Add(window)
					cur.RevertUntil = &u
				}
			}
			return true, nil
		})
		if err != nil {
			return false, err
		}
		*g = *n
	}
	return true, nil
}

// settled gives a primary that leads a shape for the first time what the others
// need: the role they log in with, and the settings of now. Patroni starts with
// those it last wrote next to the data, which may be an older shape's.
func (m *Manager) settled(ctx context.Context, g *Group, primary string) error {
	k, err := m.open(ctx, m.Store, g, &g.Shape)
	if err != nil {
		return err
	}
	q, err := roleSQL(k.Password)
	if err != nil {
		return err
	}
	if _, err := m.World.SQL(ctx, g.EnvironmentID, primary, q); err != nil {
		return err
	}
	return m.configure(ctx, g)
}

// begin starts what this step deployed of a resource. One that was paused is resumed.
func (m *Manager) begin(ctx context.Context, g *Group, id string) error {
	dep := g.Op.Deployments[id]
	if dep == "" {
		return nil
	}
	err := m.Host.Start(ctx, g.EnvironmentID, id, dep)
	if err != nil {
		p := Part{ID: id, Name: "The proxy of " + g.Name}
		if x := g.member(id); x != nil {
			p = *x
		} else if id == g.ResourceID {
			p.Name = g.Name
		}
		if derr := m.deployed(ctx, g, []Part{p}); derr != nil {
			return derr
		}
	}
	return err
}

// roleSQL makes the role that members copy and rewind with. Postgres gets the
// verifier, never the password, and does not log the statement.
func roleSQL(password string) (string, error) {
	v, err := dbx.ScramVerifier(password)
	if err != nil {
		return "", err
	}
	return `SET log_statement = 'none'; SET log_min_duration_statement = -1; SET synchronous_commit = local;
DO $kild$ BEGIN IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '` + roleName + `') THEN CREATE ROLE ` + roleName + `; END IF; END $kild$;
ALTER ROLE ` + roleName + ` WITH LOGIN REPLICATION NOSUPERUSER PASSWORD '` + v + `';
GRANT EXECUTE ON FUNCTION pg_catalog.pg_ls_dir(text, boolean, boolean), pg_catalog.pg_stat_file(text, boolean), pg_catalog.pg_read_binary_file(text), pg_catalog.pg_read_binary_file(text, bigint, bigint, boolean) TO ` + roleName + `;
`, nil
}

// primary asks a member whether it takes writes, and is the timeline it does
// that on; 0: it does not. Patroni also says yes to /primary while the holder
// of the lead still reads its log. Its own word is "replica" then, and its
// timeline the one from before.
func (m *Manager) primary(ctx context.Context, g *Group, p Part) int {
	var v memberView
	code, b, err := m.ask(ctx, g, &g.Shape, p, restPort, http.MethodGet, "/primary", nil)
	if err != nil || code != http.StatusOK || json.Unmarshal(b, &v) != nil || !primaryRole(v.Role) {
		return 0
	}
	return v.Timeline
}

const dropRoleSQL = `DO $kild$ BEGIN IF EXISTS (SELECT FROM pg_roles WHERE rolname = '` + roleName + `') THEN DROP OWNED BY ` + roleName + `; DROP ROLE ` + roleName + `; END IF; END $kild$;`

// meet looks at the data of a member before it starts in a new shape for the
// first time, and says whether it may.
//
// Until Kild stopped it, it could go on in the older one: an old primary whose
// machine comes back finds its voter beside it, and leads on a timeline of its
// own. The seed has begun one too, and both have the same number, the next one.
// Patroni and pg_rewind compare nothing but numbers, so they would leave the
// data as it is, and the member would read the primary's log on top of it:
// it never follows, or worse, it follows with other rows. The numbers tell as
// long as it has not started here: any from the group's new one on is its own.
//
// Such data can't be rewound, so it is what pgha.fresh_copy is about. It is
// only deleted while somebody leads, whose data this member copies then. The
// first look may take minutes, when the machine has to download the image, so
// all of that is asked again right before the deletion. While another member
// copies, this one keeps what it has (errTurn): it may be needed after all.
func (m *Manager) meet(ctx context.Context, g *Group, p Part) (ok bool, err error) {
	u := g.Unmet[p.ID]
	if u == nil {
		return true, nil
	}
	lead := g.member(g.Primary)
	if u.Since == 0 || lead == nil || lead.ID == p.ID || m.primary(ctx, g, *lead) == 0 {
		return false, nil
	}
	defer func() { // people see it on the page
		if !ok && !errors.Is(err, errTurn) { // the others need not wait for one that can't be started
			m.noTurn(p)
		}
		if err == nil || errors.Is(err, errTurn) || ctx.Err() != nil || short(err.Error()) == u.Trouble {
			return
		}
		why := short(err.Error())
		_, _ = m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
			x := cur.Unmet[p.ID]
			if cur.Gen != g.Gen || x == nil {
				return false, nil
			}
			x.Trouble = why
			return true, nil
		})
	}()
	fresh := setFresh.Get(m.Config, m.chainOf(ctx, g))
	if u.Apart && fresh && !m.turn(ctx, g, p) {
		return false, errTurn
	}
	limit := setStart.Get(m.Config, m.chainOf(ctx, g))
	within := func(f func(ctx context.Context) error) error { // a machine that hangs would keep this member out, and every change of the group waiting (halt)
		wctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		err := f(wctx)
		if err != nil && ctx.Err() == nil && wctx.Err() != nil {
			return fmt.Errorf("its machine did not finish within %s (pgha.start_timeout)", limit)
		}
		return err
	}
	if err := within(func(ctx context.Context) error { return m.World.Gone(ctx, g.EnvironmentID, p.ID) }); err != nil {
		return false, err
	}
	look := func(del string) (apart bool, err error) {
		err = within(func(ctx context.Context) error {
			out, err := m.World.Volume(ctx, g.EnvironmentID, p, g.Image, scriptMeet, map[string]string{"KILD_DATA": m.dataDir(ctx, g, p.ID), "KILD_SINCE": strconv.Itoa(u.Since), "KILD_FRESH": del})
			if errors.Is(err, store.ErrNotFound) { // that one never ran
				err = nil
			}
			apart = strings.TrimSpace(out) == "apart"
			return err
		})
		return apart, err
	}
	apart, err := look("off")
	if err != nil {
		return false, err
	}
	wait := false
	switch {
	case !apart:
	case !fresh:
		m.Logger.Warn("a member led on its own while the group had another primary. Its data stays, and it does not start: pgha.fresh_copy is off", "group", g.ResourceID, "member", p.Name)
	default:
		cur, err := m.get(ctx, m.Store, g.ResourceID)
		if err != nil || cur == nil || cur.Gen != g.Gen || cur.Primary != lead.ID || cur.Unmet[p.ID] == nil || cur.Op != nil && (g.Op == nil || cur.Op.ID != g.Op.ID) || m.primary(ctx, g, *lead) == 0 {
			return false, err
		}
		if wait = !m.turn(ctx, g, p); wait {
			break
		}
		m.Logger.Warn("a member led on its own while the group had another primary. That data is deleted, and it copies the primary's", "group", g.ResourceID, "member", p.Name, "primary", lead.Name)
		if apart, err = look("on"); err != nil {
			return false, err
		}
	}
	_, err = m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
		x := cur.Unmet[p.ID]
		if cur.Gen != g.Gen || x == nil {
			return false, nil
		}
		if x.Apart, x.Trouble = apart, ""; !apart {
			delete(cur.Unmet, p.ID)
		}
		return true, nil
	})
	if err == nil && wait {
		err = errTurn
	}
	return err == nil && !apart, err
}

// errTurn: a member's data has to go, and another member copies now.
var errTurn = errors.New("another member copies the data first")

// turn says that a member may give up the data it has, and has the others wait
// from then on: none of them copies now. One that was told to and does not
// answer counts for as long as a start may take, and one with a problem that
// people know of does not count.
func (m *Manager) turn(ctx context.Context, g *Group, p Part) bool {
	c := m.chainOf(ctx, g)
	others := slices.DeleteFunc(slices.Clone(g.Members), func(q Part) bool { return q.ID == p.ID || m.gone(q.Node) })
	m.mu.Lock()
	defer m.mu.Unlock()
	now, s := time.Now(), m.seen[g.ResourceID]
	for _, q := range others {
		var x *memberSight
		if s != nil && s.gen == g.Gen {
			x = s.members[q.ID]
		}
		if x == nil && now.Before(m.tries["began:"+q.ID]) || x != nil && x.help == "" && (x.state == "creating replica" || now.Before(m.tries["copied:"+q.ID])) {
			return false
		}
	}
	m.tries["began:"+p.ID], m.tries["copied:"+p.ID] = now.Add(setStart.Get(m.Config, c)), now.Add(setCopy.Get(m.Config, c))
	return true
}

// noTurn takes a turn back: this member copies nothing after all.
func (m *Manager) noTurn(p Part) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tries, "began:"+p.ID)
	delete(m.tries, "copied:"+p.ID)
}

// kept says that a member's data is its own and nobody may delete it.
func (m *Manager) kept(ctx context.Context, g *Group, p Part) bool {
	u := g.Unmet[p.ID]
	return u != nil && u.Apart && !setFresh.Get(m.Config, m.chainOf(ctx, g))
}

// follow starts the other members and waits until one has the data. Members on
// machines that are away start when those are back (watch.go).
func (m *Manager) follow(ctx context.Context, g *Group) (bool, error) {
	var others []Part
	for _, p := range g.Members {
		if p.ID != g.Seed {
			others = append(others, p)
		}
	}
	if len(others) == 0 {
		return true, nil
	}
	here := slices.DeleteFunc(slices.Clone(others), func(p Part) bool { return m.gone(p.Node) || m.kept(ctx, g, p) })
	var mu sync.Mutex
	var errs []error
	if g.Op.Deployments == nil { // the engine may start them at once, so their data is looked at before
		met, later := map[string]bool{}, map[string]bool{}
		each(here, func(p Part) {
			ok, err := m.meet(ctx, g, p)
			mu.Lock()
			defer mu.Unlock()
			if later[p.ID] = errors.Is(err, errTurn); later[p.ID] { // after this change, when the other one has the data (heal)
				return
			}
			if met[p.ID] = ok; err != nil {
				errs = append(errs, fmt.Errorf("look at the data of %s: %w", p.Name, err))
			}
		})
		all := !slices.ContainsFunc(here, func(p Part) bool { return !met[p.ID] && !later[p.ID] })
		late := time.Since(g.Op.StepAt) > setStart.Get(m.Config, m.chainOf(ctx, g))
		if late && slices.ContainsFunc(here, func(p Part) bool { return met[p.ID] }) { // the others start when this is over (heal), which may take as long as a whole copy
			all = true
		}
		if err := errors.Join(errs...); err != nil {
			switch {
			case all:
				m.Logger.Warn("a replica starts later", "group", g.ResourceID, "err", err)
				errs = nil
			case late:
				return false, refuse("ha_copy_failed", "A replica can't start", err.Error(), "The database serves, and Kild goes on trying by itself. Look at the machines (kild nodes list), and whether they can pull "+g.Image+".", nil)
			default:
				return false, err
			}
		}
		c := Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": replicas"}
		for _, p := range others { // the watch loop starts the rest when it can
			if g.Unmet[p.ID] == nil || met[p.ID] {
				c.Deploy = append(c.Deploy, p.ID)
			}
		}
		if all && len(c.Deploy) > 0 {
			if err := m.commit(ctx, g, c, nil); err != nil {
				return false, err
			}
		}
	}
	if len(here) == 0 {
		return true, nil
	}
	each(here, func(p Part) {
		if err := m.begin(ctx, g, p.ID); err != nil {
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
		}
	})
	if len(errs) > 0 {
		return false, errors.Join(errs...)
	}
	s := m.look(ctx, g)
	if s == nil {
		return false, nil
	}
	m.note(ctx, g, s)
	m.unstick(ctx, g, s)
	for _, p := range here {
		if x := s.members[p.ID]; x != nil && x.follows() {
			return true, nil
		}
	}
	if s.primary == "" && s.hidden == "" && time.Since(s.since) > 2*tuning(m.Config, m.chainOf(ctx, g)).TTL { // the change must not be in the way of a person now
		return false, conflict("no_primary", "The primary stopped during the copy", "No replica has the data yet, so none can take its place.",
			"The copy goes on when it is back: look at its machine and its logs. If it is lost for good, restore a backup. Older copies of the data that this change was to replace stay in the project as volumes.")
	}
	msg := "Copying the data"
	if out, err := m.World.SQL(ctx, g.EnvironmentID, g.Seed, "SELECT coalesce(max(100 * backup_streamed / nullif(backup_total, 0))::text, '') FROM pg_stat_progress_basebackup;"); err == nil {
		if n, err := strconv.Atoi(out); err == nil {
			msg = fmt.Sprintf("%d%% copied", min(n, 100))
		}
	}
	return false, m.say(ctx, g, msg)
}

// follows says that a replica has the data and gets what is new.
func (x *memberSight) follows() bool {
	return x.state == "streaming" || x.state == "in archive recovery" && x.lag != nil || primaryRole(x.role) && x.state == "running"
}

// move asks the group to change its primary itself.
func (m *Manager) move(ctx context.Context, g *Group) (bool, error) {
	to := g.member(g.Op.To)
	if to == nil {
		return false, errGone
	}
	s := m.look(ctx, g)
	if s == nil {
		return false, nil
	}
	if s.primary == to.ID || g.Op.Proven && s.primary != "" && s.primary != g.Op.From { // Patroni may prefer another one
		if s.primary != to.ID {
			if err := m.edit(ctx, g, func(_ store.Tx, op *Op) { op.To = s.primary }); err != nil {
				return false, err
			}
		}
		m.note(ctx, g, s)
		return true, nil
	}
	if g.Op.Proven {
		return false, m.say(ctx, g, "Waiting for "+to.Name)
	}
	path, body, via := "/switchover", obj{"candidate": to.Name}, *to
	if g.Op.Force {
		path = "/failover"
	} else {
		from := g.member(s.primary)
		if from == nil {
			return false, refuse("no_primary", "The group has no primary now", "A switchover starts at the primary, and nobody is one at the moment.", "Wait until the group has chosen one, or promote a member.", nil)
		}
		body["leader"], via = from.Name, *from
	}
	code, b, err := m.ask(ctx, g, &g.Shape, via, restPort, http.MethodPost, path, body)
	switch {
	case err != nil: // it may be on its way all the same: look
		return false, m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Proven = true })
	case code < 300 || code == http.StatusServiceUnavailable && strings.Contains(string(b), "status unknown"):
		return false, m.edit(ctx, g, func(_ store.Tx, op *Op) { op.Proven = true })
	}
	return false, refuse("switchover_refused", "The group refused to switch over", "It says: "+short(string(b))+".", "Wait until "+to.Name+" has caught up (its lag is on the page), or choose another member.", nil)
}

// clean takes Patroni's files from a stopped member's volume.
func (m *Manager) clean(ctx context.Context, g *Group, member Part) (bool, error) {
	slots := []string{}
	for _, p := range g.Members {
		slots = append(slots, strings.ReplaceAll(p.Name, "-", "_"))
	}
	_, err := m.World.Volume(ctx, g.EnvironmentID, member, g.Image, scriptClean, map[string]string{"KILD_DATA": m.dataDir(ctx, g, member.ID), "KILD_SLOTS": strings.Join(slots, " ")})
	return err == nil, err
}

// single makes the project say one Postgres again and starts it.
func (m *Manager) single(ctx context.Context, g *Group) (bool, error) {
	from := g.member(g.Op.From)
	if g.Op.Deployments == nil {
		dir := m.dataDir(ctx, g, from.ID)
		var left waste
		if err := m.commit(ctx, g, Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: g.Name + " is a single Postgres again", Deploy: []string{g.ResourceID},
			Edit: func(_ store.Tx, doc *domain.Document) (err error) {
				left, err = dissolve(doc, g, *from, dir)
				return err
			}}, func(_ store.Tx, cur *Group) error { cur.discard(left); return nil }); err != nil {
			return false, err
		}
	}
	if err := m.begin(ctx, g, g.ResourceID); err != nil {
		return false, err
	}
	var err error
	for range roleTries { // it serves a moment after its container runs
		if _, err = m.World.SQL(ctx, g.EnvironmentID, g.ResourceID, dropRoleSQL); err == nil || !pause(ctx, roleAgain) {
			break
		}
	}
	if err != nil {
		m.Logger.Warn("the group's role stays in the database", "resource", g.ResourceID, "role", roleName, "err", err)
	}
	return true, nil
}

// How often, and how far apart, a new single Postgres is asked to drop the group's role.
const (
	roleTries = 15
	roleAgain = 2 * time.Second
)

const sweepAgain = time.Minute

// sweep deletes the volumes nothing uses any more, each once what had it has
// stopped. One on a machine that is away stays in the list until that is back,
// and all of them stay until every member has the data: they may be its last copies.
func (m *Manager) sweep(ctx context.Context, g *Group) error {
	switch {
	case len(g.Trash) == 0, g.Ready && !m.sight(g.ResourceID).full(g):
		return nil
	case g.Op == nil && g.Last != nil && g.Last.Failed != "": // the single Postgres may not have started
		if _, err := m.World.SQL(ctx, g.EnvironmentID, g.ResourceID, "SELECT 1;"); err != nil {
			return nil
		}
	}
	var errs []error
	var mu sync.Mutex
	var done []string
	each(sortedKeys(g.Trash), func(v string) {
		var err error
		if part := g.Trash[v]; part != "" {
			err = m.World.Gone(ctx, g.EnvironmentID, part)
		}
		if err == nil {
			err = m.World.DropVolumes(ctx, g.EnvironmentID, g.ResourceID, []string{v})
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			errs = append(errs, err)
		} else {
			done = append(done, v)
		}
	})
	if len(done) > 0 {
		if _, err := m.change(ctx, g.ResourceID, func(_ store.Tx, cur *Group) (bool, error) {
			for _, v := range done {
				delete(cur.Trash, v)
			}
			return true, nil
		}); err != nil && !errors.Is(err, errGone) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// undo ends a conversion that did not work: the database starts again as it was, on its own volume.
func (m *Manager) undo(ctx context.Context, g *Group) (bool, error) {
	if g.Op.Failed == stepBackup || g.Op.Failed == stepCheck {
		return true, nil
	}
	stopped := g.Op.Failed == stepStop || g.Op.Failed == stepStart
	if g.Op.Deployments == nil {
		if stopped {
			if err := m.Host.Stop(ctx, g.EnvironmentID, g.ResourceID); err != nil {
				return false, err
			}
			if err := m.World.Gone(ctx, g.EnvironmentID, g.ResourceID); err != nil {
				return false, err
			}
		}
		if g.Op.Failed == stepStart && g.Next == nil { // Patroni may have written to the volume
			if _, err := m.clean(ctx, g, *g.member(g.ResourceID)); err != nil {
				return false, err
			}
		}
		var left waste
		c := Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: g.Name + " stays a single Postgres", Edit: func(_ store.Tx, doc *domain.Document) (err error) {
			left, err = dissolve(doc, g, Part{}, "")
			return err
		}}
		if stopped {
			c.Deploy, c.Rollback = []string{g.ResourceID}, map[string]string{g.ResourceID: g.FromDeployment}
		}
		if err := m.commit(ctx, g, c, func(_ store.Tx, cur *Group) error { cur.discard(left); return nil }); err != nil {
			return false, err
		}
	}
	err := m.begin(ctx, g, g.ResourceID)
	var no refusal
	if errors.As(err, &no) && m.again("undo:"+g.ResourceID, sweepAgain) { // that deployment is over, and the database has to run: the next round makes another
		if err := m.edit(ctx, g, func(_ store.Tx, op *Op) {
			op.Deployments = nil
			if op.Tries++; op.Tries < undoTries {
				return
			}
			why := no.Why
			if op.Error != nil {
				why = op.Error.What + ". Then the single Postgres did not start either: " + why
			}
			op.Over, op.Error = true, &store.BackupError{Code: "undo_failed", What: g.Name + " does not start again", Why: why, Fix: "It is a single Postgres on its own volume, as before. Look at its deployment log, fix what that says, then deploy it."}
		}); err != nil {
			return false, err
		}
	}
	return m.did(err)
}

// undoTries is how often a single Postgres is started again by itself. After that a person has to be able to.
const undoTries = 3

// removed deletes what a deleted group leaves on the machines. It waits for one
// that is away until that is back, or removed from Kild.
func (m *Manager) removed(ctx context.Context, g *Group) (bool, error) {
	var errs []error
	for _, p := range slices.Concat(g.Members, g.Voters) {
		errs = append(errs, m.World.Gone(ctx, g.EnvironmentID, p.ID))
	}
	err := errors.Join(append(errs, m.sweep(ctx, g))...)
	if err != nil {
		pause(ctx, 10*setPoll.Get(m.Config, nil))
	}
	return m.did(err)
}

// failed decides what a step that did not work leads to.
func (m *Manager) failed(ctx context.Context, g *Group, p *backup.Problem) error {
	op := g.Op
	m.Logger.Warn("an operation on a group did not work", "resource", g.ResourceID, "kind", op.Kind, "step", op.Step, "err", p.Error())
	be := &store.BackupError{Code: p.Code, What: p.What, Why: p.Why, Fix: p.Fix}
	if op.Undo && op.Was != nil && !op.Served && (op.Kind != OpSwitch || op.Step == stepStart) { // before that, the new shape of a switchover is still there, and its seed has everything
		if from := op.Was.member(op.From); from != nil && m.gone(from.Node) { // on the way back its machine has died too
			return m.asItWas(ctx, g, op.Error)
		}
	}
	switch {
	case op.Kind == OpConvert && op.Step != stepCopy:
		return m.edit(ctx, g, func(_ store.Tx, op *Op) {
			op.Failed, op.Error, op.Undo = op.Step, be, true
			op.Step, op.StepAt, op.Deployments, op.Proven, op.Message = stepUndo, time.Now().UTC(), nil, false, ""
		})
	case op.Step == stepStop && !op.Undo, op.Step == stepClean, op.Step == stepSingle && op.Deployments == nil: // the group is stopped, but whole
		m.resume(ctx, g)
	case op.Step == stepStart && !op.Undo && op.Kind != OpPromote:
		ok, err := m.back(ctx, g, be)
		if ok || err != nil {
			return err
		}
	}
	if err := m.edit(ctx, g, func(_ store.Tx, op *Op) {
		op.Failed, op.Over = op.Step, true
		if op.Error == nil {
			op.Error = be
		}
	}); err != nil {
		return err
	}
	if err := m.at("before the end"); err != nil {
		return err
	}
	return m.finish(ctx, g)
}

// resume starts the members and voters again that were only stopped.
func (m *Manager) resume(ctx context.Context, g *Group) {
	each(slices.Concat(g.Voters, g.Members), func(p Part) {
		if g.Unmet[p.ID] != nil { // it was not started in this shape yet (heal)
			return
		}
		if err := m.Host.Start(ctx, g.EnvironmentID, p.ID, ""); err != nil {
			m.Logger.Warn("a part did not start again", "resource", p.ID, "err", err) // the watch loop tries on
		}
	})
}

// back turns an operation round: the member that was the primary leads again,
// in a new cluster like any other. That is only right as long as the one that
// should have taken its place has not taken a write.
func (m *Manager) back(ctx context.Context, g *Group, be *store.BackupError) (bool, error) {
	old := g.Op.Was
	if old == nil { // the new shape is not in the project yet
		m.resume(ctx, g)
		return false, nil
	}
	from := old.member(g.Op.From)
	if from == nil {
		return false, nil
	}
	away := m.gone(from.Node)
	switch {
	case g.Op.Served && (away || from.Volume != g.member(g.Seed).Volume):
		return false, nil
	case away && g.Op.Kind == OpSwitch: // the seed was proven to have everything, and its voter is not on that machine: it is started again and again (heal)
		return false, nil
	case away:
		return true, m.asItWas(ctx, g, be)
	}
	err := m.Store.Tx(ctx, func(tx store.Tx) error {
		cur, err := m.get(ctx, tx, g.ResourceID)
		if err != nil {
			return err
		}
		if cur == nil || cur.Op == nil || cur.Op.ID != g.Op.ID {
			return errGone
		}
		head, err := tx.GetRevision(ctx, g.EnvironmentID, 0)
		if err != nil {
			return err
		}
		have := append([]Part{*old.member(g.Op.From)}, slices.DeleteFunc(slices.Clone(old.Members), func(p Part) bool { return p.ID == g.Op.From })...)
		s, err := m.shape(ctx, tx, head.Document, cur, plan{base: old, have: have, replicas: len(have) - 1, asItIs: true})
		if err != nil {
			return err
		}
		s.Image = old.Image
		cur.Next = s
		op := cur.Op
		op.Failed, op.Error, op.Undo, op.Volume = op.Step, be, true, nil
		op.Step, op.StepAt, op.Deployments, op.Proven, op.Message = stepVoters, time.Now().UTC(), nil, false, ""
		return put(ctx, tx, cur)
	})
	var no refusal
	if errors.As(err, &no) { // no machine for the voters, say: the new shape stays, and its seed is started again and again (heal)
		m.Logger.Warn("a group can't go back to what it was", "resource", g.ResourceID, "err", err)
		return false, nil
	}
	return err == nil, err
}

// asItWas puts the older shape back into the project when the machine of its
// primary has died meanwhile, so that it can't lead again. The voters and the
// other members of that shape are only stopped. The watch loop starts them, and
// they decide as they do whenever they lose a primary.
//
// shortcut: the member that did not make it is not looked at before it starts
// here (Unmet), since it may have to be the next to lead. It can only have led for
// a moment, before the address went to it (Served), so it has no rows of
// anybody's. If another one leads now, unstick sees that it gets nothing.
func (m *Manager) asItWas(ctx context.Context, g *Group, be *store.BackupError) error {
	old := *g.Op.Was
	if err := m.commit(ctx, g, Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": as it was", Edit: func(tx store.Tx, doc *domain.Document) error {
		w, err := m.composerFor(ctx, tx, g, &old)
		if err != nil {
			return err
		}
		return w.compose(doc)
	}}, func(tx store.Tx, cur *Group) error {
		head, err := tx.GetRevision(ctx, g.EnvironmentID, 0)
		if err != nil {
			return err
		}
		op := cur.Op
		if cur.Top = max(cur.Top, cur.Gen); cur.Next != nil {
			cur.Top = max(cur.Top, cur.Next.Gen)
		}
		cur.Shape, cur.Primary, cur.Timeline, cur.Sent, cur.Revision, cur.Pending = old, op.From, 0, "", head.Number, nil
		cur.CertsUntil = time.Now().Add(setCert.Get(m.Config, m.chainOf(ctx, g)) / 3).UTC() // the voters keep theirs, which last at least this long: renewed as soon as somebody leads
		op.Failed, op.Error, op.Undo, op.Over, op.Volume = cmp.Or(op.Failed, op.Step), be, true, true, nil
		return nil
	}); err != nil {
		return err
	}
	return m.finish(ctx, g)
}

// finish takes out what is not needed any more and closes the operation.
func (m *Manager) finish(ctx context.Context, g *Group) error {
	if g.Op.Kind == OpDelete {
		return m.Store.DeleteRecord(ctx, kindGroup, g.ResourceID)
	}
	if g.Ready && g.Op.Kind != OpRevert {
		head, err := m.Store.GetRevision(ctx, g.EnvironmentID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		n := len(doc.Resources)
		if prune(doc, g); len(doc.Resources) != n {
			var left waste
			if err := m.Host.Commit(ctx, Change{EnvironmentID: g.EnvironmentID, By: g.Op.By, Message: "High availability of " + g.Name + ": remove what is not used any more",
				Edit: func(_ store.Tx, doc *domain.Document) error {
					left = waste{}
					op := g.Op
					switch {
					case op.Was == nil:
					case op.Failed != "": // maybe the last good copies: they stay in the project, for a person to look at
						for _, p := range op.Was.Members {
							if v := doc.Resources[p.Volume]; v != nil && !slices.ContainsFunc(g.Members, func(x Part) bool { return x.Volume == p.Volume }) {
								v.HA = nil
							}
						}
					case op.Kind == OpRestore: // what the database held before stays, as after any restore
						left = keepData(doc, op.Was.member(g.ResourceID).Volume, op.Was.member(op.From).Volume)
					}
					maps.Copy(left, prune(doc, g))
					return nil
				},
				After: func(tx store.Tx, _ map[string]string) error {
					cur, err := m.get(ctx, tx, g.ResourceID)
					if err != nil || cur == nil {
						return cmp.Or(err, errGone)
					}
					cur.discard(left)
					return put(ctx, tx, cur)
				}}); err != nil {
				return err
			}
		}
	}
	cur, err := m.change(ctx, g.ResourceID, func(tx store.Tx, cur *Group) (bool, error) {
		if cur.Op == nil || cur.Op.ID != g.Op.ID {
			return false, nil
		}
		op := cur.Op
		if op.Restore != "" && op.Failed != "" && (op.Undo || op.Was == nil) { // the restored data is not what the database has
			if err := undone(ctx, tx, op); err != nil {
				return false, err
			}
		}
		single := op.Kind == OpConvert && op.Failed != "" && op.Undo || op.Kind == OpRevert && (op.Failed == "" || op.Failed == stepSingle && op.Deployments != nil)
		op.DoneAt, op.Trouble, op.Over, op.Was, op.Volume, op.Deployments = time.Now().UTC(), "", false, nil, nil, nil
		cur.Op, cur.Last, cur.Next = nil, op, nil
		if single {
			cur.Ready, cur.Shape, cur.Primary, cur.RevertUntil, cur.ConvertedAt = false, Shape{Gen: max(cur.Gen, cur.Top)}, "", nil, time.Time{}
			cur.Bad, cur.BadSince, cur.Told = "", time.Time{}, false
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	if err := m.sweep(ctx, cur); err != nil && m.again("sweep:"+g.ResourceID, sweepAgain) { // the watch loop goes on with it
		m.Logger.Warn("volumes of an older shape of the group are not deleted yet", "resource", g.ResourceID, "err", err)
	}
	m.poke()
	return nil
}

// undone says of a restore that its data did not stay in the group's place.
// The continuous archive goes on then as if it had never been tried (core/pitr).
func undone(ctx context.Context, tx store.Tx, op *Op) error {
	r, err := tx.GetRestore(ctx, op.Restore)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	r.State, r.Error = store.RestoreAborted, op.Error
	return tx.UpdateRestore(ctx, r)
}

func title(op *Op) string {
	switch {
	case op.Undo:
		return "back to the member that was the primary"
	case op.Kind == OpConvert:
		return "start as a group"
	case op.Kind == OpSwitch:
		return "switch over"
	case op.Kind == OpPromote:
		return "promote"
	case op.Kind == OpRestore:
		return "start from the restored data"
	}
	return "new arrangement"
}
