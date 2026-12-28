package pgupgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// clients write as fast as they can until the returned function is called.
func (r *rig) clients() (stop func()) {
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			r.f.write()
			time.Sleep(200 * time.Microsecond)
		}
	}()
	return func() { cancel(); <-done }
}

func has(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Fatalf("%q is not in: %s", w, text)
		}
	}
}

func (r *rig) failed(x *store.Restore, code string) {
	r.t.Helper()
	if x.State != store.RestoreFailed || x.Error == nil || x.Error.Code != code {
		r.t.Fatalf("%s %+v, want %s\n%s", x.State, x.Error, code, r.log(x.ID))
	}
	if x.Error.What == "" || x.Error.Why == "" || x.Error.Fix == "" {
		r.t.Fatalf("an error without what, why or how: %+v", x.Error)
	}
	if v := view(x, workOf(x)); !v.NoHarm {
		r.t.Fatal("it says that the old version is not back")
	}
}

// Everything works, with clients that never stop writing. No row is lost, no
// password is seen anywhere, and the old volume is as it was when writes stopped.
func TestUpgrade(t *testing.T) {
	t.Parallel()
	for _, m := range []string{MethodDump, MethodLink} {
		t.Run(m, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, "postgres:16")
			stop := r.clients()
			x := r.upgraded("postgres:18", method(m))
			for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(time.Millisecond) {
				if s := r.state(); s.Writes != nil && s.Writes.Rows > 0 { // the new version took one
					break
				}
			}
			stop()
			r.whole(18)
			w := workOf(x)
			if w.Method != m || r.switches != 1 || r.flushed != 1 || w.Compared == nil || w.Compared.Hashed != 2 {
				t.Fatalf("%+v, %d switches, %d flushes", w.Compared, r.switches, r.flushed)
			}
			c := r.f.serving()
			if c.Role != newCluster(16).Role || c.Conf["work_mem"] != "8MB" {
				t.Fatalf("the password or the settings did not come along: %+v", c)
			}
			if old := r.f.vols[r.key(r.vol)]; old == nil || old.data["pgdata"].Major != 16 || old.holder != "" {
				t.Fatalf("the old volume: %+v", old)
			}
			s := r.state()
			if s.Phase != "upgraded" || !s.Run.CanRevert || s.Writes == nil || !s.Writes.Known || s.Writes.Rows == 0 {
				t.Fatalf("%+v %+v", s, s.Writes)
			}
			if len(r.said) != 1 || r.said[0].Kind != "pgupgrade.finished" {
				t.Fatalf("%+v", r.said)
			}
			r.noSecret()
		})
	}
}

func (r *rig) noSecret() {
	r.t.Helper()
	all := r.f.seen.String()
	must(r.t, each(r.ctx, r.st, "", func(x *store.Restore) bool {
		raw, _ := json.Marshal(x)
		all += string(raw) + string(x.Work) + r.log(x.ID)
		return true
	}))
	raw, _ := json.Marshal(r.said)
	if all += string(raw); strings.Contains(all, secret) {
		i := strings.Index(all, secret)
		r.t.Fatalf("a password is shown: %s", all[max(0, i-300):i])
	}
}

func TestUpgradeExtensionMissing(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "pgvector/pgvector:pg16")
	r.f.serving().Ext["vector"] = "0.8.0"
	x, err := r.act(ActRehearse, image("postgres:17"))
	must(t, err)
	x = r.finish(x.ID)
	r.failed(x, "extensions_missing")
	has(t, x.Error.Why+x.Error.Fix, "vector", "pgvector/pgvector:pg17")
	if slices.Contains(r.f.ran, "base") || len(r.f.vols) != 1 {
		t.Fatalf("it was found only after the copy: %v", r.f.ran)
	}
	r.whole(16)
	r.upgraded("pgvector/pgvector:pg17") // and with that image it works
	if r.whole(17); r.f.serving().Ext["vector"] == "" {
		t.Fatal("the extension is gone")
	}
}

func TestUpgradeCollation(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		from, to, method string
		anew             bool
	}{
		{"postgres:16-alpine", "postgres:17", MethodDump, true},         // musl to glibc
		{"postgres:16", "postgres:17-alpine", MethodDump, true},         // and back
		{"postgres:16-bullseye", "postgres:17", MethodDump, true},       // another glibc
		{"postgres:16-bullseye", "postgres:17", MethodLink, true},       // the indexes are copied as they are
		{"postgres:16", "postgres:17", MethodLink, false},               // nothing changed
		{"postgres:16-alpine", "postgres:17-alpine", MethodLink, false}, // nothing changed
	} {
		t.Run(c.from+" "+c.to+" "+c.method, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, c.from)
			w := workOf(r.rehearsed(c.to, method(c.method)))
			said := slices.ContainsFunc(w.Findings, func(f Finding) bool {
				return f.Code == "text_sorts_differently" && strings.Contains(f.Why, "takes longer")
			})
			if said != c.anew {
				t.Fatalf("said %v: %+v", said, w.Findings)
			}
			if r.f.reindexed != (c.anew && c.method == MethodLink) || c.method == MethodDump && r.f.roots != c.anew {
				t.Fatalf("indexes built again: %v, rows sorted into partitions again: %v", r.f.reindexed, r.f.roots)
			}
		})
	}
	r := newRig(t, 16, "postgres:16-alpine")
	x, err := r.act(ActRehearse, image("postgres:17"), method(MethodLink))
	must(t, err)
	r.failed(r.finish(x.ID), "method_impossible")
}

