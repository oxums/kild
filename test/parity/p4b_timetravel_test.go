package parity

import (
	"testing"
	"time"
)

// P4b time travel (docs/36, D379) through the public API: a point, a plan that
// says what goes back, the way back in place, its undo, and a copy. Every edge
// case is tested in core/timetravel, real Postgres on btrfs and ZFS is `just
// test-timetravel`.
func TestEnvTimeTravel(t *testing.T) {
	c := item(t, "env.time-travel")
	p := newProject(t, c)
	path := p.envPath() + "/time-travel"
	kv := p.create(t, map[string]any{"name": "sessions", "kind": "kv"})
	web := p.service(t, "web", nil, map[string]string{"GREETING": "one"})
	p.deployOne(t, web)

	write := func(text string) {
		t.Helper()
		c.ok(t, "PUT", "/v1/kv/"+kv+"/value", map[string]any{"key": "greeting", "text": text}, nil)
	}
	is := func(when, want string) {
		t.Helper()
		var v struct{ Value any }
		c.ok(t, "GET", "/v1/kv/"+kv+"/value?key=greeting", nil, &v)
		if vars, _ := p.resolved(t, web); v.Value != want || vars["GREETING"].Value != want {
			t.Fatalf("%s: the key is %v and the variable %q, want %q", when, v.Value, vars["GREETING"].Value, want)
		}
	}
	type run struct {
		ID, State, IntoEnvironmentID string
		Error                        any
		UndoUntil                    *time.Time
	}
	until := func(r run, state string) run {
		t.Helper()
		var v struct{ Run run }
		eventually(t, func() string { return "the run is never " + state + ": " + toJSON(v.Run) }, func() bool {
			c.ok(t, "GET", "/v1/time-travel/"+r.ID, nil, &v)
			return v.Run.State == state
		})
		return v.Run
	}

	write("one")
	var point struct{ ID, State string }
	c.ok(t, "POST", path+"/points", map[string]any{"name": "before the import"}, &point)
	if point.State != "done" {
		t.Fatalf("%+v", point)
	}
	write("two")
	p.setVars(t, web, map[string]string{"GREETING": "two"})
	p.deployOne(t, web)
	is("now", "two")

	var plan struct {
		Token      string
		Back, Copy struct{ OK bool }
		Rows       []struct{ Name, Does, Source string }
	}
	c.ok(t, "POST", path+"/plan", map[string]any{"point": point.ID}, &plan)
	if !plan.Back.OK || !plan.Copy.OK || len(plan.Rows) != 2 {
		t.Fatalf("%+v", plan)
	}
	ask := map[string]any{"point": point.ID, "mode": "back", "token": plan.Token}
	c.fails(t, 428, "confirmation_required", "POST", path+"/runs", ask)
	is("nobody confirmed", "two")

	ask["confirm"] = "production"
	var back run
	c.ok(t, "POST", path+"/runs", ask, &back)
	if back = until(back, "done"); back.UndoUntil == nil {
		t.Fatalf("no undo: %+v", back)
	}
	is("after going back", "one")
	c.ok(t, "POST", "/v1/time-travel/"+back.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	until(back, "undone")
	is("after the undo", "two")

	c.ok(t, "POST", path+"/plan", map[string]any{"point": point.ID}, &plan)
	var beside run
	c.ok(t, "POST", path+"/runs", map[string]any{"point": point.ID, "mode": "copy", "name": "as it was", "token": plan.Token}, &beside)
	beside = until(beside, "done")
	is("a copy was opened", "two")
	other := project{ID: p.ID, Env: beside.IntoEnvironmentID, c: c}
	for _, r := range other.view(t).Resources {
		if r.Name != "web" {
			continue
		}
		if vars, _ := other.resolved(t, r.ID); vars["GREETING"].Value != "one" {
			t.Fatalf("the copy has %+v", vars["GREETING"])
		}
		return
	}
	t.Fatal("the copy has no web")
}
