package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/oxums/kild/core/projdb"
)

// Versions (D434). A run goes on in the version of the app it began in. When
// that one is replaced, core/deploy asks here whether a run still needs it
// (Keep), again and again, and keeps it asleep for as long as the answer is
// yes. Only a run that a person has to decide about does not keep its version
// forever. Nothing is written to the runs of a version that ends: they learn it
// when they go on (Apps.GoesOn, gone).

// ErrVersionGone: the version a run began in does not run any more, and the current one has other code.
var ErrVersionGone = errors.New("the version of the app does not run any more")

// Version is a deployment that was replaced. Into is the one that runs now, if both have the same code.
type Version struct{ Service, Deployment, Into string }

// Keep says which of these versions of an environment have to stay, by deployment. The runs of one
// whose code runs in another deployment now go on in that one, and need it no more.
func (e *Engine) Keep(ctx context.Context, project, env string, l []Version) (map[string]bool, error) {
	need := map[string]bool{}
	u := e.have(project, env)
	there := u != nil && e.o.DB.Exists(project, u.file)
	var ids []string
	for _, v := range l {
		if v.Into == "" {
			ids = append(ids, v.Deployment)
		} else if there {
			if err := u.rebind(v.Service, v.Deployment, v.Into); err != nil {
				return nil, err
			}
		}
	}
	if len(ids) == 0 {
		return need, nil
	}
	// The runs that were in a damaged file may come back (workflowsDamaged in core/api says how), and then need their versions.
	if at, err := e.o.DB.Damaged(project, fileOf(env)); err != nil {
		return nil, err
	} else if !at.IsZero() && e.o.Now().Sub(at) < e.at(project, env).limits().versionAge {
		for _, id := range ids {
			need[id] = true
		}
		return need, nil
	}
	if !there {
		return need, nil // no run was ever started here
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	now, lim := e.o.Now().UnixMilli(), u.limits()
	err = u.read(ctx, func(q projdb.Querier) error {
		doubt, err := ahead(ctx, q, now) // the clock is wrong, so nothing is old
		if err != nil {
			return err
		}
		// One step through the index for each version and status, however many runs there are.
		rows, err := q.QueryContext(ctx, `WITH s (status) AS (VALUES ('running'), ('waiting'), ('paused'), ('stopped'))
		  SELECT v.value, s.status, (SELECT max(updated) FROM runs r WHERE r.ended IS NULL AND r.deployment <> '' AND r.deployment = v.value AND r.status = s.status)
		  FROM json_each(?) v, s`, string(list))
		return each(rows, err, func() error {
			var id string
			var st Status
			var last sql.NullInt64
			if err := rows.Scan(&id, &st, &last); err != nil || !last.Valid {
				return err
			}
			if doubt || st == Running || st == Waiting && lim.keepWaiting || now-last.Int64 < lim.versionAge.Milliseconds() {
				need[id] = true
			}
			return nil
		})
	})
	if errors.Is(err, sql.ErrNoRows) { // the environment was deleted meanwhile
		err = nil
	}
	return need, err
}

// rebind takes all runs of a version to another one that has the same code.
func (u *unit) rebind(service, was, now string) error {
	for more := true; more; {
		if err := u.write(func(t *tx) error {
			ids, err := t.oldest(`SELECT id, bytes FROM runs WHERE deployment = ? AND deployment <> '' AND ended IS NULL LIMIT ?`, was, mostRuns)
			if more = len(ids) > 0; err != nil || !more {
				return err
			}
			for _, id := range ids {
				t.changed[fmt.Sprintf("%s", id)] = struct{}{}
			}
			if err := t.exec(`UPDATE todo SET lane = ? WHERE lane <> '' AND run IN `+in(len(ids)), append([]any{rowLane(service, now)}, ids...)...); err != nil {
				return err
			}
			if err := t.exec(`INSERT OR IGNORE INTO versions SELECT ?, name, retries, timeout FROM versions WHERE deployment = ?`, now, was); err != nil { // before it was asked itself
				return err
			}
			return t.exec(`UPDATE runs SET deployment = ? WHERE id IN `+in(len(ids)), append([]any{now}, ids...)...)
		}); err != nil {
			return err
		}
	}
	return nil
}

// dropVersions forgets the workflows of versions that serve no more and have no run left.
func (t *tx) dropVersions() error {
	return t.exec(`DELETE FROM versions WHERE deployment NOT IN (SELECT deployment FROM apps)
	    AND NOT EXISTS (SELECT 1 FROM runs WHERE deployment = versions.deployment AND deployment <> '' AND ended IS NULL)`)
}

const goneReason = "This run began in a version of the app that does not run any more. Move it to the current version: its finished steps stay done, and it stops again if the code asks for other ones. Or run it again from the start."

// gone is for a run whose version does not run any more. It stops, or goes on in the current one, where its
// function is asked first: so the steps are compared before any of them runs.
func (t *tx) gone(id string, h head, move bool) error {
	r, err := t.run(id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Gen != h.gen || r.Deployment != h.deployment || r.Status != Running && r.Status != Waiting) {
		return nil
	}
	if err != nil {
		return err
	}
	if move {
		t.move(r, 0)
		if err := t.undoAgain(r); err != nil {
			return err
		}
		return t.save(r)
	}
	if r.back() != nil {
		return t.stop(r, "This run is being undone, and it began in a version of the app that does not run any more. Move it to the current version to go on, or cancel it to leave what is not undone yet as it is.")
	}
	return t.stop(r, goneReason) // where it began is kept: continuing it works when that version is back
}

// giveUp stops what is due in a version that was replaced and does not start any more.
func (u *unit) giveUp(lane, why string, after time.Duration) error {
	reason := fmt.Sprintf("The version of the app this run began in could not be reached for %s (workflows.stuck.after), so Kild does not try any longer. %s. Continue the run to try again, or move it to the current version.",
		after, strings.TrimSuffix(why, "."))
	for more := true; more; {
		if err := u.write(func(t *tx) error {
			due, err := items(t.ctx, t, `SELECT DISTINCT run, 0 FROM todo WHERE lane = ? AND due <= ? LIMIT ?`, lane, t.now, actBatch)
			more = len(due) > 0
			if err != nil {
				return err
			}
			for _, x := range due {
				if err := t.try(x.run, func() error {
					r, err := t.run(x.run)
					if err != nil {
						return err
					}
					return t.stop(r, reason)
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
