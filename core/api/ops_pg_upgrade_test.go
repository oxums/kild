package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pgupgrade"
	"github.com/lu2000luk/kild/core/store"
)

// The server's part of a Postgres upgrade (D364) on the real deploy engine:
// stop, the switch in one transaction, start, and what other actions may not
// do meanwhile. The upgrade itself is tested in core/pgupgrade.
func TestDatabaseUpgrade(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("dbs")
	envID := p.Environment.ID
	env := "/v1/environments/" + envID
	var tpl stagedTemplate
	owner.ok("POST", env+"/templates/deploy", map[string]any{"templateId": "postgres", "values": map[string]string{"VERSION": "16"}}, &tpl)
	pg := tpl.IDs["postgres"]
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	type dep struct{ ID, State string }
	deps := func() (out []dep) { owner.ok("GET", "/v1/resources/"+pg+"/deployments", nil, &out); return out }
	eventually(t, "it runs", func() bool { d := deps(); return len(d) == 1 && d[0].State == "active" })
	first := deps()[0].ID
	up := "/v1/databases/" + pg + "/upgrade"

	// Who may, and what is asked for first.
	var st pgupgrade.State
	owner.ok("GET", up, nil, &st)
	if st.Phase != "idle" || st.Major != 16 || !st.Supported || st.Name != "Postgres" {
		t.Fatalf("%+v", st)
	}
	owner.fails(409, "not_rehearsed", "POST", up, map[string]any{"action": "run", "confirm": "Postgres"})
	owner.fails(409, "conflict", "POST", up, map[string]any{"action": "stop"})
	owner.fails(422, "invalid", "POST", up, map[string]any{"action": "rehearse", "image": "x'y"})
	h.user(owner, "eve@example.com", "user").fails(404, "not_found", "POST", up, map[string]any{"action": "plan", "image": "postgres:17"})

	// A deployment that has to wait would keep the database stopped: the gates are asked first.
	freeze := []map[string]any{{"name": "Holidays", "kind": "deny", "from": time.Now().Add(-time.Hour), "until": time.Now().Add(time.Hour)}}
	twoEyes := map[string]any{"enabled": true, "required": 2, "triggers": []string{"manual", "rollback"}}
	owner.ok("PUT", env+"/gates", map[string]any{"windows": freeze}, nil)
	owner.fails(423, "deploys_held", "POST", up, map[string]any{"action": "run", "confirm": "Postgres"})
	owner.ok("PUT", env+"/gates", map[string]any{"approval": twoEyes, "confirmWeaken": true}, nil)
	owner.fails(409, "approval_required", "POST", up, map[string]any{"action": "run", "confirm": "Postgres"})
	// From here on both hold every deploy. What the switch makes starts all the same.
	owner.ok("PUT", env+"/gates", map[string]any{"approval": twoEyes, "windows": freeze}, nil)

	// An upgrade holds the database stopped: nobody else starts it.
	ctx := store.WithActor(context.Background(), "system")
	host := h.api.UpgradeHost()
	doc := func() *domain.Document {
		t.Helper()
		rev, err := h.st.GetRevision(ctx, envID, 0)
		if err != nil {
			t.Fatal(err)
		}
		return rev.Document
	}
	vol := doc().Resources[pg].Volumes[0].Volume
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	record := func(id string, w map[string]any) *store.Restore {
		raw, _ := json.Marshal(w)
		return &store.Restore{ID: id, Purpose: backup.PurposeUpgrade, SourceEnvironmentID: envID, SourceResourceID: pg, TargetEnvironmentID: envID, TargetResourceID: pg, TargetResourceName: "Postgres", State: store.RestorePreparing, Work: raw}
	}
	now := time.Now().UTC()
	rec := record(domain.NewID("rst"), map[string]any{"mode": "run", "stopIntent": true, "stoppedAt": now, "deploymentId": first, "oldVolume": vol, "from": 16, "to": 17})
	must(h.st.Tx(ctx, func(tx store.Tx) error { return tx.CreateRestore(ctx, rec) }))
	must(host.Stop(ctx, envID, pg))
	must(host.Stop(ctx, envID, pg)) // a second time does nothing
	if d := deps(); d[0].State != "paused" {
		t.Fatalf("%+v", d)
	}
	owner.fails(409, "upgrade_running", "POST", "/v1/resources/"+pg+"/resume", nil)

	// The switch: all of it or nothing.
	next := domain.NewID(domain.PrefixResource)
	sw := pgupgrade.Switch{EnvironmentID: envID, ResourceID: pg, FromVolume: vol, ToVolume: next, FromImage: "postgres:16", ToImage: "postgres:17", Suffix: "Postgres 17", SetPGData: "/x", Message: "Upgrade"}
	stop := errors.New("the record could not be written")
	if err := host.Switch(ctx, sw, func(store.Tx, int64, string) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if doc().Resources[next] != nil || len(deps()) != 1 {
		t.Fatal("half of the switch happened")
	}
	wrong := sw
	wrong.FromImage = "postgres:16.1"
	if err := host.Switch(ctx, wrong, nil); !errors.Is(err, pgupgrade.ErrChanged) {
		t.Fatal(err)
	}
	was := doc().Resources[pg].Variables["PGDATA"]
	var newID string
	must(host.Switch(ctx, sw, func(tx store.Tx, _ int64, id string) error {
		newID = id
		raw, _ := json.Marshal(map[string]any{"mode": "run", "stopIntent": true, "stoppedAt": now, "deploymentId": first, "oldVolume": vol, "newVolume": next, "newDeploymentId": id, "from": 16, "to": 17})
		rec.Work = raw
		return tx.UpdateRestore(ctx, rec)
	}))
	d := doc()
	if n := d.Resources[next]; n == nil || n.Name != d.Resources[vol].Name+" (Postgres 17)" || d.Resources[pg].Volumes[0].Volume != next || d.Resources[pg].Variables["PGDATA"].Value != "/x" {
		t.Fatalf("%+v", d.Resources)
	}
	must(host.Start(ctx, envID, pg, newID))
	must(host.Start(ctx, envID, pg, newID))
	for _, x := range deps() {
		if x.ID == newID && x.State != "active" || x.ID == first && x.State != "removed" && x.State != "draining" {
			t.Fatalf("%+v", deps())
		}
	}
	rec.State = store.RestoreSwapped
	must(h.st.Tx(ctx, func(tx store.Tx) error { return tx.UpdateRestore(ctx, rec) }))

	// The deployment from before would start on the data from before.
	eventually(t, "the old one is gone", func() bool {
		return slices.ContainsFunc(deps(), func(x dep) bool { return x.ID == first && x.State == "removed" })
	})
	owner.fails(409, "before_upgrade", "POST", "/v1/deployments/"+first+"/rollback", nil)

	if err := host.DropVolume(ctx, envID, next); !errors.Is(err, pgupgrade.ErrInUse) {
		t.Fatalf("the volume in use: %v", err)
	}

	// And back: the old deployment as it was, on its own volume.
	back := pgupgrade.Switch{EnvironmentID: envID, ResourceID: pg, FromVolume: next, ToVolume: vol, FromImage: "postgres:17", ToImage: "postgres:16", UnsetPGData: "/x", Rollback: first, Message: "Back"}
	must(host.Switch(ctx, back, func(_ store.Tx, _ int64, id string) error { newID = id; return nil }))
	must(host.Start(ctx, envID, pg, newID))
	d = doc()
	if d.Resources[pg].Volumes[0].Volume != vol || d.Resources[pg].Variables["PGDATA"].Value == "/x" {
		t.Fatalf("%+v (PGDATA was %+v)", d.Resources[pg], was)
	}
	eventually(t, "the upgraded volume is free", func() bool { return host.DropVolume(ctx, envID, next) == nil })
	if doc().Resources[next] != nil {
		t.Fatal("the volume is still in the project")
	}
	must(host.DropVolume(ctx, envID, next)) // gone already

	if got := host.ImagesFor("vector", 17); !slices.Contains(got, "pgvector/pgvector:pg17") {
		t.Fatalf("images with pgvector: %v", got)
	}
}
