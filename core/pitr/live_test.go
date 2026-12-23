package pitr

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/docker"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// The proof on real Postgres servers (D351). CI runs it on amd64 and arm64
// with the oldest and the newest supported major: `just test-pitr`. It drives
// the real archive and the real restore through the real c/docker component.
const (
	liveImages = "KILD_TEST_PITR_IMAGES" // "postgres:13 postgres:19"
	liveServer = "KILD_TEST_PITR_SERVER" // the data directory, in the process that is the server
	liveName   = "kild-pitr-live-"
	liveKeep   = 256 << 20 // pitr.max_retained
	liveWAL    = 128 << 20 // max_wal_size
	liveKills  = 20
)

func liveRig(t *testing.T, dir string) *rig {
	t.Helper()
	p, err := docker.New(&sdk.Env{InstanceID: "pitr-live", StateDir: dir, Logger: slog.New(slog.DiscardHandler)})
	must(t, err)
	var schema struct {
		Properties map[string]struct {
			Default json.RawMessage `json:"default"`
		} `json:"properties"`
	}
	must(t, json.Unmarshal(p.Info.InstanceSchema, &schema))
	conf := map[string]json.RawMessage{}
	for k, v := range schema.Properties {
		if v.Default != nil {
			conf[k] = v.Default
		}
	}
	conf["namePrefix"] = json.RawMessage(strconv.Quote(liveName))
	raw, err := json.Marshal(conf)
	must(t, err)
	must(t, p.Configure(context.Background(), raw))
	t.Cleanup(p.Close)
	r := openRig(t, dir, &fakeHost{workloads: map[string]*fakeWL{}, copies: map[string]*fakeCopy{}, free: 1 << 40}, func(mux *http.ServeMux) { p.Mount(mux) })
	r.dir, r.wait = filepath.Join(dir, "server"), 2*time.Minute
	return r
}

// TestLiveServer is the server that TestLivePostgres kills: a process of its own.
func TestLiveServer(t *testing.T) {
	dir := os.Getenv(liveServer)
	if dir == "" {
		t.Skip("TestLivePostgres starts it")
	}
	liveRig(t, dir).boot()
	time.Sleep(time.Hour)
}

func TestLivePostgres(t *testing.T) {
	images := strings.Fields(os.Getenv(liveImages))
	if len(images) == 0 {
		t.Skip("set " + liveImages + ` (for example "postgres:13 postgres:19") to run against real servers in Docker`)
	}
	for _, image := range images {
		t.Run(image, func(t *testing.T) { testLive(t, image) })
	}
}

