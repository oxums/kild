package analytics

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

var (
	SetRecountPage = config.NewInt("analytics.recount.page", 2000,
		config.Desc("Recount page size", "Access lines a recount reads from the log store per request."),
		config.Range(100, 100_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetPreviewMaxLines = config.NewInt("analytics.preview.max_lines", 200_000,
		config.Desc("Filter preview lines", "Most recent access lines a filter preview reads. Past this it answers for the lines read and says so."),
		config.Range(1_000, 10_000_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
	SetPreviewWindow = config.NewDuration("analytics.preview.window", 7*24*time.Hour,
		config.Desc("Filter preview window", "How far back a filter preview looks (\"would have filtered 12% of the last 7 days\")."),
		config.UnitOf("ms"), config.Range(3_600_000, 90*86_400_000), inst, config.IsAdvanced(), config.GroupOf("Analytics"))
)

// Recount states.
const (
	RecountRunning = "running"
	RecountDone    = "done"
	RecountFailed  = "failed"
)

// ErrRecountRunning: one recount per service at a time.
var ErrRecountRunning = errors.New("a recount of this service is already running")

// ErrNoLogs: there is no log store to read raw lines from.
var ErrNoLogs = errors.New("no telemetry store is serving, so there are no raw HTTP logs to read; add or start an o/* component in Settings › Components")

// RecountState is a service's last recount.
type RecountState struct {
	State    string    `json:"state" enum:"running,done,failed"`
	From     time.Time `json:"from" doc:"The first hour rewritten: the oldest the raw logs still hold."`
	Until    time.Time `json:"until" doc:"The hour the recount began in, not rewritten: it is still being counted live."`
	Cursor   time.Time `json:"cursor" doc:"The next hour to rewrite; an interrupted recount resumes here."`
	Done     int       `json:"done" doc:"Hours rewritten."`
	Total    int       `json:"total"`
	By       string    `json:"by,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	Error    string    `json:"error,omitempty"`
}

func stateOf(state string, first, until, cursor, started, finished int64, by, errMsg string) *RecountState {
	st := &RecountState{State: state, From: time.Unix(first, 0).UTC(), Until: time.Unix(until, 0).UTC(), Cursor: time.Unix(cursor, 0).UTC(),
		Done: int((cursor - first) / 3600), Total: int((until - first) / 3600), By: by, Started: time.UnixMilli(started).UTC(), Error: errMsg}
	if finished > 0 {
		st.Finished = time.UnixMilli(finished).UTC()
	}
	return st
}

// Recounted is told a recount moved (each hour, and at the end). Set before Run; must not block.
type Recounted func(project, env, service string, st *RecountState)

// SetRecounted sets the progress callback.
func (e *Engine) SetRecounted(f Recounted) { e.recounted = f }

func (e *Engine) baseCtx() context.Context {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runCtx != nil {
		return e.runCtx
	}
	return context.Background()
}

// Recount rebuilds a service's hours from the raw HTTP logs still kept, with
// its filters as they are now. It rewrites only hours before the current
// one (the current hour is being counted live) and starts at the first whole
// hour the logs hold. It runs in the background, one hour per write, with
// its cursor saved in the same write, so an interrupted recount resumes.
func (e *Engine) Recount(ctx context.Context, project, env, service, by string) (*RecountState, error) {
	e.mu.Lock()
	_, busy := e.recounts[service]
	e.mu.Unlock()
	if busy {
		return nil, ErrRecountRunning
	}
	logs, ok := e.logs()
	if !ok {
		return nil, ErrNoLogs
	}
	res, err := logs.SearchLogs(ctx, &telemetryv1.SearchLogsRequest{Query: logQuery(service), Ascending: true, Limit: 1})
	if err != nil {
		return nil, fmt.Errorf("reading the oldest HTTP log line failed: %w; check the telemetry store in Settings › Components", err)
	}
	now := e.o.now()
	until := hourOf(now)
	first := until
	if len(res.Records) > 0 {
		t := time.UnixMilli(res.Records[0].TimeMs).UTC()
		first = hourOf(t)
		if t.Unix() != first { // the oldest hour is partly gone from the logs: keep its rollup
			first += 3600
		}
	}
	first = min(first, until)
	started := now.UnixMilli()
	state := RecountRunning
	if first >= until {
		state = RecountDone
	}
	if err := e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO recounts (service, env, state, cursor, first, until, by, started, finished, error) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
			service, env, state, first, first, until, by, started, map[bool]int64{true: started}[state == RecountDone])
		return err
	}); err != nil {
		return nil, err
	}
	st := stateOf(state, first, until, first, started, 0, by, "")
	if state == RecountRunning {
		e.startRecount(project, env, service, first, first, until, started, by)
	}
	return st, nil
}

func (e *Engine) logs() (Logs, bool) {
	if e.o.Logs == nil {
		return nil, false
	}
	return e.o.Logs()
}

func logQuery(service string) string { return "service=" + service + ` stream="http"` }

func (e *Engine) startRecount(project, env, service string, first, cursor, until, started int64, by string) {
	ctx, cancel := context.WithCancel(e.baseCtx())
	e.mu.Lock()
	if _, busy := e.recounts[service]; busy {
		e.mu.Unlock()
		cancel()
		return
	}
	e.recounts[service] = cancel
	e.mu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer cancel()
		e.runRecount(ctx, project, env, service, first, cursor, until, started, by)
		e.mu.Lock()
		delete(e.recounts, service)
		e.mu.Unlock()
	}()
}

func (e *Engine) cancelRecount(service string) {
	e.mu.Lock()
	cancel := e.recounts[service]
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// resumeRecounts restarts every recount left running (a restart, a crash).
func (e *Engine) resumeRecounts(ctx context.Context) {
	if e.o.DB == nil {
		return
	}
	for _, p := range e.o.DB.Projects(File) {
		type row struct {
			service, env, by              string
			first, cursor, until, started int64
		}
		var rows []row
		err := e.o.DB.Read(ctx, p, File, func(q projdb.Querier) error {
			rs, err := q.QueryContext(ctx, `SELECT service, env, by, first, cursor, until, started FROM recounts WHERE state = ?`, RecountRunning)
			if err != nil {
				return err
			}
			defer func() { _ = rs.Close() }() // read errors surface through rs.Err
			for rs.Next() {
				var r row
				if err := rs.Scan(&r.service, &r.env, &r.by, &r.first, &r.cursor, &r.until, &r.started); err != nil {
					return err
				}
				rows = append(rows, r)
			}
			return rs.Err()
		})
		if err != nil {
			e.o.Log.Warn("analytics: reading interrupted recounts failed", "project", p, "err", err)
			continue
		}
		for _, r := range rows {
			e.startRecount(p, r.env, r.service, r.first, r.cursor, r.until, r.started, r.by)
		}
	}
}

// runRecount rewrites hours [cursor, until) one at a time.
// shortcut: visitors of a day split by an interruption are hashed with two salts, so that day may count some visitors twice; recount again to fix it.
func (e *Engine) runRecount(ctx context.Context, project, env, service string, first, cursor, until, started int64, by string) {
	fail := func(err error) {
		msg := fmt.Sprintf("the recount stopped at %s UTC: %v; start it again to resume there", time.Unix(cursor, 0).UTC().Format("2006-01-02 15:04"), err)
		wctx := context.WithoutCancel(ctx)
		_ = e.o.DB.Write(wctx, project, File, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(wctx, `UPDATE recounts SET state = ?, error = ?, finished = ? WHERE service = ?`, RecountFailed, msg, e.o.now().UnixMilli(), service)
			return err
		})
		e.progress(project, env, service, first, RecountFailed, cursor, until, started, by, msg)
	}
	cm := &cachedMatcher{}
	{
		c := e.matcher(ctx, project, env, service) // today's filters and settings
		*cm = *c
		if !cm.ok {
			fail(errors.New("the service is unknown or analytics is off for it"))
			return
		}
	}
	salts := map[int64][]byte{} // this recount's own salts, one per day, never stored
	geo := e.geo()
	for ; cursor < until; cursor += 3600 {
		if ctx.Err() != nil {
			return // shutdown or cancel: stays running, resumed at the cursor
		}
		logs, ok := e.logs()
		if !ok {
			fail(ErrNoLogs)
			return
		}
		a := newAgg(env)
		page := ""
		for {
			res, err := logs.SearchLogs(ctx, &telemetryv1.SearchLogsRequest{Query: logQuery(service), StartMs: cursor * 1000, EndMs: (cursor + 3600) * 1000,
				Ascending: true, Limit: uint32(SetRecountPage.Get(e.o.Config, config.Instance)), Cursor: page})
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				fail(fmt.Errorf("reading the HTTP logs failed: %w", err))
				return
			}
			for _, r := range res.Records {
				l, ok := LineFromRecord(r)
				if !ok {
					continue
				}
				day := dayOf(l.Time)
				count(a, l, cm, geo, func() []byte {
					if salts[day] == nil {
						s := make([]byte, 32)
						_, _ = rand.Read(s) // crypto/rand never fails on supported platforms
						salts[day] = s
					}
					return salts[day]
				})
			}
			if page = res.NextCursor; page == "" {
				break
			}
		}
		k := aggKey{project, service, cursor}
		next := cursor + 3600
		err := e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
			if err := writeAgg(ctx, tx, k, a); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE recounts SET cursor = ? WHERE service = ?`, next, service)
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fail(err)
			return
		}
		e.forget(func(x aggKey) bool { return x == k }) // a late live line reloads the rewritten hour
		e.progress(project, env, service, first, RecountRunning, next, until, started, by, "")
	}
	err := e.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE recounts SET state = ?, finished = ? WHERE service = ?`, RecountDone, e.o.now().UnixMilli(), service)
		return err
	})
	if err == nil {
		e.progress(project, env, service, first, RecountDone, until, until, started, by, "")
	}
}

func (e *Engine) progress(project, env, service string, first int64, state string, cursor, until, started int64, by, msg string) {
	if e.recounted == nil {
		return
	}
	var finished int64
	if state != RecountRunning {
		finished = e.o.now().UnixMilli()
	}
	e.recounted(project, env, service, stateOf(state, first, until, cursor, started, finished, by, msg))
}

// recountState reads a service's last recount (nil: never).
func recountState(ctx context.Context, q projdb.Querier, service string) (*RecountState, error) {
	var state, by, msg string
	var first, until, cursor, started, finished int64
	err := q.QueryRowContext(ctx, `SELECT state, first, until, cursor, started, finished, by, error FROM recounts WHERE service = ?`, service).
		Scan(&state, &first, &until, &cursor, &started, &finished, &by, &msg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return stateOf(state, first, until, cursor, started, finished, by, msg), nil
}
