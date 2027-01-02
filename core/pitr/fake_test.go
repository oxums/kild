package pitr

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
)

// fakePG is a scripted Postgres server: a log that grows with every commit,
// replication slots, the few questions Kild asks and the replication protocol
// (pgproto3's server side). Its log is made of records Kild never looks into:
// a mark, the commit's time and a payload. The fake recovery reads them back.
type fakePG struct {
	mu       sync.Mutex
	version  int
	sys      string
	tli      uint32
	seg      int64
	from     LSN // of wal[0]
	wal      []byte
	oldest   LSN // log before it was removed
	offset   time.Duration
	last     time.Time
	commits  []fakeCommit
	slots    map[string]*fakeSlot
	settings map[string]setting
	tables   string // extra tablespaces
	walDay   string // answer of pg_stat_wal; "" is "too young"
	conns    map[net.Conn]bool
	stopped  bool // refuses connections
	stopping bool // a clean shutdown: says goodbye to its replicas
	refuse   func(params map[string]string) *pgproto3.ErrorResponse
	statuses []fakeStatus
	kills    int           // connections ended by pg_terminate_backend
	flushed  LSN           // the log on disk; 0 = all of it. Later commits were acknowledged with synchronous_commit = off
	rude     bool          // Postgres 19 with wal_sender_shutdown_timeout: says goodbye before everything was sent
	linger   time.Duration // a stop ends the SQL connections first, and the rest of the log follows after this
	mortal   bool          // the user may not change settings
	deaf     bool          // its postgresql.conf has an error: a reload changes nothing
	silent   bool          // takes connections and never answers
	based    func()        // runs once, when a base backup has everything and did not end yet
	asked    func()        // runs once, when it has read its clock and did not answer yet
	past     []Fork        // the timelines before tli
	standby  bool          // a member of a group that is not the primary
}

type fakeCommit struct {
	Text string
	At   time.Time // the time in its record
	Ack  time.Time // when the client was told
	End  LSN
}

type fakeSlot struct {
	restart LSN
	active  int // connections reading it
	status  string
	stuck   bool // a dead connection holds it until it is terminated
	conn    net.Conn
}

type fakeStatus struct {
	write, flush LSN
	end          LSN // of the log at that time
}

func newFakePG(version int, seg int64) *fakePG {
	start := LSN(7*seg) + 40
	return &fakePG{version: version, sys: "7461" + strconv.Itoa(rand.IntN(1e9)), tli: 1, seg: seg, from: start.segStart(seg), oldest: start.segStart(seg), wal: make([]byte, 40), slots: map[string]*fakeSlot{}, conns: map[net.Conn]bool{},
		settings: map[string]setting{"wal_level": {"replica", "default"}, "max_wal_senders": {"10", "default"}, "max_replication_slots": {"10", "default"}, "max_slot_wal_keep_size": {"-1", "default"},
			// Records here know nothing of pages: with one this large the end of the log never looks like the end of a page.
			"wal_block_size": {strconv.Itoa(1 << 30), "default"}, "max_wal_size": {"1024", "default"},
			"wal_segment_size": {strconv.FormatInt(seg, 10), "default"}, "wal_sender_timeout": {"60000", "default"}, "fsync": {"on", "default"}, "data_directory": {dataDir, "command line"},
			"shared_preload_libraries": {"", "default"}, "max_prepared_transactions": {"0", "default"}, "synchronous_standby_names": {"", "default"}}}
}

// promote is another member of the group that had the log up to at when p was
// lost, and is the primary now.
func (p *fakePG) promote(at LSN) *fakePG {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := newFakePG(p.version, p.seg)
	n.sys, n.tli, n.from, n.oldest, n.offset, n.last = p.sys, p.tli+1, p.from, p.oldest, p.offset, p.last
	n.wal, n.past = bytes.Clone(p.wal[:at-p.from]), append(slices.Clone(p.past), Fork{p.tli, at})
	for _, c := range p.commits {
		if c.End <= at {
			n.commits = append(n.commits, c)
		}
	}
	for name, s := range p.slots { // a permanent slot of Patroni's: on every member, and never ahead
		n.slots[name] = &fakeSlot{restart: min(s.restart, at), status: s.status}
	}
	n.write(fmt.Sprintf("timeline %d", n.tli), 50, n.now())
	return n
}

func (p *fakePG) end() LSN { return p.from + LSN(len(p.wal)) }

// disk is the flushed end: what the stream may send.
func (p *fakePG) disk() LSN {
	if p.flushed > 0 {
		return p.flushed
	}
	return p.end()
}

func (p *fakePG) now() time.Time {
	t := time.Now().Add(p.offset).Truncate(time.Microsecond)
	if !t.After(p.last) && p.last.Sub(t) < time.Second { // two commits never share a microsecond here
		t = p.last.Add(time.Microsecond)
	}
	p.last = t
	return t
}

const recordMark = 0xC1

// commit writes one transaction with that much extra log and acknowledges it.
func (p *fakePG) commit(text string, filler int) fakeCommit {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.write(text, filler, p.now())
}

func (p *fakePG) write(text string, filler int, at time.Time) fakeCommit {
	body := append([]byte(text+"\x00"), bytes.Repeat([]byte{0xAB}, filler)...)
	b := binary.BigEndian.AppendUint64([]byte{recordMark}, uint64(at.UnixMicro()))
	b = binary.BigEndian.AppendUint32(b, uint32(len(body)))
	p.wal = append(append(p.wal, b...), body...)
	c := fakeCommit{Text: text, At: at, Ack: p.now(), End: p.end()}
	p.commits = append(p.commits, c)
	return c
}

func (p *fakePG) with(f func()) { p.mu.Lock(); defer p.mu.Unlock(); f() }

func (p *fakePG) slotList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for n := range p.slots {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// crash cuts every connection. stop ends cleanly; start accepts again.
func (p *fakePG) crash() {
	p.with(func() {
		for c := range p.conns {
			_ = c.Close()
		}
	})
}

func (p *fakePG) stop() {
	p.with(func() {
		p.stopped = true
		p.stopping = p.linger == 0
		if p.linger == 0 {
			return
		}
		time.AfterFunc(p.linger, func() { p.with(func() { p.stopping = true }) })
		for c := range p.conns {
			mine := false
			for _, s := range p.slots {
				mine = mine || s.conn == c
			}
			if !mine {
				_ = c.Close()
			}
		}
	})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		n := 0
		p.with(func() {
			for _, s := range p.slots {
				n += s.active
			}
		})
		if n == 0 {
			break
		}
	}
	p.crash()
}

