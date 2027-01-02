package workflows

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/projdb"
)

// asking is a service that has to say which workflows it has.
type asking struct {
	deployment string
	tries      int
	at         time.Time
	busy       bool
}

// Deployed is told that a deployment of a service with Workflows turned on
// answers requests now. What waited for the service goes on, and a new
// deployment is asked which workflows it has.
func (e *Engine) Deployed(project, env, service, deployment string) {
	u := e.at(project, env)
	u.mu.Lock()
	u.current[service] = deployment
	for name, l := range u.lanes { // also the runs whose version is gone wait for the service
		if of, _, _ := strings.Cut(name, "/"); of == service && (!l.old || l.planned) {
			l.back()
			clear(l.later)
		}
	}
	if a := u.asks[service]; a == nil || a.deployment != deployment {
		u.asks[service] = &asking{deployment: deployment}
	}
	u.mu.Unlock()
	u.poke()
}

// Rested is told that a version that was replaced has come to rest: it did what it still had to do, and starts again
// when it is asked. What waits for it goes on.
func (e *Engine) Rested(project, env, service, deployment string) {
	u := e.have(project, env)
	if u == nil {
		return
	}
	u.mu.Lock()
	if l := u.lanes[u.laneName(service, deployment)]; l != nil {
		l.back()
		clear(l.later)
	}
	u.mu.Unlock()
	u.poke()
}

// describeDue asks the services whose turn it is, and says when the next one is due.
func (u *unit) describeDue(now time.Time) (next time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for service, a := range u.asks {
		if a.busy {
			continue
		}
		if now.Before(a.at) {
			if next.IsZero() || a.at.Before(next) {
				next = a.at
			}
			continue
		}
		a.busy = true
		u.e.wg.Add(1)
		go func() {
			defer u.e.wg.Done()
			err := u.describe(service, a, false)
			u.mu.Lock()
			a.busy = false
			a.tries++
			a.at = u.e.o.Now().Add(coolDown(a.tries, time.Minute))
			if u.asks[service] == a && (err == nil || a.tries >= SetListTries.Get(u.e.o.Config, instance)) {
				delete(u.asks, service)
			}
			u.mu.Unlock()
			u.poke()
		}()
	}
	return next
}

// Refresh asks a service now which workflows it has. The error says what is wrong with the app.
func (e *Engine) Refresh(project, env, service string) error {
	return e.at(project, env).describe(service, &asking{}, true)
}

// forget is for a service that is deleted or has its Workflows turned off, before what is known of
// it is deleted. An answer that is on its way is not stored any more.
func (u *unit) forget(service string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.drops++
	delete(u.asks, service)
	delete(u.current, service)
}

func (u *unit) dropped() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.drops
}

// describe asks a service for its workflows and stores them, or why it could not.
func (u *unit) describe(service string, a *asking, force bool) error {
	ctx, drops := u.e.calls, u.dropped()
	if !force {
		var have, problem string
		if err := u.read(ctx, func(q projdb.Querier) error {
			return q.QueryRowContext(ctx, `SELECT deployment, problem FROM apps WHERE service = ?`, service).Scan(&have, &problem)
		}); err == nil && have == a.deployment && problem == "" {
			return nil
		}
	}
	to, err := u.e.o.Apps.Current(ctx, u.project, u.env, service)
	var ans *Answer
	if err == nil {
		if a.deployment != "" && to.Deployment != a.deployment {
			return nil // replaced, and the new one is asked for itself
		}
		timeout := SetListTimeout.Get(u.e.o.Config, instance).Milliseconds()
		if ans, err = u.call(to, &call{what: "list", timeout: timeout, setting: SetListTimeout.Key,
			open: func() (*Request, *Body, error) {
				return &Request{Protocol: Protocol, Type: "describe", TimeoutMs: timeout}, &Body{}, nil
			}}); err == nil {
			u.reached(item{}, &flight{service: service}) // what waits for the app need not wait any longer
			err = ans.describes(u.e.o.Config)
		}
	}
	if ctx.Err() != nil {
		return err
	}
	if to.Deployment == "" {
		to.Deployment = a.deployment
	}
	text := ""
	if err != nil {
		text = upper(err.Error())
		if !strings.HasSuffix(text, ".") {
			text += "."
		}
	}
	if err := u.write(func(t *tx) error {
		if u.dropped() != drops {
			return errors.New("a service was deleted or its Workflows turned off at the same moment, try again")
		}
		return t.define(service, to.Deployment, ans, text)
	}); err != nil {
		return err
	}
	if text != "" {
		return errors.New(text)
	}
	return nil
}