// Nothing of a rehearsal reaches the live database, and nothing written during it is lost.
func TestUpgradeRehearsalOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t, 15, "postgres:15")
	before, gen := fakeServer{r}.list(r.ctx)[0].ID, r.f.vols[r.key(r.vol)].gen
	stop := r.clients()
	x := r.rehearsed("postgres:17")
	seen := workOf(x).Compared.Rows
	stop()
	r.whole(15)
	if now := (fakeServer{r}).list(r.ctx); len(now) != 1 || now[0].ID != before || r.switches != 0 || r.f.vols[r.key(r.vol)].gen != gen || len(r.f.vols) != 1 {
		t.Fatalf("the rehearsal touched the live database: %d switches, volumes %d", r.switches, len(r.f.vols))
	}
	if slices.Contains(r.f.ran, "copy") {
		t.Fatal("a rehearsal copied the live volume")
	}
	if w := workOf(x); w.StopIntent || w.NewDeploymentID != "" || w.EstimateMs <= 0 || w.EstimateMaxMs <= w.EstimateMs {
		t.Fatalf("%+v", w)
	}
	r.f.write()
	run := r.finish(r.started().ID)
	if n := workOf(run).Compared.Rows; n != r.f.acked+3 || n <= seen {
		t.Fatalf("the upgrade compared %d rows, and there are %d", n, r.f.acked+3)
	}
	r.whole(17)
}

// Without a rehearsal: only when asked for, with the word for what that costs, and the check comes before the stop.
func TestUpgradeUnrehearsed(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	skip := func(q *Request) { q.Skip = true }
	_, err := r.act(ActRun, skip, image("postgres:17"))
	var p *backup.Problem
	if !errors.As(err, &p) || p.Code != "confirm_mismatch" || !strings.Contains(p.Why, "nobody knows how long") || !strings.Contains(p.Why, "6h,") {
		t.Fatalf("%v", err)
	}
	if _, err := r.act(ActRun, skip, sure); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("without an image: %v", err)
	}
	x, err := r.act(ActRun, skip, sure, image("postgres:17"))
	must(t, err)
	if s := r.state(); s.Phase != "running" || s.StopLimitMs != 6*3_600_000 {
		t.Fatalf("%+v", s)
	}
	if x = r.finish(x.ID); x.State != store.RestoreSwapped || workOf(x).Method != MethodDump {
		t.Fatalf("%s %+v\n%s", x.State, x.Error, r.log(x.ID))
	}
	r.whole(17)

	// One that fits is used: the estimate and the method come from it.
	r = newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	x, err = r.act(ActRun, skip, sure, image("postgres:17"))
	must(t, err)
	if w := workOf(x); w.Unrehearsed || w.EstimateMs == 0 {
		t.Fatalf("%+v", w)
	}
}

func TestUpgradeDisk(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.f.free = 200 << 20
	_, err := r.act(ActRehearse, image("postgres:17"))
	if problemCode(err) != "disk_full" {
		t.Fatal(err)
	}
	has(t, err.Error(), "is free", "Free space")
	r.f.free = 1 << 40
	r.rehearsed("postgres:17")
	r.f.free = 200 << 20 // it got less since
	r.failed(r.finish(r.started().ID), "disk_full")
	if r.whole(16); slices.Contains(r.f.ran, "copy") {
		t.Fatal("it stopped the database for nothing")
	}
	r.f.free = 1 << 40
	for _, at := range []string{"copy", "dump", "restore", "finish"} { // it fills up while it works
		r.f.say = func(name, _ string) (int32, string) {
			if name == at {
				return 1, "could not write: No space left on device"
			}
			return 0, ""
		}
		r.failed(r.finish(r.started().ID), "disk_full")
		if r.whole(16); len(r.f.vols) != 1 {
			t.Fatalf("%s: the half copy is still there", at)
		}
	}
	r.f.say = nil
	r.finish(r.started().ID)
	r.whole(17)
}

func TestUpgradeCompareFails(t *testing.T) {
	t.Parallel()
	for name, harm := range map[string]func(*cluster){
		"a row is missing":        func(c *cluster) { c.Rows["app.orders"]-- },
		"a table is missing":      func(c *cluster) { delete(c.Rows, "app.users") },
		"an extension is missing": func(c *cluster) { delete(c.Ext, "pg_trgm") },
		"another password":        func(c *cluster) { c.Role += "x" },
	} {
		for _, m := range []string{MethodDump, MethodLink} {
			t.Run(name+" "+m, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, 16, "postgres:16")
				r.f.serving().Ext["pg_trgm"] = "1.6"
				r.rehearsed("postgres:17", method(m))
				r.f.restoring = harm
				x := r.finish(r.started().ID)
				r.failed(x, "compare_failed")
				if n := len(workOf(x).Compared.Differences); n != 1 || r.switches != 0 {
					t.Fatalf("%d differences, %d switches", n, r.switches)
				}
				r.whole(16)
				if len(r.f.vols) != 1 || len(r.said) != 1 || r.said[0].Kind != "pgupgrade.failed" {
					t.Fatalf("%d volumes, said %+v", len(r.f.vols), r.said)
				}
				r.noSecret()
			})
		}
	}
}