func (p *fakePG) start() { p.with(func() { p.stopped, p.stopping, p.linger = false, false, 0 }) }

func (p *fakePG) serve(c net.Conn) {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = c.Close()
		return
	}
	p.conns[c] = true
	refuse, silent := p.refuse, p.silent
	p.mu.Unlock()
	defer func() {
		p.with(func() { delete(p.conns, c) })
		_ = c.Close()
	}()
	be := pgproto3.NewBackend(c, c)
	m, err := be.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if silent {
		_, _ = be.Receive() // until the client gives up
		return
	}
	st, ok := m.(*pgproto3.StartupMessage)
	if !ok {
		return
	}
	if refuse != nil {
		if e := refuse(st.Parameters); e != nil {
			be.Send(e)
			_ = be.Flush()
			return
		}
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		if strings.HasPrefix(q.String, "START_REPLICATION") {
			if e := p.replicate(c, be, q.String); e != nil {
				be.Send(e)
				be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
				_ = be.Flush()
			}
			return
		}
		rows, e := p.answer(q.String)
		if e != nil {
			be.Send(e)
		} else {
			if len(rows) > 0 {
				d := &pgproto3.RowDescription{}
				for i := range rows[0] {
					d.Fields = append(d.Fields, pgproto3.FieldDescription{Name: []byte("c" + strconv.Itoa(i)), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1})
				}
				be.Send(d)
				for _, r := range rows {
					dr := &pgproto3.DataRow{}
					for _, v := range r {
						dr.Values = append(dr.Values, []byte(v))
					}
					be.Send(dr)
				}
			}
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT " + strconv.Itoa(len(rows)))})
		}
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		if be.Flush() != nil {
			return
		}
	}
}

func pgErr(code, msg string) *pgproto3.ErrorResponse {
	return &pgproto3.ErrorResponse{Severity: "ERROR", SeverityUnlocalized: "ERROR", Code: code, Message: msg}
}

var reLit = regexp.MustCompile(`'(kild_pitr_[a-z0-9_]*)'`)

