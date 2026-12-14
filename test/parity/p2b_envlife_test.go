package parity

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// P2b environment life (OXU-644): history and restore, lifetimes, sleep
// schedules and database branching, through the public API.

func envName(t *testing.T, c *client, envID string) string {
	t.Helper()
	var e struct{ Name string }
	c.ok(t, "GET", "/v1/environments/"+envID, nil, &e)
	return e.Name
}

type historyDoc struct {
	Resources map[string]struct {
		Variables map[string]struct{ Value string }
	}
}

func TestEnvsHistory(t *testing.T) {
	c := item(t, "envs.history")
	p := newProject(t, c)
	web := p.service(t, "web", nil, map[string]string{"MODE": "first-value"})
	p.apply(t, false, "one")
	r1 := headRevision(t, c, p.Env)
	p.setVars(t, web, map[string]string{"MODE": "second-value"})
	p.apply(t, false, "two")
	r2 := headRevision(t, c, p.Env)

	var page struct {
		Items []struct {
			Number  int64
			Message string
			Head    bool
		}
		Head int64
	}
	c.ok(t, "GET", p.envPath()+"/history", nil, &page)
	if page.Head != r2 || len(page.Items) < 2 || page.Items[0].Number != r2 || !page.Items[0].Head || page.Items[1].Number != r1 {
		t.Fatalf("history %+v: want r%d (head) then r%d", page, r2, r1)
	}

	var point struct {
		Document historyDoc
		Marks    map[string]map[string]string
	}
	code, _, raw, err := c.raw("GET", fmt.Sprintf("%s/history/%d", p.envPath(), r1), nil)
	if err != nil || code != 200 {
		t.Fatalf("GET history point: %d %s %v", code, raw, err)
	}
	if strings.Contains(string(raw), "first-value") || strings.Contains(string(raw), "second-value") {
		t.Fatalf("a history point shows variable values: %s", raw)
	}
	c.ok(t, "GET", fmt.Sprintf("%s/history/%d", p.envPath(), r1), nil, &point)
	if point.Marks[web]["MODE"] != "changed" {
		t.Errorf("marks %v: MODE differs from the head, want changed", point.Marks)
	}
	_, _, raw, _ = c.raw("GET", fmt.Sprintf("%s/history/compare?from=%d&to=%d", p.envPath(), r1, r2), nil)
	if !strings.Contains(string(raw), "variables") || strings.Contains(string(raw), "first-value") {
		t.Errorf("compare r%d..r%d: want a masked variables change, got %s", r1, r2, raw)
	}

	// Restore stages a changeset; nothing changes until it is applied.
	c.ok(t, "POST", fmt.Sprintf("%s/history/%d/restore", p.envPath(), r1), map[string]any{}, nil)
	if headRevision(t, c, p.Env) != r2 {
		t.Fatal("restoring applied by itself: it must only stage")
	}
	var cs changeset
	c.ok(t, "GET", p.envPath()+"/changeset", nil, &cs)
	if len(cs.Changes) == 0 {
		t.Fatal("restoring staged nothing")
	}
	p.apply(t, false, "restore")
	if vars, _ := p.resolved(t, web); vars["MODE"].Value != "first-value" {
		t.Errorf("after applying the restore MODE is %q, want first-value", vars["MODE"].Value)
	}

	// A restore that removes a resource needs the environment's name.
	p.service(t, "extra", nil, nil)
	p.apply(t, false, "add extra")
	c.fails(t, 428, "confirmation_required", "POST", fmt.Sprintf("%s/history/%d/restore", p.envPath(), r1), map[string]any{})
	c.ok(t, "POST", fmt.Sprintf("%s/history/%d/restore", p.envPath(), r1), map[string]any{"confirm": envName(t, c, p.Env)}, nil)
}

type lifetimeView struct {
	Lifetime *struct {
		Mode, Action, State string
		Days                int
		ExpiresAt           *time.Time
	}
	Deadline *time.Time
	Deletes  []struct {
		Name string
		Data bool
	}
}

func TestEnvsLifetime(t *testing.T) {
	c := item(t, "envs.lifetime")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	p.deployOne(t, web)
	name := envName(t, c, p.Env)
	lp := p.envPath() + "/lifetime"

	var v lifetimeView
	c.ok(t, "GET", lp, nil, &v)
	if v.Lifetime != nil || len(v.Deletes) == 0 {
		t.Fatalf("a new environment: %+v, want no lifetime and a delete preview", v)
	}
	c.fails(t, 428, "confirmation_required", "PUT", lp, map[string]any{"mode": "fixed", "days": 3, "action": "delete"})
	c.ok(t, "PUT", lp, map[string]any{"mode": "fixed", "days": 3, "action": "sleep"}, &v)
	if v.Deadline == nil || time.Until(*v.Deadline) < 71*time.Hour || time.Until(*v.Deadline) > 73*time.Hour {
		t.Fatalf("a fixed 3-day lifetime expires at %v", v.Deadline)
	}
	before := *v.Deadline
	c.ok(t, "POST", lp+"/extend", map[string]any{"days": 2}, &v)
	if v.Deadline == nil || v.Deadline.Sub(before) < 47*time.Hour {
		t.Fatalf("extending by 2 days moved the deadline from %v to %v", before, v.Deadline)
	}

	// Expiring now with the sleep action puts it to sleep and keeps it.
	c.ok(t, "POST", lp+"/expire", map[string]any{"confirm": name}, &v)
	eventually(t, func() string { return "the expired lifetime never reached state expired: " + toJSON(v) }, func() bool {
		c.ok(t, "GET", lp, nil, &v)
		return v.Lifetime != nil && v.Lifetime.State == "expired"
	})
	p.waitStatus(t, web, "sleeping after the lifetime expired", func(s status) bool { return s.State == "sleeping" })

	// Extending an expired sleeping environment wakes it.
	c.ok(t, "POST", lp+"/extend", map[string]any{}, &v)
	if v.Lifetime == nil || v.Lifetime.State != "" {
		t.Fatalf("after extend: %+v, want state cleared", v.Lifetime)
	}
	p.waitActive(t, web)
	c.ok(t, "DELETE", lp, nil, nil)
	var gone lifetimeView // fresh: an omitted lifetime must not keep the old one
	c.ok(t, "GET", lp, nil, &gone)
	if gone.Lifetime != nil {
		t.Errorf("after removing it the lifetime is %+v", gone.Lifetime)
	}
}