func TestUpgradeRevertWarns(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.upgraded("postgres:17")
	was := r.f.acked
	_, err := r.act(ActRevert)
	if problemCode(err) != "confirm_mismatch" {
		t.Fatal(err)
	}
	has(t, err.Error(), "Nothing was written")
	for range 5 {
		r.f.write()
	}
	_, err = r.act(ActRevert)
	has(t, fmt.Sprint(err), "5 changed rows")
	r.f.serving().Reset = "crashed" // the server lost count
	if _, err = r.act(ActRevert); !strings.Contains(fmt.Sprint(err), "can't be told") {
		t.Fatal(err)
	}
	r.f.serving().Reset = "today"

	must(t, r.st.CreateBackupDestination(r.ctx, &store.BackupDestination{Name: "here", Kind: backup.KindLocal, IsDefault: true}))
	x, err := r.act(ActRevert, sure, func(q *Request) { q.SaveFirst = true })
	must(t, err)
	done := make(chan *store.Restore)
	go func() { done <- r.finish(x.ID) }()
	var b *store.Backup
	for end := time.Now().Add(time.Minute); b == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the newer data is not backed up first")
		}
		if id := r.get(x.ID).PreRestoreBackupID; id != "" {
			b, err = r.st.GetBackup(r.ctx, id)
			must(t, err)
		}
	}
	if c := r.f.serving(); c == nil || c.Major != 17 {
		t.Fatal("it went back before the newer data was saved")
	}
	b.State = store.BackupSucceeded
	must(t, r.st.UpdateBackup(r.ctx, b))
	if x = <-done; x.State != store.RestoreSwapped {
		t.Fatalf("%+v\n%s", x.Error, r.log(x.ID))
	}
	r.f.acked = was // what was written since is in the other volume
	r.whole(16)
	w := workOf(x)
	newer := r.f.vols[r.key(w.Spare)]
	if newer == nil || newer.data["pgdata"].Rows["app.orders"] != was+5 || w.SpareUntil == nil {
		t.Fatalf("the newer data is gone: %+v", w)
	}
	if of := workOf(r.get(w.Of)); of.Spare != "" || of.Reverted != x.ID {
		t.Fatalf("the upgrade still means to delete the volume in use: %+v", of)
	}
	if _, err := r.act(ActRevert, sure); problemCode(err) != "no_way_back" {
		t.Fatal(err)
	}
	// And forward again.
	if x = r.finish(r.started().ID); x.State != store.RestoreSwapped {
		t.Fatalf("%+v\n%s", x.Error, r.log(x.ID))
	}
	r.whole(17)
}

// Kild dies between every two lines of the switch and starts again: writers
// never lose a row, and the switch happens once.
func TestUpgradeResumes(t *testing.T) {
	t.Parallel()
	points := []string{"intent", "stopped", "copied", "upgraded", "compared", "proved", "switched", "released", "started"}
	for _, mode := range []string{ModeRun, ModeRevert} {
		for _, at := range points {
			if mode == ModeRevert && slices.Contains([]string{"copied", "upgraded", "compared", "proved"}, at) {
				continue
			}
			t.Run(mode+" "+at, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, 16, "postgres:16")
				to, was := 17, r.f.acked
				var x *store.Restore
				if mode == ModeRun {
					r.rehearsed("postgres:17", method([]string{MethodDump, MethodLink}[len(at)%2]))
					x = r.started()
				} else {
					r.upgraded("postgres:17")
					to, r.switches = 16, 0
					var err error
					x, err = r.act(ActRevert, sure)
					must(t, err)
				}
				var died atomic.Int32
				r.m.crash = func(p string) error {
					if p != at {
						return nil
					}
					died.Add(1)
					return errCrash
				}
				stop := r.clients()
				err := r.m.RunUpgrade(r.ctx, x.ID)
				if !errors.Is(err, errCrash) || died.Load() != 1 || !open(r.get(x.ID)) {
					t.Fatalf("it did not die there: %v", err)
				}
				if busy, err := r.m.Busy(r.ctx, r.st, r.env.ID, r.db); err != nil || busy == nil {
					t.Fatalf("somebody else could start the database now: %v", err)
				}
				r.restart()
				x = r.finish(x.ID)
				stop()
				if x.State != store.RestoreSwapped || r.switches != 1 {
					t.Fatalf("%s %+v, %d switches\n%s", x.State, x.Error, r.switches, r.log(x.ID))
				}
				if mode == ModeRevert { // what the newer version took is left behind, as people were told
					r.f.acked = was + r.f.took[16]
				}
				r.whole(to)
				if busy, _ := r.m.Busy(r.ctx, r.st, r.env.ID, r.db); busy != nil {
					t.Fatal("it still holds the database")
				}
			})
		}
	}
	// Line 2 to 3: the deployment is paused and its container still runs and writes.
	t.Run("paused", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, 16, "postgres:16")
		r.rehearsed("postgres:17")
		x := r.started()
		r.stopping = func() error { return errCrash }
		if err := r.m.RunUpgrade(r.ctx, x.ID); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		if !r.f.write() {
			t.Fatal("the test means nothing: it does not run any more")
		}
		r.stopping = nil
		r.restart()
		r.finish(x.ID)
		r.whole(17)
	})
	// And there somebody removes the container by hand: nobody lets go of the volume for it.
	t.Run("removed", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, 16, "postgres:16")
		r.rehearsed("postgres:17")
		x := r.started()
		r.stopping = func() error {
			r.f.mu.Lock()
			defer r.f.mu.Unlock()
			delete(r.f.wls, "w-"+r.dep)
			return errCrash
		}
		if err := r.m.RunUpgrade(r.ctx, x.ID); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		if h := r.f.vols[r.key(r.vol)].holder; h != "w-"+r.dep {
			t.Fatalf("the test means nothing: %q holds the volume", h)
		}
		r.stopping = nil
		r.restart()
		r.finish(x.ID)
		r.whole(17)
	})
}