func (p *fakePG) answer(sql string) ([][]string, *pgproto3.ErrorResponse) {
	p.mu.Lock()
	defer p.mu.Unlock()
	lit := ""
	if m := reLit.FindStringSubmatch(sql); m != nil {
		lit = m[1]
	}
	us := func(t time.Time) string { return strconv.FormatInt(t.UnixMicro(), 10) }
	switch {
	case strings.HasPrefix(sql, "SELECT set_config(name"):
		return nil, nil
	case sql == settingsSQL:
		rows := [][]string{{"server_version_num", strconv.Itoa(p.version), "default"}}
		for k, v := range p.settings {
			rows = append(rows, []string{k, v.Value, v.Source})
		}
		return rows, nil
	case strings.HasPrefix(sql, "SELECT pg_is_in_recovery()"):
		if p.standby {
			return [][]string{{"true", p.tables, "0/0", "on"}}, nil
		}
		return [][]string{{"false", p.tables, p.disk().String(), "on"}}, nil
	case strings.HasPrefix(sql, "SELECT coalesce(sum(pg_database_size("):
		return [][]string{{strconv.Itoa(len(p.wal))}}, nil
	case strings.HasPrefix(sql, "SELECT (wal_bytes"):
		if p.version < 140000 {
			return nil, pgErr("42P01", `relation "pg_stat_wal" does not exist`)
		}
		if p.walDay == "" {
			return nil, nil
		}
		return [][]string{{p.walDay}}, nil
	case sql == slotsSQL:
		var rows [][]string
		for n, s := range p.slots {
			rows = append(rows, []string{n, strconv.FormatBool(s.active > 0 || s.stuck), "", s.restart.String(), s.status, "true"})
		}
		return rows, nil
	case sql == clockSQL:
		row := []string{p.end().String(), us(p.now()), p.end().String()}
		if f := p.asked; f != nil {
			p.asked = nil
			f()
		}
		return [][]string{row}, nil
	case strings.HasPrefix(sql, "SELECT lsn::text FROM pg_create_physical_replication_slot("):
		if p.slots[lit] != nil {
			return nil, pgErr("42710", "replication slot exists")
		}
		p.slots[lit] = &fakeSlot{restart: p.disk(), status: "reserved"}
		return [][]string{{p.disk().String()}}, nil
	case strings.HasPrefix(sql, "SELECT pg_drop_replication_slot("):
		s := p.slots[lit]
		if s == nil {
			return nil, nil
		}
		if s.active > 0 || s.stuck {
			return nil, pgErr("55006", "replication slot is active for PID 1")
		}
		delete(p.slots, lit)
		return [][]string{{""}}, nil
	case strings.HasPrefix(sql, "SELECT pg_terminate_backend(active_pid)"):
		if s := p.slots[lit]; s != nil && (s.stuck || s.active > 0) {
			s.stuck = false
			p.kills++
			if s.conn != nil {
				_ = s.conn.Close()
			}
		}
		return nil, nil
	case strings.HasPrefix(sql, "ALTER SYSTEM SET max_slot_wal_keep_size"):
		if p.mortal {
			return nil, pgErr("42501", `permission denied to set parameter "max_slot_wal_keep_size"`)
		}
		if !p.deaf {
			p.settings["max_slot_wal_keep_size"] = setting{strings.Trim(sql[strings.Index(sql, "'"):], "'MB"), "configuration file"}
		}
		return nil, nil
	case strings.HasPrefix(sql, "SELECT sourcefile"):
		return [][]string{{"/etc/postgresql.conf line 7: syntax error"}}, nil
	case strings.HasPrefix(sql, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity"):
		return nil, nil
	case sql == "ALTER SYSTEM RESET max_slot_wal_keep_size":
		p.settings["max_slot_wal_keep_size"] = setting{"-1", "default"}
		return nil, nil
	case strings.HasPrefix(sql, "SELECT setting FROM pg_settings"):
		return [][]string{{p.settings["max_slot_wal_keep_size"].Value}}, nil
	case sql == "SELECT pg_reload_conf()", sql == "CHECKPOINT":
		return nil, nil
	case strings.HasPrefix(sql, "SELECT restart_lsn::text FROM pg_replication_slots") && p.slots[lit] != nil:
		return [][]string{{p.slots[lit].restart.String()}}, nil
	case strings.HasPrefix(sql, "TIMELINE_HISTORY "):
		if sql != "TIMELINE_HISTORY "+strconv.Itoa(int(p.tli)) || len(p.past) == 0 {
			return nil, pgErr("58P01", `could not open file "pg_wal/`+historyName(p.tli)+`"`)
		}
		text := ""
		for _, f := range p.past {
			text += fmt.Sprintf("%d\t%s\tno recovery target specified\n\n", f.Timeline, f.At)
		}
		return [][]string{{historyName(p.tli), text}}, nil
	case sql == "IDENTIFY_SYSTEM":
		return [][]string{{p.sys, strconv.Itoa(int(p.tli)), p.disk().String(), ""}}, nil
	}
	return nil, pgErr("42601", "the fake does not know: "+sql)
}

var reStream = regexp.MustCompile(`^START_REPLICATION SLOT "([a-z0-9_]+)" PHYSICAL ([0-9A-F]+/[0-9A-F]+) TIMELINE ([0-9]+)$`)

func (p *fakePG) replicate(c net.Conn, be *pgproto3.Backend, q string) *pgproto3.ErrorResponse {
	m := reStream.FindStringSubmatch(q)
	if m == nil {
		return pgErr("42601", "bad START_REPLICATION: "+q)
	}
	pos, _ := parseLSN(m[2])
	asked, _ := strconv.ParseUint(m[3], 10, 32)
	p.mu.Lock()
	s := p.slots[m[1]]
	until, next, begun := LSN(1<<63), uint32(0), LSN(0) // where an older timeline ends, and where this one begins
	if uint32(asked) != p.tli {
		until, next = identity{Timeline: p.tli, Past: p.past}.left(uint32(asked))
	} else if n := len(p.past); n > 0 {
		begun = p.past[n-1].At.segStart(p.seg)
	}
	var e *pgproto3.ErrorResponse
	switch {
	case s == nil:
		e = pgErr("42704", `replication slot "`+m[1]+`" does not exist`)
	case s.active > 0 || s.stuck:
		e = pgErr("55006", `replication slot "`+m[1]+`" is active for PID 1`)
	case s.status == "lost":
		e = pgErr("55000", `can no longer access replication slot "`+m[1]+`"`)
	case pos > until: // also of a timeline it never had
		e = pgErr("XX000", "requested starting point "+m[2]+" on timeline "+m[3]+" is not in this server's history")
	case pos < max(p.oldest, begun):
		e = pgErr("58P01", "requested WAL segment "+segmentName(p.tli, pos, p.seg)+" has already been removed")
	case pos > p.disk():
		e = pgErr("XX000", "requested starting point "+m[2]+" is ahead of the WAL flush position of this server "+p.disk().String())
	}
	if e != nil {
		p.mu.Unlock()
		return e
	}
	s.active++
	s.conn = c
	p.mu.Unlock()
	defer p.with(func() { s.active-- })

	ends := func() { // where the next timeline began
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("next_tli"), DataTypeOID: 20}, {Name: []byte("next_tli_startpos"), DataTypeOID: 25}}})
		be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.Itoa(int(next))), []byte(until.String())}})
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("START_STREAMING")})
		_ = be.Flush()
	}
	if pos == until {
		for ends(); ; {
			if _, err := be.Receive(); err != nil {
				return nil
			}
		}
	}
	be.Send(&pgproto3.CopyBothResponse{})
	if be.Flush() != nil {
		return nil
	}
	gone := make(chan struct{})
	answered := make(chan struct{}, 16)
	go func() {
		defer close(gone)
		for {
			m, err := be.Receive()
			if _, bye := m.(*pgproto3.Terminate); err != nil || bye {
				return
			}
			if d, ok := m.(*pgproto3.CopyData); ok && len(d.Data) == 34 && d.Data[0] == 'r' {
				w, f := LSN(binary.BigEndian.Uint64(d.Data[1:])), LSN(binary.BigEndian.Uint64(d.Data[9:]))
				p.with(func() {
					p.statuses = append(p.statuses, fakeStatus{w, f, p.end()})
					if f > 0 { // walsender: PhysicalConfirmReceivedLocation, only for a known flush position
						s.restart = f
					}
				})
				select {
				case answered <- struct{}{}:
				default:
				}
			}
		}
	}()
	for {
		p.mu.Lock()
		stopping, rude, end := p.stopping, p.rude, min(p.disk(), until)
		n := min(int64(end-pos), 1+rand.Int64N(128<<10))
		b := bytes.Clone(p.wal[pos-p.from:][:n])
		p.mu.Unlock()
		if stopping && rude {
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COPY 0")})
			_ = be.Flush()
			return nil
		}
		if n > 0 {
			d := binary.BigEndian.AppendUint64([]byte{'w'}, uint64(pos))
			d = binary.BigEndian.AppendUint64(d, uint64(end))
			d = binary.BigEndian.AppendUint64(d, 0)
			be.Send(&pgproto3.CopyData{Data: append(d, b...)})
			if be.Flush() != nil {
				return nil
			}
			pos += LSN(n)
			continue
		}
		if pos == until {
			be.Send(&pgproto3.CopyDone{})
			ends()
			<-gone
			return nil
		}
		if stopping { // everything is sent: ask, wait for the answer, say goodbye
			for len(answered) > 0 {
				<-answered
			}
			d := binary.BigEndian.AppendUint64([]byte{'k'}, uint64(end))
			d = append(binary.BigEndian.AppendUint64(d, 0), 1)
			be.Send(&pgproto3.CopyData{Data: d})
			_ = be.Flush()
			select {
			case <-answered:
			case <-gone:
				return nil
			}
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COPY 0")})
			_ = be.Flush()
			return nil
		}
		select {
		case <-gone:
			return nil
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// readLog is the fake's recovery: every commit in the log from a position on,
// until the first byte that begins no record.
func readLog(b []byte, pos LSN) (out []fakeCommit) {
	for len(b) > 13 && b[0] == recordMark {
		n := int(binary.BigEndian.Uint32(b[9:]))
		if len(b) < 13+n {
			break
		}
		text, _, _ := bytes.Cut(b[13:13+n], []byte{0})
		pos += LSN(13 + n)
		out = append(out, fakeCommit{Text: string(text), At: time.UnixMicro(int64(binary.BigEndian.Uint64(b[1:]))).UTC(), End: pos})
		b = b[13+n:]
	}
	return out
}

const dataDir = "/var/lib/postgresql/data/pgdata"

// fakeCopy is a staged volume with the fake's recovery on it.
type fakeCopy struct {
	base, wal, done, running bool
	target, inclusive        bool
	at                       time.Time
	timeline                 string            // recovery_target_timeline
	files                    map[string][]byte // unpacked base
	segs                     map[string][]byte
	rows                     []string // what the recovered copy holds
	log                      string
	exit                     string
	upTo                     string // the end of the fetched log
	hist                     string // the line Postgres writes when it ends a recovery
	args                     string // a clone that is opened once: the settings it starts with
}

type fakeWL struct {
	id, handle, vol string
	version, libc   string
	labels          map[string]string
	pg              *fakePG // a running database; nil: the restore's sleeper
}

// fakeHost is a container backend and a volume driver in memory.
type fakeHost struct {
	mu        sync.Mutex
	workloads map[string]*fakeWL
	copies    map[string]*fakeCopy
	free      uint64
	size      uint64
	noTools   bool
	versions  []string // of the next containers, one after the other; then version
	version   string   // of the restore's image
	hook      func(script string) error
	slow      bool // a recovery that never ends
	unlogged  string
	libcs     []string // of the next restore containers, one after the other; then glibc
	quota     bool     // the volume's size is enforced
	group     *volumev1.Group
	hidden    bool // the database's container is restarting
}

type containerSide struct {
	containerv1connect.UnimplementedContainerServiceHandler
	*fakeHost
}

type volumeSide struct {
	volumev1connect.UnimplementedVolumeServiceHandler
	*fakeHost
}

func (f containerSide) List(_ context.Context, req *connect.Request[containerv1.ListRequest]) (*connect.Response[containerv1.ListResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &containerv1.ListResponse{}
	for _, w := range f.workloads {
		match := w.pg == nil || !f.hidden
		for k, v := range req.Msg.Labels {
			match = match && w.labels[k] == v
		}
		if match {
			out.Workloads = append(out.Workloads, &containerv1.Workload{WorkloadId: w.id, Handle: w.handle, State: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, Spec: &containerv1.WorkloadSpec{Labels: w.labels}})
		}
	}
	return connect.NewResponse(out), nil
}

func (f containerSide) Apply(_ context.Context, req *connect.Request[containerv1.ApplyRequest]) (*connect.Response[containerv1.ApplyResponse], error) {
	sp := req.Msg.Spec
	f.mu.Lock()
	defer f.mu.Unlock()
	w := &fakeWL{id: sp.WorkloadId, handle: "h-" + sp.WorkloadId, labels: sp.Labels, version: f.version}
	if len(f.versions) > 0 {
		w.version, f.versions = f.versions[0], f.versions[1:]
	}
	if len(f.libcs) > 0 {
		w.libc, f.libcs = f.libcs[0], f.libcs[1:]
	}
	if len(sp.Mounts) > 0 {
		w.vol = sp.Mounts[0].VolumeId
	}
	f.workloads[w.id] = w
	return connect.NewResponse(&containerv1.ApplyResponse{Workload: &containerv1.Workload{WorkloadId: w.id, Handle: w.handle}}), nil
}

func (f containerSide) Stop(context.Context, *connect.Request[containerv1.StopRequest]) (*connect.Response[containerv1.StopResponse], error) {
	return connect.NewResponse(&containerv1.StopResponse{}), nil
}

func (f containerSide) Delete(_ context.Context, req *connect.Request[containerv1.DeleteRequest]) (*connect.Response[containerv1.DeleteResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range f.workloads {
		if w.handle == req.Msg.Handle {
			delete(f.workloads, id)
			if c := f.copies[w.vol]; c != nil {
				c.running = false
			}
		}
	}
	return connect.NewResponse(&containerv1.DeleteResponse{}), nil
}

func (f *fakeHost) find(handle string) *fakeWL {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.workloads {
		if w.handle == handle {
			return w
		}
	}
	return nil
}

func (f containerSide) PortForward(_ context.Context, st *connect.BidiStream[containerv1.PortForwardRequest, containerv1.PortForwardResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	w := f.find(m.GetStart().GetHandle())
	if w == nil || w.pg == nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("nothing answers"))
	}
	if err := st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Connected{Connected: true}}); err != nil {
		return err
	}
	ours, theirs := net.Pipe()
	go w.pg.serve(theirs)
	go func() {
		defer func() { _ = ours.Close() }()
		for {
			m, err := st.Receive()
			if err != nil {
				return
			}
			if _, err := ours.Write(m.GetData()); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := ours.Read(buf)
		if err != nil {
			return nil
		}
		if err := st.Send(&containerv1.PortForwardResponse{Msg: &containerv1.PortForwardResponse_Data{Data: bytes.Clone(buf[:n])}}); err != nil {
			_ = ours.Close()
			return err
		}
	}
}

func (f containerSide) Exec(_ context.Context, st *connect.BidiStream[containerv1.ExecRequest, containerv1.ExecResponse]) error {
	m, err := st.Receive()
	if err != nil {
		return err
	}
	start := m.GetStart()
	script, env := start.Command[2], start.Env
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(script); err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
	}
	w := f.find(start.Handle) // after the hook, which may have removed it
	if w == nil {
		return connect.NewError(connect.CodeNotFound, errors.New("no such workload"))
	}
	out := func(s string) error {
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stdout{Stdout: []byte(s)}})
	}
	end := func(code int32, stderr string) error {
		if stderr != "" {
			_ = st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_Stderr{Stderr: []byte(stderr + "\n")}})
		}
		return st.Send(&containerv1.ExecResponse{Msg: &containerv1.ExecResponse_ExitCode{ExitCode: code}})
	}
	files := func() (map[string][]byte, error) { // stdin as a tar; an error when the caller broke off
		var in bytes.Buffer
		for {
			m, err := st.Receive()
			if err != nil {
				return nil, err
			}
			if m.GetCloseStdin() {
				break
			}
			in.Write(m.GetStdin())
		}
		got := map[string][]byte{}
		for tr := tar.NewReader(&in); ; {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return got, nil
			}
			if err != nil {
				return nil, err
			}
			if got[h.Name], err = io.ReadAll(tr); err != nil {
				return nil, err
			}
		}
	}
	eng := backup.EngineByName("postgres")
	switch script {
	case eng.Facts:
		f.mu.Lock()
		c := f.copies[w.vol]
		f.mu.Unlock()
		if c == nil || !c.running {
			return end(2, "no server")
		}
		_ = out("app,postgres\n")
		return end(0, "")
	case eng.Version:
		_ = out(cmp.Or(w.version, f.version) + "\n")
		return end(0, "")
	case eng.Post:
		return end(0, "")
	case baseScript:
		return f.baseBackup(w.pg, env["KILD_LABEL"], out, end)
	case scriptLocal:
		rows, e := w.pg.answer(env["KILD_SQL"])
		if e != nil {
			return end(3, "ERROR:  "+e.Message)
		}
		for _, r := range rows {
			_ = out(strings.Join(r, "|") + "\n")
		}
		return end(0, "")
	case scriptUnlogged:
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = out(f.unlogged)
		return end(0, "")
	case backup.ScriptLibc:
		_ = out(cmp.Or(w.libc, "glibc") + "\n")
		return end(0, "")
	}
	if strings.HasPrefix(script, "command -v pg_basebackup") {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.noTools {
			return end(1, "")
		}
		return end(0, "")
	}
	if strings.Contains(script, "CREATE ROLE") {
		return end(0, "")
	}
	f.mu.Lock()
	c := f.copies[w.vol]
	if c == nil {
		c = &fakeCopy{}
		f.copies[w.vol] = c
	}
	f.mu.Unlock()
	if w.pg != nil {
		return end(127, "the fake database does not know this script")
	}
	switch script {
	case scriptUnpack, scriptLog:
		got, err := files()
		if err != nil {
			return end(2, "unexpected end of archive")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if script == scriptUnpack {
			*c = fakeCopy{files: got, base: true}
		} else {
			c.segs, c.wal, c.upTo = got, true, env["KILD_END"]
		}
		return end(0, "")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch script {
	case scriptState:
		for k, on := range map[string]bool{"base": c.base, "wal=" + c.upTo: c.wal, "done": c.done, "finished": strings.Contains(c.log, msgReady), "target": c.target} {
			if on {
				_ = out(k + "\n")
			}
		}
	case scriptStart:
		if env["KILD_RECOVER"] == "1" {
			c.timeline = regexp.MustCompile(`recovery_target_timeline=([a-z0-9]+)'`).FindStringSubmatch(env["KILD_ARGS"])[1]
			c.target, c.at, c.inclusive = false, time.Time{}, !strings.Contains(env["KILD_ARGS"], "recovery_target_inclusive=off")
			if m := regexp.MustCompile(`recovery_target_time=([0-9][^']+)\+00'`).FindStringSubmatch(env["KILD_ARGS"]); m != nil {
				at, err := time.Parse("2006-01-02 15:04:05.999999", m[1])
				if err != nil {
					return end(1, err.Error())
				}
				c.target, c.at = true, at
			}
			c.recover(f.slow)
		} else {
			c.running = true
		}
	case scriptPoll:
		_ = out(cmp.Or(c.exit, "up") + "\n" + strconv.FormatUint(f.free>>10, 10) + "\n" + c.hist + "\n" + c.log)
	case scriptReady:
		c.done, c.segs = true, nil
	case scriptStop:
		c.running = false
	case scriptOpen:
		c.running, c.exit, c.args = false, "", env["KILD_ARGS"]
	case scriptClose:
		c.args = ""
	case scriptUp:
		if c.running {
			_ = out("up\n")
		}
	default:
		if strings.Contains(script, "base.ok") {
			c.base = false
			return end(0, "")
		}
		return end(127, "the fake does not know this script")
	}
	return end(0, "")
}

// recover replays the fetched segments over the unpacked base, along the
// history of the timeline it was told, the newest one's file first.
func (c *fakeCopy) recover(never bool) {
	c.log, c.exit, c.hist, c.running, c.rows = "starting point-in-time recovery\n", "", "", false, nil
	if never {
		return
	}
	pos, _ := parseLSN(string(reStart.FindSubmatch(c.files["backup_label"])[1]))
	base := string(reTimeline.FindSubmatch(c.files["backup_label"])[1])
	if c.timeline == "current" {
		c.timeline = base
	}
	n, _ := strconv.ParseUint(c.timeline, 10, 32)
	history := historyName(uint32(n))
	past, _ := parseHistory(string(c.segs[history]))
	if len(past) == 0 && c.timeline != base {
		c.log += "FATAL:  recovery target timeline " + c.timeline + " does not exist\n"
		c.exit = "exit 1"
		return
	}
	asked := ""
	if len(past) > 0 {
		asked = msgSeg + history + "\" from archive\n"
	}
	c.log += asked
	line, begun := []Fork{}, LSN(0) // each timeline, and where it began
	for _, f := range append(past, Fork{Timeline: uint32(n)}) {
		line = append(line, Fork{f.Timeline, begun})
		begun = f.At
	}
	left := func(why string) string { return c.timeline + "\t" + pos.String() + "\t" + why }
	_ = json.Unmarshal(c.files["base/1/rows"], &c.rows)
	seg := int64(segTest)
	for name, b := range c.segs {
		if !strings.HasSuffix(name, ".history") {
			seg = int64(len(b))
		}
	}
	var log []byte
	for at, found := pos.segStart(seg), true; found; at += LSN(seg) {
		found = false
		for _, t := range slices.Backward(line) {
			name := segmentName(t.Timeline, at, seg)
			if b, ok := c.segs[name]; ok && at >= t.At.segStart(seg) {
				c.log += msgSeg + name + "\" from archive\n"
				log, found = append(log, b...), true
				break
			}
		}
	}
	log = append(log, make([]byte, seg)...)
	for _, x := range readLog(log[int64(pos)%seg:], pos) {
		if c.target && (x.At.After(c.at) || !c.inclusive && x.At.Equal(c.at)) {
			c.log += "recovery stopping before commit of transaction 9, time " + x.At.String() + "\n" + asked + msgReady + "\n"
			c.running, c.hist = true, left("before "+x.At.Format("2006-01-02 15:04:05.999999+00"))
			return
		}
		c.rows, pos = append(c.rows, x.Text), x.End
	}
	if c.target {
		c.log += "FATAL:  " + msgEnded + "\n"
		c.exit = "exit 1"
		return
	}
	c.log += asked + msgReady + "\n"
	c.running, c.hist = true, left("no recovery target specified")
}

func (f *fakeHost) baseBackup(pg *fakePG, label string, out func(string) error, end func(int32, string) error) error {
	pg.mu.Lock()
	start := pg.end()
	var rows []string
	for _, c := range pg.commits {
		rows = append(rows, c.Text)
	}
	tli := pg.tli
	pg.mu.Unlock()
	raw, _ := json.Marshal(rows)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, x := range [][2]string{{"backup_label", fmt.Sprintf("START WAL LOCATION: %s (file %s)\nCHECKPOINT LOCATION: %s\nBACKUP METHOD: streamed\nLABEL: kild %s\nSTART TIMELINE: %d\n", start, segmentName(tli, start, pg.seg), start, label, tli)},
		{"PG_VERSION", "17\n"}, {"base/1/rows", string(raw)}} {
		_ = tw.WriteHeader(&tar.Header{Name: x[0], Mode: 0o600, Size: int64(len(x[1]))})
		_, _ = tw.Write([]byte(x[1]))
	}
	_ = tw.Close()
	pg.commit("during base "+label, 100) // log the base needs to be consistent
	if err := out(buf.String()); err != nil {
		return err
	}
	var based func()
	pg.with(func() { based, pg.based = pg.based, nil })
	if based != nil {
		based()
	}
	return end(0, "")
}

func (f volumeSide) Create(_ context.Context, req *connect.Request[volumev1.CreateRequest]) (*connect.Response[volumev1.CreateResponse], error) {
	return connect.NewResponse(&volumev1.CreateResponse{Volume: &volumev1.Volume{VolumeId: req.Msg.Spec.VolumeId}}), nil
}
func (f volumeSide) Delete(_ context.Context, req *connect.Request[volumev1.DeleteRequest]) (*connect.Response[volumev1.DeleteResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.copies, req.Msg.VolumeId)
	return connect.NewResponse(&volumev1.DeleteResponse{}), nil
}
func (f volumeSide) Attach(context.Context, *connect.Request[volumev1.AttachRequest]) (*connect.Response[volumev1.AttachResponse], error) {
	return connect.NewResponse(&volumev1.AttachResponse{Lease: &volumev1.Lease{Generation: 1}}), nil
}
func (f volumeSide) Detach(context.Context, *connect.Request[volumev1.DetachRequest]) (*connect.Response[volumev1.DetachResponse], error) {
	return connect.NewResponse(&volumev1.DetachResponse{}), nil
}
func (f volumeSide) Usage(context.Context, *connect.Request[volumev1.UsageRequest]) (*connect.Response[volumev1.UsageResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&volumev1.UsageResponse{UsedBytes: 1 << 20, SizeBytes: f.size, FreeBytes: f.free}), nil
}
func (f volumeSide) GetCapabilities(context.Context, *connect.Request[volumev1.GetCapabilitiesRequest]) (*connect.Response[volumev1.GetCapabilitiesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&volumev1.GetCapabilitiesResponse{Capabilities: &volumev1.Capabilities{Quota: f.quota, SharedQuota: f.group != nil}}), nil
}
func (f volumeSide) Get(_ context.Context, req *connect.Request[volumev1.GetRequest]) (*connect.Response[volumev1.GetResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&volumev1.GetResponse{Volume: &volumev1.Volume{VolumeId: req.Msg.VolumeId, GroupId: f.group.GetGroupId()}}), nil
}
func (f volumeSide) GetGroup(context.Context, *connect.Request[volumev1.GetGroupRequest]) (*connect.Response[volumev1.GetGroupResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&volumev1.GetGroupResponse{Group: f.group}), nil
}

type fakeComps struct {
	deploy.Components
	c containerv1connect.ContainerServiceClient
	v volumev1connect.VolumeServiceClient
}

func (f *fakeComps) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return f.c, nil
}
func (f *fakeComps) Volume(string) (volumev1connect.VolumeServiceClient, error) { return f.v, nil }

