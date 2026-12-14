package parity

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Backup area (OXU-641): volume and database backups, staged restore,
// instance export and import.

type backupView struct {
	ID, ResourceID, Method, Engine, State, Trigger, SHA256 string
	SizeBytes                                              int64 `json:"sizeBytes"`
	StoredBytes                                            int64 `json:"storedBytes"`
	Error                                                  *struct{ Code, What, Why, Fix string }
	RestoreTest                                            *struct {
		State   string `json:"state"`
		Message string `json:"message"`
	} `json:"restoreTest"`
}

// backupNow backs resource id up and waits for the run to end. A failed run
// fails the test with its error and run log.
func (p project) backupNow(t *testing.T, id string) backupView {
	t.Helper()
	var b backupView
	p.c.ok(t, "POST", "/v1/backups", map[string]string{"environmentId": p.Env, "resourceId": id, "note": "parity"}, &b)
	eventually(t, func() string { return "backup " + b.ID + " never finished; last state " + b.State }, func() bool {
		p.c.ok(t, "GET", "/v1/backups/"+b.ID, nil, &b)
		return b.State == "succeeded" || b.State == "failed"
	})
	if b.State != "succeeded" {
		_, _, logBody, _ := p.c.raw("GET", "/v1/backups/"+b.ID+"/logs", nil)
		t.Fatalf("backup %s (%s) failed: %s\nrun log:\n%s", b.ID, b.Method, toJSON(b.Error), logBody)
	}
	if b.SHA256 == "" || b.StoredBytes == 0 {
		t.Errorf("a succeeded backup has sha256 %q and %d stored bytes", b.SHA256, b.StoredBytes)
	}
	return b
}

// volumeService deploys a service with a volume at /data and returns both ids.
func (p project) volumeService(t *testing.T) (web, vol string) {
	t.Helper()
	vol = p.create(t, map[string]any{"name": "uploads", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}})
	web = p.service(t, "web", nil, nil)
	p.update(t, web, map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "/data"}}})
	p.deployOne(t, web)
	return web, vol
}

func TestBackupVolumeBackups(t *testing.T) {
	c := item(t, "backup.volume-backups")
	p := newProject(t, c)
	_, vol := p.volumeService(t)
	pp := "/v1/environments/" + p.Env + "/resources/" + vol + "/backup-policy"

	var pol struct {
		Enabled   bool
		Inherited bool
		Schedule  string
		Timezone  string
		NextRunAt *time.Time
	}
	c.ok(t, "PUT", pp, map[string]any{"enabled": true, "schedule": "0 3 * * *", "timezone": "Europe/Rome"}, &pol)
	if !pol.Enabled || pol.Inherited || pol.Schedule != "0 3 * * *" || pol.NextRunAt == nil {
		t.Fatalf("setting a schedule answered %+v", pol)
	}
	if loc, _ := time.LoadLocation("Europe/Rome"); loc != nil && pol.NextRunAt.In(loc).Hour() != 3 {
		t.Errorf("next run %s is not at 03:00 Europe/Rome", pol.NextRunAt)
	}
	var all struct {
		Items []struct {
			ResourceID string `json:"resourceId"`
		}
	}
	c.ok(t, "GET", "/v1/environments/"+p.Env+"/backup-policies", nil, &all)
	if !strings.Contains(toJSON(all), vol) {
		t.Errorf("the environment's backup policies do not list the volume: %s", toJSON(all))
	}
	c.fails(t, 422, "", "PUT", pp, map[string]any{"enabled": true, "schedule": "every tuesday"})

	b := p.backupNow(t, vol)
	if b.Method != "archive" && b.Method != "snapshot" {
		t.Errorf("a volume backup used method %q", b.Method)
	}
	code, _, body, err := c.raw("GET", "/v1/backups/"+b.ID+"/download", nil)
	if err != nil || code != 200 || len(body) == 0 {
		t.Errorf("downloading the backup: %d (%d bytes) %v", code, len(body), err)
	}
	var list struct{ Items []backupView }
	c.ok(t, "GET", "/v1/backups?environmentId="+p.Env+"&resourceId="+vol, nil, &list)
	if len(list.Items) == 0 || list.Items[0].ID != b.ID {
		t.Errorf("the backup list does not start with the new backup: %s", toJSON(list.Items))
	}
	// A restore test restores into scratch space and records the result.
	c.ok(t, "POST", "/v1/backups/"+b.ID+"/verify", nil, nil)
	eventually(t, func() string { return "the restore test of " + b.ID + " never finished: " + toJSON(b.RestoreTest) }, func() bool {
		c.ok(t, "GET", "/v1/backups/"+b.ID, nil, &b)
		return b.RestoreTest != nil && (b.RestoreTest.State == "passed" || b.RestoreTest.State == "failed")
	})
	if b.RestoreTest.State != "passed" {
		t.Errorf("the restore test failed: %s", toJSON(b.RestoreTest))
	}
}

