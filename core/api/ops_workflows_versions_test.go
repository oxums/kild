package api_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
)

// Versions of an app with workflows (D434), over the REST API and with the real deploy engine.

// update changes the service "api" and deploys it. It gives the new version.
func (f *flows) update(config map[string]any) string {
	f.h.t.Helper()
	env := "/v1/environments/" + f.p.Environment.ID
	was := f.serving("")
	f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": f.res, "patch": map[string]any{"config": config}}, nil)
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	return f.serving(was)
}

// pinned names the image by its digest: then two versions with it are the same program.
func (f *flows) pinned() string {
	f.h.t.Helper()
	env, was := "/v1/environments/"+f.p.Environment.ID, f.serving("")
	f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": f.res,
		"patch": map[string]any{"source": map[string]any{"image": "nginx:1@sha256:" + strings.Repeat("a", 64)}}}, nil)
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	return f.serving(was)
}

// serving waits for the version that serves, if it is another one than was.
func (f *flows) serving(was string) string {
	f.h.t.Helper()
	return f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "active" && s.DeploymentID != was }).DeploymentID
}

// confirmed lets every run that waits for it go on.
func (f *flows) confirmed() {
	f.h.t.Helper()
	f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/workflows/events", map[string]any{"name": "user.confirmed", "match": "ada"}, nil)
}

// asleep waits until one old version is listed, which sleeps.
func (f *flows) asleep() (l flowList) {
	f.h.t.Helper()
	return f.list("no old version sleeps", func(l flowList) bool { return len(l.Versions) == 1 && l.Versions[0].State == "asleep" })
}

// removed waits until a version has ended for good, with its containers.
func (f *flows) removed(id string) {
	f.h.t.Helper()
	var out struct {
		Deployment struct{ State, Step, Message string }
	}
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(30 * time.Millisecond) {
		if f.owner.ok("GET", "/v1/deployments/"+id, nil, &out); out.Deployment.State == "removed" {
			if n := f.replicas(id); n != 0 {
				f.h.t.Errorf("version %s has ended, and %d of its containers are there", id, n)
			}
			return
		}
	}
	f.h.t.Fatalf("version %s has not ended: %+v", id, out)
}

func (f *flows) replicas(deployment string) (n int) {
	for _, c := range f.h.containers() {
		if c.Spec.Labels[deploy.LabelDeployment] == deployment {
			n++
		}
	}
	return n
}

// where is the version in which a run did a step.
func (f *flows) where(run, step string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at[run+"/"+step]
}

// TestRunStaysOnItsVersion: a service gets a new version while a run waits. That run goes on in its own one,
// which sleeps until then and ends afterwards. What is new begins in the new one.
func TestRunStaysOnItsVersion(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	now := f.update(map[string]any{"startCommand": "node new.js"})
	if v := f.asleep().Versions[0]; v.DeploymentID != old || v.ServiceID != f.res || v.ServiceName != "api" || v.Runs != 1 || v.Undecided != 0 || v.EndsAt != "" || v.Unreachable != "" {
		t.Errorf("the old version: %+v", v)
	}
	if n := f.replicas(old); n != 0 {
		t.Errorf("it sleeps with %d containers", n)
	}
	r := f.wait(id, "", func(flowRun) bool { return true })
	if r.Version == nil || r.Version.ID != old || r.Version.Kept != "asleep" || r.Current == nil || r.Current.ID != now || r.Current.Kept != "" || r.Status != "waiting" {
		t.Errorf("the page of the run: %+v, version %+v, current %+v", r, r.Version, r.Current)
	}
	other := f.start(map[string]any{})
	if d := f.until(other, "waiting").DeploymentID; d != now {
		t.Errorf("a new run began in %s, want %s", d, now)
	}
	for q, want := range map[string]string{"deployment=" + old: id, "deployment=" + now: other} {
		var pg struct{ Items []flowRun }
		if f.owner.ok("GET", f.base+"/runs?"+q, nil, &pg); len(pg.Items) != 1 || pg.Items[0].ID != want {
			t.Errorf("%s: %+v", q, pg.Items)
		}
	}

	var alone sync.Map // deployment → whether it was told to do nothing but workflows
	f.mu.Lock()
	f.during = func(string) {
		for _, c := range f.h.containers() {
			alone.Store(c.Spec.Labels[deploy.LabelDeployment], c.Spec.Env["KILD_WORKFLOWS_ONLY"])
		}
	}
	f.mu.Unlock()
	f.confirmed()
	f.until(id, "done")
	f.until(other, "done")
	if a, b := f.where(id, "greet"), f.where(other, "greet"); a != old || b != now || f.did("greet") != 2 || f.did("load user") != 2 {
		t.Errorf("their last steps ran in %s and %s, want %s and %s", a, b, old, now)
	}
	if v, ok := alone.Load(old); !ok || v != "true" {
		t.Errorf("the old version was told KILD_WORKFLOWS_ONLY=%v", v)
	}
	if v, ok := alone.Load(now); !ok || v != "" {
		t.Errorf("the version that serves was told KILD_WORKFLOWS_ONLY=%v", v)
	}
	f.list("the old version is still listed", func(l flowList) bool { return len(l.Versions) == 0 })
	f.removed(old)
}

