package pitr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
)

// cut is a stretch of log on its way to the destination. One without a file
// only carries a moment: nothing was written, and the archive reaches further.
type cut struct {
	path       string
	start, end LSN
	clock      time.Time
	pos        LSN // of clock, see piece.Pos
}

func (c *cut) size() int64 { return int64(c.end - c.start) }

// flow is one streaming session. A single goroutine owns it; the receiver, the
// uploader and the probe report to it through channels.
type flow struct {
	w    *worker
	l    *backup.Live
	ch   *Chain
	side *pgconn.PgConn
	page int64 // wal_block_size
	dir  string

	conn net.Conn
	fe   *pgproto3.Frontend
	msgs chan received
	stop chan struct{} // closes with the replication connection

	verify []byte // log already archived, sent again and compared
	pos    LSN    // next byte expected
	file   *os.File
	start  LSN       // of file
	safe   time.Time // every commit acknowledged before it lies before pos
	before LSN       // every byte before it was written before safe

	queue     []*cut
	queued    int64
	uploading bool
	uploads   chan error

	probing bool
	lost    error // the SQL connection ended, and the log still comes
	probes  chan probeResult
	want    *probe // waits until pos reaches it
	last    probe
	lastMsg time.Time
	mute    bool // a status could not be sent: the connection is over, only the reader still uses it
}

type received struct {
	msg   walMsg
	clean bool // the server ended the stream after sending everything
	at    time.Time
	err   error
}

type probeResult struct {
	p   probe
	err error
}

var errDiverged = errors.New("the database's log differs from the archive")

// stream reads the log from where the archive ends. It returns when the
// database stops, a connection breaks or the chain ends, and only after what it
// received is archived, unless ctx ends first. confirmed is where the slot
// stands: the database itself was told that the archive holds everything before.
func (w *worker) stream(ctx context.Context, l *backup.Live, side, repl *pgconn.PgConn, ch *Chain, page int64, confirmed LSN) error {
	m := w.m
	dst, _, err := m.bk.OpenDestination(ctx, ch.DestinationID)
	if err != nil {
		return err
	}
	// The archive itself says where it ends, not the slot and not a record.
	// A destination that stalls must not hold up the session: nobody looks at the database's disk meanwhile.
	rctx, cancel := context.WithTimeout(ctx, setUpload.Get(m.cfg, config.Instance))
	defer cancel()
	a, err := m.archive(rctx, dst, ch)
	if err != nil {
		return fmt.Errorf("list the archive: %w", err)
	}
	if a.empty && !a.whole {
		// Nothing at all is a disk that is not mounted yet sooner than a
		// deletion. The database keeps its log meanwhile, up to its limit.
		return notThere(ch)
	}
	if err := m.mend(ctx, ch, a, a.whole); err != nil { // whoever ends it says so
		return err
	}
	if !a.whole {
		return w.finish(ctx, side, repl, ch, "archive_hole", fmt.Sprintf("Log is missing at the destination after %s: something deleted objects of the archive.", a.end))
	}
	joined, end := a.last, a.end
	f := &flow{w: w, l: l, ch: ch, side: side, page: page, pos: end, safe: ch.CoveredAt, uploads: make(chan error, 1), probes: make(chan probeResult, 1), lastMsg: time.Now()}
	if len(joined) > 0 {
		last := joined[len(joined)-1]
		f.before = last.Pos
		if last.Clock.After(ch.CoveredAt) { // uploaded, then Kild stopped before it wrote that down
			f.safe = last.Clock
		} else {
			f.before = max(f.before, ch.CoveredPos)
		}
		if end > ch.End || f.safe.After(ch.CoveredAt) {
			if err := f.archived(ctx, end, f.safe, f.before, int64(end-ch.End)); err != nil {
				return err
			}
		}
		// Read the last piece again and compare it: a database that went back
		// in time (an old copy of its disk) must not be joined to this archive.
		// At a segment boundary Postgres may have removed that log; it only does
		// when its slot stands there, and then it is the server we told so. A
		// timeline that began at a boundary has no file for what was before it.
		if end != end.segStart(ch.SegmentSize) || confirmed < end && last.Tli == ch.Timeline {
			if f.verify, err = readPiece(rctx, m.bk, dst, last); err != nil {
				return err
			}
			f.pos = last.Start
		}
	}
	f.dir = filepath.Join(m.spool, ch.ID)
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return backup.NewProblem("spool", "Kild can't write its archive spool", err.Error()+".", "Make "+m.spool+" writable for the kild user, or set pitr.spool.dir to a directory that is.", err)
	}
	defer f.close()
	if err := f.connect(ctx, repl); err != nil {
		return err
	}
	return f.loop(ctx)
}

