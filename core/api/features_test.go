package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
)

type recoveryKey struct {
	Code, KeyID, FileName, Text string
}

func TestRecoveryKeyAndRotation(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()

	var sess struct{ RecoveryKeyPending bool }
	owner.ok("GET", "/v1/session", nil, &sess)
	if !sess.RecoveryKeyPending {
		t.Fatal("owner should be asked to save the recovery key")
	}
	var rk recoveryKey
	owner.ok("GET", "/v1/setup/recovery-key", nil, &rk)
	if rk.Code != secrets.RecoveryCode(h.keys.PrimaryKey()) || !strings.Contains(rk.Text, rk.Code) || rk.KeyID != h.keys.PrimaryID() {
		t.Fatalf("recovery key %+v", rk)
	}
	// Others never see it.
	admin := h.user(owner, "grace@example.com", "admin")
	admin.fails(403, "owner_only", "GET", "/v1/setup/recovery-key", nil)
	admin.fails(403, "owner_only", "POST", "/v1/admin/secrets/recovery-key", map[string]string{"password": "correct horse battery"})

	owner.ok("POST", "/v1/setup/recovery-key/saved", nil, nil)
	var after struct{ RecoveryKeyPending bool }
	owner.ok("GET", "/v1/session", nil, &after)
	if after.RecoveryKeyPending {
		t.Fatal("still pending after saving")
	}
	owner.fails(409, "recovery_key_saved", "GET", "/v1/setup/recovery-key", nil)

	// Re-download needs the password.
	owner.fails(403, "wrong_password", "POST", "/v1/admin/secrets/recovery-key", map[string]string{"password": "nope"})
	var again recoveryKey
	owner.ok("POST", "/v1/admin/secrets/recovery-key", map[string]string{"password": "correct horse battery"}, &again)
	if again.Code != rk.Code {
		t.Fatal("re-download differs")
	}

	owner.fails(428, "confirmation_required", "POST", "/v1/admin/secrets/rotate", map[string]any{"password": "correct horse battery"})
	var rot struct {
		recoveryKey
		OldKeyID  string
		Rewrapped int
	}
	owner.ok("POST", "/v1/admin/secrets/rotate", map[string]any{"password": "correct horse battery", "confirm": true}, &rot)
	if rot.OldKeyID != rk.KeyID || rot.KeyID == rk.KeyID || rot.Code == rk.Code || h.keys.PrimaryID() != rot.KeyID {
		t.Fatalf("rotate %+v (primary %s)", rot, h.keys.PrimaryID())
	}
	loaded, _, _, err := secrets.LoadMasterKey(h.dir, func(string) string { return "" })
	if err != nil || secrets.MasterKeyID(loaded) != rot.KeyID {
		t.Fatalf("key file not rotated: %v", err)
	}

	// Every read and the rotation are in the event log, for admins only.
	var evs struct{ Items []struct{ Kind string } }
	owner.ok("GET", "/v1/events?topic=instance", nil, &evs)
	kinds := map[string]int{}
	for _, e := range evs.Items {
		kinds[e.Kind]++
	}
	if kinds["secrets.recovery_key.viewed"] != 2 || kinds["secrets.recovery_key.saved"] != 1 || kinds["secrets.master_key.rotated"] != 1 {
		t.Fatalf("audit events %v", kinds)
	}
	member := h.user(owner, "bob@example.com", "user")
	var hidden struct{ Items []struct{ Kind string } }
	member.ok("GET", "/v1/events?topic=instance", nil, &hidden)
	for _, e := range hidden.Items {
		if strings.HasPrefix(e.Kind, "secrets.") {
			t.Fatalf("member sees %s", e.Kind)
		}
	}
}

func TestSetupCheckRateLimited(t *testing.T) {
	h := newHarness(t)
	inst := config.Ref{Scope: config.ScopeInstance}
	if err := h.cfg.Set(inst, "auth.setup.check_max_failures", 3, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.Auth.EnsureSetupToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := h.client()
	for i := 0; i < 3; i++ {
		c.ok("POST", "/v1/setup/check", map[string]string{"token": "wrong"}, nil)
	}
	res := c.do("POST", "/v1/setup/check", map[string]string{"token": "wrong"}, nil)
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("want 429 with Retry-After, got %d", res.StatusCode)
	}
}