func cli(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func testLive(t *testing.T, image string) {
	major, _ := strconv.Atoi(regexp.MustCompile(`:(\d+)`).FindStringSubmatch(image + ":0")[1])
	mount := "/var/lib/postgresql/data"
	if major >= 18 { // the official images moved PGDATA below their volume
		mount = "/var/lib/postgresql"
	}
	clean := func() {
		if ids := strings.Fields(cli(t, "ps", "-aq", "--filter", "name="+liveName)); len(ids) > 0 {
			cli(t, append([]string{"rm", "-fv"}, ids...)...)
		}
		if vs := strings.Fields(cli(t, "volume", "ls", "-q", "--filter", "name="+liveName)); len(vs) > 0 {
			cli(t, append([]string{"volume", "rm", "-f"}, vs...)...)
		}
	}
	clean()
	t.Cleanup(clean)
	for _, img := range []string{image, "docker.io/library/busybox:1.37"} { // c/docker's portForwardImage
		cli(t, "pull", "-q", img)
	}

	dir := t.TempDir()
	r := liveRig(t, dir)
	for k, v := range map[string]any{"pitr.max_retained": liveKeep, "pitr.spool.max": 16 << 20, "pitr.base.retry": 10_000} {
		r.set(k, v)
	}
	r.env = r.makeEnv(r.project(), "production", image, mount)
	d := r.deployment(r.env, image, 1)
	c, err := r.comps.Container("")
	must(t, err)
	res, err := c.Apply(r.ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: &containerv1.WorkloadSpec{
		WorkloadId: "db", Image: &containerv1.Image{Ref: image},
		Process: &containerv1.Process{Command: []string{"postgres", "-c", "track_commit_timestamp=on", "-c", fmt.Sprintf("max_wal_size=%dMB", liveWAL>>20)}},
		Env:     map[string]string{"POSTGRES_PASSWORD": "pw", "POSTGRES_DB": "app"},
		Mounts:  []*containerv1.Mount{{VolumeId: deploy.VolumeKey(r.env.ID, r.vol), Path: mount, Name: "data"}},
		Labels:  map[string]string{deploy.LabelDeployment: d.ID, deploy.LabelResource: r.db},
		Stop:    &containerv1.StopPolicy{Signal: "SIGINT", GracePeriodMs: 60_000},
	}}))
	must(t, err)
	name := res.Msg.GetWorkload().GetHandle() // c/docker's handle is the container's name
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the database's log:\n%s", cli(t, "logs", "--tail", "80", name))
		}
	})
	r.m = New(Options{Store: r.st, Config: r.cfg, Backups: r.bk, DataDir: filepath.Join(dir, "asks")}) // only to ask and to switch it on
	db := &liveDB{r: r}
	r.eventually("the database answers", func() bool { _, err := db.try("SELECT 1"); return err == nil })
	db.ask("CREATE TABLE t (id bigserial PRIMARY KEY, v text)")
	r.on()

	// The server is killed twenty times while rows are written.
	srv := startServer(t, dir)
	r.eventually("the first base backup", func() bool { ws, _ := windows(r.chains(), r.bases()); return len(ws) == 1 })
	wr := db.write()
	defer wr.stop()
	moved, end := 0, LSN(0)
	for i := range liveKills {
		time.Sleep(time.Duration(2500+rand.IntN(3500)) * time.Millisecond)
		srv.kill()
		if e := r.chains()[0].End; e > end {
			moved, end = moved+1, e
		}
		if i < liveKills-1 {
			srv = startServer(t, dir)
		}
	}
	if moved < liveKills/2 {
		t.Fatalf("the archive moved in only %d of %d runs: the kills proved nothing", moved, liveKills)
	}
	r.boot()
	t.Cleanup(r.shutdown)
	covered := db.covered()
	first := r.chains()[0]
	db.oneArchive(first.ID)
	rows := db.rows()
	from := *r.status().Earliest
	rows = slices.DeleteFunc(rows, func(x liveRow) bool { return !x.at.After(from) })
	t.Logf("%d rows in the window, the archive moved in %d of %d runs", len(rows), moved, liveKills)
	db.check("the middle of the kills", rows[len(rows)/2].at) // a commit's own moment: that commit is not in the copy
	db.check("everything", covered)

	// A clean stop does not wait for the archive, and loses nothing.
	began := time.Now()
	cli(t, "stop", "-t", "60", name)
	stopped := time.Now()
	if code := cli(t, "inspect", "-f", "{{.State.ExitCode}}", name); code != "0" || stopped.Sub(began) > 30*time.Second {
		t.Fatalf("stopping took %s and ended with exit code %s", stopped.Sub(began), code)
	}
	r.eventually("stopped, and the last piece is in the archive", func() bool {
		_, ok := r.m.Covers(r.ctx, r.env.ID, r.db)
		return ok && r.status().State == StateStopped
	})
	covered = *r.status().CoveredAt
	db.start(name)
	for _, x := range db.rows() {
		if !x.at.Before(covered) && x.at.Before(stopped) {
			t.Fatalf("row %d was committed at %s, before the stop at %s, and the window ends at %s", x.id, x.at, stopped, covered)
		}
	}
	db.check("the clean stop", covered)

	// So does a crash.
	cli(t, "kill", "-s", "KILL", name)
	db.start(name)
	covered = db.covered()
	db.oneArchive(first.ID)
	db.check("after a crash", covered)

	// The destination is gone and the database writes far more than the slot may keep.
	repair := r.broken()
	wr.reset()
	written := 0
	for ; written < 3*(liveKeep+liveWAL); written += 32 << 20 {
		db.ask("SELECT count(pg_logical_emit_message(false, 'kild', repeat('x', 1048576))) FROM generate_series(1, 32)")
	}
	db.ask("CHECKPOINT")
	db.ask("CHECKPOINT") // the slot is invalidated by one and its log removed by the same or the next
	kept, _ := strconv.Atoi(db.ask("SELECT sum(size) FROM pg_ls_waldir()")[0][0])
	n, failed, longest := wr.report()
	t.Logf("%d MiB written, %d MiB of log kept, %d commits meanwhile, the slowest took %s", written>>20, kept>>20, n, longest)
	if kept > liveKeep+liveWAL+128<<20 {
		t.Fatalf("the database keeps %d MiB of log", kept>>20)
	}
	if n < 20 || failed > 0 || longest > 10*time.Second {
		t.Fatalf("writes stopped: %d commits, %d errors, the slowest took %s", n, failed, longest)
	}
	repair()
	r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != first.ID })
	r.eventually("a second window", func() bool { ws, _ := windows(r.chains(), r.bases()); return len(ws) == 2 })
	_, gaps := windows(r.chains(), r.bases())
	if len(gaps) != 1 || r.hasNotice("pitr.gap") == nil {
		t.Fatalf("nobody is told about the gap: %+v", gaps)
	}
	_, err = r.m.Plan(r.ctx, r.env.ID, r.db, "", gaps[0].From.Add(gaps[0].To.Sub(gaps[0].From)/2))
	_ = r.problem(err, "target_in_gap")
	db.check("the new archive", db.covered())

	// What the archive can't hold is known.
	db.ask("CREATE UNLOGGED TABLE scratch (id int)")
	if _, ok := r.m.Covers(r.ctx, r.env.ID, r.db); ok {
		t.Fatal("the archive claims an unlogged table")
	}
	l, err := r.bk.Live(r.ctx, r.env.ID, r.db)
	must(t, err)
	w, err := l.Workload(r.ctx)
	must(t, err)
	if names, err := unlogged(r.ctx, w, nil); err != nil || names != "app.scratch" {
		t.Fatalf("unlogged tables: %q %v", names, err)
	}
	if got, err := r.m.asksLocally(l)(r.ctx, slotsSQL); err != nil || len(got) != 1 || len(got[0]) != 6 {
		t.Fatalf("through the container's own socket: %q %v", got, err)
	}

	// Off leaves nothing behind.
	must(t, r.m.Set(r.ctx, r.env.ID, r.db, Change{}))
	r.eventually("the limit is gone (a reload takes a moment)", func() bool { return db.ask("SHOW max_slot_wal_keep_size")[0][0] == "-1" })
	if s := db.ask("SELECT count(*) FROM pg_replication_slots"); s[0][0] != "0" {
		t.Fatalf("slots after turning it off: %v", s)
	}
}