// TestOldVersionGetsNewTokens: somebody revokes the tokens of key-value stores while a run waits. Its version starts with
// the new ones that its service has, in its variables and in its files. It gets no others: the service may have given up
// a store, may only read from it by now, or has a token that somebody pasted, which is as revoked as before.
func TestOldVersionGetsNewTokens(t *testing.T) {
	f := newFlows(t)
	f.ready()
	env, names := "/v1/environments/"+f.p.Environment.ID, []string{"cache", "dropped", "reads", "pasted"}
	for _, name := range names {
		f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "kv"}}, nil)
	}
	f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
	ids := resourcesOf(f.owner, f.p.Environment.ID)
	var pasted struct{ Token string }
	f.owner.ok("GET", "/v1/kv/"+ids["pasted"]+"/connection", nil, &pasted)
	change := func(patch map[string]any) string {
		was := f.serving("")
		f.owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": f.res, "patch": patch}, nil)
		f.owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": true}, nil)
		return f.serving(was)
	}
	has := func(deployment string) (vars map[string]string, file string) {
		for _, c := range f.h.containers() {
			if c.Spec.Labels[deploy.LabelDeployment] == deployment && len(c.Spec.Files) == 1 {
				vars, file = c.Spec.Env, string(c.Spec.Files[0].Content)
			}
		}
		return vars, file
	}
	app := f.h.client()
	opens := func(name, token string) int {
		return app.do("GET", "/v1/data/kv/"+ids[name], nil, nil, "Authorization: Bearer "+token).StatusCode
	}

	old := change(map[string]any{
		"variables": map[string]any{"CACHE": "${{ cache.KV_TOKEN }}", "DROPPED": "${{ dropped.KV_TOKEN }}", "PASTED": pasted.Token,
			"READS": "${{ reads.KV_TOKEN }}", "ONLY_READS": "${{ reads.KV_READ_TOKEN }}"},
		"files": []map[string]any{{"path": "/etc/cache.conf", "content": "token=${{ cache.KV_TOKEN }}"}}})
	id := f.start(map[string]any{})
	before, _ := has(old)
	if d := f.until(id, "waiting").DeploymentID; d != old {
		t.Fatalf("it began in %s, want %s", d, old)
	}
	for _, name := range names {
		if code := opens(name, before[strings.ToUpper(name)]); code != 200 {
			t.Fatalf("%s: the token it was deployed with gives %d", name, code)
		}
	}
	change(map[string]any{"variables": map[string]any{"DROPPED": nil, "READS": nil}})
	f.asleep()
	for _, name := range names {
		was, out := f.serving(""), struct{ Redeployed []string }{}
		f.owner.ok("POST", "/v1/kv/"+ids[name]+"/rotate", map[string]any{"confirm": name, "redeploy": true}, &out)
		if len(out.Redeployed) > 0 {
			f.serving(was)
		}
	}
	var woke map[string]string
	var file string
	f.mu.Lock()
	f.during = func(string) { woke, file = has(old) }
	f.mu.Unlock()
	f.confirmed()
	f.until(id, "done")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.at[id+"/greet"] != old || opens("cache", woke["CACHE"]) != 200 || file != "token="+woke["CACHE"] || opens("reads", woke["ONLY_READS"]) != 200 {
		t.Errorf("%s started without the tokens that its service has now: %d, %d, the file %q", old, opens("cache", woke["CACHE"]), opens("reads", woke["ONLY_READS"]), file)
	}
	for _, name := range names[1:] {
		if code := opens(name, woke[strings.ToUpper(name)]); code != 401 {
			t.Errorf("%s: an old version got a token that its service does not have: %d", name, code)
		}
	}
}

