package rotation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
)

// Schedules and age warnings. A schedule is an age (everyDays): a value is
// due once it is that old, wherever its age came from (a rotation, an edit
// by hand, the environment's first revision). The tick asks the deploy
// windows first (Gates.MayStart, trigger rotation): a due rotation in a
// freeze is deferred and announced once a day, and starts on the first
// tick after the window. Sealed values with no schedule warn once they are
// older than secrets.age.warn, once per value.

// SecretView is one sealed variable with its age, rotation settings and runs.
type SecretView struct {
	Owner     string                   `json:"owner" doc:"The resource it belongs to, or shared."`
	OwnerName string                   `json:"ownerName"`
	Name      string                   `json:"name"`
	Since     time.Time                `json:"since" doc:"When it got its current value: the revision that last changed it."`
	AtLeast   bool                     `json:"atLeast,omitempty" doc:"The history read ends before that: it is at least this old."`
	AgeDays   int                      `json:"ageDays"`
	Warn      bool                     `json:"warn" doc:"Older than secrets.age.warn with no schedule."`
	WarnDays  int                      `json:"warnDays" doc:"secrets.age.warn in days (0: never)."`
	Rotation  *domain.VariableRotation `json:"rotation,omitempty" doc:"Its rotation settings (hookSecret is never returned)."`
	HookSet   bool                     `json:"hookSecretSet,omitempty"`
	NextDue   *time.Time               `json:"nextDue,omitempty" doc:"When its schedule rotates it next."`
	Deferred  string                   `json:"deferred,omitempty" doc:"Why a due rotation waits (a deploy window)."`
	Active    *RunView                 `json:"active,omitempty" doc:"The rotation running now."`
	Last      *RunView                 `json:"last,omitempty" doc:"The last one that ended."`
}

// Ages brings envID's age book to head and returns a copy of its ages.
func (e *Engine) Ages(ctx context.Context, envID string, head *domain.Revision) (map[string]Age, error) {
	e.mu.Lock()
	b := e.books[envID]
	if b == nil {
		b = &AgeBook{}
		e.books[envID] = b
	}
	e.mu.Unlock()
	nb := &AgeBook{Revision: b.Revision, Ages: b.Ages}
	load := func(ctx context.Context, n int64) (*domain.Revision, error) { return e.host.Revision(ctx, envID, n) }
	if err := nb.Update(ctx, head, load, SetRevisionScan.Get(e.cfg, config.Instance)); err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.books[envID] = nb
	e.mu.Unlock()
	return nb.Ages, nil
}

// Secrets lists an environment's sealed variables for the API and the dashboard.
func (e *Engine) Secrets(ctx context.Context, envID string) ([]SecretView, error) {
	env, head, err := e.host.Head(ctx, envID)
	if err != nil {
		return nil, err
	}
	ages, err := e.Ages(ctx, envID, head)
	if err != nil {
		return nil, err
	}
	runs, err := e.host.Runs(ctx, envID, false)
	if err != nil {
		return nil, err
	}
	now := e.Now().UTC()
	warn := SetAgeWarn.Get(e.cfg, Chain(env.ProjectID, env.ID))
	out := []SecretView{}
	for _, s := range sealedVars(head.Document) {
		a := ages[s.key()]
		v := SecretView{Owner: s.owner, OwnerName: s.ownerName, Name: s.name, Since: a.Since, AtLeast: a.AtLeast,
			AgeDays: int(now.Sub(a.Since).Hours() / 24), WarnDays: int(warn.Hours() / 24)}
		if m := s.v.Rotation; m != nil {
			c := *m
			v.HookSet, c.HookSecret = c.HookSecret != "", ""
			v.Rotation = &c
			if m.Rotator != "" && m.EveryDays > 0 {
				due := a.Since.Add(time.Duration(m.EveryDays) * 24 * time.Hour)
				v.NextDue = &due
			}
		}
		v.Warn = warn > 0 && v.NextDue == nil && now.Sub(a.Since) > warn
		e.mu.Lock()
		v.Deferred = e.deferred[envID+"/"+s.key()]
		e.mu.Unlock()
		for _, r := range runs { // newest first
			if r.Key() != s.key() {
				continue
			}
			rv := r.View()
			if !r.Terminal() && v.Active == nil {
				v.Active = &rv
			} else if r.Terminal() && v.Last == nil {
				v.Last = &rv
			}
		}
		out = append(out, v)
	}
	return out, nil
}