// rig is a Kild server with one running Postgres and its manager.
type rig struct {
	t     *testing.T
	ctx   context.Context
	st    *sqlite.Store
	cfg   *config.Resolver
	bk    *backup.Service
	m     *Manager
	host  *fakeHost
	pg    *fakePG
	env   *domain.Environment
	db    string // the resource
	vol   string
	keys  *rigKeys
	comps *fakeComps
	dir   string        // the server's data; "" = a new one each time it starts
	wait  time.Duration // how long eventually waits

	mu      sync.Mutex
	notices []backup.Notice
	events  []domain.Event
	primary string                             // the member of the group that takes the writes; "" = the database itself
	told    []string                           // what the group heard about slots
	refuses func(slot string, keep bool) error // its answer
	stop    context.CancelFunc
	stopped chan struct{}
}

// rigKeys are master keys that a test can rotate.
type rigKeys struct {
	mu sync.Mutex
	k  backup.MasterKeys
}

func (k *rigKeys) Primary() (string, []byte) { k.mu.Lock(); defer k.mu.Unlock(); return k.k.Primary() }
func (k *rigKeys) Lookup(id string) []byte   { k.mu.Lock(); defer k.mu.Unlock(); return k.k.Lookup(id) }

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newRig(t *testing.T, pg *fakePG) *rig {
	t.Helper()
	host := &fakeHost{workloads: map[string]*fakeWL{}, copies: map[string]*fakeCopy{}, free: 1 << 40, version: strconv.Itoa(pg.version/10000) + ".2"}
	r := openRig(t, t.TempDir(), host, func(mux *http.ServeMux) {
		mux.Handle(containerv1connect.NewContainerServiceHandler(containerSide{fakeHost: host}))
	})
	r.pg = pg
	r.env = r.addEnv(r.project(), "production", pg)
	r.boot()
	t.Cleanup(r.shutdown)
	return r
}