// TestRollbackTakesRunsAlong: the version that a rollback deploys has the code of the one that is kept, so its
// runs go on there, and the kept one ends.
func TestRollbackTakesRunsAlong(t *testing.T) {
	f := newFlows(t)
	f.ready()
	f.pinned()
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	next := f.update(map[string]any{"startCommand": "node new.js"})
	f.asleep()
	f.owner.ok("POST", "/v1/deployments/"+old+"/rollback", nil, nil)
	back := f.serving(next)
	f.wait(id, "it was not taken along", func(r flowRun) bool { return r.DeploymentID == back && r.Status == "waiting" })
	f.removed(old)
	f.removed(next)
	f.confirmed()
	f.until(id, "done")
	if d := f.where(id, "greet"); d != back || f.did("load user") != 1 {
		t.Errorf("it went on in %s, want %s", d, back)
	}
}

// TestOldVersionIsLeft: its runs move to the version that serves, all at once, and it ends. Turning Workflows
// off in a new version ends nothing that is in progress: a step of an old run still starts and sends.
func TestOldVersionIsLeft(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	first := f.until(id, "waiting").DeploymentID
	second := f.update(map[string]any{"startCommand": "node new.js"})
	f.asleep()
	var n struct{ Count, Changed int }
	move := map[string]any{"action": "move", "deployment": first, "dryRun": true}
	if f.owner.ok("POST", f.base+"/runs/bulk", move, &n); n.Count != 1 || n.Changed != 0 {
		t.Fatalf("to be moved: %+v", n)
	}
	delete(move, "dryRun")
	if f.owner.ok("POST", f.base+"/runs/bulk", move, &n); n.Changed != 1 {
		t.Fatalf("moved: %+v", n)
	}
	f.wait(id, "it did not move", func(r flowRun) bool { return r.DeploymentID == second && r.Status == "waiting" })
	f.removed(first)

	third := f.update(map[string]any{"workflows": false})
	l := f.asleep()
	if len(l.Workflows) != 1 || !l.Workflows[0].Old || len(l.Apps) != 0 || l.Versions[0].DeploymentID != second {
		t.Errorf("Workflows is off in %s: %+v", third, l)
	}
	app, auth, started := f.h.client(), "", ""
	call := func(what string, body map[string]any) (int, map[string]any) {
		var out map[string]any
		return app.do("POST", "/v1/data/workflows/"+f.res+"/"+what, body, &out, auth).StatusCode, out
	}
	f.mu.Lock()
	f.during = func(step string) {
		if step != "greet" || auth != "" {
			return
		}
		for _, c := range f.h.containers() {
			if c.Spec.Labels[deploy.LabelDeployment] == second {
				auth = "Authorization: Bearer " + c.Spec.Env["KILD_WORKFLOW_TOKEN"]
			}
		}
		if code, out := call("runs", map[string]any{"workflow": "signup"}); code != 409 || out["code"] != "workflows_off" {
			t.Errorf("a start outside of a run: %d %v", code, out)
		}
		code, out := call("runs", map[string]any{"workflow": "signup", "from": id})
		if started, _ = out["id"].(string); code != 201 || started == "" {
			t.Errorf("a start inside of a run: %d %v", code, out)
		}
		if code, out := call("events", map[string]any{"name": "paid", "from": id}); code != 200 {
			t.Errorf("an event from inside of a run: %d %v", code, out)
		}
	}
	f.mu.Unlock()
	f.confirmed()
	f.until(id, "done")
	if d := f.where(id, "greet"); d != second || f.did("greet") != 1 || started == "" {
		t.Fatalf("it went on in %s, want %s, and started %q", d, second, started)
	}
	if d := f.until(started, "waiting").DeploymentID; d != second {
		t.Errorf("what it started began in %s, want %s", d, second)
	}
	if code, out := call("events", map[string]any{"name": "paid", "from": id}); code != 409 || out["code"] != "workflows_off" {
		t.Errorf("an event from a run that is done: %d %v", code, out)
	}
	f.confirmed()
	f.until(started, "done")
	f.removed(second)
}