type sealedVar struct {
	owner, ownerName, name string
	v                      domain.Variable
}

func (s sealedVar) key() string { return s.owner + "/" + s.name }

// sealedVars lists doc's sealed variables, by owner name then variable name.
func sealedVars(doc *domain.Document) []sealedVar {
	var out []sealedVar
	for id, r := range doc.Resources {
		if r == nil {
			continue
		}
		for k, v := range r.Variables {
			if vars.IsSealed(v) {
				out = append(out, sealedVar{id, r.Name, k, v})
			}
		}
	}
	for k, v := range doc.SharedVariables {
		if vars.IsSealed(v) {
			out = append(out, sealedVar{SharedOwner, "Shared", k, v})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ownerName != out[j].ownerName {
			return out[i].ownerName < out[j].ownerName
		}
		return out[i].name < out[j].name
	})
	return out
}

// Tick starts due scheduled rotations, warns about old secrets and books
// any active run whose job was lost (the job's key is per version, so a
// booked one is not doubled).
func (e *Engine) Tick(ctx context.Context) {
	envs, heads, err := e.host.Environments(ctx)
	if err != nil {
		e.log.Warn("rotation tick: cannot list environments", "err", err)
		return
	}
	active, err := e.host.Runs(ctx, "", true)
	if err != nil {
		e.log.Warn("rotation tick: cannot list rotations", "err", err)
		return
	}
	now := e.Now().UTC()
	running := map[string]bool{}
	for _, r := range active {
		running[r.EnvironmentID+"/"+r.Key()] = true
		if now.Sub(r.UpdatedAt) > SetTick.Get(e.cfg, config.Instance) {
			if err := e.host.Book(ctx, r, now); err != nil {
				e.log.Warn("rotation tick: cannot book a run", "run", r.ID, "err", err)
			}
		}
	}
	seen := map[string]bool{}
	for _, env := range envs {
		seen[env.ID] = true
		head := heads[env.ID]
		if head == nil || head.Document == nil {
			continue
		}
		if err := e.tickEnv(ctx, env, head, running, now); err != nil {
			e.log.Warn("rotation tick", "environment", env.ID, "err", err)
		}
	}
	e.mu.Lock()
	for id := range e.books {
		if !seen[id] {
			delete(e.books, id)
		}
	}
	e.mu.Unlock()
}

func (e *Engine) tickEnv(ctx context.Context, env *domain.Environment, head *domain.Revision, running map[string]bool, now time.Time) error {
	ages, err := e.Ages(ctx, env.ID, head)
	if err != nil {
		return err
	}
	chain := Chain(env.ProjectID, env.ID)
	on := Flag.OnFor(e.cfg, env.ProjectID)
	warn := SetAgeWarn.Get(e.cfg, chain)
	for _, s := range sealedVars(head.Document) {
		a, k := ages[s.key()], env.ID+"/"+s.key()
		m := s.v.Rotation
		if m == nil || m.Rotator == "" || m.EveryDays <= 0 {
			e.setDeferred(k, "")
			if warn > 0 && now.Sub(a.Since) > warn {
				e.host.Notify(ctx, &Run{RunView: RunView{ProjectID: env.ProjectID, EnvironmentID: env.ID, Owner: s.owner, OwnerName: s.ownerName, Name: s.name}},
					EventAge, "warning", s.name+" is "+fmt.Sprint(int(now.Sub(a.Since).Hours()/24))+" days old",
					fmt.Sprintf("%s of %s in %s has had the same value since %s. Rotate it (variable menu › Rotate now) or give it a schedule.", s.name, s.ownerName, env.Name, a.Since.Format("Jan 2, 2006")),
					"secret.age:"+k+":"+a.Since.Format(time.RFC3339))
			}
			continue
		}
		if !on || running[k] || now.Sub(a.Since) < time.Duration(m.EveryDays)*24*time.Hour {
			e.setDeferred(k, "")
			continue
		}
		if err := e.host.Gate(ctx, env.ID); err != nil { // a freeze: deferred, announced once a day (edge case 14)
			why := err.Error()
			e.setDeferred(k, why)
			e.host.Notify(ctx, &Run{RunView: RunView{ProjectID: env.ProjectID, EnvironmentID: env.ID, Owner: s.owner, OwnerName: s.ownerName, Name: s.name}},
				EventDeferred, "info", "Rotation of "+s.name+" deferred", "Its schedule is due, and a deploy window holds it: "+why,
				"rotation.deferred:"+k+":"+now.Format("2006-01-02"))
			continue
		}
		e.setDeferred(k, "")
		if _, err := e.Start(ctx, StartRequest{EnvironmentID: env.ID, Owner: s.owner, Name: s.name, Trigger: TriggerSchedule, By: "system"}); err != nil && !errors.Is(err, ErrBusy) {
			e.host.Notify(ctx, &Run{RunView: RunView{ProjectID: env.ProjectID, EnvironmentID: env.ID, Owner: s.owner, OwnerName: s.ownerName, Name: s.name}},
				EventFailed, "warning", "Scheduled rotation of "+s.name+" did not start", err.Error(), "rotation.start:"+k+":"+now.Format("2006-01-02"))
		}
	}
	return nil
}