// dies runs a new upgrade until Kild dies at a point.
func (r *rig) dies(at string) *store.Restore {
	r.t.Helper()
	r.rehearsed("postgres:17")
	x := r.started()
	r.m.crash = func(p string) error {
		if p == at {
			return errCrash
		}
		return nil
	}
	if err := r.m.RunUpgrade(r.ctx, x.ID); !errors.Is(err, errCrash) {
		r.t.Fatal(err)
	}
	r.restart()
	return r.get(x.ID)
}

// The new version served and took writes before Kild knew. Whatever happens to
// it then, nothing goes back by itself.
func TestUpgradeServedAlready(t *testing.T) {
	t.Parallel()
	for name, then := range map[string]func(r *rig, x *store.Restore){
		"it crashed": func(*rig, *store.Restore) {},
		"it crashed and going back was decided": func(r *rig, x *store.Restore) {
			must(r.t, r.m.change(r.ctx, x.ID, func(_ store.Tx, _ *store.Restore, w *work) error {
				w.Undo, w.UndoWhy = true, &store.BackupError{Code: "new_not_started"}
				return nil
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, "postgres:16")
			was := r.f.acked
			x := r.dies("started")
			if !r.f.write() {
				t.Fatal("it does not serve")
			}
			fakeServer{r}.crash(workOf(x).NewDeploymentID)
			then(r, x)
			x = r.finish(x.ID)
			w := workOf(x)
			if x.State != store.RestoreSwapped || r.switches != 1 || r.doc().Resources[r.db].Volumes[0].Volume != w.NewVolume {
				t.Fatalf("%s %+v, %d switches\n%s", x.State, x.Error, r.switches, r.log(x.ID))
			}
			if n := r.f.vols[r.key(w.NewVolume)].data["pgdata"].Rows["app.orders"]; n != was+1 {
				t.Fatalf("%d orders, of %d", n, was+1)
			}
			if len(r.said) != 1 || r.said[0].Severity != "warning" {
				t.Fatalf("%+v", r.said)
			}

			// People can go back, now that it is down more than ever.
			if s := r.state(); !s.Run.CanRevert || s.Writes == nil || s.Writes.Known {
				t.Fatalf("%+v %+v", s.Run, s.Writes)
			}
			_, err := r.act(ActRevert, sure, func(q *Request) { q.SaveFirst = true })
			if problemCode(err) != "not_running" {
				t.Fatal(err)
			}
			b, err := r.act(ActRevert, sure)
			must(t, err)
			if b = r.finish(b.ID); b.State != store.RestoreSwapped {
				t.Fatalf("%+v\n%s", b.Error, r.log(b.ID))
			}
			r.f.acked = was
			r.whole(16)
		})
	}
}

// Somebody deploys while the new version starts: that deployment takes its place.
func TestUpgradeRedeployed(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	x := r.dies("released")
	d, err := r.st.GetDeployment(r.ctx, workOf(x).NewDeploymentID)
	must(t, err)
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { _, err := r.deployment(tx, r.doc(), 2); return err }))
	must(t, fakeServer{r}.move(r.ctx, d, domain.DeployCancelled))
	x = r.finish(x.ID)
	if x.State != store.RestoreSwapped || r.switches != 1 {
		t.Fatalf("%s %+v, %d switches", x.State, x.Error, r.switches)
	}
	r.whole(17)
}

// Something outside breaks: the same job goes on in seconds, not after the job runner's hour.
func TestUpgradeGoesOnSoon(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.set("pgupgrade.retry.max", 1000)
	r.rehearsed("postgres:17")
	x := r.started()
	n := 0
	r.starting = func() error {
		if n++; n < 3 {
			return errors.New("the machine does not answer")
		}
		return nil
	}
	must(t, r.m.RunUpgrade(r.ctx, x.ID))
	if x = r.get(x.ID); x.State != store.RestoreSwapped || n != 3 {
		t.Fatalf("%s %+v after %d", x.State, x.Error, n)
	}
	r.whole(17)
}

// The project was edited and not deployed: known before anything stops.
func TestUpgradeEditedBefore(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	x := r.started()
	doc := r.doc().Clone()
	doc.Resources[r.db].Spec = json.RawMessage(`{"source":{"image":"postgres:16.9"}}`)
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		_, err := tx.AppendRevision(r.ctx, r.env.ID, 1, doc, "edit")
		return err
	}))
	x = r.finish(x.ID)
	r.failed(x, "changed_meanwhile")
	if workOf(x).StoppedAt != nil {
		t.Fatal("it was stopped for nothing")
	}
	r.whole(16)
}

