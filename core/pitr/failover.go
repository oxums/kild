package pitr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// A database that is a high-availability group (core/pgha, D360) fails over:
// another member takes the writes, on its own volume, and Postgres goes on on a
// new timeline from the last log it had. The archive goes on with it, the way
// pg_receivewal does (PostgreSQL's src/bin/pg_basebackup/receivelog.c): the new
// primary first sends the rest of the old timeline, then the next one. Log the
// old primary wrote after the switch never happened there: it is not used.

// Fork is a timeline that was left, and the position where the next one began.
type Fork struct {
	Timeline uint32 `json:"timeline"`
	At       LSN    `json:"at"`
}

// identity is what tells one run of log from another.
type identity struct {
	System   string
	Timeline uint32
	Past     []Fork // the timelines before this one, oldest first
	File     string // the server's history file, which says so
}

// left says where the server left a timeline and for which one; next is 0 when
// it is not in its past.
func (id identity) left(tli uint32) (at LSN, next uint32) {
	for i, f := range id.Past {
		switch {
		case f.Timeline != tli:
		case i+1 < len(id.Past):
			return f.At, id.Past[i+1].Timeline
		default:
			return f.At, id.Timeline
		}
	}
	return 0, 0
}

// parseHistory reads a timeline history file as Postgres does
// (readTimeLineHistory): "1<tab>0/3000148<tab>why" per line, # begins a comment.
func parseHistory(s string) (past []Fork, err error) {
	for line := range strings.Lines(s) {
		f := strings.Fields(line)
		if len(f) == 0 || f[0][0] == '#' {
			continue
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("%q is not a line of a timeline history", strings.TrimSpace(line))
		}
		tli, err1 := strconv.ParseUint(f[0], 10, 32)
		at, err2 := parseLSN(f[1])
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("%q is not a line of a timeline history: %w", strings.TrimSpace(line), err)
		}
		if n := len(past); n > 0 && past[n-1].Timeline >= uint32(tli) {
			return nil, fmt.Errorf("the timeline history has %d after %d", tli, past[n-1].Timeline)
		}
		past = append(past, Fork{uint32(tli), at})
	}
	return past, nil
}

// historyFiles are the files of a timeline and of all before it, by the names
// Postgres asks for: a history file begins with a copy of its parent's.
func historyFiles(tli uint32, text string) (map[string]string, error) {
	past, err := parseHistory(text)
	files, sofar := map[string]string{}, ""
	for i, f := range past {
		sofar += fmt.Sprintf("%d\t%s\tfailover\n", f.Timeline, f.At)
		next := tli
		if i+1 < len(past) {
			next = past[i+1].Timeline
		}
		files[historyName(next)] = sofar
	}
	return files, err
}

func historyName(tli uint32) string { return fmt.Sprintf("%08X.history", tli) }

// limit is the position up to which the log of a timeline is part of the archive.
func (c *Chain) limit(tli uint32) LSN {
	for _, f := range c.Forks {
		if f.Timeline == tli {
			return f.At
		}
	}
	if tli == c.Timeline {
		return math.MaxUint64
	}
	return 0
}

// unnamed says that the archive was on volumes that it does not name: it failed
// over before Kild wrote them down.
func (c *Chain) unnamed() bool {
	return len(c.Past) == 0 && slices.ContainsFunc(c.Forks, func(f Fork) bool { return f.Timeline != c.Timeline })
}

// live are the pieces of log on the archive's own line of history.
func (c *Chain) live(all []piece) []piece {
	out := make([]piece, 0, len(all))
	for _, p := range all {
		if p.Parent == 0 && p.End <= c.limit(p.Tli) {
			out = append(out, p)
		}
	}
	return out
}

// goesOn says whether the server's log continues the archive: it made the same
// switches so far, and left the archive's timeline after log that is still kept.
func (c *Chain) goesOn(id identity) bool {
	from := c.KeepFrom
	for _, f := range c.Forks {
		if at, _ := id.left(f.Timeline); at != f.At {
			return false
		}
		if f.Timeline != c.Timeline {
			from = max(from, f.At)
		}
	}
	at, next := id.left(c.Timeline)
	return c.Timeline == id.Timeline || next != 0 && at >= from
}

const codeFailover = "failover"

