package issues

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/projdb"
)

// File is the projdb file of a project's errors: nothing of them is in the
// system database.
const File = "issues"

func init() {
	projdb.Register(projdb.Schema{Name: File, Migrations: []string{
		// 1. Times are unix milliseconds, hours unix hours.
		`CREATE TABLE issues (
			id       TEXT PRIMARY KEY,
			service  TEXT NOT NULL,
			env      TEXT NOT NULL,
			rules    INTEGER NOT NULL,            -- the version of the grouping rules that made it
			other    INTEGER NOT NULL DEFAULT 0,  -- 1: "Other errors", past issues.new.max_per_hour
			language TEXT NOT NULL DEFAULT '',
			type     TEXT NOT NULL,
			message  TEXT NOT NULL,
			fn       TEXT NOT NULL DEFAULT '',    -- where in the app it came from, newest seen
			file     TEXT NOT NULL DEFAULT '',
			line     INTEGER NOT NULL DEFAULT 0,
			status   TEXT NOT NULL DEFAULT 'open',
			made     INTEGER NOT NULL,            -- when the row was
			first_at INTEGER NOT NULL,
			last_at  INTEGER NOT NULL,
			n        INTEGER NOT NULL DEFAULT 0,
			first_dep TEXT NOT NULL DEFAULT '',
			last_dep  TEXT NOT NULL DEFAULT '',
			resolved_at   INTEGER NOT NULL DEFAULT 0,
			resolved_dep  TEXT NOT NULL DEFAULT '',  -- only a deployment made after this one opens it again
			resolved_made INTEGER NOT NULL DEFAULT 0,
			ignore_until  INTEGER NOT NULL DEFAULT 0,
			ignore_n      INTEGER NOT NULL DEFAULT 0, -- ignored until n reaches this
			back_at  INTEGER NOT NULL DEFAULT 0,      -- when it returned after it was resolved
			back_dep TEXT NOT NULL DEFAULT '',
			spike_at INTEGER NOT NULL DEFAULT 0,
			assignee TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX issues_last ON issues (last_at);
		CREATE INDEX issues_service ON issues (service, made);
		CREATE INDEX issues_first ON issues (first_dep);
		CREATE INDEX issues_back ON issues (back_dep);
		CREATE TABLE prints ( -- which issue a fingerprint is, or how many frames to look at instead
			service TEXT NOT NULL,
			fp      TEXT NOT NULL,
			issue   TEXT NOT NULL DEFAULT '',
			frames  INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (service, fp)
		) WITHOUT ROWID;
		CREATE INDEX prints_issue ON prints (issue);
		CREATE TABLE hours (
			issue TEXT NOT NULL,
			hour  INTEGER NOT NULL,
			n     INTEGER NOT NULL,
			PRIMARY KEY (issue, hour)
		) WITHOUT ROWID;
		CREATE INDEX hours_hour ON hours (hour);
		CREATE TABLE events (
			id      INTEGER PRIMARY KEY AUTOINCREMENT,
			issue   TEXT NOT NULL,
			at      INTEGER NOT NULL,
			dep     TEXT NOT NULL DEFAULT '',
			replica TEXT NOT NULL DEFAULT '',
			stream  TEXT NOT NULL DEFAULT '',
			seq     INTEGER NOT NULL DEFAULT 0, -- of its first log line
			trace   TEXT NOT NULL DEFAULT '',
			span    TEXT NOT NULL DEFAULT '',
			mixed   INTEGER NOT NULL DEFAULT 0,
			text    TEXT NOT NULL
		);
		CREATE INDEX events_issue ON events (issue, id);
		CREATE TABLE deployments (
			issue    TEXT NOT NULL,
			dep      TEXT NOT NULL,
			first_at INTEGER NOT NULL,
			last_at  INTEGER NOT NULL,
			n        INTEGER NOT NULL,
			PRIMARY KEY (issue, dep)
		) WITHOUT ROWID;
		CREATE INDEX deployments_dep ON deployments (dep);`,
		// 2. Errors that SDKs send, and source maps (D384).
		`ALTER TABLE issues ADD COLUMN kind TEXT NOT NULL DEFAULT ''; -- '', sdk or noise (sdk.go)
		CREATE INDEX issues_kind ON issues (service, kind, made);
		ALTER TABLE prints ADD COLUMN sdk INTEGER NOT NULL DEFAULT 0; -- 1: only how SDKs show an error of the logs. What the logs find does not follow it
		ALTER TABLE events ADD COLUMN data TEXT NOT NULL DEFAULT ''; -- what the SDK sent, as IssueReport
		CREATE TABLE maps ( -- the source map of one built file
			service TEXT NOT NULL,
			dep     TEXT NOT NULL,
			path    TEXT NOT NULL,             -- of the built file: /app/dist/assets/index-a1b2.js
			env     TEXT NOT NULL,
			base    TEXT NOT NULL,             -- its last part
			debug   TEXT NOT NULL DEFAULT '',  -- its Debug ID
			hash    TEXT NOT NULL,
			store   TEXT NOT NULL,             -- maps: a file of its own, static: one of the site's
			size    INTEGER NOT NULL,
			at      INTEGER NOT NULL,
			PRIMARY KEY (service, dep, path)
		) WITHOUT ROWID;
		CREATE INDEX maps_base ON maps (service, base);
		CREATE INDEX maps_debug ON maps (service, debug);
		CREATE INDEX maps_hash ON maps (hash);
		CREATE TABLE mapruns ( -- the deployments whose files were looked at
			service TEXT NOT NULL,
			dep     TEXT NOT NULL,
			env     TEXT NOT NULL,
			at      INTEGER NOT NULL,
			note    TEXT NOT NULL DEFAULT '',
			done    INTEGER NOT NULL DEFAULT 0, -- not looked at again
			tries   INTEGER NOT NULL DEFAULT 0, -- begun and not ended: the server went down with it
			PRIMARY KEY (service, dep)
		) WITHOUT ROWID;`,
	}})
}