func TestBackupDbBackups(t *testing.T) {
	c := item(t, "backup.db-backups")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", nil)
	v := database(t, c, db)
	if v.Backup == nil || len(v.Backup.Dump) == 0 {
		t.Fatal("a Postgres database names no dump command (GET /database backup)")
	}
	// The dump runs inside the container, where the variables are set: they
	// must reach it as references, not be blanked when the template renders.
	if dump := strings.Join(v.Backup.Dump, " "); !strings.Contains(dump, "$POSTGRES_USER") || !strings.Contains(dump, "$POSTGRES_DB") {
		t.Errorf("the Postgres dump command lost its variables: %q (templates/postgres.yaml needs $$POSTGRES_USER so Compose interpolation keeps it)", dump)
	}
	b := p.backupNow(t, db)
	if b.Method != "dump" || b.Engine != "postgres" {
		t.Errorf("a Postgres backup used method %q engine %q, want a postgres dump", b.Method, b.Engine)
	}
}

func TestBackupStagedRestore(t *testing.T) {
	c := item(t, "backup.staged-restore")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", nil)
	b := p.backupNow(t, db)

	var staging struct{ ID string }
	c.ok(t, "POST", "/v1/projects/"+p.ID+"/environments", map[string]string{"name": "staging"}, &staging)
	sp := project{ID: p.ID, Env: staging.ID, c: c}
	target := sp.quickAdd(t, "postgres", "db", nil)

	type restoreView struct {
		ID, State, StagedVolumeID, PreRestoreBackupID, TargetResourceID, TargetEnvironmentID string
		Error                                                                                any
	}
	var r restoreView
	c.ok(t, "POST", "/v1/restores", map[string]string{"backupId": b.ID, "targetEnvironmentId": staging.ID}, &r)
	if r.TargetEnvironmentID != staging.ID || r.TargetResourceID != target {
		t.Fatalf("the restore targets %s/%s, want staging's db %s/%s", r.TargetEnvironmentID, r.TargetResourceID, staging.ID, target)
	}
	eventually(t, func() string { return "restore " + r.ID + " never got ready; last " + toJSON(r) }, func() bool {
		c.ok(t, "GET", "/v1/restores/"+r.ID, nil, &r)
		return r.State == "ready" || r.State == "failed"
	})
	if r.State != "ready" {
		_, _, logBody, _ := c.raw("GET", "/v1/restores/"+r.ID+"/logs", nil)
		t.Fatalf("the restore failed: %s\nrun log:\n%s", toJSON(r.Error), logBody)
	}
	if r.StagedVolumeID == "" || r.PreRestoreBackupID == "" {
		t.Errorf("a ready restore has staged volume %q and pre-restore backup %q", r.StagedVolumeID, r.PreRestoreBackupID)
	}
	// Nothing live changed yet; production was never touched.
	before := p.view(t).res(t, db).Volumes
	// The swap is dangerous: it needs the target's name, and only stages a change that goes live on apply.
	c.fails(t, 428, "confirmation_required", "POST", "/v1/restores/"+r.ID+"/swap", map[string]string{"confirm": "wrong"})
	c.ok(t, "POST", "/v1/restores/"+r.ID+"/swap", map[string]string{"confirm": "db"}, nil)
	sp.apply(t, true, "parity: swap in the restored data")
	eventually(t, func() string { return "restore " + r.ID + " never swapped; last " + r.State }, func() bool {
		c.ok(t, "GET", "/v1/restores/"+r.ID, nil, &r)
		return r.State == "swapped" || r.State == "done" || r.State == "failed"
	})
	if r.State == "failed" {
		t.Fatalf("swapping failed: %s", toJSON(r.Error))
	}
	sp.waitActive(t, target)
	if vols := sp.view(t).res(t, target).Volumes; len(vols) != 1 || vols[0].ID != r.StagedVolumeID {
		t.Errorf("staging's db mounts %+v after the swap, want the restored volume %s", vols, r.StagedVolumeID)
	}
	if after := p.view(t).res(t, db).Volumes; toJSON(after) != toJSON(before) {
		t.Errorf("restoring into staging changed production's volumes: %s → %s", toJSON(before), toJSON(after))
	}
}

