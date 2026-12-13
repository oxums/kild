package storetest

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// testBackups covers the backup catalog: destinations (one default, unique
// names, refusal while used, redacted events), policies, backups (filters,
// newest-first paging, batch get, usage) and restores.
func testBackups(t *testing.T, s store.Store) {
	_, _, e := newEnv(t, s)
	head, _ := s.HeadSeq(ctx)

	a := &store.BackupDestination{Name: "local", Kind: "local", Config: json.RawMessage(`{"path":"/b"}`), IsDefault: true}
	must(t, s.CreateBackupDestination(ctx, a))
	b := &store.BackupDestination{Name: "s3", Kind: "s3", Config: json.RawMessage(`{"secretAccessKey":"kild:enc:v1:dk_x:abc"}`), IsDefault: true}
	must(t, s.CreateBackupDestination(ctx, b))
	wantErr(t, s.CreateBackupDestination(ctx, &store.BackupDestination{Name: "s3", Kind: "s3"}), store.ErrConflict)
	ds, err := s.ListBackupDestinations(ctx)
	must(t, err)
	if len(ds) != 2 || ds[0].Name != "local" || ds[0].IsDefault || !ds[1].IsDefault {
		t.Fatalf("one default, by name: %+v", ds)
	}
	ds[0].IsDefault, ds[0].Name = true, "disk"
	must(t, s.UpdateBackupDestination(ctx, ds[0]))
	got, err := s.GetBackupDestination(ctx, b.ID)
	must(t, err)
	if got.IsDefault {
		t.Fatal("setting a default must unset the previous one")
	}
	evs, err := s.EventsAfter(ctx, head, []string{domain.TopicInstance}, 0)
	must(t, err)
	var sawRedacted bool
	for _, ev := range evs {
		if ev.Kind == "backup_destination.created" && ev.SubjectID == b.ID {
			var d store.BackupDestination
			must(t, json.Unmarshal(ev.Payload, &d))
			sawRedacted = string(d.Config) == `{"secretAccessKey":"set"}`
		}
	}
	if !sawRedacted {
		t.Fatal("destination events must show sealed values as \"set\"")
	}

	// Policies: upsert, list by environment.
	p := &store.BackupPolicy{EnvironmentID: e.ID, ResourceID: "res_db", Enabled: true, Schedule: "0 3 * * *", Method: "auto",
		Retention: store.BackupRetention{KeepLast: 3, Daily: 7}}
	must(t, s.PutBackupPolicy(ctx, p))
	p.Retention.Weekly = 4
	must(t, s.PutBackupPolicy(ctx, p))
	gp, err := s.GetBackupPolicy(ctx, e.ID, "res_db")
	must(t, err)
	if gp.Retention != (store.BackupRetention{KeepLast: 3, Daily: 7, Weekly: 4}) || gp.Schedule != "0 3 * * *" {
		t.Fatalf("policy round trip: %+v", gp)
	}
	ps, err := s.ListBackupPolicies(ctx, e.ID)
	must(t, err)
	all, err := s.ListBackupPolicies(ctx)
	must(t, err)
	if len(ps) != 1 || len(all) < 1 {
		t.Fatalf("policies: %d / %d", len(ps), len(all))
	}
	must(t, s.DeleteBackupPolicy(ctx, e.ID, "res_db"))
	_, err = s.GetBackupPolicy(ctx, e.ID, "res_db")
	wantErr(t, err, store.ErrNotFound)

	// Backups.
	var ids []string
	for i := range 5 {
		bk := &store.Backup{EnvironmentID: e.ID, ResourceID: "res_db", ResourceName: "Postgres", Method: "dump", Engine: "postgres",
			Trigger: "manual", DestinationID: a.ID, Meta: map[string]string{"databases": "app"}}
		if i == 4 {
			bk.ResourceID = "res_other"
		}
		must(t, s.CreateBackup(ctx, bk))
		ids = append(ids, bk.ID)
	}
	b0, err := s.GetBackup(ctx, ids[0])
	must(t, err)
	if b0.State != store.BackupQueued || b0.CreatedBy != "usr_test" || b0.Tiers == nil || b0.Meta["databases"] != "app" {
		t.Fatalf("backup defaults: %+v", b0)
	}
	start := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Millisecond)
	end := start.Add(1500 * time.Millisecond)
	b0.State, b0.StartedAt, b0.FinishedAt, b0.StoredBytes, b0.SizeBytes, b0.Pinned = store.BackupSucceeded, &start, &end, 1000, 4000, true
	b0.Tiers = []string{"last", "daily"}
	must(t, s.UpdateBackup(ctx, b0))
	b0, _ = s.GetBackup(ctx, ids[0])
	if b0.DurationMs != 1500 || !b0.Pinned || b0.StoredBytes != 1000 || len(b0.Tiers) != 2 {
		t.Fatalf("update: %+v", b0)
	}
	l, err := s.ListBackups(ctx, store.BackupFilter{EnvironmentID: e.ID, ResourceID: "res_db"}, store.Page{Limit: 2})
	must(t, err)
	if len(l.Items) != 2 || l.Items[0].ID != ids[3] || l.Next == "" {
		t.Fatalf("newest first page: %+v", l)
	}
	l2, err := s.ListBackups(ctx, store.BackupFilter{EnvironmentID: e.ID, ResourceID: "res_db"}, store.Page{After: l.Next, Limit: 2})
	must(t, err)
	if len(l2.Items) != 2 || l2.Items[0].ID != ids[1] {
		t.Fatalf("second page: %+v", l2)
	}
	l3, err := s.ListBackups(ctx, store.BackupFilter{States: []store.BackupState{store.BackupSucceeded}, DestinationID: a.ID}, store.Page{})
	must(t, err)
	if len(l3.Items) != 1 || l3.Items[0].ID != ids[0] {
		t.Fatalf("state filter: %+v", l3)
	}
	m, err := s.GetBackups(ctx, []string{ids[0], ids[4], "bkp_missing"})
	must(t, err)
	if len(m) != 2 || m[ids[4]].ResourceID != "res_other" {
		t.Fatalf("batch get: %v", m)
	}
	u, err := s.BackupUsage(ctx)
	must(t, err)
	if u[a.ID] != (store.BackupUsage{Bytes: 1000, Count: 1}) {
		t.Fatalf("usage: %+v", u)
	}
	wantErr(t, s.DeleteBackupDestination(ctx, a.ID), store.ErrConflict)
	must(t, s.DeleteBackupDestination(ctx, b.ID))

	// Restores.
	r := &store.Restore{BackupID: ids[0], SourceEnvironmentID: e.ID, SourceResourceID: "res_db", TargetEnvironmentID: e.ID, TargetResourceID: "res_db",
		Steps: []store.RestoreStep{{Name: "volume", State: store.StepPending}}, Work: json.RawMessage(`{"handle":"h1"}`)}
	must(t, s.CreateRestore(ctx, r))
	gr, err := s.GetRestore(ctx, r.ID)
	must(t, err)
	if gr.Purpose != "restore" || gr.State != store.RestorePreparing || string(gr.Work) != `{"handle":"h1"}` || len(gr.Steps) != 1 {
		t.Fatalf("restore defaults: %+v", gr)
	}
	gr.State, gr.Steps[0].State, gr.Work = store.RestoreReady, store.StepDone, json.RawMessage(`{"handle":"h2"}`)
	must(t, s.UpdateRestore(ctx, gr))
	must(t, s.CreateRestore(ctx, &store.Restore{BackupID: ids[1], Purpose: "test", TargetEnvironmentID: e.ID, TargetResourceID: "res_db"}))
	rl, err := s.ListRestores(ctx, store.RestoreFilter{EnvironmentID: e.ID, Purpose: "restore"}, store.Page{})
	must(t, err)
	if len(rl.Items) != 1 || rl.Items[0].State != store.RestoreReady || string(rl.Items[0].Work) != `{"handle":"h2"}` {
		t.Fatalf("restores: %+v", rl.Items)
	}
	busy, err := s.ListRestores(ctx, store.RestoreFilter{BackupIDs: ids[:2], States: []string{store.RestorePreparing}}, store.Page{})
	must(t, err)
	if len(busy.Items) != 1 || busy.Items[0].Purpose != "test" {
		t.Fatalf("restores by backup and state: %+v", busy.Items)
	}

	must(t, s.DeleteBackup(ctx, ids[4]))
	_, err = s.GetBackup(ctx, ids[4])
	wantErr(t, err, store.ErrNotFound)
	evs, err = s.EventsAfter(ctx, head, []string{domain.TopicEnv(e.ID)}, 0)
	must(t, err)
	kinds := map[string]int{}
	for _, ev := range evs {
		kinds[ev.Kind]++
	}
	if kinds["backup.created"] != 5 || kinds["backup.updated"] != 1 || kinds["backup.deleted"] != 1 || kinds["restore.created"] != 2 ||
		kinds["restore.updated"] != 1 || kinds["backup_policy.updated"] != 3 {
		t.Fatalf("env events: %v", kinds)
	}
}