// Status of an issue.
const (
	Open     = "open"
	Resolved = "resolved"
	Ignored  = "ignored"
)

// OtherTitle is the message of the entry that counts what would be too many.
const OtherTitle = "Other errors, too many kinds to list"

// Issue is one kind of error of one service.
type Issue struct {
	ID          string    `json:"id"`
	Service     string    `json:"serviceId"`
	Env         string    `json:"environmentId"`
	Other       bool      `json:"other,omitempty" doc:"This entry counts the errors past issues.new.max_per_hour, which were too many different ones to list."`
	Kind        string    `json:"kind,omitempty" enum:"sdk,noise" doc:"sdk: only SDKs reported it, the logs do not have it. noise: the service's one entry for errors of browser extensions and of scripts from other sites, ignored from the start. Absent: from the logs."`
	Language    string    `json:"language,omitempty"`
	Type        string    `json:"type,omitempty" doc:"Such as TypeError. Empty for a message without a type."`
	Message     string    `json:"message"`
	Function    string    `json:"function,omitempty" doc:"Where in the app's code it came from, as of the newest occurrence."`
	File        string    `json:"file,omitempty"`
	Line        int       `json:"line,omitempty"`
	Status      string    `json:"status" enum:"open,resolved,ignored"`
	FirstSeen   time.Time `json:"firstSeen"`
	LastSeen    time.Time `json:"lastSeen"`
	Count       int64     `json:"count"`
	ResolvedAt  time.Time `json:"resolvedAt,omitzero"`
	IgnoreUntil time.Time `json:"ignoreUntil,omitzero" doc:"Ignored until then."`
	IgnoreLeft  int64     `json:"ignoreLeft,omitempty" doc:"Ignored until it occurs this many times more."`
	ReturnedAt  time.Time `json:"returnedAt,omitzero" doc:"When it came back after it was resolved."`
	Rules       int       `json:"rules" doc:"Version of the grouping rules it was made with."`

	FirstDep, LastDep, ResolvedDep, BackDep, Assignee string `json:"-"`
}

const issueCols = `id, service, env, other, language, type, message, fn, file, line, ` + statusNow + `, first_at, last_at, n, resolved_at, resolved_dep,
	ignore_until, ignore_n, back_at, back_dep, rules, first_dep, last_dep, assignee, kind`

// statusNow: an issue ignored until a time that has passed is open, without anybody writing it.
// Each use takes the time as an argument.
const statusNow = `CASE WHEN status = 'ignored' AND ignore_until > 0 AND ignore_until <= ? THEN 'open' ELSE status END`

type scanner interface{ Scan(...any) error }

func scanIssue(r scanner) (*Issue, error) {
	i := &Issue{}
	var first, last, resolved, until, target, back int64
	err := r.Scan(&i.ID, &i.Service, &i.Env, &i.Other, &i.Language, &i.Type, &i.Message, &i.Function, &i.File, &i.Line, &i.Status, &first, &last, &i.Count,
		&resolved, &i.ResolvedDep, &until, &target, &back, &i.BackDep, &i.Rules, &i.FirstDep, &i.LastDep, &i.Assignee, &i.Kind)
	if err != nil {
		return nil, err
	}
	i.FirstSeen, i.LastSeen = at(first), at(last)
	if i.Status == Resolved {
		i.ResolvedAt = at(resolved)
	}
	if i.Status == Ignored {
		i.IgnoreUntil = at(until)
		if target > 0 {
			i.IgnoreLeft = max(target-i.Count, 1)
		}
	}
	i.ReturnedAt = at(back)
	return i, nil
}