// openRig opens a server's data in dir, with the containers that mount serves.
func openRig(t *testing.T, dir string, host *fakeHost, mount func(*http.ServeMux)) *rig {
	t.Helper()
	ctx := store.WithActor(context.Background(), "usr_test")
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	keys, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: keys})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	r := &rig{t: t, ctx: ctx, st: st, cfg: config.NewResolver(st.ConfigStore(), nil), host: host, wait: 90 * time.Second, db: domain.NewID(domain.PrefixResource), vol: domain.NewID(domain.PrefixResource), keys: &rigKeys{k: backup.StaticKeys(bytes.Repeat([]byte{7}, 32))}}
	for k, v := range map[string]any{"backup.poll.interval": 100, "pitr.flush_interval": 1000, "pitr.check_interval": 1000, "pitr.status_interval": 1000, "pitr.retry.max_backoff": 1000, "pitr.keepalive_interval": 1000, "pitr.disk_check_interval": 1000} {
		r.set(k, v)
	}
	mux := http.NewServeMux()
	mount(mux)
	mux.Handle(volumev1connect.NewVolumeServiceHandler(volumeSide{fakeHost: r.host}))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.CloseClientConnections)
	r.comps = &fakeComps{c: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL), v: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL)}
	r.bk = backup.New(backup.Options{Store: st, Config: r.cfg, Keys: r.keys, DataDir: dir, Components: r.comps, Primary: r.leader})
	return r
}