type server struct{ cmd *exec.Cmd }

func startServer(t *testing.T, dir string) *server {
	t.Helper()
	s := &server{cmd: exec.Command(os.Args[0], "-test.run=^TestLiveServer$", "-test.timeout=1h")}
	s.cmd.Env = append(os.Environ(), liveServer+"="+dir)
	out, err := os.OpenFile(filepath.Join(dir, "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(t, err)
	s.cmd.Stdout, s.cmd.Stderr = out, out
	must(t, s.cmd.Start())
	_ = out.Close()
	t.Cleanup(func() {
		s.kill()
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(dir, "server.log"))
			t.Logf("the server's log ends with:\n%s", b[max(0, len(b)-8<<10):])
		}
	})
	return s
}

func (s *server) kill() {
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

// liveDB asks the running database as its user would.
type liveDB struct{ r *rig }

type liveRow struct {
	id int64
	at time.Time // when it was committed, by Postgres' own record
}

func (d *liveDB) open() (*pgconn.PgConn, error) {
	l, err := d.r.bk.Live(d.r.ctx, d.r.env.ID, d.r.db)
	if err != nil {
		return nil, err
	}
	return d.r.m.connect(d.r.ctx, l, "test", false)
}

func (d *liveDB) try(sql string) ([][]string, error) {
	pc, err := d.open()
	if err != nil {
		return nil, err
	}
	defer closeConn(d.r.ctx, pc)
	return d.r.m.rows(d.r.ctx, pc, sql)
}

func (d *liveDB) ask(sql string) [][]string {
	d.r.t.Helper()
	rows, err := d.try(sql)
	must(d.r.t, err)
	return rows
}

// start waits for the database too: the archive still counts as protected while it replays its log.
func (d *liveDB) start(name string) {
	d.r.t.Helper()
	cli(d.r.t, "start", name)
	d.r.eventually("the database answers", func() bool { _, err := d.try("SELECT 1"); return err == nil })
	d.r.protected()
}

func (d *liveDB) rows() (out []liveRow) {
	d.r.t.Helper()
	for _, x := range d.ask("SELECT id::text, (extract(epoch FROM pg_xact_commit_timestamp(xmin)) * 1000000)::bigint::text FROM t ORDER BY t.id") {
		id, err1 := strconv.ParseInt(x[0], 10, 64)
		us, err2 := strconv.ParseInt(x[1], 10, 64)
		must(d.r.t, errors.Join(err1, err2))
		if n := len(out); n > 0 && us < out[n-1].at.UnixMicro() {
			d.r.t.Fatalf("row %d was committed before the one before it: the test's writer is not alone", id)
		}
		out = append(out, liveRow{id, time.UnixMicro(us).UTC()})
	}
	return out
}

// covered waits until the archive holds everything committed so far.
func (d *liveDB) covered() time.Time {
	d.r.t.Helper()
	rows := d.rows()
	last := rows[len(rows)-1].at
	d.r.eventually("the archive holds the last row", func() bool {
		d.r.m.Flush(d.r.ctx, d.r.env.ID, d.r.db, time.Now())
		s := d.r.status()
		return s.CoveredAt != nil && s.CoveredAt.After(last)
	})
	return *d.r.status().CoveredAt
}

// oneArchive says that nothing broke the first archive, and nothing is missing in it.
func (d *liveDB) oneArchive(id string) {
	d.r.t.Helper()
	cs := d.r.chains()
	if len(cs) != 1 || cs[0].ID != id || cs[0].EndedAt != nil {
		d.r.t.Fatalf("the archive was not continued: %+v", cs)
	}
	dst, _, err := d.r.bk.OpenDestination(d.r.ctx, cs[0].DestinationID)
	must(d.r.t, err)
	ps, err := listPieces(d.r.ctx, dst, cs[0])
	must(d.r.t, err)
	if _, end, hole := run(ps, cs[0].KeepFrom); hole || end < cs[0].End {
		d.r.t.Fatalf("the archive has a hole at %s and claims to reach %s", end, cs[0].End)
	}
}

// check restores to a moment: the copy must hold exactly the rows committed before it.
func (d *liveDB) check(what string, at time.Time) {
	r := d.r
	r.t.Helper()
	began := time.Now()
	rs, err := r.bk.StartRestore(r.ctx, backup.RestoreRequest{SourceEnvironmentID: r.env.ID, SourceResourceID: r.db, TargetTime: &at})
	must(r.t, err)
	runErr := r.bk.RunRestore(r.ctx, rs)
	rs = r.reload(rs.ID)
	if runErr != nil || rs.State != store.RestoreReady {
		r.t.Fatalf("%s: the restore is %s: %v %+v\n%+v", what, rs.State, runErr, rs.Error, rs.Steps)
	}
	var w struct {
		Handle string `json:"handle"`
	}
	must(r.t, json.Unmarshal(rs.Work, &w))
	c, err := r.comps.Container("")
	must(r.t, err)
	got, code, stderr, err := (&backup.Workload{Client: c, Handle: w.Handle}).Output(r.ctx,
		`psql -X -At -U postgres -d app -c "SELECT count(*) || ' ' || coalesce(max(id), 0) || ' ' || md5(coalesce(string_agg(id::text, ',' ORDER BY id), '')) FROM t"`, nil)
	if err != nil || code != 0 {
		r.t.Fatalf("%s: ask the copy: %v, exit code %d: %s", what, err, code, stderr)
	}
	var ids []string
	last := int64(0)
	for _, x := range d.rows() {
		if x.at.Before(at.Truncate(time.Microsecond)) {
			ids, last = append(ids, strconv.FormatInt(x.id, 10)), x.id
		}
	}
	sum := md5.Sum([]byte(strings.Join(ids, ",")))
	if want := fmt.Sprintf("%d %d %s", len(ids), last, hex.EncodeToString(sum[:])); got != want || len(ids) == 0 {
		r.t.Fatalf("%s: restored to %s: the copy holds %q, and before that moment were committed %q", what, at.Format(time.RFC3339Nano), got, want)
	}
	r.t.Logf("%s: %d rows restored exactly to %s in %s", what, len(ids), at.Format(time.RFC3339Nano), time.Since(began).Round(time.Second))
	_, err = r.bk.Abort(r.ctx, rs.ID)
	must(r.t, err)
}

// liveWriter commits one row after the other, alone, so that the order of the
// commits in the log is their order in time.
type liveWriter struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu        sync.Mutex
	n, failed int
	longest   time.Duration
}

