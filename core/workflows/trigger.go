package workflows

// What starts a workflow from outside, besides events and schedules (D382): the messages of a queue, read here, and
// calls of a webhook, which the server takes in and checks with what is in webhook.go.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
	"github.com/oxums/kild/core/queue"
)

// The names of the events with which such a run begins.
const (
	OnQueue   = "queue"
	OnWebhook = "webhook"
)

// schema5: the key has the two new columns, or a workflow could not have two queues.
const schema5 = `
CREATE TABLE triggers5 (
  service TEXT NOT NULL, name TEXT NOT NULL,
  event TEXT NOT NULL, cron TEXT NOT NULL, tz TEXT NOT NULL, queue TEXT NOT NULL,
  webhook TEXT NOT NULL,      -- how its calls are checked
  next INTEGER,
  run TEXT NOT NULL,          -- the last one that the schedule started
  PRIMARY KEY (service, name, event, cron, tz, queue, webhook)
) STRICT, WITHOUT ROWID;
INSERT INTO triggers5 SELECT service, name, event, cron, tz, '', '', next, run FROM triggers;
DROP TABLE triggers;
ALTER TABLE triggers5 RENAME TO triggers;
CREATE INDEX triggers_event ON triggers (event) WHERE event <> '';
CREATE INDEX triggers_next ON triggers (next) WHERE next IS NOT NULL;
CREATE INDEX triggers_queue ON triggers (queue) WHERE queue <> '';
`

func (x *Trigger) check(workflow string) error {
	kinds := 0
	for _, s := range []string{x.Event, x.Cron, x.Queue, x.Webhook} {
		if s != "" {
			kinds++
		}
	}
	if kinds != 1 {
		return fmt.Errorf("a trigger of workflow `%s` has to be one of these: an event, a schedule, a queue or a webhook. If its code is right, its SDK is newer than this Kild: update Kild", workflow)
	}
	switch {
	case x.Event != "":
		if !eventOK.MatchString(x.Event) {
			return fmt.Errorf("workflow `%s` waits for the event %q, which is no usable name: letters, digits and . _ : / -, at most 200", workflow, Excerpt([]byte(x.Event), 100))
		}
	case x.Cron != "":
		if _, err := schedule(x.Cron, x.Timezone); err != nil {
			return fmt.Errorf("workflow `%s`: %w", workflow, err)
		}
	case x.Queue != "":
		if queue.ValidName(x.Queue) != nil {
			return fmt.Errorf("workflow `%s` reads the queue %q, which is no usable name: 1 to 63 lowercase letters, digits, dots, dashes and underscores", workflow, Excerpt([]byte(x.Queue), 100))
		}
	case !slices.Contains(HookKinds, x.Webhook):
		return fmt.Errorf("workflow `%s` has a webhook that is checked as %q, which this Kild does not know. It knows %s. If the code is right, update Kild", workflow, Excerpt([]byte(x.Webhook), 40), strings.Join(HookKinds, ", "))
	}
	return nil
}

// ---- queues ----

// readQueues has a reader for each queue that starts a workflow, and no others. Only the loop calls it.
func (u *unit) readQueues(names []string) {
	for name, stop := range u.readers {
		if !slices.Contains(names, name) {
			stop()
			delete(u.readers, name)
		}
	}
	for _, name := range names {
		if u.readers[name] != nil || u.e.o.Queue == nil {
			continue
		}
		ctx, stop := context.WithCancel(u.e.calls)
		if u.readers == nil {
			u.readers = map[string]context.CancelFunc{}
		}
		u.readers[name] = stop
		u.e.wg.Add(1)
		go func() {
			defer u.e.wg.Done()
			defer u.works("queue " + name) // what it could not do is no problem any more
			u.readQueue(ctx, name)
		}()
	}
}

// queueWait is for one question to a queue. One on another server may not answer at all, and Kild has to be able to stop.
const queueWait = 10 * time.Second

