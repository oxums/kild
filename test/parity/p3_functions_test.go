package parity

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// P3 functions (docs/28, functions agent): a function written in the
// dashboard (the editor's API) answers HTTP, a schedule and a queue message
// on the runner fakes; the same code deploys on f/deno (and f/workerd when
// it is installed), through the public API only.

type fnView struct {
	ID       string
	Runner   string
	Revision int64
	Spec     json.RawMessage
	Serving  *struct{ ID, State string }
	Latest   *struct{ ID, State, Message string }
}

type fnSaved struct {
	Function   fnView
	Revision   int64
	Deployment *struct{ ID string }
	Warnings   []string
}

type fnInvocation struct {
	Trigger, Error, Detail string
	Status                 int
}

// runnerOf returns the id of the runner instance of component comp ("" when there is none).
func runnerOf(t *testing.T, c *client, comp string) (id string, available bool, reason string) {
	t.Helper()
	var runners []struct {
		ID, Component, UnavailableReason string
		Available                        bool
	}
	c.ok(t, "GET", "/v1/function-runners", nil, &runners)
	for _, r := range runners {
		if r.Component == comp {
			return r.ID, r.Available, r.UnavailableReason
		}
	}
	return "", false, ""
}

// newFunction creates a function on runner and waits until it serves.
func newFunction(t *testing.T, p project, name, runner string, public bool) fnView {
	t.Helper()
	var saved fnSaved
	p.c.ok(t, "POST", p.envPath()+"/functions", map[string]any{"name": name, "runner": runner, "public": public}, &saved)
	return waitServing(t, p.c, saved.Function.ID, "")
}

// waitServing waits until the function's serving deployment is active (and is not old).
func waitServing(t *testing.T, c *client, id, old string) fnView {
	t.Helper()
	var v fnView
	eventually(t, func() string {
		return fmt.Sprintf("function %s never served a new deployment: %+v %+v", id, v.Serving, v.Latest)
	}, func() bool {
		v = fnView{}
		c.ok(t, "GET", "/v1/functions/"+id, nil, &v)
		return v.Serving != nil && v.Serving.State == "active" && v.Serving.ID != old
	})
	return v
}