func (r *rig) project() string {
	r.t.Helper()
	ws := &domain.Workspace{Name: "Team"}
	must(r.t, r.st.CreateWorkspace(r.ctx, ws, ""))
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(r.t, r.st.CreateProject(r.ctx, proj))
	return proj.ID
}

// addEnv makes an environment with the database running on pg.
func (r *rig) addEnv(projectID, name string, pg *fakePG) *domain.Environment {
	r.t.Helper()
	e := r.makeEnv(projectID, name, "postgres:17", "/var/lib/postgresql/data")
	r.deploy(e, pg, 1)
	return e
}

func (r *rig) makeEnv(projectID, name, image, mount string) *domain.Environment {
	r.t.Helper()
	doc := domain.NewDocument()
	doc.Resources[r.vol] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
	doc.Resources[r.db] = &domain.Resource{Kind: domain.KindService, Name: "db", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"},
		Volumes: []domain.VolumeAttachment{{Volume: r.vol, MountPath: mount}}, Spec: json.RawMessage(`{"source":{"image":"` + image + `"}}`)}
	e := &domain.Environment{ProjectID: projectID, Name: name}
	must(r.t, r.st.CreateEnvironment(r.ctx, e, doc))
	return e
}

func (r *rig) deploy(e *domain.Environment, pg *fakePG, rev int64) *domain.Deployment {
	r.t.Helper()
	d := r.deployment(e, "postgres:17", rev)
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	id := "w-" + e.Name
	r.host.workloads[id] = &fakeWL{id: id, handle: "h-" + d.ID, pg: pg, vol: deploy.VolumeKey(e.ID, r.vol), labels: map[string]string{deploy.LabelDeployment: d.ID}}
	return d
}