// Every single command fails once, in turn: the old version is back each time.
func TestUpgradeEveryCommandFails(t *testing.T) {
	t.Parallel()
	for _, m := range []string{MethodDump, MethodLink} {
		for _, how := range []string{"exit", "connection", "server dies"} {
			t.Run(m+" "+how, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, 16, "postgres:16")
				r.rehearsed("postgres:18", method(m))
				for k := 1; ; k++ {
					var n, loads atomic.Int32
					hit := ""
					// Nothing is lost when these fail: the first is only to save time, and what
					// does not load in the three databases of the old server is no fault of the upgrade.
					may := func(in string) bool {
						return in == "CHECKPOINT;" || in == loadLibraries && loads.Add(1) <= 3
					}
					fail := func(name string) bool {
						if n.Add(1) == int32(k) {
							hit = name
							return true
						}
						return false
					}
					r.f.say, r.f.hook = nil, nil
					switch how {
					case "exit":
						r.f.say = func(name, in string) (int32, string) {
							if !may(in) && fail(name) {
								return 1, "pg_restore: error: could not execute query: ERROR:  no\nCommand was: ALTER ROLE app PASSWORD '" + secret + "';"
							}
							return 0, ""
						}
					case "connection":
						r.f.say = func(name, in string) (int32, string) {
							if !may(in) && fail(name) {
								return 137, ""
							}
							return 0, ""
						}
					default:
						r.f.hook = func(name string, w *fakeWL) error {
							if w.db || !fail(name) {
								return nil
							}
							r.f.mu.Lock()
							r.f.end(w.id)
							r.f.mu.Unlock()
							return errors.New("the container is gone")
						}
					}
					r.f.write()
					x := r.finish(r.started().ID)
					if hit == "" {
						if x.State != store.RestoreSwapped || k < 15 {
							t.Fatalf("after %d commands: %+v", k, x.Error)
						}
						r.whole(18)
						break
					}
					if x.State != store.RestoreFailed || r.switches != 0 {
						t.Fatalf("command %d (%s) failed and it went on\n%s", k, hit, r.log(x.ID))
					}
					r.failed(x, x.Error.Code)
					r.whole(16)
					if len(r.f.vols) != 1 {
						t.Fatalf("command %d (%s): the copy is still there", k, hit)
					}
				}
				r.noSecret()
			})
		}
	}
}

func TestPg18DataPath(t *testing.T) {
	t.Parallel()
	const lib = "/var/lib/postgresql"
	for _, c := range []struct {
		data, mount, image, variable string
		old, neu                     string
		set                          bool
	}{
		{dataDir, mountPath, lib + "/18/docker", dataDir, "pgdata", "pgdata", false},       // Kild's own databases
		{mountPath, mountPath, lib + "/18/docker", "", "", "", true},                       // 17 as its page says it: 18 would start empty, next to the volume
		{lib + "/data", lib, lib + "/18/docker", "", "data", "18/docker", false},           // the volume is one up: the new default is on it
		{lib + "/18/docker", lib, lib + "/19/docker", "", "18/docker", "19/docker", false}, // from 18 on
		{mountPath, mountPath, mountPath, "", "", "", false},                               // up to 17
	} {
		old, neu, set, err := where(c.data, c.mount, c.image, c.variable)
		if err != nil || old != c.old || neu != c.neu || set != c.set {
			t.Errorf("%+v: %q %q %v %v", c, old, neu, set, err)
		}
	}
	if _, _, _, err := where("/data", mountPath, mountPath, ""); problemCode(err) != "data_elsewhere" {
		t.Error(err)
	}
	// 17 without PGDATA: the new version is told where its data is, and going back takes that away.
	r := newRigAt(t, 17, "postgres:17", mountPath, "")
	r.upgraded("postgres:18")
	r.whole(18)
	if v := r.doc().Resources[r.db].Variables["PGDATA"].Value; v != mountPath {
		t.Fatalf("PGDATA is %q", v)
	}
	x, err := r.act(ActRevert, sure)
	must(t, err)
	r.finish(x.ID)
	r.whole(17)
	if v, ok := r.doc().Resources[r.db].Variables["PGDATA"]; ok {
		t.Fatalf("PGDATA stays: %+v", v)
	}
	// 18 to 19, each in a directory of its own.
	r = newRigAt(t, 18, "postgres:18", lib, "")
	x = r.upgraded("postgres:19")
	r.whole(19)
	if r.f.vols[r.key(workOf(x).NewVolume)].data["19/docker"] == nil {
		t.Fatal("the data is not where 19 looks")
	}
}

// core/pgha (D360) is not there yet: Options.Group stands in for it.
func TestUpgradeOnGroup(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.group = &Group{Members: []string{"db-1", "db-2"}, Order: "Upgrade the replicas db-2 first, then switch over, then db-1."}
	for _, a := range []string{ActPlan, ActRehearse} {
		var err error
		if a == ActPlan {
			_, err = r.m.Plan(r.ctx, Request{EnvironmentID: r.env.ID, ResourceID: r.db, Image: "postgres:17"})
		} else {
			_, err = r.act(a, image("postgres:17"))
		}
		if problemCode(err) != "high_availability" {
			t.Fatal(err)
		}
		has(t, err.Error(), "db-1, db-2", r.group.Order)
	}
	if s := r.state(); s.Supported || !strings.Contains(s.Reason, r.group.Order) {
		t.Fatalf("%+v", s)
	}
	r.group = nil
	r.rehearsed("postgres:17")
	x := r.started()
	r.group = &Group{Members: []string{"db"}, Order: "First the other one."} // it became one since
	r.failed(r.finish(x.ID), "high_availability")
	r.whole(16)
}

func TestUpgradeSkipsVersions(t *testing.T) {
	t.Parallel()
	for _, m := range []string{MethodDump, MethodLink} {
		r := newRig(t, 13, "postgres:13")
		r.f.serving().Conf["old_snapshot_threshold"] = "60" // gone since 17
		r.f.images["postgres:18"].missing = []string{"old_snapshot_threshold"}
		x := r.upgraded("postgres:18", method(m))
		r.whole(18)
		if c := r.f.serving(); c.Conf["old_snapshot_threshold"] != "" || c.Conf["work_mem"] != "8MB" {
			t.Fatalf("%+v", c.Conf)
		}
		if !slices.ContainsFunc(workOf(x).Findings, func(f Finding) bool { return f.Code == "settings_dropped" && f.Level == Warn }) {
			t.Fatal("it does not say that a setting is left out")
		}
	}
}