// kildBinary is the binary the harness runs.
func kildBinary(t *testing.T) string {
	t.Helper()
	if b := os.Getenv("KILD_PARITY_BIN"); b != "" {
		return b
	}
	exe := ""
	if runtime.GOOS == "windows" {
		exe = ".exe"
	}
	return filepath.Join(srv.tmp, "kild-parity"+exe)
}

func TestBackupInstanceExport(t *testing.T) {
	c := item(t, "backup.instance-export")
	p := newProject(t, c)
	p.live(t, "exported-web", nil, map[string]string{"MARK": "parity"})
	p.apply(t, false, "parity: before export")

	type exportView struct {
		ID, State, FileName, KeyID, SHA256, ImportCommand string
		HasPassphrase                                     bool
		SizeBytes                                         int64
		Error                                             any
	}
	var ex exportView
	c.ok(t, "POST", "/v1/instance/exports", map[string]any{"passphrase": "correct horse battery staple"}, &ex)
	eventually(t, func() string { return "export " + ex.ID + " never finished; last " + ex.State }, func() bool {
		c.ok(t, "GET", "/v1/instance/exports/"+ex.ID, nil, &ex)
		return ex.State == "succeeded" || ex.State == "failed"
	})
	if ex.State != "succeeded" {
		t.Fatalf("the export failed: %s", toJSON(ex.Error))
	}
	if !ex.HasPassphrase || ex.SizeBytes == 0 || !strings.Contains(ex.ImportCommand, "kild import") {
		t.Errorf("export %+v: want a passphrase, a size and the import command", ex)
	}
	code, _, file, err := c.raw("GET", "/v1/instance/exports/"+ex.ID+"/download", nil)
	if err != nil || code != 200 || int64(len(file)) != ex.SizeBytes {
		t.Fatalf("download: %d, %d bytes (want %d), %v", code, len(file), ex.SizeBytes, err)
	}

	// Onto a fresh host: kild import into an empty data directory with the recovery key.
	var rk struct {
		Code string `json:"code"`
	}
	c.ok(t, "POST", "/v1/admin/secrets/recovery-key", map[string]string{"password": "correct horse battery staple"}, &rk)
	if rk.Code == "" {
		t.Fatal("the owner could not read the recovery key (POST /v1/admin/secrets/recovery-key)")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ex.FileName)
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		cmd := exec.Command(kildBinary(t), args...)
		cmd.Env = append(os.Environ(), "KILD_YES=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("kild %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	run("import", path, "--check", "--recovery-code", rk.Code)
	data := filepath.Join(dir, "fresh-host")
	run("import", path, "--data-dir", data, "--recovery-code", rk.Code)
	if _, err := os.Stat(filepath.Join(data, "kild.db")); err != nil {
		t.Errorf("the imported data directory has no system database: %v", err)
	}
	// Running it again after success changes nothing.
	run("import", path, "--data-dir", data, "--recovery-code", rk.Code)
}