type statusOut struct {
	State, DeploymentID, Message string
	LastDeployFailed, Restarting bool
	FailedDeploymentID           string
}

func (c *client) waitStatus(envID, resID string, ok func(statusOut) bool) statusOut {
	c.h.t.Helper()
	var last statusOut
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		var v struct {
			Resources []struct {
				ID     string
				Status *statusOut
			}
		}
		c.ok("GET", "/v1/environments/"+envID+"/view", nil, &v)
		for _, r := range v.Resources {
			if r.ID == resID && r.Status != nil {
				if last = *r.Status; ok(last) {
					return last
				}
			}
		}
	}
	c.h.t.Fatalf("status never matched; last %+v", last)
	return last
}

func TestStatusFlags(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("flags")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "api")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	good := owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return s.State == "active" })

	// A failing deploy leaves the old one serving, flagged.
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID,
		"patch": map[string]any{"config": map[string]any{"simulateBuildFailure": true}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	failed := owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return s.LastDeployFailed })
	if failed.State != "active" || failed.DeploymentID != good.DeploymentID || failed.FailedDeploymentID == "" || failed.FailedDeploymentID == good.DeploymentID {
		t.Fatalf("failed status %+v", failed)
	}

	// Restart: flagged while it runs, then back.
	owner.ok("POST", "/v1/resources/"+resID+"/restart", nil, nil)
	owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return s.Restarting && s.State == "active" })
	owner.waitStatus(p.Environment.ID, resID, func(s statusOut) bool { return !s.Restarting })
}

func TestHostnameAuto(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("hosts")
	env := "/v1/environments/" + p.Environment.ID
	resID, _ := owner.stageService(p.Environment.ID, "Web app")
	host := func() (string, bool) {
		var v struct {
			Resources []struct {
				ID, Hostname string
				HostnameAuto bool
			}
		}
		owner.ok("GET", env+"/view", nil, &v)
		for _, r := range v.Resources {
			if r.ID == resID {
				return r.Hostname, r.HostnameAuto
			}
		}
		t.Fatal("resource missing")
		return "", false
	}
	if h, auto := host(); h != "web-app" || !auto {
		t.Fatalf("new resource: %s %v", h, auto)
	}
	patch := func(m map[string]any) {
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": resID, "patch": m}, nil)
	}
	patch(map[string]any{"name": "Storefront"})
	if h, auto := host(); h != "storefront" || !auto {
		t.Fatalf("after rename: %s %v", h, auto)
	}
	patch(map[string]any{"hostname": "shop"})
	if h, auto := host(); h != "shop" || auto {
		t.Fatalf("override: %s %v", h, auto)
	}
	patch(map[string]any{"hostname": ""})
	if h, auto := host(); h != "storefront" || !auto {
		t.Fatalf("back to auto: %s %v", h, auto)
	}
	// A second service whose name derives the same label gets a suffix.
	other, _ := owner.stageService(p.Environment.ID, "storefront!")
	var v struct {
		Resources []struct{ ID, Hostname string }
	}
	owner.ok("GET", env+"/view", nil, &v)
	for _, r := range v.Resources {
		if r.ID == other && r.Hostname != "storefront-2" {
			t.Fatalf("clash: %s", r.Hostname)
		}
	}
}

func TestOtherDraftsWithAuthors(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("drafts")
	member := h.user(owner, "grace@example.com", "admin") // admins edit every project
	env := "/v1/environments/" + p.Environment.ID
	_, cs := member.stageService(p.Environment.ID, "worker")
	_ = cs
	var v struct {
		Changeset   *struct{ ID string }
		OtherDrafts []struct {
			AuthorID string
			Author   struct{ Name, Initials, Color string }
			Changes  []struct{ ID string }
		}
	}
	owner.ok("GET", env+"/view", nil, &v)
	if v.Changeset != nil || len(v.OtherDrafts) != 1 || len(v.OtherDrafts[0].Changes) == 0 {
		t.Fatalf("view %+v", v)
	}
	a := v.OtherDrafts[0].Author
	if a.Name == "" || a.Initials == "" || !strings.HasPrefix(a.Color, "#") {
		t.Fatalf("author %+v", a)
	}
	// The member's own view has it as their changeset, with the author too.
	var mine struct {
		Changeset *struct {
			Author struct{ Name string }
		}
		OtherDrafts []any
	}
	member.ok("GET", env+"/view", nil, &mine)
	if mine.Changeset == nil || mine.Changeset.Author.Name == "" || len(mine.OtherDrafts) != 0 {
		t.Fatalf("member view %+v", mine)
	}
}

