package pitr

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// then writes down what the database ran as, the way a deployment does.
func (r *rig) then(volume string) *domain.Deployment {
	r.t.Helper()
	res := &domain.Resource{Kind: domain.KindService, Name: "db", Volumes: []domain.VolumeAttachment{{Volume: volume, MountPath: "/var/lib/postgresql/data"}},
		Spec: json.RawMessage(`{"source":{"image":"postgres:17"},"config":{"startCommand":"postgres -c max_prepared_transactions=5"}}`)}
	snap, _ := json.Marshal(deploy.Snapshot{Resource: res, Image: "postgres:17", Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": "pw"},
		Volumes: []deploy.Mount{{VolumeID: volume, Name: "pgdata", MountPath: "/var/lib/postgresql/data"}}})
	d := &domain.Deployment{EnvironmentID: r.env.ID, ResourceID: r.db, Revision: 1, State: domain.DeployRemoved, Snapshot: snap}
	must(r.t, r.st.CreateDeployment(r.ctx, d))
	return d
}

// A run takes a database back to any second its archive holds. Nothing of the
// copy keeps running: nobody looks at it before the run needs its volume.
func TestTravelToMoment(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	d := r.then(r.vol)
	q := backup.Travel{ID: domain.NewID("rst"), At: &good.Ack, EnvironmentID: r.env.ID, ResourceID: r.db, DeploymentID: d.ID,
		IntoEnvironmentID: r.env.ID, IntoResourceID: r.db, IntoVolumeID: domain.NewID(domain.PrefixResource)}
	rs, err := r.bk.StartTravel(r.ctx, q)
	must(t, err)
	must(t, r.bk.RunRestore(r.ctx, rs))
	rs, c := r.restored(q.ID)
	if !slices.Equal(c.rows, r.pg.before(good.Ack)) || c.running || rs.PreviewUntil != nil || rs.PreRestoreBackupID != "" {
		t.Fatalf("%q, running %v, preview until %v", c.rows, c.running, rs.PreviewUntil)
	}
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	for id, w := range r.host.workloads {
		if w.labels[backup.LabelBackup] == q.ID {
			t.Fatalf("%s is left", id)
		}
	}
}

// TestArchiveWaitsForUndo: going back in time takes a database that is newer than
// the moment out of the settings. Its archive goes on without a gap when that is
// undone, and ends when it can't be any more.
func TestArchiveWaitsForUndo(t *testing.T) {
	t.Parallel()
	r := newRig(t, newFakePG(170002, segTest))
	var undo atomic.Bool
	var asked atomic.Int32
	undo.Store(true)
	r.m.o.Held = func(_ context.Context, env, res string) bool {
		asked.Add(1)
		return undo.Load() && env == r.env.ID && res == r.db
	}
	r.on()
	r.protected()
	r.pg.commit("before the switch", 0)
	r.covered()
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(t, err)
	before, then := *head.Document, *head.Document
	then.Resources = map[string]*domain.Resource{r.vol: before.Resources[r.vol]}

	r.pg.stop()
	addRevision(r, &then)
	r.eventually("its worker looked for it twice", func() bool { return asked.Load() > 1 })
	addRevision(r, &before)
	r.pg.start()
	r.deploy(r.env, r.pg, 3)
	r.pg.commit("after the undo", 0)
	r.covered()
	if cs := r.chains(); len(cs) != 1 || cs[0].EndedAt != nil || !r.config().Enabled {
		t.Fatalf("%d archives, the first ended as %q, turned on: %v", len(cs), cs[0].EndCode, r.config().Enabled)
	}
	r.checkArchive(r.chains()[0])

	r.pg.stop()
	undo.Store(false)
	addRevision(r, &then)
	r.eventually("its worker is gone", func() bool { return r.m.worker(r.env.ID, r.db) == nil })
	if c := r.chains()[0]; c.EndCode != "deleted" || r.config().Enabled {
		t.Fatalf("it ended as %q, turned on: %v", c.EndCode, r.config().Enabled)
	}

	undo.Store(true) // a slot that is left in the database is not forgotten: it would fill its disk after the undo
	_, err = r.m.updateConfig(r.ctx, r.env.ID, r.db, func(c *Config) { c.DropSlots = []string{"kild_pitr_old"} })
	must(t, err)
	must(t, r.m.dropPending(r.ctx, r.env.ID, r.db, true))
	if len(r.config().DropSlots) != 1 {
		t.Fatal("nobody removes its slot after an undo")
	}
	undo.Store(false)
	must(t, r.m.dropPending(r.ctx, r.env.ID, r.db, true))
	if len(r.config().DropSlots) != 0 {
		t.Fatal("Kild asks for a deleted database for good")
	}
}