// follow moves the archive along the server's history, to the first timeline
// it does not hold to its end yet. all is what the destination has, and now the
// new primary's clock. lost is the stretch of time the archive had to give up.
func (c *Chain) follow(id identity, all []piece, now time.Time) (lost *Cut) {
	for at, next := id.left(c.Timeline); next != 0; at, next = id.left(c.Timeline) {
		if n := len(c.Forks); n == 0 || c.Forks[n-1].Timeline != c.Timeline {
			c.Forks = append(slices.Clone(c.Forks), Fork{c.Timeline, at})
			if c.End > at || slices.ContainsFunc(all, func(p piece) bool { return p.Parent == 0 && p.Tli == c.Timeline && p.End > at }) {
				lost = c.rewind(at, all, now)
			}
		}
		if c.End < at { // the new primary has the rest of this timeline
			return lost
		}
		c.Timeline = next
	}
	return lost
}

// rewind goes back to the last piece from before a switch. A piece that goes
// past it is given up whole: the new primary has its good part, because it keeps
// the segment it began in. People may have been told that changes after the
// switch were saved, so the moments since then are not offered.
//
// shortcut: the stretch goes from the clock of the last piece, which was long
// ago if nothing was written since, to when Kild first asked the new primary.
// Only names are kept per piece; a finer one needs both moments in the record.
func (c *Chain) rewind(at LSN, all []piece, now time.Time) *Cut {
	end, from := c.KeepFrom, time.Time{}
	for _, p := range c.live(all) {
		end = max(end, p.End)
		if p.Clock.After(from) {
			from = p.Clock
		}
	}
	if c.End > at {
		c.End, c.CoveredAt, c.CoveredPos = end, from, 0
	} else if c.CoveredAt.After(from) {
		from = c.CoveredAt
	}
	if now.Before(from) {
		now = from
	}
	x := Cut{From: from, To: now, Code: codeFailover, Reason: "The database failed over to another machine before the old primary's newest log was copied there. Changes in it are gone from the database."}
	c.addCut(x)
	return &x
}

// needsBase: the database failed over and has no base backup since. The older
// ones still work, over more and more log.
func (c *Chain) needsBase(bases []*store.Backup) bool {
	return len(c.Forks) > 0 && !slices.ContainsFunc(bases, func(b *store.Backup) bool {
		i, ok := readBase(b)
		return ok && i.Chain == c.ID && i.Timeline == c.Timeline
	})
}

// history reads the server's timeline history. The first timeline has none, and
// neither has a server whose file is gone.
func (m *Manager) history(ctx context.Context, pc *pgconn.PgConn, id *identity) error {
	if id.Timeline < 2 {
		return nil
	}
	r, err := m.row(ctx, pc, fmt.Sprintf("TIMELINE_HISTORY %d", id.Timeline), 2)
	if pgCode(err) == "58P01" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the database's timeline history: %w", err)
	}
	if id.Past, err = parseHistory(r[1]); err != nil {
		m.log.Warn("the database's timeline history can't be read", "timeline", id.Timeline, "err", err)
	}
	id.File = r[1]
	return nil
}

// follow takes the open archive over to the server the database is now.
func (w *worker) follow(ctx context.Context, l *backup.Live, side *pgconn.PgConn, f *facts, ch *Chain, id identity) (*Chain, error) {
	if ch.Timeline == id.Timeline && ch.Group == l.Group && ch.VolumeKey == l.VolumeKey {
		return ch, nil
	}
	var all []piece
	var p probe
	if ch.Timeline != id.Timeline {
		var err error
		if all, err = w.m.keepHistory(ctx, ch, id); err != nil {
			return nil, err
		}
		if p, err = w.m.probe(ctx, side, f.num("wal_block_size"), ch.SegmentSize); err != nil {
			return nil, err
		}
	}
	var lost *Cut
	c, err := w.m.updateChain(ctx, ch.ID, func(c *Chain) {
		unnamed := c.unnamed() // then one name would look like all of them
		if lost = c.follow(id, all, p.clock); c.Timeline == id.Timeline {
			if !unnamed && c.VolumeKey != l.VolumeKey && !slices.Contains(c.Past, c.VolumeKey) {
				c.Past = append(slices.Clone(c.Past), c.VolumeKey)
			}
			c.Group, c.VolumeKey = l.Group, l.VolumeKey
		}
	})
	if err != nil {
		return nil, err
	}
	w.set(func() { w.chain, w.stale = clone(c), true })
	w.m.log.Info("the archive follows its database", "resource", w.res, "chain", c.ID, "member", l.Member, "timeline", c.Timeline, "of", id.Timeline, "from", c.End.String(), "lost", lost != nil)
	if lost != nil {
		w.m.notify(ctx, c, "pitr.gap", "warning", "Moments around the failover of "+c.Name+" can't be restored",
			fmt.Sprintf("%s No moment between %s and %s can be restored; all others can, and the archive goes on. A synchronous group (pgha.synchronous) does not lose changes this way.", lost.Reason, lost.From.UTC().Format(time.RFC3339), up(lost.To).Format(time.RFC3339)))
	}
	return c, nil
}