func TestUpgradeDowngrade(t *testing.T) {
	t.Parallel()
	r := newRig(t, 17, "postgres:17")
	r.f.images["registry.example/db:stable"] = r.f.images["postgres:15"] // its name does not say
	_, err := r.act(ActRehearse, image("postgres:16"))
	if problemCode(err) != "pg_downgrade" {
		t.Fatal(err)
	}
	has(t, err.Error(), "Go back", "pg_dump")
	x, err := r.act(ActRehearse, image("registry.example/db:stable"))
	must(t, err)
	r.failed(r.finish(x.ID), "pg_downgrade")
	if _, err = r.act(ActRehearse, image("postgres:17-alpine")); problemCode(err) != "same_version" {
		t.Fatal(err)
	}
	if r.whole(17); len(r.f.vols) != 1 {
		t.Fatal("it copied something")
	}
}

// The new version runs on the copy and not as the service (its health check, its memory): back, by itself.
func TestUpgradeNewDoesNotStart(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"", "undone"} {
		t.Run("crash "+at, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, "postgres:16")
			r.rehearsed("postgres:18")
			r.f.images["postgres:18"].broken = true
			x := r.started()
			if at != "" {
				r.m.crash = func(p string) error {
					if p == at {
						return errCrash
					}
					return nil
				}
			}
			stop := r.clients()
			x = r.finish(x.ID)
			stop()
			r.failed(x, "new_not_started")
			r.whole(16)
			if r.last.ToImage != "postgres:16" || r.last.ToVolume != r.vol || r.switches != 2 {
				t.Fatalf("%+v", r.last)
			}
			if w := workOf(x); w.Spare == "" || w.Spare == r.vol {
				t.Fatalf("it keeps %q", w.Spare)
			}
			// What it left goes away with time, and never the volume in use.
			r.m.Expire(r.ctx, time.Now().Add(100*24*time.Hour))
			if r.whole(16); len(r.f.vols) != 1 || r.f.vols[r.key(r.vol)] == nil {
				t.Fatalf("%v", r.f.deleted)
			}
		})
	}
}

// A copy that can't be deleted never keeps the database stopped: the old
// version starts, and the copy goes when that works again.
func TestUpgradeCopyStaysBehind(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:18")
	x := r.started()
	r.f.stuck = true
	r.f.say = func(name, _ string) (int32, string) {
		if name == "restore" {
			return 1, "ERROR: out of shared memory"
		}
		return 0, ""
	}
	if err := r.m.once(r.ctx, x.ID); err != nil {
		t.Fatalf("it waits for the copy to be deleted: %v", err)
	}
	x = r.get(x.ID)
	r.failed(x, "command_failed")
	r.whole(16)
	if v := view(x, workOf(x)); len(r.f.vols) != 2 || v.KeptUntil != nil || v.CanRevert {
		t.Fatalf("%+v, %d volumes", v, len(r.f.vols))
	}
	r.f.stuck = false
	r.m.Expire(r.ctx, time.Now().Add(time.Second))
	if r.whole(16); len(r.f.vols) != 1 || r.f.vols[r.key(r.vol)] == nil {
		t.Fatalf("%v", r.f.deleted)
	}
}

// The environment, or its whole project, is deleted at any point of an
// upgrade: it stops, and its helper and its copy go, also when Kild restarts meanwhile.
func TestUpgradeEnvironmentDeleted(t *testing.T) {
	t.Parallel()
	remove := map[string]func(r *rig) error{
		"environment": func(r *rig) error { return r.st.DeleteEnvironment(r.ctx, r.env.ID) },
		"project":     func(r *rig) error { return r.st.DeleteProject(r.ctx, r.env.ProjectID) },
	}
	clean := func(t *testing.T, r *rig, x *store.Restore, volumes int) {
		t.Helper()
		r.failed(x, "target_gone")
		if len(r.said) != 0 {
			t.Errorf("it told people about a database they deleted: %+v", r.said)
		}
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		for id := range r.f.wls {
			if strings.HasPrefix(id, "kpu-") {
				t.Errorf("helper %s is left", id)
			}
		}
		if len(r.f.vols) != volumes || r.f.vols[r.key(r.vol)] == nil {
			t.Errorf("%d volumes are left, want %d; deleted %v\n%s", len(r.f.vols), volumes, r.f.deleted, r.log(x.ID))
		}
	}
	for what, del := range remove {
		for _, mode := range []string{ModeRehearsal, ModeRun} {
			t.Run(what+" during a "+mode, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, 16, "postgres:16")
				var x *store.Restore
				if mode == ModeRun {
					r.rehearsed("postgres:17", method(MethodDump))
					x = r.started()
				} else {
					var err error
					x, err = r.act(ActRehearse, image("postgres:17"), method(MethodDump))
					must(t, err)
				}
				r.f.ran = nil
				r.f.hook = func(name string, _ *fakeWL) error {
					if name == "dump" {
						must(t, del(r))
						time.Sleep(200 * time.Millisecond) // the dump takes a while; it is told meanwhile
					}
					return nil
				}
				x = r.finish(x.ID)
				if slices.Contains(r.f.ran, "restore") {
					t.Error("it went on as if nothing had happened")
				}
				clean(t, r, x, 1)
			})
		}
		for _, at := range []string{"stopped", "copied", "compared", "switched"} {
			t.Run(what+" while Kild is down, "+at, func(t *testing.T) {
				t.Parallel()
				r := newRig(t, 16, "postgres:16")
				x := r.dies(at)
				must(t, del(r))
				clean(t, r, r.finish(x.ID), map[bool]int{true: 2, false: 1}[at == "switched"]) // the volume in use is not the upgrade's any more
			})
		}
	}
	t.Run("the copy can't be deleted at first", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, 16, "postgres:16")
		x := r.dies("copied")
		must(t, r.st.DeleteEnvironment(r.ctx, r.env.ID))
		r.f.stuck = true
		x = r.finish(x.ID)
		clean(t, r, x, 2)
		r.m.Expire(r.ctx, time.Now().Add(time.Second))
		if workOf(r.get(x.ID)).Spare == "" {
			t.Fatal("it forgot a copy that is still there")
		}
		r.f.stuck = false
		r.m.Expire(r.ctx, time.Now().Add(time.Second))
		clean(t, r, r.get(x.ID), 1)
	})
}