func notThere(ch *Chain) error {
	return backup.NewProblem("archive_not_there", "The destination holds nothing of the archive of "+ch.Name, "It should hold the log from "+ch.KeepFrom.String()+" to "+ch.End.String()+", and there is no object of it under "+ch.Prefix+".",
		"Check that the destination's disk is mounted and that its path or bucket is right. If the objects were deleted, turn point-in-time recovery off and on again (kild backup pitr off, then on).", nil)
}

// readPiece fetches one piece whole; pieces are at most pitr.piece.max.
func readPiece(ctx context.Context, bk *backup.Service, dst backup.Destination, p piece) ([]byte, error) {
	src, err := bk.Open(ctx, dst, p.Key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	b, err := io.ReadAll(src)
	if err == nil && int64(len(b)) != int64(p.End-p.Start) {
		err = fmt.Errorf("the archive's piece %s has %d bytes", p.Key, len(b))
	}
	return b, err
}

// survey is what the destination really holds of an archive.
type survey struct {
	chain  *Chain          // as it was after the listing
	bases  []*store.Backup // the resource's, of any archive
	pieces []piece         // all that is there, also what is not part of the log any more
	last   []piece         // the unbroken run up to end
	end    LSN
	cuts   []Cut    // log that is missing
	gone   []string // base backups that are missing
	whole  bool     // end is as far as the archive says
	news   bool     // cuts and gone are not those already known
	lost   *Cut     // the newest that nobody was told about
	fresh  []string // of gone, those nobody was told about
	empty  bool     // there should be something, and there is nothing at all
}

// newest is the last moment, up to now, that the archive itself speaks of.
func (s survey) newest(now time.Time) (t time.Time) {
	see := func(x time.Time) {
		if x.After(t) && !x.After(now) {
			t = x
		}
	}
	see(s.chain.CoveredAt)
	see(s.chain.SeenAt)
	for _, p := range s.pieces {
		see(p.Clock)
	}
	for _, b := range s.bases {
		if i, ok := readBase(b); ok && i.Chain == s.chain.ID {
			see(i.EndTime)
		}
	}
	return t
}

// look follows the log from the kept start on. Where some is missing, it goes
// on at the next base backup that still has its own log: everything after that
// one can be restored. A base backup from before the kept log, a pinned one,
// needs only its own, and that is looked at too.
func look(c *Chain, bases []*store.Backup, pieces []piece) survey {
	known := slices.DeleteFunc(slices.Clone(c.Cuts), func(x Cut) bool { return x.Code != codeHole })
	clean := *c
	clean.Cuts = nil // objects can come back: a disk that is mounted again
	var s survey
	missing := func(x Cut) {
		x.Code, x.Reason = codeHole, "Something deleted objects of the archive at the destination."
		s.cuts = append(s.cuts, x)
		if !slices.ContainsFunc(known, func(k Cut) bool { return k.Start <= x.Start && k.End >= x.End }) {
			s.lost = &x
		}
	}
	usable := basesOf(&clean, bases)
	for _, b := range usable {
		at := b.Start.segStart(c.SegmentSize)
		if at >= c.KeepFrom {
			continue
		}
		if _, end, _ := run(pieces, at); end < b.End {
			next := b.End // exactly what is missing: the base backup after it may share a segment with this one
			for _, p := range pieces {
				if p.Start > end {
					next = min(next, p.Start)
				}
			}
			missing(Cut{From: b.EndTime, To: b.EndTime, Start: end, End: next})
		}
	}
	var since time.Time // the first moment of the run
	s.last, s.end, _ = run(pieces, c.KeepFrom)
	for _, b := range usable {
		at := b.Start.segStart(c.SegmentSize)
		if s.end >= c.End || at <= s.end {
			continue
		}
		if next, end, _ := run(pieces, at); end >= b.End {
			missing(Cut{From: lastClock(s.last, since), To: b.EndTime, Start: s.end, End: at})
			s.last, s.end, since = next, end, b.EndTime
		}
	}
	if s.whole = s.end >= c.End; !s.whole {
		missing(Cut{From: lastClock(s.last, since), Start: s.end, End: c.End})
	}
	slices.SortStableFunc(s.cuts, func(a, b Cut) int { return a.From.Compare(b.From) }) // as addCut does
	s.news = !slices.EqualFunc(known, s.cuts, func(a, b Cut) bool {
		return a.Start == b.Start && a.End == b.End && a.From.Equal(b.From) && a.To.Equal(b.To)
	})
	return s
}

// archive lists what the destination holds of ch and compares it with the records.
func (m *Manager) archive(ctx context.Context, dst backup.Destination, ch *Chain) (survey, error) {
	pieces, err := listPieces(ctx, dst, ch)
	if err != nil {
		return survey{}, err
	}
	bases, err := listBases(ctx, m.st, ch.EnvironmentID, ch.ResourceID)
	if err != nil {
		return survey{}, err
	}
	own := slices.DeleteFunc(slices.Clone(bases), func(b *store.Backup) bool {
		i, ok := readBase(b)
		return !ok || i.Chain != ch.ID || b.ObjectKey == "" || b.DestinationID != ch.DestinationID
	})
	gone, err := missingObjects(ctx, dst, own)
	if err != nil {
		return survey{}, err
	}
	// One deleted meanwhile is not missing, it is just not there any more.
	for i := 0; i < len(gone); {
		b, err := m.st.GetBackup(ctx, gone[i])
		if err == nil && b.State == store.BackupSucceeded {
			i++
			continue
		}
		if ignoreNotFound(err) != nil {
			return survey{}, err
		}
		not := func(b *store.Backup) bool { return b.ID == gone[i] }
		bases, own = slices.DeleteFunc(bases, not), slices.DeleteFunc(own, not)
		gone = slices.Delete(gone, i, i+1)
	}
	// Read after the listing: retention moves KeepFrom before it deletes, and
	// the archive's end may have moved on since.
	now, err := getChain(ctx, m.st, ch.ID)
	if err != nil {
		return survey{}, err
	}
	if len(now.Forks) != len(ch.Forks) || now.Timeline != ch.Timeline { // a failover since: it went back, and wrote again what was listed as missing
		return m.archive(ctx, dst, now)
	}
	now.End = min(now.End, ch.End)
	c := *now
	c.Gone = gone
	s := look(&c, bases, c.live(pieces))
	s.chain, s.bases, s.pieces, s.gone = now, bases, pieces, gone
	s.fresh = slices.DeleteFunc(slices.Clone(gone), func(id string) bool { return slices.Contains(now.Gone, id) })
	s.news = s.news || !slices.Equal(now.Gone, gone)
	s.empty = len(pieces) == 0 && (now.End > now.KeepFrom || len(gone) > 0 && len(gone) == len(own))
	return s, nil
}

// missingObjects are the ids of the backups whose object the destination says
// it does not have. Any other answer is an error: it proves nothing.
func missingObjects(ctx context.Context, dst backup.Destination, bs []*store.Backup) ([]string, error) {
	if len(bs) == 0 {
		return nil, nil
	}
	prefix := bs[0].ObjectKey // what all keys begin with: one listing for all of them
	for _, b := range bs {
		n := 0
		for n < min(len(prefix), len(b.ObjectKey)) && prefix[n] == b.ObjectKey[n] {
			n++
		}
		prefix = prefix[:n]
	}
	objs, err := dst.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	there := map[string]bool{}
	for _, o := range objs {
		there[o.Key] = true
	}
	var gone []string
	for _, b := range bs {
		if there[b.ObjectKey] {
			continue
		}
		if _, err := dst.Stat(ctx, b.ObjectKey); errors.Is(err, backup.ErrObjectNotFound) {
			gone = append(gone, b.ID)
		} else if err != nil {
			return nil, err
		}
	}
	return gone, nil
}

// mend writes down what is gone, and tells people. What the archive once held
// stays in its record, so the moments are back when the objects are. ch
// changes too.
func (m *Manager) mend(ctx context.Context, ch *Chain, s survey, tell bool) error {
	if !s.news {
		return nil
	}
	fix := func(c *Chain) { c.setHoles(s.cuts); c.Gone = s.gone }
	fix(ch)
	if _, err := m.updateChain(ctx, ch.ID, fix); err != nil {
		return err
	}
	if s.lost == nil && len(s.fresh) == 0 || !tell {
		return nil
	}
	body, under := "", ch.Prefix
	if s.lost != nil {
		from, to := s.lost.From.UTC().Format(time.RFC3339), s.lost.To.UTC().Format(time.RFC3339)
		gone := "Moments between " + from + " and " + to
		switch {
		case s.lost.To.IsZero() && s.lost.From.IsZero():
			gone = "The moments in it"
		case s.lost.To.IsZero():
			gone = "Moments after " + from + " in it"
		case s.lost.From.IsZero():
			gone = "Moments before " + to
		case s.lost.From.Equal(s.lost.To):
			gone = "The base backup of " + from
		}
		body = "Log is missing at the destination. " + gone + " can't be restored any more. "
	}
	if len(s.fresh) > 0 {
		body += "Missing at the destination: base backup " + strings.Join(s.fresh, ", ") + ". Moments after it are restored from the one before it, which takes longer; without one they can't be. "
		under, _, _ = strings.Cut(ch.Prefix, "/pitr/")
	}
	m.notify(ctx, ch, "pitr.gap", "error", "Part of the archive of "+ch.Name+" is gone", body+"Check for a lifecycle rule that deletes objects under "+under+", and that the destination's disk is mounted.")
	return nil
}

// finish ends the chain: the stream first, because Postgres refuses to drop a slot in use.
func (w *worker) finish(ctx context.Context, side, repl *pgconn.PgConn, ch *Chain, code, reason string) error {
	if repl != nil {
		closeConn(ctx, repl)
	}
	if err := w.giveUp(ctx, ch, code, reason); err != nil {
		return err
	}
	if err := w.m.dropAfter(ctx, side, w); err != nil {
		return err
	}
	return errNext
}

func (f *flow) connect(ctx context.Context, repl *pgconn.PgConn) error {
	h, err := repl.Hijack()
	if err != nil {
		return err
	}
	f.conn, f.fe, f.stop, f.msgs, f.mute = h.Conn, h.Frontend, make(chan struct{}), make(chan received), false
	f.fe.SendQuery(&pgproto3.Query{String: fmt.Sprintf(`START_REPLICATION SLOT "%s" PHYSICAL %s TIMELINE %d`, f.ch.Slot, f.pos, f.ch.Timeline)})
	if err := f.flush(); err != nil {
		return err
	}
	go receive(f.fe, f.msgs, f.stop)
	return nil
}

func receive(fe *pgproto3.Frontend, out chan<- received, stop <-chan struct{}) {
	for {
		m, err := fe.Receive()
		r := received{at: time.Now()}
		switch m := m.(type) {
		case *pgproto3.CopyData:
			r.msg, r.err = parseWAL(bytes.Clone(m.Data)) // the buffer is used again
		case *pgproto3.ErrorResponse:
			r.err = pgconn.ErrorResponseToPgError(m)
		case *pgproto3.CommandComplete: // walsender's goodbye: the server stops and everything was sent
			r.clean = true
		case *pgproto3.CopyDone, *pgproto3.RowDescription: // all of an older timeline is sent, or there was nothing left of it
			r.err = errNext
		default:
			if err == nil {
				continue // CopyBothResponse, notices, parameters
			}
			r.err = fmt.Errorf("the connection to the database ended: %w", err)
		}
		select {
		case out <- r:
		case <-stop:
			return
		}
		if r.err != nil || r.clean {
			return
		}
	}
}

func (f *flow) flush() error {
	_ = f.conn.SetWriteDeadline(time.Now().Add(setConnect.Get(f.w.m.cfg, config.Instance)))
	return f.fe.Flush()
}

// disconnect says goodbye first: Postgres then frees the slot at once, also
// behind a relay that does not pass on a closed connection.
func (f *flow) disconnect() {
	if f.conn != nil {
		close(f.stop)
		f.fe.Send(&pgproto3.Terminate{})
		_ = f.conn.SetWriteDeadline(time.Now().Add(time.Second))
		_ = f.fe.Flush()
		_ = f.conn.Close()
		f.conn, f.fe = nil, nil
	}
}

// close leaves nothing behind. What was not archived is still in the slot.
func (f *flow) close() {
	f.disconnect()
	if f.probing {
		<-f.probes // the session's SQL connection is about to be used or closed
	}
	if f.file != nil {
		_ = f.file.Close()
	}
	_ = os.RemoveAll(f.dir)
}

// tell sends a status. archived is confirmed only when it moved; otherwise the
// flush position is 0, "no news" (see status). It is never moved back.
//
// A status that can't be sent does not end the session: a server that stops
// closes the connection right after its goodbye, which may be here unread. The
// reader ends it, with the goodbye or with the reason, and gets some time for it.
func (f *flow) tell(archived LSN) {
	if f.conn == nil || f.mute {
		return
	}
	if archived > 0 {
		f.fe.Send(&pgproto3.CopyData{Data: status(max(f.pos, archived), archived, time.Now())})
	}
	f.fe.Send(&pgproto3.CopyData{Data: status(max(f.pos, f.ch.End), 0, time.Now())})
	if f.flush() != nil {
		f.mute = true
		_ = f.conn.SetReadDeadline(time.Now().Add(setConnect.Get(f.w.m.cfg, config.Instance)))
	}
}

func (f *flow) loop(ctx context.Context) error {
	m, w := f.w.m, f.w
	cfgChain := m.chain(ctx, f.ch.ProjectID, f.ch.EnvironmentID)
	every := setFlush.Get(m.cfg, cfgChain)
	alive := time.NewTicker(setKeepalive.Get(m.cfg, config.Instance))
	defer alive.Stop()
	disk := time.NewTicker(setDiskCheck.Get(m.cfg, config.Instance))
	defer disk.Stop()
	tick := time.NewTicker(every)
	defer tick.Stop()
	uctx, cancel := context.WithCancel(ctx)
	defer func() { // before close() removes the files an upload reads
		cancel()
		if f.uploading {
			<-f.uploads //nolint:errcheck // it ended because ctx did, or the piece is sent again
		}
	}()

	w.toPhase("streaming")
	f.probe(ctx)
	w.baseIfDue(ctx, f.l, f.ch)
	if f.verify == nil { // nothing to compare: what the archive holds can be confirmed right away
		f.tell(f.ch.End)
	}
	var ended error // why the stream is over, once it is
	over := false
	for {
		if over && len(f.queue) == 0 {
			if ended == errAway {
				w.set(func() { w.complete = true }) // Covers looks whether it runs again
			}
			return ended
		}
		if !f.uploading && len(f.queue) > 0 {
			f.uploading = true
			go func(ch *Chain, c *cut) { f.uploads <- w.upload(uctx, ch, c) }(f.ch, f.queue[0])
		}
		if !over && f.queued > int64(setSpoolMax.Get(m.cfg, cfgChain)) {
			// Closed, not just unread: a stream nobody reads would make a stop of the database wait.
			f.disconnect()
			over, ended = true, errMore
			continue
		}
		var in <-chan received
		if !over {
			in = f.msgs
		}
		select {
		case <-ctx.Done():
			return ctx.Err()

		case r := <-in:
			f.lastMsg = time.Now()
			err := r.err
			if err == nil && !r.clean {
				err = f.message(r.msg)
			}
			if err == nil && !r.clean {
				continue
			}
			f.disconnect()
			over = true
			if r.clean {
				w.toPhase("stopped")
				ended = errStopped
				if !f.last.at.IsZero() && len(f.verify) == 0 && w.patient { // everything is flushed and here, and nothing can be committed after the server's last word
					ended = errAway
					if err := f.advance(f.last.clock.Add(r.at.Sub(f.last.at)), f.pos); err != nil {
						return err
					}
				}
			} else if ended = err; errors.Is(err, errDiverged) {
				return w.finish(ctx, f.quiet(), nil, f.ch, "history_changed", "The database's log no longer continues the archive: its files were put back to an older state.")
			} else if code, reason := chainEnd(err); code != "" {
				return w.finish(ctx, f.quiet(), nil, f.ch, code, reason)
			} else if pgCode(err) == "55006" { // a connection of ours that died without saying so
				_, _ = m.rows(ctx, f.quiet(), "SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE active_pid IS NOT NULL AND slot_name = "+quoteLit(f.ch.Slot))
			}
			if err := f.cutNow(); err != nil {
				return err
			}

		case err := <-f.uploads:
			f.uploading = false
			if err != nil {
				return err // ctx ended, or the spool is damaged: the database sends it again
			}
			c := f.queue[0]
			f.queue, f.queued = f.queue[1:], f.queued-c.size()
			if err := f.archived(ctx, c.end, c.clock, c.pos, c.size()); err != nil {
				m.log.Warn("the archive's position was not saved, it is read from the destination next time", "resource", w.res, "err", err)
			}
			w.problem(nil)
			if c.size() > 0 {
				f.tell(f.ch.End)
			}

		case r := <-f.probes:
			f.probing = false
			if r.err != nil {
				if over {
					continue
				}
				err := fmt.Errorf("ask the database for its position: %w", r.err)
				if !f.side.IsClosed() {
					return err
				}
				f.lost = err // a server that stops ends this connection first, and sends the rest of its log after that
				continue
			}
			back, err := f.clock(ctx, r.p)
			if err != nil {
				return err
			}
			if back > 0 {
				return w.finish(ctx, f.quiet(), nil, f.ch, "clock_moved_back", fmt.Sprintf("The database's clock was set back by %s, so the same moment exists twice. Moments just before that are on the clock as it was then.", back.Round(time.Second)))
			}
			f.last, f.want = r.p, &r.p
			skew := r.p.skew()
			w.set(func() { w.skew = &skew })
			if err := f.settle(); err != nil {
				return err
			}

		case <-alive.C:
			if n := setFlush.Get(m.cfg, cfgChain); n != every { // changed while this session runs
				every = n
				tick.Reset(every)
			}
			f.tell(0)
			if f.lost != nil && !over {
				if pc, err := m.connect(ctx, f.l, "kild-pitr", false); err == nil { // it does not stop: begin again
					closeConn(ctx, pc)
					return f.lost
				}
			}

		case <-tick.C:
			if !over && (f.want != nil || f.lost != nil) && time.Since(f.lastMsg) > 2*time.Minute {
				return errors.New("the database stopped sending its log")
			}
			f.probe(ctx)
			w.baseIfDue(ctx, f.l, f.ch)

		case <-disk.C:
			if over && (ended == errAway || ended == errStopped) {
				if up, _ := m.runs(ctx, w.env, w.res); up && (w.failing() || m.low(ctx, f.l)) {
					return errNext // the database writes again and nobody reads. What is not archived is still in its slot
				}
				continue // it writes nothing
			}
			if gone, err := f.guard(ctx, over); gone {
				return err
			}

		case <-w.now:
			f.probe(ctx)
		}
	}
}

// clock compares the database's clock with what it was. One that went back ends
// the archive, and back says by how much; one that jumped ahead leaves a
// stretch of time in which nobody can say what was committed when.
func (f *flow) clock(ctx context.Context, p probe) (back time.Duration, err error) {
	w, step := f.w, setClockStep.Get(f.w.m.cfg, config.Instance)
	was, of := w.clock, f.ch.ID+f.l.Member // also from before a connection that broke; another member has another clock
	if w.clockOf != of {
		was = probe{}
	}
	x := Cut{From: was.clock, To: p.clock, Code: "clock_jumped"}
	ahead := p.jumpedAhead(was)
	if back = max(f.safe.Sub(p.clock), p.steppedBack(was)); back <= step {
		back = 0
	}
	var change func(*Chain)
	switch {
	case back > 0:
		change = func(c *Chain) { c.distrust(p.clock, back) }
	case ahead > step:
		x.Reason = "The database's clock jumped ahead by " + ahead.Round(time.Second).String() + ", so nobody can say what was committed at a moment in between."
		change = func(c *Chain) { c.addCut(x) }
	case was.at.IsZero() && !f.safe.IsZero() && p.clock.Sub(f.safe) > step:
		x.From, x.Maybe, x.Reason = f.safe, true, "The database's clock was found to be wrong later, and Kild was not running to see since when."
		change = func(c *Chain) { c.addCut(x) }
	}
	if change != nil {
		c, err := w.m.updateChain(ctx, f.ch.ID, change)
		if err != nil {
			return 0, err // asked again: the clock before this one is still the one to compare with
		}
		f.ch = c
	}
	if back == 0 {
		w.clock, w.clockOf = p, of
	}
	return back, nil
}

// quiet is the SQL connection with no question in flight.
func (f *flow) quiet() *pgconn.PgConn {
	f.disconnect()
	if f.probing {
		<-f.probes
		f.probing = false
	}
	return f.side
}

// chainEnd says whether an error of START_REPLICATION means the log is gone.
func chainEnd(err error) (code, reason string) {
	switch c := pgCode(err); { // codes, not texts: a server may speak another language
	case c == "58P01":
		return "slot_lost", "Postgres already removed the log the archive needed next."
	case c == "42704":
		return "slot_gone", "Its replication slot was removed from the database."
	case c == "55000":
		return "slot_lost", "The archive was behind for so long that Postgres dropped the log it still needed (max_slot_wal_keep_size), to keep the disk from filling up."
	case c != "" && strings.Contains(err.Error(), "ahead of the WAL flush position"): // it has no code of its own; session compares the positions first
		return "history_changed", "The database is older than its archive: its files were put back to an older state."
	}
	return "", ""
}

func (f *flow) message(m walMsg) error {
	if m.keepalive {
		if m.reply { // a server that shuts down waits for this
			f.tell(0)
		}
		return nil
	}
	if m.start != f.pos {
		return fmt.Errorf("the log jumped from %s to %s", f.pos, m.start)
	}
	b := m.data
	if n := min(len(b), len(f.verify)); n > 0 {
		if !bytes.Equal(b[:n], f.verify[:n]) {
			return errDiverged
		}
		f.verify, b, f.pos = f.verify[n:], b[n:], f.pos+LSN(n)
		if len(f.verify) == 0 { // same history: confirm what the archive holds, also when nothing new follows
			f.tell(f.ch.End)
		}
	}
	for len(b) > 0 {
		if f.file == nil {
			file, err := os.OpenFile(filepath.Join(f.dir, fmt.Sprintf("%016x", uint64(f.pos))), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("write the archive spool: %w", err)
			}
			f.file, f.start = file, f.pos
		}
		limit := min(f.pos.segStart(f.ch.SegmentSize)+LSN(f.ch.SegmentSize), f.start+LSN(setPiece.Get(f.w.m.cfg, config.Instance)))
		n := min(len(b), int(limit-f.pos))
		if _, err := f.file.Write(b[:n]); err != nil {
			return backup.NewProblem("spool", "Kild can't write its archive spool", err.Error()+".", "Free space on the disk that holds "+f.dir+", or set pitr.spool.dir to another one. Nothing is lost: the database keeps its log.", err)
		}
		b, f.pos = b[n:], f.pos+LSN(n)
		if f.pos == limit {
			if err := f.cutNow(); err != nil {
				return err
			}
		}
	}
	return f.settle()
}

// settle uses the last probe once everything up to its position is here.
func (f *flow) settle() error {
	if f.want == nil || f.pos < f.want.pos {
		return nil
	}
	p := f.want
	f.want = nil
	if p.clock.After(f.safe) {
		return f.advance(p.clock, p.before)
	}
	return f.cutNow() // the clock went back a little: archive, but claim nothing new
}

// advance says that every commit before c is among the bytes received, and
// that every byte before pos was written before c.
func (f *flow) advance(c time.Time, pos LSN) error {
	if !c.After(f.safe) {
		return nil
	}
	f.safe, f.before = c, pos
	if f.file != nil {
		return f.cutNow()
	}
	if n := len(f.queue); n > 0 && f.queue[n-1].size() == 0 && (n > 1 || !f.uploading) {
		f.queue[n-1].clock, f.queue[n-1].pos = c, pos
	} else {
		f.queue = append(f.queue, &cut{start: f.pos, end: f.pos, clock: c, pos: pos})
	}
	return nil
}

// cutNow closes the current piece and queues it. A piece never claims a moment
// that bytes after it are needed for.
func (f *flow) cutNow() error {
	if f.file == nil {
		return nil
	}
	c := &cut{path: f.file.Name(), start: f.start, end: f.pos, clock: f.safe, pos: f.before}
	err := f.file.Close()
	f.file = nil
	if err != nil {
		return fmt.Errorf("write the archive spool: %w", err)
	}
	f.queue, f.queued = append(f.queue, c), f.queued+c.size()
	return nil
}

func (f *flow) probe(ctx context.Context) {
	if f.probing || f.want != nil || f.conn == nil || f.lost != nil {
		return
	}
	f.probing = true
	side, page, size := f.side, f.page, f.ch.SegmentSize // read here: the loop changes them meanwhile
	go func() {
		p, err := f.w.m.probe(ctx, side, page, size)
		f.probes <- probeResult{p, err}
	}()
}

// archived moves the chain forward after an upload. pos is the one of clock, see piece.Pos.
func (f *flow) archived(ctx context.Context, end LSN, clock time.Time, pos LSN, n int64) error {
	apply := func(c *Chain) {
		c.End = max(c.End, end)
		if clock.After(c.CoveredAt) {
			c.CoveredAt, c.CoveredPos = clock, pos
		}
		c.Bytes += n
	}
	apply(f.ch) // the archive holds it whatever happens to the record
	c, err := f.w.m.updateChain(ctx, f.ch.ID, apply)
	if err == nil {
		f.ch = c
	}
	f.w.set(func() { f.w.chain = clone(f.ch) })
	return err
}

// guard gives the archive up when it holds log and the database's disk runs
// low. max_slot_wal_keep_size is the first limit; this one also counts what
// else fills the disk, and works where the user set no limit. over: the stream
// is closed, because more came than the spool may hold or the connection broke,
// and the database keeps what is not archived.
func (f *flow) guard(ctx context.Context, over bool) (gone bool, err error) {
	if behind := f.pos > f.ch.End && int64(f.pos-f.ch.End) > heldSegments*f.ch.SegmentSize; !behind && !over {
		return false, nil // dropping the slot would free nothing
	}
	if !f.w.m.low(ctx, f.l) {
		return false, nil
	}
	side := f.quiet()
	if side.IsClosed() { // the database restarted since: ask again on a new connection
		if side, err = f.w.m.connect(ctx, f.l, "kild-pitr", false); err != nil {
			return true, err // the next session looks at the disk before anything else
		}
		defer closeConn(ctx, side)
	}
	return true, f.w.finish(ctx, side, nil, f.ch, "disk_low", diskLowReason)
}

const (
	diskLowReason = "The archive was behind and the database's disk was almost full, so Kild freed the log it kept for the archive."
	heldSegments  = 2 // log a healthy archive holds too
)

// usage is the data volume's room. A driver that hangs must not stop a stream.
func (m *Manager) usage(ctx context.Context, l *backup.Live) (used, size, free int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, setConnect.Get(m.cfg, config.Instance))
	defer cancel()
	return l.Usage(ctx)
}