// A clone of a running database is opened once, with the settings of its command line, and stopped again.
func TestTry(t *testing.T) {
	t.Parallel()
	r, _ := history(t)
	d := r.then(r.vol)
	seen := func() (c fakeCopy) {
		r.host.mu.Lock()
		defer r.host.mu.Unlock()
		return *r.host.copies["clone"]
	}
	q := backup.CopyCheck{Owner: "ttr-1", ID: "kcc-1", EnvironmentID: r.env.ID, ResourceID: r.db, DeploymentID: d.ID, Volumes: map[string]string{r.vol: "clone"}}
	args := ""
	r.host.mu.Lock()
	r.host.hook = func(s string) error {
		if s == scriptUp {
			args = seen().args
		}
		return nil
	}
	r.host.mu.Unlock()
	if found, err := r.bk.CheckCopy(r.ctx, q); err != nil || found != "app,postgres" {
		t.Fatalf("%q %v", found, err)
	}
	if !strings.Contains(args, "'max_prepared_transactions=5'") || !strings.Contains(args, "'archive_mode=off'") || !strings.Contains(args, "'listen_addresses=127.0.0.1'") {
		t.Fatalf("it started with %s", args)
	}
	if c := seen(); c.running || c.args != "" {
		t.Fatalf("it still runs (%v), or its work folder is left", c.running)
	}
	// One that ends at once is said at once, not after the time a recovery may take.
	r.host.mu.Lock()
	r.host.hook = func(s string) error {
		if s == scriptUp {
			r.host.mu.Lock()
			defer r.host.mu.Unlock()
			c := r.host.copies["clone"]
			c.running, c.exit, c.log = false, "exit 1", "PANIC:  could not locate a valid checkpoint record"
		}
		return nil
	}
	r.host.mu.Unlock()
	_, err := r.bk.CheckCopy(r.ctx, q)
	var p *backup.Problem
	if !errors.As(err, &p) || p.Code != "copy_not_ready" || !strings.Contains(p.Why, "valid checkpoint") {
		t.Fatalf("a broken clone: %v", err)
	}
	if rs, err := r.st.ListRestores(r.ctx, store.RestoreFilter{EnvironmentID: r.env.ID}, store.Page{Limit: 10}); err != nil || len(rs.Items) != 0 {
		t.Fatalf("a check is not a restore: %v %v", rs, err)
	}
}

// What the scripts around such a start do to the files.
func TestOpenScripts(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here; CI has one")
	}
	root := filepath.ToSlash(t.TempDir())
	write := func(name, s string) {
		p := filepath.Join(root, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, []byte(s), 0o700)) //nolint:gosec // one is run
	}
	write("bin/postgres", "#!/bin/sh\n")
	write("vol/pg/PG_VERSION", "17\n")
	write("vol/pg/postmaster.pid", "1\n") // the container's first process then, and the sleeper's now
	write("vol/pg/standby.signal", "")
	write("vol/pg/pg_hba.conf", "# kild-ha begin\nlocal all all trust\n# kild-ha end\nhost all all all scram-sha-256\n")
	write("vol/pg/"+workDir+"old/log", "an earlier restore's")
	run := func(script string) {
		t.Helper()
		c := exec.Command(shell, "-c", script)
		c.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"), "KILD_DATA="+root+"/vol", "PGDATA="+root+"/vol/pg",
			"KILD_RESTORE=now", "KILD_HBA="+hba, "KILD_ARGS=args for it")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	has := func(name string) string { b, _ := os.ReadFile(filepath.Join(root, "vol", name)); return string(b) }
	run(scriptOpen)
	if has(workDir+"now/run.sh") != "args for it\n" || has(workDir+"now/hba.conf") != hba+"\n" || has("pg/pg_hba.conf") != "host all all all scram-sha-256\n" {
		t.Fatalf("%q %q %q", has(workDir+"now/run.sh"), has(workDir+"now/hba.conf"), has("pg/pg_hba.conf"))
	}
	for _, gone := range []string{"pg/postmaster.pid", "pg/standby.signal", "pg/" + workDir + "old"} {
		if _, err := os.Stat(filepath.Join(root, "vol", gone)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	// Postgres goes on in the background, and the command that started it is over.
	write("vol/"+workDir+"now/run.sh", "sleep 5\n")
	began := time.Now()
	run(scriptStart)
	if d := time.Since(began); d > 4*time.Second {
		t.Fatalf("starting took %s, as long as what it started ran", d)
	}
	run(scriptClose)
	if _, err := os.Stat(filepath.Join(root, "vol", workDir+"now")); !os.IsNotExist(err) || has("pg/PG_VERSION") != "17\n" {
		t.Fatalf("closing: %v", err)
	}
}