// TestOldVersionSleepsAtNight: a sleep schedule is for the old versions of a service too. The run waits and says
// why, and goes on in the morning.
func TestOldVersionSleepsAtNight(t *testing.T) {
	f := newFlows(t)
	f.ready()
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	f.update(map[string]any{"startCommand": "node new.js"})
	f.asleep()
	env := "/v1/environments/" + f.p.Environment.ID
	in3days := strings.ToLower(time.Now().UTC().Add(72 * time.Hour).Weekday().String()[:3])
	schedule := map[string]any{"enabled": true, "timeZone": "UTC", "windows": []any{map[string]any{"days": []string{in3days}, "wake": "08:00", "sleep": "20:00"}}}
	f.owner.ok("PUT", env+"/sleep-schedule", schedule, nil)
	var night struct{ Schedule struct{ Asleep bool } }
	for end := time.Now().Add(15 * time.Second); !night.Schedule.Asleep; time.Sleep(20 * time.Millisecond) {
		if f.owner.ok("GET", env+"/sleep-schedule", nil, &night); time.Now().After(end) {
			t.Fatal("the environment does not fall asleep")
		}
	}
	f.confirmed()
	f.wait(id, "it does not say why it waits", func(r flowRun) bool { return r.Status == "running" && strings.Contains(r.Held, "sleep schedule") })
	f.list("the old version does not say why its run waits", func(l flowList) bool {
		return len(l.Versions) == 1 && strings.Contains(l.Versions[0].Unreachable, "sleep schedule")
	})
	if n := f.replicas(old); n != 0 {
		t.Errorf("%d containers of it run at night", n)
	}
	schedule["enabled"] = false
	f.owner.ok("PUT", env+"/sleep-schedule", schedule, nil)
	f.until(id, "done")
	if d := f.where(id, "greet"); d != old {
		t.Errorf("it went on in %s, want %s", d, old)
	}
}

// TestStoppedServiceKeepsItsRuns: a service that somebody stopped starts for none of its runs, although its version is
// kept for them. They say why they wait, and go on in it once the service is deployed again. Meanwhile it is stopped
// for everybody else, also on the public status page.
func TestStoppedServiceKeepsItsRuns(t *testing.T) {
	f := newFlows(t)
	f.h.set("statuspage.page.enabled", true)
	f.h.set("statuspage.page.cache_ttl", 0)
	f.ready()
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	public := func() bool {
		t.Helper()
		var page struct{ Items []struct{ Name string } }
		f.h.client().ok("GET", "/v1/status-page", nil, &page)
		return slices.ContainsFunc(page.Items, func(i struct{ Name string }) bool { return i.Name == "api" })
	}
	if !public() {
		t.Fatal("a service that runs is not on the status page")
	}
	do := func(action string) {
		t.Helper()
		var out struct{ Succeeded int }
		f.owner.ok("POST", "/v1/environments/"+f.p.Environment.ID+"/bulk", map[string]any{"action": action, "resourceIds": []string{f.res}, "confirm": true}, &out)
		if out.Succeeded != 1 {
			t.Fatalf("%s: %+v", action, out)
		}
	}
	do("stop")
	f.wait(id, "its version is not kept", func(r flowRun) bool { return r.Version != nil && r.Version.ID == old && r.Version.Kept == "asleep" })
	f.owner.waitStatus(f.p.Environment.ID, f.res, func(s statusOut) bool { return s.State == "removed" })
	if public() {
		t.Error("a stopped service is on the status page")
	}
	f.confirmed()
	f.wait(id, "it does not say why it waits", func(r flowRun) bool {
		return r.Status == "running" && r.Held == "The service was stopped. Its runs go on when it is deployed again."
	})
	if n := f.replicas(old); n != 0 {
		t.Errorf("%d containers of a stopped service", n)
	}
	do("redeploy")
	f.until(id, "done")
	if d := f.where(id, "greet"); d != old || f.did("load user") != 1 {
		t.Errorf("it went on in %s, want %s", d, old)
	}
	f.removed(old)
	if !public() {
		t.Error("it is not back on the status page")
	}

	// The same program again: the run goes on in the deployment that serves, and the old one does not start for it.
	was := f.pinned()
	f.h.set("deploy.hold.check_interval", 3_600_000) // else a pass takes the run along, sooner or later
	id = f.start(map[string]any{})
	f.until(id, "waiting")
	do("stop")
	f.wait(id, "its version is not kept", func(r flowRun) bool { return r.Version != nil && r.Version.ID == was && r.Version.Kept == "asleep" })
	time.Sleep(1500 * time.Millisecond) // the last pass of the shorter interval
	do("redeploy")
	now := f.serving(was)
	f.confirmed()
	f.until(id, "done")
	if d := f.where(id, "greet"); d != now {
		t.Errorf("it went on in %s, want %s", d, now)
	}
}