func (a *Answer) describes(cfg *config.Resolver) error {
	if a.Status != 200 {
		if a.Error != nil {
			return a.Error
		}
		return fmt.Errorf("the app answered with status %d when it was asked for its workflows", a.Status)
	}
	if most := SetMaxWorkflows.Get(cfg, instance); len(a.Workflows) > most {
		return fmt.Errorf("the app has %d workflows, and %d is the most for one service (workflows.list.max)", len(a.Workflows), most)
	}
	seen := map[string]bool{}
	for i := range a.Workflows {
		d := &a.Workflows[i]
		if err := d.check(SetMaxTriggers.Get(cfg, instance)); err != nil {
			return err
		}
		if seen[d.Name] {
			return fmt.Errorf("two workflows of the app are named `%s`. Give one of them another name", d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// define stores what a service has. With a problem, what is known stays: a page that is missing is no order to delete.
// Of a list that is refused, only what the runs of that version need is taken: they go on all the same.
func (t *tx) define(service, deployment string, a *Answer, problem string) error {
	t.changed[""] = struct{}{}
	sdk := ""
	if a != nil {
		sdk = Excerpt([]byte(a.SDK), 60)
	}
	if err := t.exec(`INSERT INTO apps (service, deployment, at, sdk, problem) VALUES (?, ?, ?, ?, ?)
	    ON CONFLICT (service) DO UPDATE SET deployment = excluded.deployment, at = excluded.at, sdk = excluded.sdk, problem = excluded.problem`,
		service, deployment, t.now, sdk, problem); err != nil || a == nil || a.Status != 200 {
		return err
	}
	if err := t.exec(`DELETE FROM versions WHERE deployment = ?`, deployment); err != nil {
		return err
	}
	if err := t.dropVersions(); err != nil {
		return err
	}
	for _, d := range a.Workflows[:min(len(a.Workflows), SetMaxWorkflows.Get(t.u.e.o.Config, instance))] {
		if !nameOK.MatchString(d.Name) {
			continue
		}
		if err := t.exec(`INSERT OR IGNORE INTO versions (deployment, name, retries, timeout) VALUES (?, ?, ?, ?)`, deployment, d.Name, d.Retries, d.TimeoutMs); err != nil {
			return err
		}
	}
	if problem != "" {
		return nil
	}
	l, err := schedules(t.ctx, t)
	if err != nil {
		return err
	}
	had := map[[3]string]planned{}
	for _, x := range l {
		if x.service == service {
			had[[3]string{x.name, x.cron, x.tz}] = x
		}
	}
	for _, table := range []string{"definitions", "triggers"} {
		if err := t.exec(`DELETE FROM `+table+` WHERE service = ?`, service); err != nil {
			return err
		}
	}
	for _, d := range a.Workflows {
		if err := t.exec(`INSERT INTO definitions (service, name, retries, timeout, limits) VALUES (?, ?, ?, ?, ?)`, service, d.Name, d.Retries, d.TimeoutMs, d.text()); err != nil {
			return err
		}
		for _, x := range d.On {
			var next sql.NullInt64
			was := had[[3]string{d.Name, x.Cron, x.Timezone}]
			if x.Cron != "" {
				sc, err := schedule(x.Cron, x.Timezone)
				if err != nil {
					return err
				}
				if next = sc.after(t.now); was.next.Valid && was.next.Int64 < next.Int64 {
					next = was.next // a deploy does not skip one that is late
				}
			}
			if err := t.exec(`INSERT INTO triggers (service, name, event, cron, tz, queue, webhook, next, run) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
				service, d.Name, x.Event, x.Cron, x.Timezone, x.Queue, x.Webhook, next, was.run); err != nil {
				return err
			}
		}
	}
	return t.toServeAll(service) // its limits may be others now
}