// readQueue starts runs with the messages of a queue until ctx ends. A message leaves the queue once its runs are
// stored, and its id is their key: one that is delivered again starts nothing. None is taken while there is no room
// for its runs, because every delivery uses up one of its attempts. For the same reason what was taken is worked off
// also when ctx ends.
func (u *unit) readQueue(ctx context.Context, name string) {
	o, q, source := &u.e.o, queue.Scoped(u.env, name), "queue "+name
	doing := "starting runs with the messages of a queue"
	nap := func(d time.Duration, wake <-chan struct{}) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-wake:
		case <-t.C:
		}
	}
	// ask is for a question whose answer counts also when ctx ends.
	ask := func(hidden time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), min(hidden, queueWait))
	}
	for ctx.Err() == nil {
		chain := o.Chain(u.project, u.env)
		poll, hidden := queue.SetPoll.Get(o.Config, instance), queue.SetVisibility.Get(o.Config, chain)
		wait := o.Queue.Wait(q)
		n, err := u.takes(ctx, name, SetQueueBatch.Get(o.Config, chain))
		var msgs []queue.Message
		if err == nil && ctx.Err() == nil {
			c, done := ask(hidden)
			msgs, err = o.Queue.Receive(c, q, n, hidden)
			done()
		}
		if ctx.Err() != nil && len(msgs) == 0 {
			return
		}
		if errors.As(err, new(lineFull)) { // as it should be, and nothing for the log
			u.says(source, fmt.Errorf("the messages of queue `%s` wait: %w", name, err))
			nap(max(poll, second*time.Millisecond), nil)
			continue
		}
		if err != nil {
			u.fails(source, doing, fmt.Errorf("the messages of queue `%s` wait: %w", name, err))
			nap(max(poll, second*time.Millisecond), nil)
			continue
		}
		if u.works(source); len(msgs) == 0 {
			nap(poll, wait)
			continue
		}
		why, err := u.take(name, msgs)
		for err != nil && !errors.Is(err, errNobody) { // the disk: they stay hidden, and use up no attempt
			u.fails(source, doing, fmt.Errorf("the messages of queue `%s` wait: %w", name, err))
			if nap(min(soon, hidden/3), nil); ctx.Err() != nil {
				break
			}
			c, done := ask(hidden)
			held, lost := o.Queue.Extend(c, q, msgs, hidden)
			if done(); lost == nil && held == 0 {
				break // they were delivered again
			}
			if why, err = u.take(name, msgs); err == nil {
				u.works(source)
			}
		}
		for i, m := range msgs {
			settle, done := ask(hidden)
			no := ""
			if err != nil {
				no = upper(err.Error())
			} else {
				no = why[i]
			}
			if no == "" {
				err := o.Queue.Ack(settle, q, m)
				if done(); err != nil && !queue.IsLost(err) { // it comes again, and finds its runs
					u.trouble("taking a message out of its queue", err)
				}
				continue
			}
			err := o.Queue.Nack(settle, q, m, queue.Backoff(queue.SetRetryBase.Get(o.Config, chain), queue.SetRetryMax.Get(o.Config, chain), m.Attempts), no)
			if done(); err != nil && !queue.IsLost(err) {
				u.trouble("giving a message back to its queue", err)
			}
		}
	}
}

// lineFull is why no message is taken for now.
type lineFull string

func (r lineFull) Error() string { return string(r) }

// takes is how many messages of a queue there is room for, at most n. With room for none, the error says why. Where no
// limit holds runs back, those that have not begun count: a queue is a better place for a million messages than a file
// of runs, which nobody can take out again.
func (u *unit) takes(ctx context.Context, name string, n int) (int, error) {
	full, most := "", u.limits().maxWaiting
	var tight bool
	err := u.read(ctx, func(q projdb.Querier) error {
		// The lane of a service itself has the runs that are in no version yet.
		rows, err := q.QueryContext(ctx, `SELECT d.name, d.limits, (SELECT count(*) FROM turns t WHERE t.service = d.service AND t.name = d.name AND t.state = 'waits'),
		      (SELECT count(*) FROM (SELECT 1 FROM todo WHERE lane = d.service LIMIT ?))
		    FROM triggers x JOIN definitions d ON d.service = x.service AND d.name = x.name WHERE x.queue = ?`, most, name)
		if err := each(rows, err, func() error {
			var workflow, limits string
			var waiting, fresh int
			if err := rows.Scan(&workflow, &limits, &waiting, &fresh); err != nil {
				return err
			}
			r, err := readRules(limits)
			if err != nil {
				return err
			}
			if r != nil && (r.Limit.waits() != nil || r.Rate.waits() != nil) {
				if n = min(n, max(0, most-waiting)); n == 0 && full == "" {
					full = fmt.Sprintf("%d runs of workflow `%s` wait for their turn already, and that is the most (workflows.limit.max_waiting). They go on by themselves when some of these are done. Raise the workflow's limit in the code, or cancel runs nobody needs", most, workflow)
				}
			}
			if n = min(n, max(0, most-fresh)); n == 0 && full == "" {
				full = fmt.Sprintf("%d runs of the app of workflow `%s` have not begun yet, and that is the most (workflows.limit.max_waiting). They go on by themselves when some of these have. Give the app more replicas or a higher workflows.service.concurrency, or cancel runs nobody needs", most, workflow)
			}
			return nil
		}); err != nil {
			return err
		}
		used, line, limit, err := usedOf(ctx, q, u.e.o.Config)
		tight = limit > 0 && used >= line
		return err
	})
	if err == nil && tight {
		err = u.write((*tx).room) // makes some, if it can
	}
	if err == nil && full != "" {
		err = lineFull(full)
	}
	return n, err
}