// low reports whether the database's disk has less than pitr.min_free left.
func (m *Manager) low(ctx context.Context, l *backup.Live) bool {
	_, _, free, err := m.usage(ctx, l)
	return err == nil && free > 0 && free < int64(setMinFree.Get(m.cfg, m.chain(ctx, l.ProjectID, l.EnvironmentID))) // not known: the slot's own limit holds
}

// errSpool: a file of the spool is gone or too short. Trying again would not
// help, reading the log again does.
var errSpool = errors.New("the archive spool lost a file")

// upload stores one cut, for as long as it takes. It fails only when ctx ends
// or the spool is damaged.
func (w *worker) upload(ctx context.Context, ch *Chain, c *cut) error {
	if c.size() == 0 {
		return ctx.Err()
	}
	for wait := time.Second; ; wait = min(wait*2, setBackoff.Get(w.m.cfg, config.Instance)) {
		err := w.uploadOnce(ctx, ch, c)
		if err == nil {
			_ = os.Remove(c.path)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errSpool) {
			return backup.NewProblem("spool", "Kild's archive spool lost a file", err.Error()+".", "Nothing is lost: the database sends it again. Keep other programs out of "+w.m.spool+".", err)
		}
		w.problem(asError(err, "The archive's destination does not take the log"))
		w.m.log.Info("archive upload failed", "resource", w.res, "err", err, "again_in", wait)
		if !pause(ctx, wait) {
			return ctx.Err()
		}
	}
}