// TestTravelPastOldVersions: an environment goes back in time, and comes back, while an old version of a service
// waits for its runs (D379). That is not in the way, no version of before starts on its own, and each run goes on in
// the one it began in, or in one that serves and has the same code.
func TestTravelPastOldVersions(t *testing.T) {
	f := newFlows(t)
	w := travelsIn(t, f.h, f.owner, f.p, 30*time.Second)
	w.create("sessions", "kv", nil) // a point is of data
	f.pinned()
	f.ready()
	then := w.point("then")
	begin := func(in string) string {
		t.Helper()
		id := f.start(map[string]any{})
		if d := f.until(id, "waiting").DeploymentID; d != in {
			t.Fatalf("a new run began in %s, want %s", d, in)
		}
		return id
	}
	old := f.update(map[string]any{"startCommand": "node old.js"})
	a := begin(old)
	last := f.update(map[string]any{"startCommand": "node last.js"})
	f.asleep()
	b := begin(last)
	if n := strings.Join(w.plan(map[string]any{"point": then.ID}).row("api").Notes, " "); !strings.Contains(n, "Workflow runs in progress: 2. Going back in place, each waits meanwhile and then goes on with the data of then.") {
		t.Errorf("the plan: %s", n)
	}
	r := w.until(w.goes("back", map[string]any{"point": then.ID}).ID, "done")
	back := f.serving(last)
	f.list("the versions of before do not both sleep", func(l flowList) bool {
		return len(l.Versions) == 2 && l.Versions[0].State == "asleep" && l.Versions[1].State == "asleep"
	})
	if n := f.replicas(old) + f.replicas(last); n != 0 {
		t.Errorf("%d containers of them", n)
	}
	c := begin(back)

	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	w.until(r.ID, "undone")
	again := f.serving(back)
	f.wait(b, "the undo did not take it along", func(r flowRun) bool { return r.DeploymentID == again && r.Status == "waiting" })
	f.removed(last)
	f.confirmed()
	for id, in := range map[string]string{a: old, b: again, c: back} {
		f.until(id, "done")
		if d := f.where(id, "greet"); d != in {
			t.Errorf("a run went on in %s, want %s", d, in)
		}
	}
	if x, y := f.did("load user"), f.did("greet"); x != 3 || y != 3 {
		t.Errorf("three runs did their steps %d and %d times", x, y)
	}
	f.removed(old)
	f.removed(back)
}

// TestPreviewEnds: with its environment every version ends, also one that does a step at that moment.
func TestPreviewEnds(t *testing.T) {
	f := newFlows(t)
	f.h.set("deploy.orphans.grace", 1000)
	f.ready()
	id := f.start(map[string]any{})
	old := f.until(id, "waiting").DeploymentID
	f.update(map[string]any{"startCommand": "node new.js"})
	f.asleep()
	began, stopped := make(chan struct{}), make(chan struct{})
	defer close(stopped)
	var once sync.Once
	f.mu.Lock()
	f.during = func(string) { once.Do(func() { close(began) }); <-stopped }
	f.mu.Unlock()
	f.confirmed()
	<-began
	if n := f.replicas(old); n != 1 {
		t.Fatalf("the old version is awake with %d containers", n)
	}
	env := "/v1/environments/" + f.p.Environment.ID
	if p := f.owner.fails(428, "confirmation_required", "DELETE", env, nil); !strings.Contains(p.Detail, "1 workflow run in progress") {
		t.Errorf("the question: %s", p.Detail)
	}
	f.owner.ok("DELETE", env+"?confirm=production", nil, nil)
	for end := time.Now().Add(20 * time.Second); len(f.h.containers()) > 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("containers of a deleted environment: %v", f.h.containers())
		}
	}
	f.owner.fails(404, "run_not_found", "GET", f.base+"/runs/"+id, nil)
}

// TestOldVersionsOfEach: many versions with a run each. They are read together, and each ends with its own run.
func TestOldVersionsOfEach(t *testing.T) {
	f := newFlows(t)
	f.ready()
	var versions, runs []string
	for i := range 4 {
		if i > 0 {
			f.update(map[string]any{"startCommand": fmt.Sprintf("node new%d.js", i)})
		}
		id := f.start(map[string]any{})
		runs = append(runs, id)
		versions = append(versions, f.until(id, "waiting").DeploymentID)
	}
	old := slices.Clone(versions[:3])
	l := f.list("the old versions do not all sleep", func(l flowList) bool {
		return len(l.Versions) == 3 && !slices.ContainsFunc(l.Versions, func(v oldVersion) bool { return v.State != "asleep" })
	})
	for i, v := range l.Versions { // the newest first
		if v.DeploymentID != old[2-i] {
			t.Errorf("version %d is %s, want %s", i, v.DeploymentID, old[2-i])
		}
	}
	f.confirmed()
	for i, id := range runs {
		f.until(id, "done")
		if d := f.where(id, "greet"); d != versions[i] {
			t.Errorf("run %d went on in %s, want %s", i, d, versions[i])
		}
	}
	for _, id := range old {
		f.removed(id)
	}
}