func saveSpec(t *testing.T, c *client, v fnView, edit func(map[string]any)) fnView {
	t.Helper()
	var spec map[string]any
	if err := json.Unmarshal(v.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	edit(spec)
	var saved fnSaved
	c.ok(t, "PUT", "/v1/functions/"+v.ID, map[string]any{"spec": spec, "baseRevision": v.Revision}, &saved)
	if saved.Revision <= v.Revision || saved.Deployment == nil {
		t.Fatalf("save: revision %d (was %d), deployment %v: want a new revision, deployed", saved.Revision, v.Revision, saved.Deployment)
	}
	return waitServing(t, c, v.ID, v.Serving.ID)
}

func invocations(t *testing.T, c *client, id string) []fnInvocation {
	t.Helper()
	var l struct{ Items []fnInvocation }
	c.ok(t, "GET", "/v1/functions/"+id+"/invocations", nil, &l)
	return l.Items
}

func TestFunctionsHTTP(t *testing.T) {
	c := item(t, "functions.http")
	p := newProject(t, c)
	runner, _, _ := runnerOf(t, c, "f/fake")
	if runner == "" {
		t.Fatal("kild dev has no f/fake runner")
	}
	v := newFunction(t, p, "hello", runner, true)

	// Public: anyone, no sign-in; Kild's own trigger headers never get through.
	pub := newClient(c.base)
	var echo struct{ Runner, Method, Path, Query, Body, Trigger string }
	pub.ok(t, "POST", "/fn/"+v.ID+"/hello?name=kild", map[string]string{"hi": "there"}, &echo, "x-kild-trigger: schedule", "x-kild-trigger-token: forged")
	if echo.Runner != "f/fake" || echo.Method != "POST" || echo.Path != "/hello" || echo.Query != "name=kild" || !strings.Contains(echo.Body, "there") {
		t.Errorf("public call echoed %+v", echo)
	}

	// The editor's Test button, and the invocation history.
	var res struct {
		Status int
		Body   string
	}
	c.ok(t, "POST", "/v1/functions/"+v.ID+"/test", map[string]any{"method": "GET", "path": "/ping"}, &res)
	if res.Status != 200 || !strings.Contains(res.Body, `"/ping"`) {
		t.Errorf("test invocation: %+v", res)
	}
	eventually(t, func() string { return "no recorded test invocation" }, func() bool {
		for _, inv := range invocations(t, c, v.ID) {
			if inv.Trigger == "test" && inv.Status == 200 {
				return true
			}
		}
		return false
	})

	// Private: /fn refuses it; members (and tokens that may deploy) call /v1/functions/{id}/invoke.
	v = saveSpec(t, c, v, func(sp map[string]any) { sp["http"] = map[string]any{"public": false} })
	pub.fails(t, 404, "not_public", "GET", "/fn/"+v.ID+"/", nil)
	pub.fails(t, 401, "unauthenticated", "GET", "/v1/functions/"+v.ID+"/invoke/x", nil)
	echo.Path = ""
	c.ok(t, "GET", "/v1/functions/"+v.ID+"/invoke/x", nil, &echo)
	if echo.Path != "/x" {
		t.Errorf("private call echoed %+v", echo)
	}

	// The editor refuses code the runner rejects, and a save based on an old revision.
	var spec map[string]any
	_ = json.Unmarshal(v.Spec, &spec)
	spec["entry"] = "missing.ts"
	c.fails(t, 422, "", "PUT", "/v1/functions/"+v.ID, map[string]any{"spec": spec})
	c.fails(t, 409, "function_changed", "PUT", "/v1/functions/"+v.ID, map[string]any{"spec": map[string]any{"entry": "index.ts", "files": []any{}}, "baseRevision": 1})
}

func TestFunctionsSchedule(t *testing.T) {
	c := item(t, "functions.schedule")
	p := newProject(t, c)
	runner, _, _ := runnerOf(t, c, "f/fake")
	v := newFunction(t, p, "ticker", runner, false)
	v = saveSpec(t, c, v, func(sp map[string]any) { sp["schedules"] = []any{map[string]any{"cron": "@every 2s"}} })
	var got []fnInvocation
	eventually(t, func() string { return fmt.Sprintf("no scheduled run answered 204: %+v", got) }, func() bool {
		got = invocations(t, c, v.ID)
		for _, inv := range got {
			if inv.Trigger == "schedule" && inv.Status == 204 && inv.Detail == "@every 2s" {
				return true
			}
		}
		return false
	})
	var fv struct {
		Schedules []struct{ Cron, Next string }
	}
	c.ok(t, "GET", "/v1/functions/"+v.ID, nil, &fv)
	if len(fv.Schedules) != 1 || fv.Schedules[0].Next == "" {
		t.Errorf("schedules %+v: want the next firing shown", fv.Schedules)
	}
	c.fails(t, 422, "", "PUT", "/v1/functions/"+v.ID, map[string]any{"spec": map[string]any{"schedules": []any{map[string]any{"cron": "every minute"}}}})
}

func TestFunctionsQueue(t *testing.T) {
	c := item(t, "functions.queue")
	opsSet(t, c, "queue.retry.base", 50)
	opsSet(t, c, "queue.retry.max", 200)
	p := newProject(t, c)
	runner, _, _ := runnerOf(t, c, "f/fake")
	v := newFunction(t, p, "worker", runner, false)
	v = saveSpec(t, c, v, func(sp map[string]any) { sp["queues"] = []any{map[string]any{"queue": "orders", "batchSize": 5}} })

	q := p.envPath() + "/queues/orders"
	var sent struct{ IDs []string }
	c.ok(t, "POST", q+"/messages", map[string]any{"messages": []any{map[string]any{"n": 1}, map[string]any{"retry": true}}, "maxAttempts": 2}, &sent)
	if len(sent.IDs) != 2 {
		t.Fatalf("sent %v", sent.IDs)
	}
	type qv struct {
		Name                  string
		Ready, Inflight, Dead int
		Consumers             []struct{ FunctionID string }
	}
	var queues []qv
	eventually(t, func() string {
		return fmt.Sprintf("the acked message stayed or the retried one never died: %+v", queues)
	}, func() bool {
		queues = nil
		c.ok(t, "GET", p.envPath()+"/queues", nil, &queues)
		return len(queues) == 1 && queues[0].Ready == 0 && queues[0].Inflight == 0 && queues[0].Dead == 1
	})
	if len(queues[0].Consumers) != 1 || queues[0].Consumers[0].FunctionID != v.ID {
		t.Errorf("consumers %+v", queues[0].Consumers)
	}
	var dead struct {
		Items []struct {
			ID, LastError string
			Body          json.RawMessage
			Attempts      int
		}
	}
	c.ok(t, "GET", q+"/messages?state=dead", nil, &dead)
	if len(dead.Items) != 1 || dead.Items[0].ID != sent.IDs[1] || dead.Items[0].Attempts != 2 || dead.Items[0].LastError == "" {
		t.Fatalf("dead letters %+v: want the retried message, after 2 attempts, with why", dead.Items)
	}
	found := false
	for _, inv := range invocations(t, c, v.ID) {
		found = found || inv.Trigger == "queue" && inv.Status == 200
	}
	if !found {
		t.Error("no queue invocation recorded")
	}

	// Redrive, then purge (which must be confirmed with the queue's name).
	var n struct{ Count int }
	c.ok(t, "POST", q+"/redrive", map[string]any{}, &n)
	if n.Count != 1 {
		t.Errorf("redrive moved %d, want 1", n.Count)
	}
	eventually(t, func() string { return "the redriven message did not die again" }, func() bool {
		queues = nil
		c.ok(t, "GET", p.envPath()+"/queues", nil, &queues)
		return len(queues) == 1 && queues[0].Dead == 1
	})
	c.fails(t, 400, "confirm_required", "DELETE", q+"/messages?state=dead", nil)
	c.ok(t, "DELETE", q+"/messages?state=dead&confirm=orders", nil, &n)
	if n.Count != 1 {
		t.Errorf("purge deleted %d, want 1", n.Count)
	}
}

func TestFunctionsRunners(t *testing.T) {
	c := item(t, "functions.runners")
	p := newProject(t, c)
	ran := 0
	for _, comp := range []string{"f/deno", "f/workerd"} {
		bin := strings.TrimPrefix(comp, "f/")
		if _, err := exec.LookPath(bin); err != nil {
			t.Logf("%s: %s is not installed here, so it is not run (not verified)", comp, bin)
			continue
		}
		id, _, _ := runnerOf(t, c, comp)
		if id == "" {
			var cv struct{ ID string }
			c.ok(t, "POST", "/v1/components", map[string]any{"component": comp, "name": "parity " + bin}, &cv)
			id = cv.ID
			t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+id, nil, nil) })
		}
		var avail bool
		var reason string
		eventually(t, func() string { return comp + " never became available: " + reason }, func() bool {
			_, avail, reason = runnerOf(t, c, comp)
			return avail
		})
		// The same starter code, on the real runtime.
		v := newFunction(t, p, "same-"+bin, id, true)
		var hello struct{ Message string }
		newClient(c.base).ok(t, "GET", "/fn/"+v.ID+"/?name=parity", nil, &hello)
		if hello.Message != "Hello, parity!" {
			t.Errorf("%s answered %+v", comp, hello)
		}
		var res struct{ Status int }
		c.ok(t, "POST", "/v1/functions/"+v.ID+"/test", map[string]any{"trigger": "schedule", "cron": "@hourly"}, &res)
		if res.Status != 204 {
			t.Errorf("%s: scheduled() answered %d, want 204", comp, res.Status)
		}
		c.ok(t, "POST", "/v1/functions/"+v.ID+"/test", map[string]any{"trigger": "queue", "messages": []any{"a", map[string]any{"b": 1}}}, &res)
		if res.Status != 200 {
			t.Errorf("%s: queue() answered %d, want 200", comp, res.Status)
		}
		ran++
	}
	if ran == 0 {
		t.Skip("neither deno nor workerd is installed: the runtimes are covered by their plugin tests' unit checks only")
	}
}