func at(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

const hourMs = 3_600_000

// ---- writing a batch ----

// group is what one save knows of the same errors.
type group struct {
	service, env string
	tr           *IssueTrace
	base         string // the fingerprint with issues.frames
	first, last  int64
	n            int64
	hours        map[int64]int64
	deps         map[string]*depCount
	events       []event // the newest
	kind         string  // KindLog, KindSDK or KindNoise
	alias        string  // of an error the logs have too: how the SDK's looks
	unsure       bool    // it may be one that is known: it makes no entry of its own
}

type depCount struct{ first, last, n int64 }

type event struct {
	at              int64
	dep, replica    string
	stream          string
	seq             uint64
	traceID, spanID string
	mixed           bool
	text            string
	data            []byte // of an SDK
	typ, msg        string
	fn, file        string
	line            int
}

// Deployment is what the server knows of a deployment.
type Deployment struct {
	Service string
	// Made is when what it runs was first deployed: a rollback counts as the deployment it went back to.
	Made time.Time
}

// news is something worth telling, found while a batch was written.
type news struct {
	kind  string // EventNew, EventBack or EventSpike
	from  string // the kind of what caused it: KindLog or KindSDK
	issue Issue
	dep   string
	n     int64 // of the last ten minutes, for a spike
}

type writer struct {
	tx       *sql.Tx
	ctx      context.Context
	now      int64
	set      saveSettings
	deps     map[string]Deployment
	news     []news
	touched  []string
	counting bool                                          // the file is so full that errors of SDKs are only counted
	floods   map[string]*flood                             // by service and kind
	recent   func(issue string, n int64, last int64) int64 // counts the last ten minutes
}

type saveSettings struct {
	frames, newMax, keep, max int
	spikeMin, spikeFactor     int64
	spikeAgain                time.Duration
	sdkMax, share             int
}

func (w *writer) exec(q string, args ...any) error {
	_, err := w.tx.ExecContext(w.ctx, q, args...)
	return err
}

func (w *writer) num(q string, args ...any) (n int64, err error) {
	err = w.tx.QueryRowContext(w.ctx, q, args...).Scan(&n)
	return n, err
}

// find follows a group's fingerprint to its issue; "" when there is none yet,
// with the fingerprint a new one gets.
func (w *writer) find(g *group) (id, fp string, err error) {
	fp = g.base
	for range 64 { // a split asks for one frame more each time, at most issues.join.max_lines
		var frames int
		err := w.tx.QueryRowContext(w.ctx, `SELECT issue, frames FROM prints WHERE service = ? AND fp = ? AND sdk <= ?`, g.service, fp, g.kind != KindLog).Scan(&id, &frames)
		if errors.Is(err, sql.ErrNoRows) {
			return "", fp, nil
		}
		if err != nil || id != "" {
			return id, fp, err
		}
		next := fingerprint(g.tr, frames)
		if next == fp { // it has no frame that deep: the message decides
			if next = fingerprint(g.tr, -1); next == fp {
				return "", fp, nil
			}
		}
		fp = next
	}
	return "", fp, nil
}

func (w *writer) save(g *group) error {
	var id, fp string
	var err error
	if g.kind != KindNoise {
		if id, fp, err = w.find(g); err != nil {
			return err
		}
	}
	if g.n == 0 {
		return w.join(id, g)
	}
	fresh, other := false, false
	if id == "" {
		f, err := w.flood(g.service, g.kind)
		if err != nil {
			return err
		}
		if other = g.kind == KindNoise || g.unsure || f.made >= int64(w.set.newMax) || w.counting && g.kind == KindSDK; other {
			id = f.other
		}
		if id == "" {
			if err := w.room(g); err != nil {
				return err
			}
			if f, err = w.flood(g.service, g.kind); err != nil { // room may have removed some
				return err
			}
			id, fresh = domain.NewID("iss"), true
			firstDep := ""
			var firstAt int64
			for d, c := range g.deps {
				if firstAt == 0 || c.first < firstAt {
					firstDep, firstAt = d, c.first
				}
			}
			status := Open
			if g.kind == KindNoise {
				status = Ignored
			}
			if err := w.exec(`INSERT INTO issues (id, service, env, rules, other, type, message, made, first_at, last_at, first_dep, kind, status) VALUES (?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?, ?)`,
				id, g.service, g.env, Rules, other, w.now, g.first, g.last, firstDep, g.kind, status); err != nil {
				return err
			}
			if other {
				f.other = id
			} else {
				f.made++
				if err := w.exec(`INSERT INTO prints (service, fp, issue) VALUES (?, ?, ?) ON CONFLICT (service, fp) DO UPDATE SET issue = excluded.issue, frames = 0, sdk = 0`, g.service, fp, id); err != nil {
					return err
				}
			}
		}
	}
	return w.count(id, g, fresh)
}

// maxAliases is how many ways SDKs may show one error of the logs. Whoever has the key makes them up.
const maxAliases = 20

// join adds occurrences of an SDK to the issue that the logs' own made and counted.
func (w *writer) join(id string, g *group) error {
	if id == "" { // deleted within these seconds
		return nil
	}
	if !w.counting {
		if err := w.exec(`INSERT INTO prints (service, fp, issue, sdk) SELECT ?1, ?2, ?3, 1 WHERE (SELECT COUNT(*) FROM prints WHERE issue = ?3 AND sdk = 1) < ?4 ON CONFLICT (service, fp) DO NOTHING`,
			g.service, g.alias, id, maxAliases); err != nil {
			return err
		}
	}
	w.touched = append(w.touched, id)
	return w.events(id, g)
}

// events keeps the newest occurrences of an issue, those of the logs and those of SDKs apart: neither pushes the other out.
func (w *writer) events(id string, g *group) error {
	if w.counting && g.kind != KindLog {
		return nil
	}
	for _, e := range g.events {
		if err := w.exec(`INSERT INTO events (issue, at, dep, replica, stream, seq, trace, span, mixed, text, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, e.at, e.dep, e.replica, e.stream, int64(e.seq), e.traceID, e.spanID, e.mixed, e.text, string(e.data)); err != nil { //nolint:gosec // microseconds since the epoch
			return err
		}
	}
	return w.trim(id, g.kind != KindLog, w.set.keep)
}

func (w *writer) trim(id string, sdk bool, keep int) error {
	return w.exec(`DELETE FROM events WHERE issue = ?1 AND (stream = 'sdk') = ?2 AND id <= (SELECT id FROM events WHERE issue = ?1 AND (stream = 'sdk') = ?2 ORDER BY id DESC LIMIT 1 OFFSET ?3)`, id, sdk, keep)
}

// flood is how many issues a service got this hour, and its "Other errors" entry.
type flood struct {
	made  int64
	other string
}

// flood reads them once per save: a flood has a thousand errors that each ask.
func (w *writer) flood(service, kind string) (*flood, error) {
	key := service + " " + kind
	if f := w.floods[key]; f != nil {
		return f, nil
	}
	f := &flood{}
	var err error
	if f.made, err = w.num(`SELECT COUNT(*) FROM issues WHERE service = ? AND kind = ? AND made >= ? AND other = 0`, service, kind, w.now-w.now%hourMs); err != nil {
		return nil, err
	}
	err = w.tx.QueryRowContext(w.ctx, `SELECT id FROM issues WHERE service = ? AND kind = ? AND other = 1`, service, kind).Scan(&f.other)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if w.floods == nil {
		w.floods = map[string]*flood{}
	}
	w.floods[key] = f
	return f, nil
}

// room makes place for a new issue in a project that has issues.max of them. Those only SDKs reported go
// first, and one of them never takes the place of one from the logs.
func (w *writer) room(g *group) error {
	n, err := w.num(`SELECT COUNT(*) FROM issues`)
	if err != nil {
		return err
	}
	limit, where := int64(w.set.max), ``
	if g.kind != KindLog {
		logs, err := w.num(`SELECT COUNT(*) FROM issues WHERE kind = ''`)
		if err != nil {
			return err
		}
		n, limit, where = n-logs, max(min(int64(w.set.sdkMax), limit-logs), 1), `WHERE kind <> ''`
	}
	if n < limit {
		return nil
	}
	args := []any{}
	if g.kind != KindLog { // of the service that has the most: the key of one takes nothing from the others
		most, err := w.strings(`SELECT service FROM issues WHERE kind <> '' GROUP BY service ORDER BY COUNT(*) DESC, service = ? DESC LIMIT 1`, g.service)
		if err != nil {
			return err
		}
		where, args = where+` AND service = ?`, append(args, most[0])
	}
	ids, err := w.strings(`SELECT id FROM issues `+where+` ORDER BY kind = '', status <> 'resolved', assignee <> '', last_at LIMIT ?`, append(args, n-limit+max(limit/50, 1))...)
	if err != nil {
		return err
	}
	return w.remove(ids)
}

func (w *writer) strings(q string, args ...any) ([]string, error) {
	rows, err := w.tx.QueryContext(w.ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read errors surface through rows.Err
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (w *writer) remove(ids []string) error {
	w.floods = nil // what they counted may be gone
	for part := range slices.Chunk(ids, 500) {
		in, args := list(part)
		for _, q := range []string{`DELETE FROM issues WHERE id IN `, `DELETE FROM hours WHERE issue IN `, `DELETE FROM events WHERE issue IN `,
			`DELETE FROM deployments WHERE issue IN `, `DELETE FROM prints WHERE issue IN `} {
			if err := w.exec(q+in, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

func list(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")", args
}

// count adds a group to its issue, and opens it again when that is due.
func (w *writer) count(id string, g *group, fresh bool) error {
	i, err := scanIssue(w.tx.QueryRowContext(w.ctx, `SELECT `+issueCols+` FROM issues WHERE id = ?`, w.now, id))
	if err != nil {
		return err
	}
	var target, spiked, resolvedAt, resolvedMade int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT ignore_n, spike_at, resolved_at, resolved_made FROM issues WHERE id = ?`, id).Scan(&target, &spiked, &resolvedAt, &resolvedMade); err != nil {
		return err
	}
	last := g.events[len(g.events)-1]
	i.Count += g.n
	newest := g.last >= i.LastSeen.UnixMilli() || fresh
	found := g.kind == KindLog && i.Kind == KindSDK // so far only SDKs said so, which anybody can
	if g.kind == KindLog {
		i.Kind = KindLog
	}
	if newest && !i.Other && (g.kind == i.Kind) { // a stranger does not rename what the logs found
		i.Type, i.Message, i.Function, i.File, i.Line, i.Language = last.typ, last.msg, last.fn, last.file, last.line, g.tr.Language
	}
	if i.Other {
		i.Type, i.Message = "", OtherTitle
		if i.Kind == KindNoise {
			i.Message = NoiseTitle
		}
	}
	if newest {
		i.LastDep, i.LastSeen = last.dep, at(g.last)
	}
	if g.kind == KindLog || i.Kind != KindLog { // a sender's clock does not say since when the logs have it
		i.FirstSeen = at(min(i.FirstSeen.UnixMilli(), g.first))
	}

	back, backDep := i.ReturnedAt.UnixMilli(), i.BackDep
	if i.ReturnedAt.IsZero() {
		back = 0
	}
	status := i.Status
	switch {
	case i.Status == Resolved:
		// Only what was deployed after the fix can say that the error is still
		// there: old replicas print it until they stop (edge case 12), also the
		// newer ones that a rollback replaced, and so does a rollback (edge case 13).
		// Ids of deployments sort by when they were made.
		var since int64
		for dep, c := range g.deps {
			if dep == "" && g.kind != KindLog { // it may be of a page opened before the fix
				continue
			}
			d, known := w.deps[dep]
			if known && d.Made.UnixMilli() > resolvedMade && resolvedMade > 0 && dep > i.ResolvedDep || (!known || resolvedMade == 0) && c.last > resolvedAt {
				if since == 0 || c.first < since {
					since, backDep = c.first, dep
				}
				status = Open
			}
		}
		if status == Open {
			back = max(since, resolvedAt)
		}
	case i.Status == Ignored && target > 0 && i.Count >= target:
		status, backDep = Open, last.dep
	}
	if i.Kind == KindNoise {
		i.Status = status // nobody is told
	} else if status != i.Status {
		i.Status = status
		w.news = append(w.news, news{kind: EventBack, from: g.kind, issue: *i, dep: backDep})
	} else if fresh || found && i.Status == Open {
		w.news = append(w.news, news{kind: EventNew, from: g.kind, issue: *i, dep: orStr(i.FirstDep, last.dep)})
	}
	if w.recent != nil {
		ten := w.recent(id, g.n, g.last)
		if status == Open && !fresh && i.Kind != KindNoise && ten >= w.set.spikeMin && w.now-spiked >= w.set.spikeAgain.Milliseconds() {
			usual, known, err := w.usual(id, i.FirstSeen.UnixMilli())
			if err != nil {
				return err
			}
			// Ten minutes against the hour: six times as many in the same time.
			if known && float64(ten)*6 >= float64(w.set.spikeFactor)*usual {
				spiked = w.now
				w.news = append(w.news, news{kind: EventSpike, from: g.kind, issue: *i, dep: last.dep, n: ten})
			}
		}
	}
	if err := w.exec(`UPDATE issues SET n = ?, type = ?, message = ?, fn = ?, file = ?, line = ?, language = ?, first_at = ?, last_at = ?, last_dep = ?, status = ?,
		back_at = ?, back_dep = ?, spike_at = ?, kind = ? WHERE id = ?`,
		i.Count, i.Type, i.Message, i.Function, i.File, i.Line, i.Language, i.FirstSeen.UnixMilli(), i.LastSeen.UnixMilli(), i.LastDep, i.Status, back, backDep, spiked, i.Kind, id); err != nil {
		return err
	}
	if w.counting && g.kind != KindLog { // no new row: the number, and what is there already
		for h, n := range g.hours {
			if err := w.exec(`UPDATE hours SET n = n + ? WHERE issue = ? AND hour = ?`, n, id, h); err != nil {
				return err
			}
		}
		w.touched = append(w.touched, id)
		return nil
	}
	for h, n := range g.hours {
		if err := w.exec(`INSERT INTO hours (issue, hour, n) VALUES (?, ?, ?) ON CONFLICT (issue, hour) DO UPDATE SET n = n + excluded.n`, id, h, n); err != nil {
			return err
		}
	}
	for dep, c := range g.deps {
		if dep == "" {
			continue
		}
		if err := w.exec(`INSERT INTO deployments (issue, dep, first_at, last_at, n) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (issue, dep) DO UPDATE SET n = n + excluded.n, first_at = MIN(first_at, excluded.first_at), last_at = MAX(last_at, excluded.last_at)`, id, dep, c.first, c.last, c.n); err != nil {
			return err
		}
	}
	w.touched = append(w.touched, id)
	return w.events(id, g)
}

// usual is how often the issue occurred per hour over the last seven days,
// without the last hour. known is false in its first hour: nothing is usual yet.
func (w *writer) usual(id string, first int64) (perHour float64, known bool, err error) {
	hour := w.now / hourMs
	from := max(first/hourMs, hour-7*24)
	if hour-from < 1 {
		return 0, false, nil
	}
	n, err := w.num(`SELECT COALESCE(SUM(n), 0) FROM hours WHERE issue = ? AND hour >= ? AND hour < ?`, id, from, hour)
	return float64(n) / float64(hour-from), true, err
}

// ---- reading ----

// Filter selects issues. Envs is what the caller may read.
type Filter struct {
	Envs       []string
	Service    string
	Deployment string // that occurred in it
	Status     string // "": every one
	Kind       string // "log", KindSDK or KindNoise; "": every one
	Assignee   string
	Search     string
	Sort       string // "last" or "count"
	After      string
	Limit      int
}

func (f Filter) where(now int64, status bool) (string, []any) {
	in, args := list(f.Envs)
	q := `env IN ` + in
	add := func(s string, a ...any) { q, args = q+` AND `+s, append(args, a...) }
	if f.Service != "" {
		add(`service = ?`, f.Service)
	}
	if f.Deployment != "" {
		add(`id IN (SELECT issue FROM deployments WHERE dep = ?)`, f.Deployment)
	}
	if f.Kind != "" {
		add(`kind = ?`, strings.TrimPrefix(f.Kind, "log"))
	}
	if f.Assignee != "" {
		add(`assignee = ?`, f.Assignee)
	}
	if s := strings.TrimSpace(f.Search); s != "" {
		p := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
		add(`(type LIKE ? ESCAPE '\' OR message LIKE ? ESCAPE '\' OR file LIKE ? ESCAPE '\' OR fn LIKE ? ESCAPE '\')`, p, p, p, p)
	}
	if status && f.Status != "" {
		add(statusNow+` = ?`, now, f.Status)
	}
	return q, args
}

// Page is one page of issues.
type Page struct {
	Items  []*Issue
	Next   string
	Counts map[string]int64 // per status, with every other filter
}

// ErrCursor: after is not a cursor of this list.
var ErrCursor = errors.New("after is not a page of this list: leave it out to start again")

// List reads a page.
func (s *Service) List(ctx context.Context, project string, f Filter) (*Page, error) {
	p := &Page{Counts: map[string]int64{Open: 0, Resolved: 0, Ignored: 0}}
	if len(f.Envs) == 0 || !s.o.DB.Exists(project, File) {
		return p, nil
	}
	now := s.now().UnixMilli()
	col := "last_at"
	if f.Sort == "count" {
		col = "n"
	}
	err := s.o.DB.Snapshot(ctx, project, File, func(q projdb.Querier) error {
		where, args := f.where(now, false)
		rows, err := q.QueryContext(ctx, `SELECT `+statusNow+`, COUNT(*) FROM issues WHERE `+where+` GROUP BY 1`, append([]any{now}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var st string
			var n int64
			if err := rows.Scan(&st, &n); err != nil {
				_ = rows.Close() // the scan error is the one to report
				return err
			}
			p.Counts[st] = n
		}
		if err := rows.Close(); err != nil {
			return err
		}
		where, args = f.where(now, true)
		if f.After != "" {
			v, id, ok := strings.Cut(f.After, ":")
			n, err := strconv.ParseInt(v, 10, 64)
			if !ok || err != nil {
				return ErrCursor
			}
			where += ` AND (` + col + ` < ? OR ` + col + ` = ? AND id < ?)`
			args = append(args, n, n, id)
		}
		p.Items, err = issues(ctx, q, `SELECT `+issueCols+` FROM issues WHERE `+where+` ORDER BY `+col+` DESC, id DESC LIMIT ?`, append(append([]any{now}, args...), f.Limit+1)...)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(p.Items) > f.Limit {
		p.Items = p.Items[:f.Limit]
		l := p.Items[f.Limit-1]
		n := l.LastSeen.UnixMilli()
		if col == "n" {
			n = l.Count
		}
		p.Next = strconv.FormatInt(n, 10) + ":" + l.ID
	}
	return p, nil
}

func issues(ctx context.Context, q projdb.Querier, query string, args ...any) ([]*Issue, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }() // read errors surface through rows.Err
	out := []*Issue{}
	for rows.Next() {
		i, err := scanIssue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// ErrNotFound: there is no such issue in the project.
var ErrNotFound = errors.New("no such error")

// Get reads issues by id; the ones that are gone are left out.
func (s *Service) Get(ctx context.Context, project string, ids ...string) (out []*Issue, err error) {
	if len(ids) == 0 || !s.o.DB.Exists(project, File) {
		return nil, nil
	}
	in, args := list(ids)
	err = s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		out, err = issues(ctx, q, `SELECT `+issueCols+` FROM issues WHERE id IN `+in, append([]any{s.now().UnixMilli()}, args...)...)
		return err
	})
	return out, err
}

// ForDeployment reads the issues that were first seen in a deployment, or came
// back in it, most frequent first, and counts the known ones that occurred too.
func (s *Service) ForDeployment(ctx context.Context, project, dep string, limit int) (out []*Issue, known int64, err error) {
	if !s.o.DB.Exists(project, File) {
		return []*Issue{}, 0, nil
	}
	err = s.o.DB.Snapshot(ctx, project, File, func(q projdb.Querier) error {
		out, err = issues(ctx, q, `SELECT `+issueCols+` FROM issues WHERE first_dep = ? OR back_dep = ? ORDER BY n DESC, id DESC LIMIT ?`, s.now().UnixMilli(), dep, dep, limit)
		if err != nil {
			return err
		}
		return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments d JOIN issues i ON i.id = d.issue WHERE d.dep = ? AND i.first_dep <> ? AND i.back_dep <> ?`, dep, dep, dep).Scan(&known)
	})
	return out, known, err
}

// Hours reads the counts of issues per hour since from, for the charts of a page of them.
func (s *Service) Hours(ctx context.Context, project string, ids []string, from time.Time) (map[string]map[int64]int64, error) {
	out := map[string]map[int64]int64{}
	if len(ids) == 0 || !s.o.DB.Exists(project, File) {
		return out, nil
	}
	in, args := list(ids)
	err := s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT issue, hour, n FROM hours WHERE issue IN `+in+` AND hour >= ?`, append(args, from.UnixMilli()/hourMs)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var id string
			var h, n int64
			if err := rows.Scan(&id, &h, &n); err != nil {
				return err
			}
			if out[id] == nil {
				out[id] = map[int64]int64{}
			}
			out[id][h] = n
		}
		return rows.Err()
	})
	return out, err
}

// SeenIn is an issue's occurrences in one deployment.
type SeenIn struct {
	Issue, Deployment string
	First, Last       time.Time
	N                 int64
}

// Seen reads where issues occurred, newest first.
func (s *Service) Seen(ctx context.Context, project string, limit int, ids ...string) (out []SeenIn, err error) {
	if len(ids) == 0 || !s.o.DB.Exists(project, File) {
		return nil, nil
	}
	in, args := list(ids)
	err = s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT issue, dep, first_at, last_at, n FROM deployments WHERE issue IN `+in+` ORDER BY last_at DESC LIMIT ?`, append(args, limit)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var d SeenIn
			var f, l int64
			if err := rows.Scan(&d.Issue, &d.Deployment, &f, &l, &d.N); err != nil {
				return err
			}
			d.First, d.Last = at(f), at(l)
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// Occurrence is one time an error happened, with its text.
type Occurrence struct {
	ID         int64
	At         time.Time
	Deployment string
	Replica    string
	Stream     string
	Seq        uint64
	TraceID    string
	SpanID     string
	Mixed      bool
	Text       string
	Report     *IssueReport // of an SDK
}

// Events reads the newest occurrences that are kept, older than before when that is set.
func (s *Service) Events(ctx context.Context, project, issue string, before int64, limit int) (out []Occurrence, err error) {
	if !s.o.DB.Exists(project, File) {
		return nil, nil
	}
	err = s.o.DB.Read(ctx, project, File, func(q projdb.Querier) error {
		rows, err := q.QueryContext(ctx, `SELECT id, at, dep, replica, stream, seq, trace, span, mixed, text, data FROM events WHERE issue = ? AND (? = 0 OR id < ?) ORDER BY id DESC LIMIT ?`, issue, before, before, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var o Occurrence
			var ms, seq int64
			var data []byte
			if err := rows.Scan(&o.ID, &ms, &o.Deployment, &o.Replica, &o.Stream, &seq, &o.TraceID, &o.SpanID, &o.Mixed, &o.Text, &data); err != nil {
				return err
			}
			o.Report = reportOf(data)
			o.At, o.Seq = at(ms), uint64(max(seq, 0)) //nolint:gosec // not negative
			out = append(out, o)
		}
		return rows.Err()
	})
	return out, err
}

// ---- changes by people ----

// Change is what somebody decided about issues.
type Change struct {
	Status string // "": as it is
	// Resolved: only deployments made after this one open it again.
	Deployment  string
	Made        time.Time
	IgnoreUntil time.Time
	IgnoreMore  int64
	Assignee    *string // "": nobody
}

// Update changes issues of one project and returns them.
func (s *Service) Update(ctx context.Context, project string, ids []string, c Change) ([]*Issue, error) {
	now := s.now().UnixMilli()
	err := s.write(ctx, project, func(w *writer) error {
		for part := range slices.Chunk(ids, 500) {
			in, args := list(part)
			switch c.Status {
			case Open:
				if err := w.exec(`UPDATE issues SET status = 'open', ignore_until = 0, ignore_n = 0, resolved_at = 0 WHERE id IN `+in, args...); err != nil {
					return err
				}
			case Resolved:
				made := int64(0)
				if !c.Made.IsZero() {
					made = c.Made.UnixMilli()
				}
				if err := w.exec(`UPDATE issues SET status = 'resolved', resolved_at = ?, resolved_dep = ?, resolved_made = ?, ignore_until = 0, ignore_n = 0 WHERE id IN `+in,
					append([]any{now, c.Deployment, made}, args...)...); err != nil {
					return err
				}
			case Ignored:
				until := int64(0)
				if !c.IgnoreUntil.IsZero() {
					until = c.IgnoreUntil.UnixMilli()
				}
				if err := w.exec(`UPDATE issues SET status = 'ignored', resolved_at = 0, ignore_until = ?, ignore_n = CASE WHEN ? > 0 THEN n + ? ELSE 0 END WHERE id IN `+in,
					append([]any{until, c.IgnoreMore, c.IgnoreMore}, args...)...); err != nil {
					return err
				}
			}
			if c.Assignee != nil {
				if err := w.exec(`UPDATE issues SET assignee = ? WHERE id IN `+in, append([]any{*c.Assignee}, args...)...); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(project, ids)
	return s.Get(ctx, project, ids...)
}

// Delete removes issues with everything counted. One that occurs again is new.
func (s *Service) Delete(ctx context.Context, project string, ids []string) error {
	err := s.write(ctx, project, func(w *writer) error { return w.remove(ids) })
	if err == nil {
		s.changed(project, ids)
	}
	return err
}

// ErrOtherService: issues of two services are never one.
var ErrOtherService = errors.New("these errors are of different services: only errors of one service can be merged")

// Merge makes one issue of several: into takes the fingerprints, the counts
// and the occurrences of from, which are gone after it.
func (s *Service) Merge(ctx context.Context, project, into string, from []string) error {
	err := s.write(ctx, project, func(w *writer) error {
		var service string
		if err := w.tx.QueryRowContext(ctx, `SELECT service FROM issues WHERE id = ? AND other = 0`, into).Scan(&service); err != nil {
			return notFound(err)
		}
		from = slices.Clone(from)
		slices.Sort(from)
		for _, id := range slices.Compact(from) {
			if id == into {
				continue
			}
			var sv, dep, lastDep, status, kind string
			var first, last, n int64
			if err := w.tx.QueryRowContext(ctx, `SELECT service, first_dep, last_dep, first_at, last_at, n, `+statusNow+`, kind FROM issues WHERE id = ? AND other = 0`, w.now, id).Scan(&sv, &dep, &lastDep, &first, &last, &n, &status, &kind); err != nil {
				return notFound(err)
			}
			if sv != service {
				return ErrOtherService
			}
			// One of them is open, so the whole is.
			if err := w.exec(`UPDATE issues SET first_dep = CASE WHEN ?2 < first_at THEN ?3 ELSE first_dep END, first_at = MIN(first_at, ?2),
					last_dep = CASE WHEN ?4 > last_at THEN ?6 ELSE last_dep END, last_at = MAX(last_at, ?4), n = n + ?5,
					ignore_n = CASE WHEN ignore_n > 0 THEN ignore_n + ?5 ELSE 0 END, kind = CASE WHEN ?8 = '' THEN '' ELSE kind END, status = CASE WHEN ?7 = 'open' THEN 'open' ELSE status END WHERE id = ?1`,
				into, first, dep, last, n, lastDep, status, kind); err != nil {
				return err
			}
			for _, q := range []string{
				`INSERT INTO hours (issue, hour, n) SELECT ?1, hour, n FROM hours WHERE issue = ?2 ON CONFLICT (issue, hour) DO UPDATE SET n = n + excluded.n`,
				`INSERT INTO deployments (issue, dep, first_at, last_at, n) SELECT ?1, dep, first_at, last_at, n FROM deployments WHERE issue = ?2
					ON CONFLICT (issue, dep) DO UPDATE SET n = n + excluded.n, first_at = MIN(first_at, excluded.first_at), last_at = MAX(last_at, excluded.last_at)`,
				`UPDATE events SET issue = ?1 WHERE issue = ?2`,
				`UPDATE prints SET issue = ?1 WHERE issue = ?2`,
			} {
				if err := w.exec(q, into, id); err != nil {
					return err
				}
			}
			if err := w.remove([]string{id}); err != nil {
				return err
			}
		}
		keep := SetKeep.Get(s.o.Config, instance)
		return errors.Join(w.trim(into, false, keep), w.trim(into, true, keep))
	})
	if err == nil {
		s.changed(project, append(from, into))
	}
	return err
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ErrSplit: nothing is left that could tell the occurrences apart.
var ErrSplit = errors.New("nothing in these occurrences tells them apart any more: their stack traces are the same, and their messages but for numbers, ids and quoted text")

// Split answers "these are different": from now on this issue's errors are told
// apart by one more frame, and after the last one by their message too. The
// issue stays the one of its newest occurrence; what differs becomes new ones.
func (s *Service) Split(ctx context.Context, project, id string) error {
	err := s.write(ctx, project, func(w *writer) error {
		var service, text string
		var mixed bool
		var data []byte
		if err := w.tx.QueryRowContext(ctx, `SELECT service FROM issues WHERE id = ? AND other = 0`, id).Scan(&service); err != nil {
			return notFound(err)
		}
		if err := w.tx.QueryRowContext(ctx, `SELECT text, mixed, data FROM events WHERE issue = ? ORDER BY stream = 'sdk', id DESC LIMIT 1`, id).Scan(&text, &mixed, &data); err != nil {
			return notFound(err)
		}
		tr := s.TraceOf(project, Occurrence{Text: text, Report: reportOf(data)})
		if mixed { // counted without its frames (Service.found)
			tr = &IssueTrace{Exceptions: []IssueException{{Type: tr.cause().Type, Message: tr.cause().Message}}}
		}
		fps, err := w.strings(`SELECT fp FROM prints WHERE service = ? AND issue = ?`, service, id)
		if err != nil {
			return err
		}
		// How deep the issue's own fingerprint looks, found by trying.
		n := len(topFrames(tr.origin()))
		depth, found := 0, false
		for d := 1; d <= n; d++ {
			if slices.Contains(fps, fingerprint(tr, d)) {
				depth, found = d, true
				break
			}
		}
		if n == 0 || slices.Contains(fps, fingerprint(tr, -1)) {
			return ErrSplit
		}
		next := depth + 1
		if !found || next > n {
			next = -1
		}
		for _, fp := range fps {
			if err := w.exec(`UPDATE prints SET issue = '', frames = ? WHERE service = ? AND fp = ?`, next, service, fp); err != nil {
				return err
			}
		}
		return w.exec(`INSERT INTO prints (service, fp, issue) VALUES (?, ?, ?) ON CONFLICT (service, fp) DO UPDATE SET issue = excluded.issue, frames = 0, sdk = 0`, service, fingerprint(tr, next), id)
	})
	if err == nil {
		s.changed(project, []string{id})
	}
	return err
}

func (s *Service) write(ctx context.Context, project string, fn func(w *writer) error) error {
	if !s.o.DB.Exists(project, File) {
		return ErrNotFound
	}
	return s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		return fn(&writer{tx: tx, ctx: ctx, now: s.now().UnixMilli()})
	})
}

// deleteWhere removes the issues of a service or an environment that is gone.
func (s *Service) deleteWhere(ctx context.Context, project, col, id string) error {
	if !s.o.DB.Exists(project, File) {
		return nil
	}
	defer s.dropMaps(context.WithoutCancel(ctx), project) // their files
	return s.write(ctx, project, func(w *writer) error {
		ids, err := w.strings(`SELECT id FROM issues WHERE `+col+` = ?`, id)
		if err != nil {
			return err
		}
		if err := w.remove(ids); err != nil {
			return err
		}
		for _, t := range []string{"maps", "mapruns"} {
			if err := w.exec(`DELETE FROM `+t+` WHERE `+col+` = ?`, id); err != nil {
				return err
			}
		}
		if col == "service" { // the ones that only say "look deeper"
			return w.exec(`DELETE FROM prints WHERE service = ?`, id)
		}
		return w.exec(`DELETE FROM prints WHERE service NOT IN (SELECT service FROM issues)`)
	})
}

// sweep drops what is older than the retention, and issues of services that are gone.
func (s *Service) sweep(ctx context.Context, project string) error {
	cut := s.now().Add(-SetRetention.Get(s.o.Config, instance)).UnixMilli()
	var services []string
	err := s.write(ctx, project, func(w *writer) error {
		ids, err := w.strings(`SELECT id FROM issues WHERE last_at < ?`, cut)
		if err != nil {
			return err
		}
		if err := w.remove(ids); err != nil {
			return err
		}
		if err := w.exec(`DELETE FROM hours WHERE hour < ?`, cut/hourMs); err != nil {
			return err
		}
		services, err = w.strings(`SELECT service FROM issues UNION SELECT service FROM mapruns UNION SELECT service FROM maps`)
		return err
	})
	if err != nil {
		return err
	}
	for _, sv := range services {
		if _, _, err := s.o.Place(ctx, sv); errors.Is(err, ErrGone) {
			if err := s.deleteWhere(ctx, project, "service", sv); err != nil {
				return fmt.Errorf("remove the errors of the deleted service %s: %w", sv, err)
			}
		}
	}
	return nil
}

// newestEvents reads when each replica printed its newest error. Each issue keeps its newest occurrences, so it is among them.
func newestEvents(ctx context.Context, q projdb.Querier, into map[[2]string]int64) error {
	rows, err := q.QueryContext(ctx, `SELECT dep, replica, MAX(at) FROM events WHERE stream NOT IN ('otlp', 'sdk') GROUP BY dep, replica`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k [2]string
		var at int64
		if err := rows.Scan(&k[0], &k[1], &at); err != nil {
			return err
		}
		into[k] = at
	}
	return rows.Err()
}