func TestDisableDefaultComponent(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	cfg := map[string]any{"pullSeconds": 0.01, "startSeconds": 0.01, "stopSeconds": 0.01, "healthSeconds": 0.01, "tickMillis": 20}
	var a, b struct{ ID string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Fake A", "isDefault": true, "config": cfg}, &a)

	// Only instance, and a resource inherits it: blocked with the reason.
	p := owner.project("uses")
	owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var use struct {
		Count     int
		Resources []struct{ Name string }
	}
	owner.ok("GET", "/v1/components/"+a.ID+"/usage", nil, &use)
	if use.Count != 1 || use.Resources[0].Name != "web" {
		t.Fatalf("usage %+v", use)
	}
	if pr := owner.fails(409, "component_in_use", "POST", "/v1/components/"+a.ID+"/disable", nil); !strings.Contains(pr.Detail, "web") {
		t.Fatalf("reason %q", pr.Detail)
	}

	// With another instance, the caller must pick the new default.
	owner.ok("POST", "/v1/components", map[string]any{"component": "c/fake", "name": "Fake B", "config": cfg}, &b)
	owner.fails(409, "default_needs_replacement", "POST", "/v1/components/"+a.ID+"/disable", nil)
	owner.fails(422, "bad_new_default", "POST", "/v1/components/"+a.ID+"/disable?newDefault=cmp_nope", nil)
	owner.ok("POST", "/v1/components/"+a.ID+"/disable?newDefault="+b.ID, nil, nil)
	var got struct {
		Instance struct{ IsDefault, Enabled bool }
	}
	owner.ok("GET", "/v1/components/"+b.ID, nil, &got)
	if !got.Instance.IsDefault {
		t.Fatal("new default not set")
	}
	owner.ok("GET", "/v1/components/"+a.ID, nil, &got)
	if got.Instance.IsDefault || got.Instance.Enabled {
		t.Fatalf("old default %+v", got.Instance)
	}
}

// TestDependencyFailureCascades (D80): a service whose dependency failed (and
// nothing of it runs) fails at once, naming it, and so do the services that
// wait for it in turn; once the dependency deploys fine, they redeploy by
// themselves.
func TestDependencyFailureCascades(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "gates.recheck.interval", 1000, ""); err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	p := owner.project("cascade")
	envID := p.Environment.ID
	env := "/v1/environments/" + envID
	minio, _ := owner.stageService(envID, "MinIO")
	api, _ := owner.stageService(envID, "api")
	web, _ := owner.stageService(envID, "web")
	patch := func(id string, body map[string]any) {
		owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": id, "patch": body}, nil)
	}
	patch(minio, map[string]any{"config": map[string]any{"simulateBuildFailure": true}})
	patch(api, map[string]any{"dependsOn": []map[string]string{{"service": minio}}})
	patch(web, map[string]any{"dependsOn": []map[string]string{{"service": api}}})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)

	failed := func(s statusOut) bool { return s.State == "failed" }
	owner.waitStatus(envID, minio, failed)
	if s := owner.waitStatus(envID, api, failed); !strings.HasPrefix(s.Message, "MinIO failed, so this didn't start") {
		t.Fatalf("api's reason should name MinIO: %+v", s)
	}
	if s := owner.waitStatus(envID, web, failed); !strings.HasPrefix(s.Message, "api failed, so this didn't start") {
		t.Fatalf("web's reason should name api: %+v", s)
	}
	var v struct {
		Resources []struct {
			ID     string
			Status struct{ BlockedBy string }
		}
	}
	owner.ok("GET", env+"/view", nil, &v)
	for _, r := range v.Resources {
		if r.ID == api && r.Status.BlockedBy != "MinIO" {
			t.Fatalf("api's card should say MinIO failed: blockedBy %q", r.Status.BlockedBy)
		}
	}

	// MinIO fixed and redeployed: api, then web, follow by themselves.
	patch(minio, map[string]any{"config": map[string]any{"simulateBuildFailure": false}})
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	active := func(s statusOut) bool { return s.State == "active" }
	owner.waitStatus(envID, minio, active)
	owner.waitStatus(envID, api, active)
	owner.waitStatus(envID, web, active)
}