func TestEnvsSleepSchedule(t *testing.T) {
	c := item(t, "envs.sleep-schedule")
	p := newProject(t, c)
	web := p.service(t, "web", nil, nil)
	db := p.service(t, "keep", nil, nil)
	p.apply(t, true, "deploy")
	p.waitActive(t, web)
	p.waitActive(t, db)
	sp := p.envPath() + "/sleep-schedule"

	// A window three days from now only: asleep now. keep is excluded.
	day := strings.ToLower(time.Now().UTC().Add(72 * time.Hour).Weekday().String()[:3])
	var v struct {
		Schedule   struct{ Enabled, Asleep bool }
		Awake      bool
		NextChange *time.Time
	}
	c.fails(t, 422, "", "PUT", sp, map[string]any{"enabled": true, "timeZone": "Mars/Olympus", "windows": []any{map[string]any{"days": []string{day}, "wake": "08:00", "sleep": "20:00"}}})
	c.ok(t, "PUT", sp, map[string]any{"enabled": true, "timeZone": "Europe/Rome", "exclude": []string{db},
		"windows": []any{map[string]any{"days": []string{day}, "wake": "08:00", "sleep": "20:00"}}}, &v)
	if v.Awake || v.NextChange == nil {
		t.Fatalf("schedule view %+v: want asleep with a next change", v)
	}
	p.waitStatus(t, web, "sleeping by the schedule", func(s status) bool { return s.State == "sleeping" })
	time.Sleep(2 * time.Second)
	if st := p.waitActive(t, db); st.State != "active" {
		t.Errorf("an excluded service went %s", st.State)
	}

	// Wake now overrides the schedule for a while; Sleep now ends that.
	c.ok(t, "POST", p.envPath()+"/wake", map[string]any{"hours": 1}, nil)
	p.waitActive(t, web)
	c.ok(t, "GET", sp, nil, &v)
	if !v.Awake {
		t.Error("after Wake now the schedule still wants it asleep")
	}
	c.ok(t, "POST", p.envPath()+"/sleep", nil, nil)
	p.waitStatus(t, web, "sleeping after Sleep now", func(s status) bool { return s.State == "sleeping" })

	// Disabling the schedule wakes what it put to sleep.
	c.ok(t, "PUT", sp, map[string]any{"enabled": false, "timeZone": "Europe/Rome", "windows": []any{map[string]any{"days": []string{day}, "wake": "08:00", "sleep": "20:00"}}}, &v)
	c.ok(t, "POST", p.envPath()+"/wake", map[string]any{}, nil)
	p.waitActive(t, web)
}

func TestEnvsDatabaseBranching(t *testing.T) {
	c := item(t, "envs.database-branching")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", map[string]string{"VERSION": "16"})
	_ = db

	var dup struct{ Environment struct{ ID, Name string } }
	c.ok(t, "POST", p.envPath()+"/duplicate", map[string]any{"name": "branch-target"}, &dup)
	staging := project{ID: p.ID, Env: dup.Environment.ID, c: c}
	staging.apply(t, false, "take the copy")

	var plan struct {
		Databases []struct{ Name, Method, Reason, Volume string }
	}
	c.ok(t, "GET", staging.envPath()+"/branch?from="+p.Env, nil, &plan)
	if len(plan.Databases) != 1 || plan.Databases[0].Method != "snapshot" {
		t.Fatalf("plan %+v: want db copied by snapshot (the fake volume driver clones)", plan)
	}
	c.fails(t, 428, "confirmation_required", "POST", staging.envPath()+"/branch", map[string]any{"from": p.Env})
	c.ok(t, "POST", staging.envPath()+"/branch", map[string]any{"from": p.Env, "confirm": dup.Environment.Name}, &plan)
	if len(plan.Databases) != 1 || plan.Databases[0].Method != "snapshot" || plan.Databases[0].Volume == "" {
		t.Fatalf("branch answered %+v: want a staged cloned volume", plan)
	}
	var cs changeset
	c.ok(t, "GET", staging.envPath()+"/changeset", nil, &cs)
	if len(cs.Changes) == 0 {
		t.Fatal("branching staged nothing in the target's draft")
	}

	// The project policy is listed and saved per database.
	c.ok(t, "PUT", "/v1/projects/"+p.ID+"/branching/db", map[string]any{"enabled": true, "maxSnapshotAgeMinutes": 60}, nil)
	var bv struct {
		Policies []struct {
			Database string
			Enabled  bool
		}
		Databases []struct{ Name string }
	}
	c.ok(t, "GET", "/v1/projects/"+p.ID+"/branching", nil, &bv)
	if len(bv.Policies) != 1 || !bv.Policies[0].Enabled || len(bv.Databases) != 1 {
		t.Errorf("branching view %+v", bv)
	}
}
