package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pgha"
	"github.com/lu2000luk/kild/core/store"
)

// haWorld has a Postgres to look at and nothing else: a group itself is
// tested in core/pgha, what the server does around one here.
type haWorld struct{ pgha.World }

var errNobody = errors.New("nobody answers")

func (haWorld) Facts(context.Context, string, string) (*pgha.Facts, error) {
	const dir = "/var/lib/postgresql/data/pgdata"
	return &pgha.Facts{Version: 160004, User: "postgres", Super: true, DataDir: dir, HBA: dir + "/pg_hba.conf", Conf: dir + "/postgresql.conf", PostgresDB: true, Libc: "glibc 2.41",
		Settings: map[string]string{"max_connections": "100", "wal_level": "replica", "max_wal_senders": "10", "max_replication_slots": "10"}, Extensions: map[string][]string{},
		Name: "Postgres", Image: "postgres:16", MountPath: "/var/lib/postgresql/data", Node: "server", Used: 1 << 20, Size: 1 << 30, Free: 1 << 30}, nil
}
func (haWorld) Image(context.Context, string, string, string, *pgha.Facts) (*pgha.ImageFacts, error) {
	return nil, errNobody
}
func (haWorld) SQL(context.Context, string, string, string) (string, error) { return "", errNobody }
func (haWorld) Lines(context.Context, string, []string) (pgha.Dial, error)  { return nil, errNobody }
func (haWorld) Gone(context.Context, string, string) error                  { return nil }
func (haWorld) DropVolumes(context.Context, string, string, []string) error { return nil }