func (r *rig) deployment(e *domain.Environment, image string, rev int64) *domain.Deployment {
	r.t.Helper()
	return r.deploymentOf(r.db, e, image, rev)
}

func (r *rig) deploymentOf(id string, e *domain.Environment, image string, rev int64) *domain.Deployment {
	r.t.Helper()
	snap, _ := json.Marshal(deploy.Snapshot{Image: image, Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": "pw", "POSTGRES_DB": "app"}})
	d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: id, Revision: rev, State: domain.DeployActive, Snapshot: snap}
	must(r.t, r.st.CreateDeployment(r.ctx, d))
	return d
}

// group makes the database a high-availability group; what runs is its primary.
func (r *rig) group() {
	r.t.Helper()
	r.edit(func(doc *domain.Document) { doc.Resources[r.db].HA = &domain.HAPart{Of: r.db, Part: domain.HADatabase} })
}

func (r *rig) edit(f func(doc *domain.Document)) {
	r.t.Helper()
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(r.t, err)
	doc := head.Document.Clone()
	f(doc)
	addRevision(r, doc)
}

func (r *rig) leader(_ context.Context, _ *domain.Document, resID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cmp.Or(r.primary, resID)
}

// failover loses the primary. Another member, which had the log up to at, takes
// over with its own container and volume.
func (r *rig) failover(at LSN) {
	r.t.Helper()
	r.pg.with(func() { r.pg.stopped = true })
	r.pg.crash()
	next := r.pg.promote(at)
	id, vol := domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource)
	name := fmt.Sprintf("-%d", next.tli)
	r.edit(func(doc *domain.Document) {
		m, v := *doc.Resources[r.db], *doc.Resources[r.vol]
		m.Name, m.HA = m.Name+name, &domain.HAPart{Of: r.db, Part: domain.HAMember}
		m.Volumes = []domain.VolumeAttachment{{Volume: vol, MountPath: m.Volumes[0].MountPath}}
		v.Name, v.HA = v.Name+name, &domain.HAPart{Of: r.db, Part: domain.HAVolume}
		doc.Resources[id], doc.Resources[vol] = &m, &v
	})
	r.run(id, vol, next)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.primary, r.pg = id, next
}

// run deploys a resource of the environment on a volume.
func (r *rig) run(id, vol string, pg *fakePG) {
	r.t.Helper()
	d := r.deploymentOf(id, r.env, "postgres:17", 1)
	r.host.with(func() {
		r.host.workloads["w-"+id] = &fakeWL{id: "w-" + id, handle: "h-" + d.ID, pg: pg, vol: deploy.VolumeKey(r.env.ID, vol), labels: map[string]string{deploy.LabelDeployment: d.ID}}
	})
}

// keepSlot is the group's side of Options.KeepSlot.
func (r *rig) keepSlot(_ context.Context, envID, resID, slot string, keep bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pg == nil || envID != r.env.ID || resID != r.db { // a real Postgres, or another environment's: not a group
		return nil
	}
	r.told = append(r.told, fmt.Sprintf("%s keep=%v made=%v", slot, keep, slices.Contains(r.pg.slotList(), slot)))
	if r.refuses != nil {
		return r.refuses(slot, keep)
	}
	return nil
}