// Whatever somebody else does to the database while it is stopped is noticed before the switch.
func TestUpgradeChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, meddle := range map[string]func(r *rig){
		"the old volume was attached": func(r *rig) {
			r.f.mu.Lock()
			_, _ = r.f.attach(r.key(r.vol), "somebody", true)
			r.f.vols[r.key(r.vol)].holder = ""
			r.f.mu.Unlock()
		},
		"a deployment waits": func(r *rig) {
			must(r.t, r.st.Tx(r.ctx, func(tx store.Tx) error { _, err := r.deployment(tx, r.doc(), 1); return err }))
		},
		"another image": func(r *rig) {
			doc := r.doc().Clone()
			doc.Resources[r.db].Spec = json.RawMessage(`{"source":{"image":"postgres:16.9"}}`)
			must(r.t, r.st.Tx(r.ctx, func(tx store.Tx) error {
				_, err := tx.AppendRevision(r.ctx, r.env.ID, 1, doc, "edit")
				return err
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, "postgres:16")
			r.rehearsed("postgres:17")
			x := r.started()
			r.m.crash = func(p string) error {
				if p == map[bool]string{true: "proved", false: "compared"}[name == "another image"] {
					meddle(r)
				}
				return nil
			}
			x = r.finish(x.ID)
			if x.State != store.RestoreFailed || x.Error.Code != "changed_meanwhile" || r.switches != 0 {
				t.Fatalf("%s %+v", x.State, x.Error)
			}
			if c := r.f.serving(); c == nil || c.Major != 16 || c.Rows["app.orders"] != r.f.acked {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// Two servers work on one record, as after a lease that ran out: the switch happens once.
func TestUpgradeTwoRunners(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"stopped", "copied", "proved", "switched"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, 16, "postgres:16")
			r.rehearsed("postgres:17")
			x := r.started()
			first := r.m
			first.crash = func(p string) error {
				if p == at {
					r.restart()
					r.finish(x.ID)
				}
				return nil
			}
			err := first.RunUpgrade(r.ctx, x.ID)
			if x = r.get(x.ID); x.State != store.RestoreSwapped || r.switches != 1 {
				t.Fatalf("%s %+v, %d switches (%v)\n%s", x.State, x.Error, r.switches, err, r.log(x.ID))
			}
			r.whole(17)
		})
	}
}

func TestUpgradeStop(t *testing.T) {
	t.Parallel()
	for _, at := range []string{"base", "dump", "copy", "restore", "finish"} {
		r := newRig(t, 16, "postgres:16")
		if at != "base" {
			r.rehearsed("postgres:17")
		}
		var x *store.Restore
		var err error
		if at == "base" {
			x, err = r.act(ActRehearse, image("postgres:17"))
			must(t, err)
		} else {
			x = r.started()
		}
		r.f.hook = func(name string, _ *fakeWL) error {
			if name == at {
				_, err := r.act(ActStop)
				if err != nil {
					t.Error(err)
				}
			}
			return nil
		}
		x = r.finish(x.ID)
		r.f.hook = nil
		r.failed(x, "stopped")
		if v := view(x, workOf(x)); v.State != "stopped" || len(r.said) != 0 || len(r.f.vols) != 1 {
			t.Fatalf("%s: %+v, said %+v", at, v, r.said)
		}
		r.whole(16)
	}
	// Asked for in the last moment, and answered with yes: the switch's own transaction sees it.
	r := newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	x := r.started()
	r.m.crash = func(p string) error {
		if p == "proved" {
			return r.m.change(r.ctx, x.ID, func(_ store.Tx, _ *store.Restore, w *work) error { w.Stop = true; return nil })
		}
		return nil
	}
	r.failed(r.finish(x.ID), "stopped")
	if r.whole(16); r.switches != 0 {
		t.Fatal("it switched")
	}

	r = newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	x = r.started()
	r.m.crash = func(p string) error {
		if p == "released" {
			if _, err := r.act(ActStop); problemCode(err) != "too_late" {
				t.Errorf("stop after the switch: %v", err)
			}
		}
		return nil
	}
	r.finish(x.ID)
	r.whole(17)
	if _, err := r.act(ActStop); !errors.Is(err, store.ErrConflict) {
		t.Fatal(err)
	}
}

func TestUpgradeLimits(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	r.set("pgupgrade.writes_stop_limit", 60_000)
	x := r.started()
	r.m.crash = func(p string) error {
		if p == "stopped" { // it has been stopped for an hour already
			return r.m.change(r.ctx, x.ID, func(_ store.Tx, _ *store.Restore, w *work) error {
				was := w.StoppedAt.Add(-time.Hour)
				w.StoppedAt = &was
				return nil
			})
		}
		if p == "copied" {
			return errCrash
		}
		return nil
	}
	_ = r.m.RunUpgrade(r.ctx, x.ID)
	must(t, r.m.change(r.ctx, x.ID, func(_ store.Tx, _ *store.Restore, w *work) error {
		was := w.StoppedAt.Add(-time.Hour)
		w.StoppedAt = &was
		return nil
	}))
	r.restart()
	r.failed(r.finish(x.ID), "stopped_too_long")
	r.whole(16)

	x = r.started()
	must(t, r.m.change(r.ctx, x.ID, func(_ store.Tx, _ *store.Restore, w *work) error {
		was := time.Now().Add(-1000 * time.Hour)
		w.Began = &was
		return nil
	}))
	r.failed(r.finish(x.ID), "timed_out")
	r.whole(16)
}

// Prepared transactions and slots that came after the rehearsal.
func TestUpgradeChecksAgain(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	r.rehearsed("postgres:17")
	r.f.serving().Slots = []string{"debezium"}
	r.failed(r.finish(r.started().ID), "logical_slots")
	r.f.serving().Slots = nil
	x := r.started()
	r.m.crash = func(p string) error {
		if p == "intent" {
			r.f.serving().Prep = []string{"tx1"} // in the last second
		}
		return nil
	}
	r.failed(r.finish(x.ID), "prepared_transactions")
	r.whole(16)
}

func TestUpgradeGates(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	code := func(want string, action string, more ...func(*Request)) {
		t.Helper()
		if _, err := r.act(action, more...); problemCode(err) != want {
			t.Fatalf("%s: %v, want %s", action, err, want)
		}
	}
	code("not_rehearsed", ActRun, sure)
	code("no_way_back", ActRevert, sure)
	r.rehearsed("postgres:17")
	code("confirm_mismatch", ActRun)
	code("not_rehearsed", ActRun, sure, image("postgres:18"))
	code("not_rehearsed", ActRun, sure, method(MethodLink))
	r.set("pgupgrade.rehearsal.max_age", 60_000)
	x, w, err := r.m.latest(r.ctx, r.env.ID, r.db, func(*store.Restore, *work) bool { return true })
	must(t, err)
	if x.State != store.RestoreDone || w.Mode != ModeRehearsal || r.state().Phase != "rehearsed" {
		t.Fatalf("%+v", r.state())
	}
	must(t, r.st.CreateBackup(r.ctx, &store.Backup{ID: domain.NewID("bkp"), ProjectID: r.env.ProjectID, EnvironmentID: r.env.ID, ResourceID: r.db, State: store.BackupRunning, Method: "dump", Trigger: backup.TriggerManual}))
	code("backup_running", ActRun, sure)
	bs, err := r.st.ListBackups(r.ctx, store.BackupFilter{EnvironmentID: r.env.ID}, store.Page{Limit: 1})
	must(t, err)
	bs.Items[0].State = store.BackupFailed
	must(t, r.st.UpdateBackup(r.ctx, bs.Items[0]))
	must(t, r.m.Changing(r.ctx, r.st, r.env.ID, r.db)) // a rehearsal changes nothing
	r.started()
	if err := r.m.Changing(r.ctx, r.st, r.env.ID, r.db); problemCode(err) != "upgrade_running" || !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a restore may start: %v", err)
	}
	code("upgrade_running", ActRun, sure)
	code("upgrade_running", ActRehearse, image("postgres:17"))
	r.set("pgupgrade.enabled", false)
	if s := r.state(); s.Supported || s.Reason == "" {
		t.Fatalf("%+v", s)
	}
	code("upgrades_off", ActRehearse, image("postgres:17"))
	for _, bad := range []string{"", "a b", "x'y", "$(id)"} {
		if _, err := r.act(ActRehearse, image(bad)); !errors.Is(err, store.ErrInvalid) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

// The old volume goes when its time is over, or when someone says so, and never while it is in use.
func TestUpgradeExpires(t *testing.T) {
	t.Parallel()
	r := newRig(t, 16, "postgres:16")
	x := r.upgraded("postgres:17")
	until := *workOf(x).SpareUntil
	r.m.Expire(r.ctx, until.Add(-time.Minute))
	if r.f.vols[r.key(r.vol)] == nil {
		t.Fatal("too early")
	}
	d, err := r.st.GetDeployment(r.ctx, workOf(x).DeploymentID)
	must(t, err)
	if err := r.m.OldDeployment(r.ctx, d, []string{r.vol}); problemCode(err) != "before_upgrade" {
		t.Fatal(err)
	}
	r.m.Expire(r.ctx, until.Add(time.Minute))
	if r.f.vols[r.key(r.vol)] != nil || r.doc().Resources[r.vol] != nil {
		t.Fatal("it is still there")
	}
	r.whole(17)
	if _, err := r.act(ActRevert, sure); problemCode(err) != "no_way_back" {
		t.Fatal(err)
	}

	r = newRig(t, 16, "postgres:16")
	r.upgraded("postgres:17")
	if _, err := r.act(ActKeep); problemCode(err) != "confirm_mismatch" {
		t.Fatal(err)
	}
	_, err = r.act(ActKeep, sure)
	must(t, err)
	if r.whole(17); len(r.f.vols) != 1 || r.state().Run.CanRevert {
		t.Fatal("it is still there")
	}

	// It is in use again, by whatever way: it stays.
	r = newRig(t, 16, "postgres:16")
	x = r.upgraded("postgres:17")
	doc := r.doc().Clone()
	doc.Resources[r.db].Volumes[0].Volume = r.vol
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) error {
		_, err := tx.AppendRevision(r.ctx, r.env.ID, 2, doc, "edit")
		return err
	}))
	r.m.Expire(r.ctx, until.Add(100*24*time.Hour))
	if r.f.vols[r.key(r.vol)] == nil || workOf(r.get(x.ID)).Spare != "" {
		t.Fatal("a volume in use was deleted")
	}
}