// errNobody: since the message was received, its workflow was removed or its environment paused.
var errNobody = errors.New("no workflow takes it at the moment")

// take starts the runs of these messages, all in one transaction. why says for each what is wrong with it, or nothing.
func (u *unit) take(name string, msgs []queue.Message) (why []string, err error) {
	err = u.write(func(t *tx) error {
		why = make([]string, len(msgs))
		if held, err := t.paused(); held || err != nil {
			return cmp.Or(err, errNobody)
		}
		var to [][2]string
		rows, err := t.QueryContext(t.ctx, `SELECT service, name FROM triggers WHERE queue = ? ORDER BY service, name`, name)
		if err := each(rows, err, func() error {
			var x [2]string
			err := rows.Scan(&x[0], &x[1])
			to = append(to, x)
			return err
		}); err != nil {
			return err
		}
		if len(to) == 0 {
			return errNobody
		}
		for i, m := range msgs {
			data := json.RawMessage(m.Body)
			if !json.Valid(data) {
				if data, err = json.Marshal(m.Body); err != nil {
					return err
				}
			}
			ev := Event{ID: m.ID, Name: OnQueue, Queue: name, Data: data, At: m.CreatedAt.UTC()}
			switch err := t.part(func() error { // for all of its workflows or for none
				if err := u.checkData(data); err != nil {
					return err
				}
				for _, x := range to {
					if _, _, err := t.start(begin{Service: x[0], Name: x[1], Key: OnQueue + ":" + name + ":" + m.ID, After: -1, Event: ev}); err != nil {
						return err
					}
				}
				return nil
			}); {
			case passing(err):
				return err
			case err != nil:
				why[i] = upper(asked(err).Error())
			}
		}
		return nil
	})
	return why, err
}

// part does one of several things of a transaction. If fn fails, only what it did is taken back.
func (t *tx) part(fn func() error) error {
	marks := len(t.marks)
	if err := t.exec(`SAVEPOINT part`); err != nil {
		return err
	}
	err := fn()
	switch {
	case err == nil:
		return t.exec(`RELEASE part`)
	case passing(err):
		return err // the whole transaction is done again
	}
	t.marks = t.marks[:marks]
	return errors.Join(err, t.exec(`ROLLBACK TO part`), t.exec(`RELEASE part`))
}

// queuesOf are the queues whose messages start a workflow.
func queuesOf(ctx context.Context, q projdb.Querier) (names []string, err error) {
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT queue FROM triggers WHERE queue <> ''`)
	err = each(rows, err, func() error {
		var name string
		err := rows.Scan(&name)
		names = append(names, name)
		return err
	})
	return names, err
}

// ---- webhooks ----

// Webhook is how the calls of a workflow's webhook are checked, in the version that serves. ErrNotFound: it has none.
func (e *Engine) Webhook(ctx context.Context, project, env, service, name string) (kind string, err error) {
	if !SetEnabled.Get(e.o.Config, instance) {
		return "", ErrOff
	}
	err = e.have(project, env).read(ctx, func(q projdb.Querier) error {
		return q.QueryRowContext(ctx, `SELECT webhook FROM triggers WHERE service = ? AND name = ? AND webhook <> ''`, service, name).Scan(&kind)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: the workflow `%s` has no webhook in the version that runs", ErrNotFound, name)
	}
	return kind, err
}

// Touch tells open pages to load an environment's workflows again: something that is not stored with them changed.
func (e *Engine) Touch(project, env string) {
	if u := e.have(project, env); u != nil {
		u.tell(map[string]struct{}{"": {}})
	}
}