// keepHistory stores the server's history file with the archive, before the
// record goes on with it, and returns what the destination holds.
func (m *Manager) keepHistory(ctx context.Context, ch *Chain, id identity) ([]piece, error) {
	ctx, cancel := context.WithTimeout(ctx, setUpload.Get(m.cfg, config.Instance))
	defer cancel()
	dst, _, err := m.bk.OpenDestination(ctx, ch.DestinationID)
	if err != nil {
		return nil, err
	}
	all, err := listPieces(ctx, dst, ch)
	if err != nil {
		return nil, fmt.Errorf("list the archive: %w", err)
	}
	if len(all) == 0 && ch.End > ch.KeepFrom {
		return nil, notThere(ch)
	}
	if slices.ContainsFunc(all, func(p piece) bool { return p.Parent != 0 && p.Tli == id.Timeline }) {
		return all, nil
	}
	last := id.Past[len(id.Past)-1]
	sink, err := m.bk.NewSink(ctx, dst, piece{Parent: last.Timeline, Start: last.At}.key(ch.Prefix, id.Timeline), walHeader(ch), true)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(sink, id.File); err != nil {
		sink.Abort(err)
		return nil, err
	}
	_, err = sink.Close()
	return all, err
}

// histories are the history files a recovery along the archive asks for. The
// newest one that is stored holds all the others.
func (m *Manager) histories(ctx context.Context, dst backup.Destination, c *Chain) (map[string]string, error) {
	all, err := listPieces(ctx, dst, c)
	if err != nil {
		return nil, err
	}
	var newest piece
	for _, p := range all {
		if p.Parent != 0 && p.Tli > newest.Tli {
			newest = p
		}
	}
	if newest.Parent == 0 {
		return nil, nil
	}
	src, err := m.bk.Open(ctx, dst, newest.Key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	text, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	return historyFiles(newest.Tli, string(text))
}

// swapped says whether a restore took the place of the group's data since the archive began.
func (m *Manager) swapped(ctx context.Context, ch *Chain) (bool, error) {
	for after := ""; ; {
		page, err := m.st.ListRestores(ctx, store.RestoreFilter{EnvironmentID: ch.EnvironmentID, States: []string{store.RestoreSwapped}}, store.Page{After: after, Limit: 500})
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(page.Items, func(r *store.Restore) bool {
			return r.TargetResourceID == ch.ResourceID && r.UpdatedAt.After(ch.StartedAt)
		}) {
			return true, nil
		}
		if page.Next == "" {
			return false, nil
		}
		after = page.Next
	}
}

// keepSlot tells the database's group about the archive's slot before it is
// made. The members then have it too, and it moves along on them.
func (m *Manager) keepSlot(ctx context.Context, ch *Chain) error {
	if m.o.KeepSlot == nil {
		return nil
	}
	if err := m.o.KeepSlot(ctx, ch.EnvironmentID, ch.ResourceID, ch.Slot, true); err != nil {
		return backup.NewProblem("slot_not_kept", "The high-availability group of "+ch.Name+" does not take the archive's replication slot", "Patroni removes slots it was not told about, and the archive would have a gap. It said: "+err.Error()+".",
			"Kild tries again by itself. If it stays, look at the group's members (kild db ha "+ch.Name+") and their logs.", err)
	}
	return nil
}
