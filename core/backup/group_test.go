package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// asGroup makes the rig's database in e a high-availability group (D360): a
// second member with other data, on a volume of its own.
func (r *rig) asGroup(e *domain.Environment, data string) (member string) {
	r.t.Helper()
	member, vol := domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource)
	head, err := r.st.GetRevision(r.ctx, e.ID, 0)
	must(r.t, err)
	doc := head.Document
	m := *doc.Clone().Resources[r.dbID]
	m.Name, m.HA, m.Volumes[0].Volume = "db 2", &domain.HAPart{Of: r.dbID, Part: domain.HAMember, Alias: "db-2"}, vol
	v := *doc.Resources[r.volID]
	v.Name, v.HA = "db 2 data", &domain.HAPart{Of: r.dbID, Part: domain.HAVolume}
	doc.Resources[member], doc.Resources[vol] = &m, &v
	doc.Resources[r.dbID].HA = &domain.HAPart{Of: r.dbID, Part: domain.HADatabase, Alias: "db-1"}
	_, err = r.st.AppendRevision(r.ctx, e.ID, head.Number, doc, "A group")
	must(r.t, err)
	snap, _ := json.Marshal(deploy.Snapshot{Image: "postgres:17", Bindings: map[string]string{"c": "c1", "v": "v1"}, Env: map[string]string{"POSTGRES_PASSWORD": "pw"}})
	d := &domain.Deployment{EnvironmentID: e.ID, ResourceID: member, Revision: 2, State: domain.DeployActive, Snapshot: snap}
	must(r.t, r.st.CreateDeployment(r.ctx, d))
	key := deploy.VolumeKey(e.ID, vol)
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	r.host.vols[key] = &fakeVol{files: map[string][]byte{"pgdata": []byte(data)}, lease: "w-2"}
	r.host.workloads["w-2"] = &fakeWL{id: "w-2", handle: "h-2", volKey: key, state: containerv1.WorkloadState_WORKLOAD_STATE_RUNNING, labels: map[string]string{deploy.LabelDeployment: d.ID}}
	return member
}

func (r *rig) content(b *store.Backup) string {
	r.t.Helper()
	dst, _, err := r.svc.OpenDestination(r.ctx, b.DestinationID)
	must(r.t, err)
	src, err := r.svc.Open(r.ctx, dst, b.ObjectKey)
	must(r.t, err)
	got, err := io.ReadAll(src)
	must(r.t, err)
	_ = src.Close()
	return string(got)
}

// A group is backed up as one database, from the member that takes the writes,
// and a backup that a failover breaks off is made again on the new primary.
func TestBackupOfGroup(t *testing.T) {
	r := newRig(t)
	const newer = "CREATE DATABASE app;\nINSERT INTO orders VALUES (2, 'newer');\n"
	m2 := r.asGroup(r.prod, newer)
	primary := r.dbID
	r.svc.o.Primary = func(context.Context, *domain.Document, string) string { return primary }
	if b := r.backup(); r.content(b) != string(r.sourceDB) || b.ResourceID != r.dbID {
		t.Fatalf("not the primary's data: %+v", b)
	}

	// The primary dies. The hook waits for the next one.
	r.host.mu.Lock()
	delete(r.host.workloads, "w-production")
	r.host.mu.Unlock()
	asked := 0
	r.svc.o.Failover = func(_ context.Context, envID, resID string, since time.Time) bool {
		if asked++; envID != r.prod.ID || resID != r.dbID || since.IsZero() {
			t.Errorf("asked for %s %s since %s", envID, resID, since)
		}
		primary = m2
		return true
	}
	if b := r.backup(); asked != 1 || r.content(b) != newer || b.ResourceID != r.dbID {
		t.Fatalf("after a failover (%d): %+v", asked, b)
	}

	ps, err := r.svc.PoliciesFor(r.ctx, r.prod.ID)
	must(t, err)
	for _, p := range ps {
		if p.ResourceName != "db" && p.ResourceName != "pgdata" {
			t.Errorf("%s has a schedule of its own", p.ResourceName)
		}
	}
	// Its image may have any name.
	if eng, _ := Detect(&domain.Resource{Kind: domain.KindDatabase, HA: &domain.HAPart{Part: domain.HAMember}}, "registry.example.com/mine:18"); eng == nil || eng != engines["postgres"] {
		t.Errorf("a member runs %v", eng)
	}
}

// A restored volume goes to the whole group: no changeset that points one member at it.
func TestSwapIntoGroup(t *testing.T) {
	r := newRig(t)
	b := r.backup()
	r.asGroup(r.staging, "CREATE DATABASE other;\n")
	r.svc.o.Primary = func(context.Context, *domain.Document, string) string { return r.dbID }
	rs, err := r.svc.StartRestore(r.ctx, RestoreRequest{BackupID: b.ID, TargetEnvironmentID: r.staging.ID})
	must(t, err)
	must(t, r.svc.RunRestore(r.ctx, rs))
	if _, err := r.svc.Swap(r.ctx, rs.ID, "db", "usr_test"); err == nil || !strings.Contains(err.Error(), "group") {
		t.Fatalf("without core/pgha: %v", err)
	}
	var got GroupSwap
	r.svc.o.SwapGroup = func(_ context.Context, _ store.Tx, w GroupSwap) error { got = w; return nil }
	sw, err := r.svc.Swap(r.ctx, rs.ID, "db", "usr_test")
	must(t, err)
	var w restoreWork
	must(t, json.Unmarshal(rs.Work, &w))
	if cur, err := r.st.GetRestore(r.ctx, rs.ID); err != nil || cur.State != store.RestoreSwapped || json.Unmarshal(cur.Work, &w) != nil {
		t.Fatalf("%+v %v", cur, err)
	}
	if sw.ChangesetID != "" || got.ResourceID != r.dbID || got.EnvironmentID != r.staging.ID || got.RestoreID != rs.ID || got.VolumeID != w.VolResID || got.Volume == nil || got.By != "usr_test" {
		t.Fatalf("swap %+v, asked for %+v", sw, got)
	}
	r.host.mu.Lock()
	defer r.host.mu.Unlock()
	if v := r.host.vols[w.VolKey]; v == nil || !bytes.Equal(v.files["pgdata"], r.sourceDB) {
		t.Fatal("the restored volume does not have the backup's data")
	}
}