func (r *rig) set(key string, v any) {
	r.t.Helper()
	must(r.t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

// boot starts the server's part: the manager and a job runner for backups.
// shutdown stops it, as a crash would: nothing is said to the database.
func (r *rig) boot() {
	ctx, cancel := context.WithCancel(r.ctx)
	dir := r.dir
	if dir == "" {
		dir = r.t.TempDir()
	}
	r.m = New(Options{Store: r.st, Config: r.cfg, Backups: r.bk, DataDir: dir, KeepSlot: r.keepSlot,
		Publish: func(e domain.Event) { r.mu.Lock(); defer r.mu.Unlock(); r.events = append(r.events, e) },
		Notify: func(_ context.Context, n backup.Notice) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.notices = append(r.notices, n)
		}})
	r.stop, r.stopped = cancel, make(chan struct{})
	m, done := r.m, r.stopped
	go func() {
		var wg sync.WaitGroup
		defer close(done)
		defer wg.Wait()
		wg.Go(func() { m.Run(ctx) })
		wg.Go(func() {
			for pause(ctx, 20*time.Millisecond) {
				l, err := r.st.ListBackups(ctx, store.BackupFilter{States: []store.BackupState{store.BackupQueued}}, store.Page{Limit: 100})
				if err != nil {
					continue
				}
				for _, b := range l.Items {
					_ = r.bk.Run(ctx, b)
				}
			}
		})
	}()
}

func (r *rig) shutdown() { r.stop(); <-r.stopped }

func (r *rig) on() {
	r.t.Helper()
	must(r.t, r.m.Set(r.ctx, r.env.ID, r.db, Change{Enabled: true}))
}

func (r *rig) eventually(what string, f func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(r.wait); !f(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s, _ := json.Marshal(r.status())
			r.t.Fatalf("never happened: %s\nstatus: %s", what, s)
		}
	}
}

func (r *rig) status() *Status {
	r.t.Helper()
	s, err := r.m.Status(r.ctx, r.env.ID, r.db, false)
	must(r.t, err)
	return s
}

func (r *rig) config() *Config {
	r.t.Helper()
	c, err := getConfig(r.ctx, r.st, r.env.ID, r.db)
	must(r.t, err)
	return c
}

func (r *rig) chains() []*Chain {
	r.t.Helper()
	cs, err := listChains(r.ctx, r.st, r.env.ID, r.db)
	must(r.t, err)
	return cs
}

func (r *rig) bases() []*store.Backup {
	r.t.Helper()
	bs, err := listBases(r.ctx, r.st, r.env.ID, r.db)
	must(r.t, err)
	return bs
}

// covered waits until every commit so far can be restored.
func (r *rig) covered() {
	r.t.Helper()
	at := time.Time{}
	r.pg.with(func() { at = r.pg.now() })
	r.eventually("the archive covers "+at.String(), func() bool {
		r.m.Flush(r.ctx, r.env.ID, r.db, time.Now())
		s := r.status()
		return s.CoveredAt != nil && !s.CoveredAt.Before(at)
	})
}

func (r *rig) hasNotice(kind string) *backup.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range r.notices {
		if n.Kind == kind {
			return &n
		}
	}
	return nil
}

func (r *rig) problem(err error, code string) *backup.Problem {
	r.t.Helper()
	var p *backup.Problem
	if !errors.As(err, &p) || p.Code != code {
		r.t.Fatalf("want the problem %s, got %v", code, err)
	}
	if p.What == "" || p.Why == "" || p.Fix == "" {
		r.t.Fatalf("%s does not say what, why and how to fix it: %+v", code, p)
	}
	return p
}

// checkArchive proves that the chain holds the database's log byte for byte,
// without a hole, from its start to its end.
func (r *rig) checkArchive(c *Chain) {
	r.t.Helper()
	dst, _, err := r.bk.OpenDestination(r.ctx, c.DestinationID)
	must(r.t, err)
	ps, err := listPieces(r.ctx, dst, c)
	must(r.t, err)
	joined, end, hole := run(c.live(ps), c.KeepFrom)
	if hole || end < c.End {
		r.t.Fatalf("the archive has a hole at %s (chain ends at %s)", end, c.End)
	}
	pos := c.KeepFrom
	for _, p := range joined {
		b, err := readPiece(r.ctx, r.bk, dst, p)
		must(r.t, err)
		b = b[pos-p.Start:]
		r.pg.mu.Lock()
		want := bytes.Clone(r.pg.wal[pos-r.pg.from:][:len(b)])
		for _, x := range r.pg.commits {
			if !p.Clock.IsZero() && x.Ack.Before(p.Clock) && x.End > p.End {
				r.pg.mu.Unlock()
				r.t.Fatalf("piece %s claims %s, but the commit %q acknowledged at %s ends at %s", p.Key, p.Clock, x.Text, x.Ack, x.End)
			}
		}
		r.pg.mu.Unlock()
		if !bytes.Equal(b, want) {
			r.t.Fatalf("piece %s differs from the database's log", p.Key)
		}
		pos = p.End
	}
}

// restore runs a whole restore to at and returns the restored copy's rows.
func (r *rig) restore(at time.Time) (*store.Restore, *fakeCopy) {
	r.t.Helper()
	rs, err := r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: &at})
	must(r.t, err)
	must(r.t, r.bk.RunRestore(r.ctx, rs))
	return r.restored(rs.ID)
}

func (r *rig) restored(id string) (*store.Restore, *fakeCopy) {
	r.t.Helper()
	rs, err := r.st.GetRestore(r.ctx, id)
	must(r.t, err)
	if rs.State != store.RestoreReady {
		r.t.Fatalf("the restore is %s: %+v\n%+v", rs.State, rs.Error, rs.Steps)
	}
	return rs, r.copyOf(rs)
}

func (r *rig) copyOf(rs *store.Restore) *fakeCopy {
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	return r.host.copies[deploy.VolumeKey(rs.TargetEnvironmentID, rs.StagedVolumeID)]
}

// before is what was committed before a moment.
func (p *fakePG) before(at time.Time) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, c := range p.commits {
		if c.At.Before(at) {
			out = append(out, c.Text)
		}
	}
	return out
}