func walHeader(ch *Chain) *backup.Header {
	return &backup.Header{BackupID: ch.ID, Method: backup.MethodWAL, Engine: "postgres", ProjectID: ch.ProjectID, EnvID: ch.EnvironmentID, ResourceID: ch.ResourceID, Resource: ch.Name}
}

func (w *worker) uploadOnce(ctx context.Context, ch *Chain, c *cut) error {
	release, err := w.m.uploadSlot(ctx, ch.DestinationID)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, setUpload.Get(w.m.cfg, config.Instance))
	defer cancel()
	dst, _, err := w.m.bk.OpenDestination(ctx, ch.DestinationID) // again each time: its settings may be fixed by now
	if err != nil {
		return err
	}
	in, err := os.Open(c.path)
	if err != nil {
		return fmt.Errorf("%w: %w", errSpool, err)
	}
	defer func() { _ = in.Close() }()
	p := piece{Start: c.start, End: c.end, Clock: c.clock, Pos: c.pos}
	sink, err := w.m.bk.NewSink(ctx, dst, p.key(ch.Prefix, ch.Timeline), walHeader(ch), true)
	if err != nil {
		return err
	}
	// Only its own bytes: a write that failed half way (a full disk) leaves more in the file.
	n, err := io.Copy(sink, io.NewSectionReader(in, 0, c.size()))
	if err == nil && n != c.size() {
		err = fmt.Errorf("%w: it has %d of %d bytes", errSpool, n, c.size())
	}
	if err != nil {
		sink.Abort(err)
		return err
	}
	_, err = sink.Close()
	return err
}