func (d *liveDB) write() *liveWriter {
	ctx, cancel := context.WithCancel(d.r.ctx)
	w := &liveWriter{cancel: cancel, done: make(chan struct{})}
	m := d.r.m // the server's part is started again meanwhile
	go func() {
		defer close(w.done)
		var pc *pgconn.PgConn
		for n := 0; pause(ctx, 5*time.Millisecond); n++ {
			began := time.Now()
			var err error
			if pc == nil {
				if l, e := d.r.bk.Live(ctx, d.r.env.ID, d.r.db); e != nil {
					err = e
				} else {
					pc, err = m.connect(ctx, l, "test-writer", false)
				}
			}
			if err == nil {
				// Every other commit is acknowledged before its log is on disk.
				_, err = m.rows(ctx, pc, "SET synchronous_commit = "+[]string{"on", "off"}[n%2]+"; INSERT INTO t (v) VALUES (repeat(md5(random()::text), 64))")
			}
			w.mu.Lock()
			if err == nil {
				w.n++
			} else if ctx.Err() == nil {
				w.failed++
			}
			w.longest = max(w.longest, time.Since(began))
			w.mu.Unlock()
			if err != nil && pc != nil {
				closeConn(ctx, pc)
				pc = nil
			}
		}
		if pc != nil {
			closeConn(ctx, pc)
		}
	}()
	return w
}

func (w *liveWriter) stop() { w.cancel(); <-w.done }

func (w *liveWriter) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n, w.failed, w.longest = 0, 0, 0
}

func (w *liveWriter) report() (n, failed int, longest time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n, w.failed, w.longest
}