func TestDatabaseHA(t *testing.T) {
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
	deps := func(id string) (out []dep) {
		owner.ok("GET", "/v1/resources/"+id+"/deployments", nil, &out)
		return out
	}
	eventually(t, "it runs", func() bool { d := deps(pg); return len(d) == 1 && d[0].State == "active" })
	h.api.SetHAWorld(haWorld{})
	ha := "/v1/databases/" + pg + "/ha"

	// A single Postgres on a single machine: what it could be, with an honest label.
	var st pgha.State
	owner.ok("GET", ha, nil, &st)
	if st.Group || st.Offer == nil || st.Offer.Level != pgha.Process || st.Offer.Machines != 1 {
		t.Fatalf("%+v %+v", st, st.Offer)
	}
	var act struct{ Plan *pgha.Plan }
	owner.ok("POST", ha, map[string]any{"action": "plan"}, &act)
	if act.Plan.Level != pgha.Process || len(act.Plan.Members) != 2 || !strings.Contains(act.Plan.Image, "16") || !slices.ContainsFunc(act.Plan.Findings, func(f pgha.Finding) bool { return f.Code == "image_unchecked" }) {
		t.Fatalf("%+v", act.Plan)
	}
	ask := owner.fails(428, "confirm_mismatch", "POST", ha, map[string]any{"action": "convert"})
	if !strings.Contains(ask.Detail, "restarts once") {
		t.Fatalf("it does not say what happens: %s", ask.Detail)
	}
	owner.fails(409, "not_a_group", "POST", ha, map[string]any{"action": "switchover"})
	owner.fails(409, "not_a_group", "POST", ha, map[string]any{"action": "promote", "confirm": "Postgres"})
	owner.fails(422, "", "POST", ha, map[string]any{"action": "explode"})
	eve := h.user(owner, "eve@example.com", "user")
	eve.fails(404, "not_found", "GET", ha, nil)
	eve.fails(404, "not_found", "POST", ha, map[string]any{"action": "plan"})
	freeze := []map[string]any{{"name": "Holidays", "kind": "deny", "from": time.Now().Add(-time.Hour), "until": time.Now().Add(time.Hour)}}
	owner.ok("PUT", env+"/gates", map[string]any{"windows": freeze}, nil)
	owner.fails(423, "deploys_held", "POST", ha, map[string]any{"action": "convert", "confirm": "Postgres"})
	owner.ok("PUT", env+"/gates", map[string]any{"windows": []any{}, "confirmWeaken": true}, nil)

	// A group, made by hand: two members and a proxy, in one transaction with its record.
	ctx := store.WithActor(context.Background(), "system")
	host := h.api.HAHost()
	doc := func() *domain.Document {
		t.Helper()
		rev, err := h.st.GetRevision(ctx, envID, 0)
		if err != nil {
			t.Fatal(err)
		}
		return rev.Document
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	vol := doc().Resources[pg].Volumes[0].Volume
	m2, vol2, proxy := domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource), domain.NewID(domain.PrefixResource)
	record := map[string]any{"projectId": p.Project.ID, "environmentId": envID, "resourceId": pg, "name": "postgres", "host": "postgres", "ready": true, "gen": 1, "level": "process", "seed": pg, "primary": pg,
		"members": []map[string]any{{"id": pg, "name": "postgres-1", "volume": vol, "node": "server"}, {"id": m2, "name": "postgres-2", "volume": vol2, "node": "server"}},
		"voters":  []any{}, "proxies": 1, "proxy": proxy, "image": "postgres:16", "major": 16, "certsUntil": time.Now().AddDate(1, 0, 0)}
	stop := errors.New("the record could not be written")
	change := func(after func(store.Tx, map[string]string) error) pgha.Change {
		return pgha.Change{EnvironmentID: envID, Message: "Make Postgres highly available", Deploy: []string{pg, m2, proxy}, After: after, Edit: func(_ store.Tx, d *domain.Document) error {
			db := d.Resources[pg]
			before, _ := json.Marshal(domain.HABefore{Spec: db.Spec, Hostname: db.Hostname})
			member, volume := *d.Clone().Resources[pg], *d.Resources[vol]
			db.HA = &domain.HAPart{Of: pg, Part: domain.HADatabase, Alias: "postgres-1", Before: before}
			member.Name, member.Hostname, member.HA = "postgres-2", "", &domain.HAPart{Of: pg, Part: domain.HAMember, Alias: "postgres-2"}
			member.Volumes[0].Volume = vol2
			volume.Name, volume.HA = "postgres-2 data", &domain.HAPart{Of: pg, Part: domain.HAVolume}
			d.Resources[m2], d.Resources[vol2] = &member, &volume
			d.Resources[proxy] = &domain.Resource{Kind: domain.KindService, Name: "postgres address", Icon: db.Icon, Spec: json.RawMessage(`{"source":{"image":"haproxy:3"}}`), HA: &domain.HAPart{Of: pg, Part: domain.HAProxy}}
			return nil
		}}
	}
	if err := host.Commit(ctx, change(func(store.Tx, map[string]string) error { return stop })); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if doc().Resources[m2] != nil || len(deps(pg)) != 1 {
		t.Fatal("half of the change happened")
	}
	made := map[string]string{}
	must(host.Commit(ctx, change(func(tx store.Tx, ids map[string]string) error {
		made = ids
		raw, _ := json.Marshal(record)
		return tx.PutRecord(ctx, &store.Record{Kind: "pgha.group", ID: pg, Scope: "environment", ScopeID: envID, Data: raw})
	})))
	for _, id := range []string{pg, m2, proxy} {
		must(host.Start(ctx, envID, id, made[id]))
	}
	owner.ok("GET", ha, nil, &st)
	if !st.Group || st.Level != pgha.Process || len(st.Members) != 2 || st.WriteAddress != "postgres.internal:5432" {
		t.Fatalf("%+v", st)
	}

	// Nobody changes, stops or upgrades a part of it on its own.
	apply := func(in map[string]any) {
		t.Helper()
		owner.ok("POST", env+"/changeset/changes", in, nil)
		owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	}
	refused := func(in map[string]any) {
		t.Helper()
		owner.ok("POST", env+"/changeset/changes", in, nil)
		owner.fails(409, "part_of_group", "POST", env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true})
		owner.ok("DELETE", env+"/changeset", nil, nil)
	}
	refused(map[string]any{"op": "update", "resourceId": pg, "patch": map[string]any{"source": map[string]any{"image": "postgres:17"}}})
	refused(map[string]any{"op": "update", "resourceId": m2, "patch": map[string]any{"config": map[string]any{"memoryLimit": 256 << 20}}})
	refused(map[string]any{"op": "delete", "resourceId": m2})
	whole := doc() // written as a whole it is no other thing
	delete(whole.Resources, m2)
	head, err := h.st.GetRevision(ctx, envID, 0)
	must(err)
	owner.fails(409, "part_of_group", "PUT", env+"/document", map[string]any{"document": whole, "confirmDestructive": true}, fmt.Sprintf(`If-Match: "r%d"`, head.Number))
	owner.fails(409, "part_of_group", "POST", "/v1/resources/"+pg+"/pause", nil)
	owner.fails(409, "part_of_group", "POST", "/v1/resources/"+m2+"/pause", nil)
	owner.fails(409, "part_of_group", "POST", "/v1/databases/"+m2+"/ha", map[string]any{"action": "switchover"})
	owner.fails(422, "high_availability", "POST", "/v1/databases/"+pg+"/upgrade", map[string]any{"action": "rehearse", "image": "postgres:17"})

	// A restore swapped into a group is live at once, so what holds a deploy holds it too.
	swap := &store.Restore{ID: domain.NewID("rst"), BackupID: "bkp_1", Purpose: "restore", SourceEnvironmentID: envID, SourceResourceID: pg, TargetEnvironmentID: envID, TargetResourceID: pg, TargetResourceName: "Postgres", State: store.RestoreReady, Work: json.RawMessage(`{}`)}
	must(h.st.Tx(ctx, func(tx store.Tx) error { return tx.CreateRestore(ctx, swap) }))
	owner.ok("PUT", env+"/gates", map[string]any{"windows": freeze}, nil)
	owner.fails(423, "deploys_held", "POST", "/v1/restores/"+swap.ID+"/swap", map[string]any{"confirm": "Postgres"})
	owner.ok("PUT", env+"/gates", map[string]any{"windows": []any{}, "confirmWeaken": true}, nil)
	owner.fails(428, "confirmation_required", "POST", "/v1/restores/"+swap.ID+"/swap", map[string]any{"confirm": "postgres"})

	// A person's settings stay a person's. Its members start anew one after the other, not all at once.
	n := len(deps(pg))
	apply(map[string]any{"op": "update", "resourceId": pg, "patch": map[string]any{"variables": map[string]any{"TZ": "UTC"}}})
	rec, err := h.st.GetRecord(ctx, "pgha.group", pg)
	must(err)
	if len(deps(pg)) != n || !strings.Contains(string(rec.Data), `"pending":["`+pg+`"`) {
		t.Fatalf("a member was deployed right away (%d, %d): %s", n, len(deps(pg)), rec.Data)
	}

	// People see one database, wherever a project is copied or written down.
	var file struct{ Content string }
	owner.ok("GET", "/v1/projects/"+p.Project.ID+"/iac/pull", nil, &file)
	if strings.Contains(file.Content, "postgres-2") || strings.Contains(file.Content, "haproxy") || !strings.Contains(file.Content, "postgres") {
		t.Fatalf("the project file has the group's parts:\n%s", file.Content)
	}
	var plan struct{ Changes bool }
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/iac/plan", map[string]any{"content": file.Content}, &plan)
	if plan.Changes {
		t.Fatal("the file that was just pulled changes something")
	}
	var dup dupResult
	owner.ok("POST", env+"/duplicate", map[string]any{"name": "staging"}, &dup)
	if s := fmt.Sprintf("%+v", dup.Changeset.Changes); strings.Contains(s, "postgres-2") || strings.Contains(s, "address") {
		t.Fatalf("the copy has the group's parts: %s", s)
	}

	// What it waited for runs again. An ordinary service is deployed by that. A member is not: only its group knows whether it may start.
	dependency, _ := owner.stageService(envID, "dependency")
	plain, _ := owner.stageService(envID, "plain")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	for _, id := range []string{pg, plain} {
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"dependsOn": []map[string]string{{"service": dependency, "condition": "healthy"}}}}, nil) // applies at once
	}
	rev, err := h.st.GetRevision(ctx, envID, 0)
	must(err)
	ended := time.Now()
	must(h.st.Tx(ctx, func(tx store.Tx) error {
		for _, id := range []string{pg, plain} {
			if err := tx.CreateDeployment(ctx, &domain.Deployment{EnvironmentID: envID, ResourceID: id, Revision: rev.Number, State: domain.DeployFailed, Step: deploy.StepDependency, FinishedAt: &ended}); err != nil {
				return err
			}
		}
		return nil
	}))
	n, was := len(deps(pg)), len(deps(plain))
	owner.ok("POST", "/v1/resources/"+dependency+"/redeploy", nil, nil)
	eventually(t, "the service is deployed again", func() bool { return len(deps(plain)) > was })
	if len(deps(pg)) != n {
		t.Fatal("a member was deployed without its group")
	}

	// Without its database there is no group.
	apply(map[string]any{"op": "delete", "resourceId": pg})
	d := doc()
	if d.Resources[pg] != nil || d.Resources[m2] != nil || d.Resources[proxy] != nil || d.Resources[vol2] != nil || d.Resources[vol] == nil {
		t.Fatalf("left over: %v", d.Resources)
	}
	eventually(t, "the group is gone", func() bool {
		_, err := h.st.GetRecord(ctx, "pgha.group", pg)
		return errors.Is(err, store.ErrNotFound)
	})
}