func (e *Engine) setDeferred(k, why string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if why == "" {
		delete(e.deferred, k)
	} else {
		e.deferred[k] = why
	}
}

// Plan is what rotating a variable would do, for the Rotate dialog.
type Plan struct {
	Rotator    string     `json:"rotator" enum:"random,database,hook"`
	Dependents []string   `json:"dependents" doc:"Resources whose environment holds the value (ids)."`
	Names      []string   `json:"names" doc:"Their names, in the same order."`
	Waves      [][]string `json:"waves" doc:"The redeploy order, by resource name."`
	Warnings   []string   `json:"warnings" doc:"What to know first."`
	Busy       string     `json:"busy,omitempty" doc:"Why it would wait now."`
	Active     *RunView   `json:"active,omitempty"`
}

// PlanFor answers what a rotation of owner/name would redeploy.
func (e *Engine) PlanFor(ctx context.Context, envID, owner, name, rotator string) (*Plan, error) {
	env, head, err := e.host.Head(ctx, envID)
	if err != nil {
		return nil, err
	}
	v, _, err := lookup(head.Document, owner, name)
	if err != nil {
		return nil, err
	}
	p := &Plan{Rotator: rotator, Warnings: []string{}}
	if v.Rotation != nil && v.Rotation.Rotator != "" {
		p.Rotator = v.Rotation.Rotator
	}
	doc := e.withFiles(ctx, env.ProjectID, envID, head.Document)
	p.Dependents = Dependents(doc, owner, name)
	for _, id := range p.Dependents {
		p.Names = append(p.Names, head.Document.Resources[id].Name)
	}
	for _, w := range Waves(doc, p.Dependents) {
		var names []string
		for _, id := range w {
			names = append(names, head.Document.Resources[id].Name)
		}
		p.Waves = append(p.Waves, names)
	}
	switch p.Rotator {
	case domain.RotatorRandom:
		p.Warnings = append(p.Warnings, "A random value replaces the old one: anything signed or encrypted with the old value (sessions, tokens, stored data) stops working once every dependent runs with the new one.")
	case domain.RotatorDatabase:
		if uv, fixed := UserVarFor(name); fixed == "root" || uv == "POSTGRES_USER" {
			p.Warnings = append(p.Warnings, "If this is the administrator's own login, its password changes at once: new connections with the old one fail until each dependent is redeployed.")
		}
	}
	if why, err := e.host.Busy(ctx, envID, p.Dependents); err == nil {
		p.Busy = why
	}
	if runs, err := e.host.Runs(ctx, envID, true); err == nil {
		for _, r := range runs {
			if r.Key() == owner+"/"+name {
				rv := r.View()
				p.Active = &rv
			}
		}
	}
	if p.Names == nil {
		p.Names = []string{}
	}
	if p.Waves == nil {
		p.Waves = [][]string{}
	}
	return p, nil
}
