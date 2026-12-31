package api_test

// Going back in time (core/timetravel, D379) on the real deploy engine, with fake
// components that keep real files. The edge cases of a run are tested in
// core/timetravel. What is pinned here is what only the server can get wrong:
//
//   - files, keys, settings and versions of then; what came since goes, what was
//     deleted comes back, a paused service stays paused; the undo of all that
//   - settings from before it went back, restored after that, bring no data back, also for a service that
//     was deleted since; what somebody exchanged by hand comes back and is named
//   - only the data; a copy, which touches nothing and is protected like its source
//   - what a run holds, for everybody but itself, and that it lets go of it
//   - who may see points, open a copy and go back, also in a protected environment and with a token,
//     and who may read the log of what fills a copy
//   - a rotated secret and a run wait for each other
//   - workflow runs wait meanwhile and go on, those of a copy wait for a person, and what a service
//     that goes left in analytics, errors and workflows stays for the undo
//   - a schedule neither catches up nor runs twice
//   - the snapshots of a point are nobody else's to delete

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/workflows"
)

// travels is an environment with data that goes back in time.
type travels struct {
	*testing.T
	h     *harness
	owner *client
	p     created
	id    string // the environment
	env   string // its path
	ctx   context.Context
	slow  time.Duration // how long something may take
}

func newTravels(t *testing.T) *travels {
	h := newHarness(t)
	h.fakes()
	return travelsOf(t, h, 30*time.Second)
}

func travelsOf(t *testing.T, h *harness, slow time.Duration) *travels {
	owner := h.setupOwner()
	return travelsIn(t, h, owner, owner.project("shop"), slow)
}

func travelsIn(t *testing.T, h *harness, owner *client, p created, slow time.Duration) *travels {
	h.set("timetravel.poll_interval", 20)
	return &travels{T: t, h: h, owner: owner, p: p, id: p.Environment.ID, env: "/v1/environments/" + p.Environment.ID, ctx: store.WithActor(context.Background(), "system"), slow: slow}
}

func (w *travels) wait(what string, f func() bool) {
	w.Helper()
	for deadline := time.Now().Add(w.slow); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		if f() {
			return
		}
	}
	w.Fatalf("timed out waiting for %s", what)
}

// told waits for the notification that opens path in the web app.
func (w *travels) told(path string) {
	w.Helper()
	w.wait("a notification that opens "+path, func() bool {
		var inbox struct{ Items []struct{ Link string } }
		w.owner.ok("GET", "/v1/me/notifications", nil, &inbox)
		return slices.Contains(inbox.Items, struct{ Link string }{path})
	})
}

type travelPoint struct {
	ID, Name, State string
	At              time.Time
	Kept            bool
	SpreadMs        int64
	Parts           []struct{ Name, SnapshotID, VolumeID string }
	Missed          []struct{ Name, Why string }
}

type travelRow struct {
	ResourceID, Name, Does, InCopy, Source, Runs, Starts, Why string
	At                                                        *time.Time
	Notes                                                     []string
}

type travelPlan struct {
	Token      string
	PointID    string
	Rows       []travelRow
	Back, Copy struct {
		OK       bool
		Problems []struct{ Name, Code, Why, Fix string }
	}
}

func (p travelPlan) row(name string) travelRow {
	for _, r := range p.Rows {
		if r.Name == name {
			return r
		}
	}
	return travelRow{}
}

type travelRun struct {
	ID, State, Step, IntoEnvironmentID, IntoName string
	Notes                                        []string
	Error                                        *struct{ Code, What, Why, Fix string }
	Services                                     []struct{ Name, State, Message string }
	UndoUntil, CreatedAt, ReadyAt                *time.Time
	DownFrom, DownTo                             *time.Time
}

func (w *travels) change(c map[string]any) string {
	w.Helper()
	var cs changeset
	w.owner.ok("POST", w.env+"/changeset/changes", c, &cs)
	return cs.Changes[len(cs.Changes)-1].ResourceID
}

func (w *travels) create(name, kind string, config map[string]any) string {
	w.Helper()
	in := map[string]any{"name": name, "kind": kind, "config": config}
	if kind == "service" {
		in["source"] = map[string]string{"image": "nginx:1"}
	}
	return w.change(map[string]any{"op": "create", "input": in})
}

// service makes one with a volume.
func (w *travels) service(name string) string {
	w.Helper()
	id, vol := w.create(name, "service", nil), w.create(name+"-files", "volume", nil)
	w.change(map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"volumes": []map[string]any{{"volume": vol, "mountPath": "/data"}}}})
	return id
}

func (w *travels) apply() {
	w.Helper()
	w.owner.ok("POST", w.env+"/changeset/apply", map[string]any{"deploy": true, "confirmDestructive": true}, nil)
	w.settle(w.id)
}

func (w *travels) doc(env string) *domain.Document {
	w.Helper()
	rev, err := w.h.st.GetRevision(w.ctx, env, 0)
	if err != nil {
		w.Fatal(err)
	}
	return rev.Document
}

// open are the deployments that are not over.
func (w *travels) open(env string) []*domain.Deployment {
	w.Helper()
	l, err := w.h.st.ListDeployments(w.ctx, store.DeploymentFilter{EnvironmentID: env, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		w.Fatal(err)
	}
	return l.Items
}

// serving is one of them for each resource, by name.
func (w *travels) serving(env string) map[string]*domain.Deployment {
	w.Helper()
	doc, out := w.doc(env), map[string]*domain.Deployment{}
	for _, d := range w.open(env) {
		if r := doc.Resources[d.ResourceID]; r != nil {
			out[r.Name] = d
		} else {
			out[d.ResourceID] = d
		}
	}
	return out
}

// settle waits until nothing is on its way and every service runs or is paused.
func (w *travels) settle(env string) {
	w.Helper()
	w.wait("everything to run", func() bool {
		all, on := w.open(env), w.serving(env)
		if len(all) != len(on) { // an old one beside a new one
			return false
		}
		for _, d := range all {
			if !slices.Contains([]domain.DeploymentState{domain.DeployActive, domain.DeployPaused, domain.DeploySleeping}, d.State) {
				return false
			}
		}
		for id, r := range w.doc(env).Resources {
			if r.Kind == domain.KindService && on[r.Name] == nil {
				return false
			}
			if r.Kind == domain.KindKV { // its store is made a moment after its settings
				if _, err := w.h.st.GetRecord(w.ctx, kvs.KindRecord, id); err != nil {
					return false
				}
			}
		}
		return true
	})
}

// file is where a service has data.txt on the disk.
func (w *travels) file(env, service string) string {
	w.Helper()
	_, r := named(w.T, w.doc(env), service)
	if len(r.Volumes) == 0 {
		w.Fatalf("%s has no volume", service)
	}
	m, _ := filepath.Glob(filepath.Join(w.h.dir, "components", "*", "volumes", deploy.VolumeKey(env, r.Volumes[0].Volume), "data"))
	if len(m) != 1 {
		w.Fatalf("the volume of %s: %v", service, m)
	}
	return filepath.Join(m[0], "data.txt")
}

// write puts text into the files of the services and the keys of the stores.
func (w *travels) write(env, text string, names ...string) {
	w.Helper()
	for _, n := range names {
		id, r := named(w.T, w.doc(env), n)
		if r.Kind == domain.KindKV {
			w.owner.ok("PUT", "/v1/kv/"+id+"/value", map[string]any{"key": "is", "text": text}, nil)
		} else if err := os.WriteFile(w.file(env, n), []byte(text), 0o600); err != nil {
			w.Fatal(err)
		}
	}
}

func (w *travels) reads(env, want string, names ...string) {
	w.Helper()
	for _, n := range names {
		id, r := named(w.T, w.doc(env), n)
		got := ""
		if r.Kind == domain.KindKV {
			var v struct{ Text string }
			w.owner.ok("GET", "/v1/kv/"+id+"/value?key=is", nil, &v)
			got = v.Text
		} else {
			b, err := os.ReadFile(w.file(env, n))
			if got = string(b); err != nil {
				got = err.Error()
			}
		}
		if got != want {
			w.Fatalf("%s has %q, want %q", n, got, want)
		}
	}
}

func (w *travels) images(env string) map[string]string {
	out := map[string]string{}
	for n, d := range w.serving(env) {
		if s := deploy.ReadSnapshot(d); s.Image != "" {
			out[n] = s.Image + " " + string(d.State)
		}
	}
	return out
}

func (w *travels) wantImages(env string, want map[string]string) {
	w.Helper()
	if got := w.images(env); len(got) != len(want) {
		w.Fatalf("runs %v, want %v", got, want)
	} else {
		for n, x := range want {
			if got[n] != x {
				w.Fatalf("runs %v, want %v", got, want)
			}
		}
	}
}

func (w *travels) point(name string) (p travelPoint) {
	w.Helper()
	w.owner.ok("POST", w.env+"/time-travel/points", map[string]any{"name": name}, &p)
	if p.State != "done" || len(p.Missed) != 0 || !p.Kept { // somebody took it, so it stays until somebody deletes it
		w.Fatalf("%+v", p)
	}
	return p
}

func (w *travels) plan(body map[string]any) (p travelPlan) {
	w.Helper()
	w.owner.ok("POST", w.env+"/time-travel/plan", body, &p)
	return p
}

// goes starts a run for a point after looking at its plan.
func (w *travels) goes(mode string, body map[string]any) (r travelRun) {
	w.Helper()
	ask := map[string]any{}
	for _, k := range []string{"point", "at", "what"} {
		if v, ok := body[k]; ok {
			ask[k] = v
		}
	}
	body["mode"], body["token"], body["confirm"] = mode, w.plan(ask).Token, "production"
	w.owner.ok("POST", w.env+"/time-travel/runs", body, &r)
	return r
}

func (w *travels) run(id string) travelRun {
	w.Helper()
	var v struct{ Run travelRun }
	w.owner.ok("GET", "/v1/time-travel/"+id, nil, &v)
	return v.Run
}

func (w *travels) until(id, state string) (r travelRun) {
	w.Helper()
	for deadline := time.Now().Add(w.slow); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		if r = w.run(id); r.State == state {
			return r
		} else if slices.Contains([]string{"done", "undone", "failed", "aborted"}, r.State) {
			break
		}
	}
	w.Fatalf("the run is %s, want %s: %+v %+v", r.State, state, r, r.Error)
	return r
}

func TestTravelBack(t *testing.T) {
	w := newTravels(t)
	web, _, still := w.service("web"), w.service("old"), w.create("still", "service", nil)
	w.create("sessions", "kv", nil)
	w.apply()
	w.owner.ok("POST", "/v1/resources/"+still+"/pause", nil, nil)
	w.write(w.id, "one", "web", "old", "sessions")
	p := w.point("before the import")
	if len(p.Parts) != 3 {
		t.Fatalf("%+v", p)
	}

	later := w.create("later", "service", nil)
	old, _ := named(t, w.doc(w.id), "old")
	w.change(map[string]any{"op": "delete", "resourceId": old})
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]any{"image": "nginx:2"}}})
	w.owner.ok("POST", "/v1/resources/"+still+"/resume", nil, nil)
	w.apply()
	w.write(w.id, "two", "web", "sessions")
	now := map[string]string{"web": "nginx:2 active", "still": "nginx:1 active", "later": "nginx:1 active"}
	eventually(t, "the old one to be gone", func() bool { return len(w.images(w.id)) == 3 })
	w.wantImages(w.id, now)
	dataNow := w.file(w.id, "web")
	var ran struct {
		Items []struct {
			ResourceID string
			Deleted    []string
		}
	}
	w.owner.ok("GET", w.env+"/deployments", nil, &ran)
	for _, d := range ran.Items { // newest first
		if d.ResourceID == web {
			if !slices.Equal(d.Deleted, []string{"old"}) {
				t.Fatalf("what the same change deleted: %q", d.Deleted)
			}
			break
		}
	}

	// The plan says what each does, and nothing moved yet.
	plan := w.plan(map[string]any{"point": p.ID})
	for n, want := range map[string]travelRow{"web": {Does: "returns", Runs: "then", Starts: "running"}, "old": {Does: "comes_back", Runs: "then", Starts: "running"}, "sessions": {Does: "returns"},
		"still": {Does: "settings", Runs: "same", Starts: "paused"}, "later": {Does: "removed"}} {
		if r := plan.row(n); r.Does != want.Does || r.Runs != want.Runs || r.Starts != want.Starts {
			t.Fatalf("%s: %+v, want %+v", n, r, want)
		}
	}
	if !plan.Back.OK || !plan.Copy.OK {
		t.Fatalf("%+v %+v", plan.Back, plan.Copy)
	}
	start := map[string]any{"point": p.ID, "mode": "back", "token": plan.Token}
	if d := w.owner.fails(428, "confirmation_required", "POST", w.env+"/time-travel/runs", start).Detail; !strings.Contains(d, "stops for a while") || !strings.Contains(d, "for 7 days, after that it is deleted") || !strings.Contains(d, `"confirm": "production"`) {
		t.Fatal(d)
	}
	w.owner.fails(409, "plan_stale", "POST", w.env+"/time-travel/runs", map[string]any{"point": p.ID, "mode": "back", "token": "0123456789abcdef", "confirm": "production"})
	w.reads(w.id, "two", "web", "sessions")

	start["confirm"] = "production"
	var r travelRun
	w.owner.ok("POST", w.env+"/time-travel/runs", start, &r)
	r = w.until(r.ID, "done")
	w.told("/p/" + w.p.Project.ID + "/e/" + w.id + "?travel=" + r.ID)
	w.settle(w.id)
	w.reads(w.id, "one", "web", "old", "sessions")
	w.wantImages(w.id, map[string]string{"web": "nginx:1 active", "old": "nginx:1 active", "still": "nginx:1 paused"})
	if w.doc(w.id).Resources[later] != nil || w.file(w.id, "web") == dataNow || r.UndoUntil == nil {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(dataNow); string(b) != "two" {
		t.Fatalf("what the undo needs: %q %v", b, err)
	}

	// The undo, with what was done since.
	w.create("newest", "service", nil)
	w.apply()
	w.write(w.id, "three", "web", "sessions")
	if d := w.owner.fails(428, "confirmation_required", "POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{}).Detail; !strings.Contains(d, "one change of settings") || !strings.Contains(d, "Removes what was added since: newest.") {
		t.Fatal(d)
	}
	// It has another name by now: that is what the undo asks for, and what a client is told.
	w.owner.ok("PATCH", w.env, map[string]any{"name": "live"}, nil)
	var v struct{ Run travelRun }
	var st struct{ Runs []travelRun }
	var runs []travelRun
	w.owner.ok("GET", "/v1/time-travel/"+r.ID, nil, &v)
	w.owner.ok("GET", w.env+"/time-travel", nil, &st)
	w.owner.ok("GET", w.env+"/time-travel/runs", nil, &runs)
	if v.Run.IntoName != "live" || st.Runs[0].IntoName != "live" || runs[0].IntoName != "live" {
		t.Fatalf("%q %q %q", v.Run.IntoName, st.Runs[0].IntoName, runs[0].IntoName)
	}
	w.owner.fails(428, "confirmation_required", "POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"})
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": v.Run.IntoName}, &r)
	if r.IntoName != "live" {
		t.Fatalf("the news of the undo names %q", r.IntoName)
	}
	w.until(r.ID, "undone")
	w.settle(w.id)
	w.reads(w.id, "two", "web", "sessions")
	w.wantImages(w.id, now)
	if w.file(w.id, "web") != dataNow {
		t.Fatal("the undo put its files somewhere else")
	}
	for _, confirm := range []string{"", "live"} { // nobody confirms what can't be done
		w.owner.fails(409, "nothing_to_undo", "POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": confirm})
	}

	var a struct{ Items []struct{ Action string } }
	w.owner.ok("GET", "/v1/audit?action=environment.", nil, &a)
	seen := map[string]bool{}
	for _, x := range a.Items {
		seen[x.Action] = true
	}
	for _, want := range []string{"environment.point.taken", "environment.time_travel.started", "environment.time_travel.undone"} {
		if !seen[want] {
			t.Errorf("no %s in the audit log: %v", want, seen)
		}
	}
}

// TestRestoreAfterTravel: settings from before an environment went back come back
// without its data of before, and the undo still has that.
func TestRestoreAfterTravel(t *testing.T) {
	w := newTravels(t)
	web := w.service("web")
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("")
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]any{"image": "nginx:2"}}})
	w.apply()
	w.write(w.id, "two", "web")
	before := w.file(w.id, "web")
	var h struct{ Head int64 }
	w.owner.ok("GET", w.env+"/history", nil, &h)
	r := w.goes("back", map[string]any{"point": p.ID})
	w.until(r.ID, "done")
	w.settle(w.id)
	w.write(w.id, "three", "web")

	then := fmt.Sprintf("%s/history/%d/restore", w.env, h.Head)
	type plan struct{ Swapped, Removes, Empty []string }
	restore := func(when, want string, names plan) {
		t.Helper()
		var p plan
		if w.owner.ok("GET", then, nil, &p); !slices.Equal(p.Swapped, names.Swapped) || !slices.Equal(p.Removes, names.Removes) || !slices.Equal(p.Empty, names.Empty) {
			t.Fatalf("%s: %+v, want %+v", when, p, names)
		}
		w.owner.ok("POST", then, map[string]any{"confirm": "production"}, nil)
		w.apply()
		w.wantImages(w.id, map[string]string{"web": "nginx:2 active"})
		w.reads(w.id, want, "web")
	}
	restore("it went back", "three", plan{})
	for _, done := range []bool{false, true} { // also for a service that is gone, or goes with the draft: its volume is still there
		w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]any{"image": "nginx:3"}}})
		w.apply()
		w.change(map[string]any{"op": "delete", "resourceId": web})
		if done {
			w.apply()
		}
		restore(fmt.Sprintf("web is deleted, applied: %v", done), "three", plan{})
	}
	if b, err := os.ReadFile(before); string(b) != "two" {
		t.Fatalf("what the undo needs: %q %v", b, err)
	}
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	w.until(r.ID, "undone")
	w.settle(w.id)
	w.reads(w.id, "two", "web")

	_, r0 := named(t, w.doc(w.id), "web")
	vol, other := r0.Volumes[0].Volume, w.create("other", "volume", nil)
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"volumes": []map[string]any{{"volume": other, "mountPath": "/data"}}}})
	w.apply()
	w.write(w.id, "four", "web")
	first := then
	w.owner.ok("GET", w.env+"/history", nil, &h)
	right := fmt.Sprintf("%s/history/%d/restore", w.env, h.Head)
	restore("another volume by hand", "two", plan{Swapped: []string{"web"}, Removes: []string{"other"}})
	then = right // a restore can be taken back: what it took out of the settings is still on the disk
	restore("right before that", "four", plan{Empty: []string{"other"}})
	then = first
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"volumes": []map[string]any{{"volume": other, "mountPath": "/data"}, {"volume": vol, "mountPath": "/old"}}}})
	w.apply()
	restore("somebody looks into the old one", "two", plan{Swapped: []string{"web"}, Removes: []string{"other"}})
	then = right
	restore("right before the first of them", "four", plan{Empty: []string{"other"}})
	then = first
	w.change(map[string]any{"op": "delete", "resourceId": web})
	w.apply()
	restore("web is deleted, and had the other one", "two", plan{Swapped: []string{"web"}, Removes: []string{"other"}})
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"volumes": []map[string]any{}}})
	w.apply()
	restore("its volume was taken off", "two", plan{Swapped: []string{"web"}})

	// A database that was deleted has its data while its volumes are there.
	db := w.create("db", "database", nil)
	vol = w.create("db-data", "volume", nil)
	w.change(map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"volumes": []map[string]any{{"volume": vol, "mountPath": "/data"}}}})
	settings := func() {
		w.owner.ok("POST", w.env+"/changeset/apply", map[string]any{"deploy": false, "confirmDestructive": true}, nil)
	}
	settings()
	w.owner.ok("GET", w.env+"/history", nil, &h)
	then = fmt.Sprintf("%s/history/%d/restore", w.env, h.Head)
	for _, gone := range [][]string{{db}, {vol, db}} {
		for _, id := range gone {
			w.change(map[string]any{"op": "delete", "resourceId": id})
		}
		settings()
		var p plan
		if w.owner.ok("GET", then, nil, &p); len(gone) == 1 && len(p.Empty) != 0 || len(gone) == 2 && !slices.Equal(p.Empty, []string{"db", "db-data"}) {
			t.Fatalf("%d of them are gone, and %q come back empty", len(gone), p.Empty)
		}
		w.owner.ok("POST", then, map[string]any{}, nil)
		settings()
	}

	// With another one at another path, and the first one deleted, that comes back empty: nobody gets what was in it.
	other = w.create("db-new", "volume", nil)
	w.change(map[string]any{"op": "update", "resourceId": db, "patch": map[string]any{"volumes": []map[string]any{{"volume": other, "mountPath": "/new"}}}})
	w.change(map[string]any{"op": "delete", "resourceId": vol})
	settings()
	var p2 plan
	if w.owner.ok("GET", then, nil, &p2); len(p2.Swapped) != 0 || !slices.Equal(p2.Removes, []string{"db-new"}) || !slices.Equal(p2.Empty, []string{"db-data"}) {
		t.Fatalf("its volume is gone, and it has another one: %+v", p2)
	}
}

// TestRestoreOverAnOldDraft: a draft from before the environment went back does
// not keep a restore from putting everything as it was then, whether it says
// something else or something that clashes with what is there now.
func TestRestoreOverAnOldDraft(t *testing.T) {
	w := newTravels(t)
	web, api := w.service("web"), w.service("api")
	image := func(id, image string) {
		w.change(map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"source": map[string]any{"image": image}}})
	}
	w.apply()
	p := w.point("")
	image(web, "nginx:2")
	w.apply()
	var h struct{ Head int64 }
	w.owner.ok("GET", w.env+"/history", nil, &h)
	then := fmt.Sprintf("%s/history/%d/restore", w.env, h.Head)
	for name, id := range map[string]string{"another service": api, "the same one": web} {
		image(id, "nginx:9")
		w.until(w.goes("back", map[string]any{"point": p.ID}).ID, "done")
		w.settle(w.id)
		var plan struct {
			Diff struct{ Resources []struct{ Name string } }
		}
		w.owner.ok("GET", then, nil, &plan)
		if len(plan.Diff.Resources) == 0 || !slices.ContainsFunc(plan.Diff.Resources, func(r struct{ Name string }) bool { return r.Name == "web" }) {
			t.Fatalf("a draft of %s: the preview does not say that web changes: %+v", name, plan)
		}
		w.owner.ok("POST", then, map[string]any{}, nil)
		w.apply()
		w.wantImages(w.id, map[string]string{"web": "nginx:2 active", "api": "nginx:1 active"})
	}
}

func TestTravelOnlyData(t *testing.T) {
	w := newTravels(t)
	web := w.service("web")
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("")
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]any{"image": "nginx:2"}}})
	w.apply()
	w.write(w.id, "two", "web")
	r := w.goes("back", map[string]any{"point": p.ID, "what": "data"})
	w.until(r.ID, "done")
	w.settle(w.id)
	w.reads(w.id, "one", "web")
	w.wantImages(w.id, map[string]string{"web": "nginx:2 active"})
}

func TestTravelCopy(t *testing.T) {
	w := newTravels(t)
	web := w.service("web")
	w.create("sessions", "kv", nil)
	w.apply()
	w.write(w.id, "one", "web", "sessions")
	p := w.point("")
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"source": map[string]any{"image": "nginx:2"}}})
	w.apply()
	w.write(w.id, "two", "web", "sessions")
	w.owner.ok("PATCH", w.env, map[string]any{"protected": true}, nil)
	before := w.serving(w.id)["web"].ID

	r := w.goes("copy", map[string]any{"point": p.ID, "name": "what it was"})
	r = w.until(r.ID, "done")
	w.told("/p/" + w.p.Project.ID + "/e/" + r.IntoEnvironmentID)
	w.settle(r.IntoEnvironmentID)
	w.reads(r.IntoEnvironmentID, "one", "web", "sessions")
	w.wantImages(r.IntoEnvironmentID, map[string]string{"web": "nginx:1 active"})
	w.reads(w.id, "two", "web", "sessions")
	if d := w.serving(w.id)["web"]; d.ID != before || d.State != domain.DeployActive {
		t.Fatalf("the source was touched: %+v", d)
	}
	e, err := w.h.st.GetEnvironment(w.ctx, r.IntoEnvironmentID)
	if err != nil || e.Name != "what it was" || !e.Protected {
		t.Fatalf("%+v %v", e, err)
	}
	// Written there, it is there alone.
	w.write(r.IntoEnvironmentID, "three", "web", "sessions")
	w.reads(w.id, "two", "web", "sessions")

	w.owner.fails(409, "", "POST", w.env+"/time-travel/runs", map[string]any{"point": p.ID, "mode": "copy", "name": "What it was", "token": w.plan(map[string]any{"point": p.ID}).Token})
	// Without a name it has the moment in it.
	r = w.goes("copy", map[string]any{"point": p.ID})
	if r = w.until(r.ID, "done"); !strings.HasPrefix(r.IntoName, "production ") || r.IntoName == "production " {
		t.Fatalf("%q", r.IntoName)
	}
}

// What a run in place holds, until it ends.
func TestTravelHolds(t *testing.T) {
	w := newTravels(t)
	web := w.service("web")
	w.create("sessions", "kv", nil)
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("mine")
	w.write(w.id, "two", "web")
	dep := w.serving(w.id)["web"].ID
	vol := w.doc(w.id).Resources[web].Volumes[0].Volume
	count := func() int {
		m, _ := filepath.Glob(filepath.Join(w.h.dir, "components", "*", "volumes", "*"))
		return len(m)
	}
	volumes := count()

	r := w.goes("back", map[string]any{"point": p.ID, "auto": false})
	w.until(r.ID, "ready")
	staged := w.create("later", "service", nil) // a draft is nobody's business
	for _, x := range []struct {
		method, path string
		body         any
	}{
		{"POST", w.env + "/changeset/apply", map[string]any{"deploy": true}},
		{"POST", w.env + "/changeset/apply", map[string]any{"deploy": false}},
		{"POST", "/v1/resources/" + web + "/redeploy", map[string]any{}},
		{"POST", "/v1/resources/" + web + "/restart", nil},
		{"POST", "/v1/resources/" + web + "/pause", nil},
		{"POST", "/v1/deployments/" + dep + "/rollback", map[string]any{}},
		{"POST", w.env + "/sleep", nil},
		{"POST", w.env + "/wake", map[string]any{}},
		{"POST", w.env + "/time-travel/runs", map[string]any{"point": p.ID, "mode": "back", "confirm": "production", "token": w.plan(map[string]any{"point": p.ID}).Token}},
	} {
		var pb problem
		res := w.owner.do(x.method, x.path, x.body, &pb)
		if res.StatusCode != http.StatusConflict || pb.Code != "time_travel_running" || !strings.Contains(pb.Detail, "kild environment travel stop "+r.ID) {
			t.Errorf("%s %s: %d %+v", x.method, x.path, res.StatusCode, pb)
		}
	}
	for _, action := range []string{"redeploy", "restart", "stop"} { // answers for each resource
		var out api.BulkOut
		w.owner.ok("POST", w.env+"/bulk", map[string]any{"action": action, "resourceIds": []string{web}, "confirm": true}, &out)
		if out.Succeeded != 0 || out.Results[0].Code != "time_travel_running" || !strings.Contains(out.Results[0].Message, "kild environment travel stop "+r.ID) {
			t.Errorf("bulk %s: %+v", action, out)
		}
	}
	w.owner.fails(409, "point_in_use", "DELETE", w.env+"/time-travel/points/"+p.ID+"?confirm=true", nil)
	if d := w.serving(w.id)["web"]; d.ID != dep || d.State != domain.DeployActive {
		t.Fatalf("%+v", d)
	}

	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/abort", nil, nil)
	w.until(r.ID, "aborted")
	w.reads(w.id, "two", "web")
	eventually(t, "its copies to be deleted", func() bool { return count() == volumes })
	w.apply()
	if w.doc(w.id).Resources[staged] == nil {
		t.Fatal("the draft is gone")
	}

	// The snapshots of a point go with the point, and a restore of one leaves them where they are.
	snaps := w.env + "/volumes/" + vol + "/snapshots"
	var l struct{ Items []snapshotView }
	w.owner.ok("GET", snaps, nil, &l)
	if len(l.Items) != 1 || l.Items[0].Reason != "point" || l.Items[0].Name != "mine" {
		t.Fatalf("%+v", l)
	}
	if d := w.owner.fails(409, "part_of_a_point", "DELETE", snaps+"/"+l.Items[0].ID+"?confirm=true", nil).Detail; !strings.Contains(d, "kild environment travel point delete "+p.ID) {
		t.Fatal(d)
	}
	w.owner.ok("POST", snaps+"/"+l.Items[0].ID+"/restore", map[string]any{"name": "beside"}, nil)
	if plan := w.plan(map[string]any{"point": p.ID}); plan.row("web").Does != "returns" {
		t.Fatalf("%+v", plan)
	}
	w.owner.fails(428, "confirmation_required", "DELETE", w.env+"/time-travel/points/"+p.ID, nil)
	w.owner.ok("DELETE", w.env+"/time-travel/points/"+p.ID+"?confirm=true", nil, nil)
	w.owner.ok("GET", snaps, nil, &l)
	if len(l.Items) != 0 {
		t.Fatalf("%+v", l)
	}
	if w.owner.ok("POST", w.env+"/time-travel/points", map[string]any{"keep": false}, &p); p.Kept {
		t.Fatalf("%+v", p)
	}

	// Somebody who no longer keeps a point is asked first when it goes at once.
	one := w.env + "/time-travel/points/" + p.ID
	w.owner.ok("PATCH", one, map[string]any{"keep": true}, nil)
	w.owner.ok("PUT", w.env+"/time-travel", map[string]any{"keepLast": 1, "keepHourly": 0, "keepDaily": 0, "keepWeekly": 0}, nil)
	w.owner.ok("PATCH", one, map[string]any{"keep": false}, nil) // it is the newest
	w.owner.ok("PATCH", one, map[string]any{"keep": true}, nil)
	w.owner.ok("POST", w.env+"/time-travel/points", map[string]any{"keep": false}, nil)
	w.owner.ok("PATCH", one, map[string]any{"name": "mine"}, nil)
	if d := w.owner.fails(428, "confirmation_required", "PATCH", one, map[string]any{"keep": false}).Detail; !strings.HasPrefix(d, "The schedule has no room for this point, and deletes it at once.") {
		t.Fatal(d)
	}
	w.owner.ok("PATCH", one, map[string]any{"keep": false, "confirmDelete": true}, nil)
	eventually(t, "the point to be deleted", func() bool { return w.owner.do("DELETE", one, nil, nil).StatusCode == 404 }) // 428 while it is there
}

// Whoever may not see an environment does not see its past. Reading is not
// going back, and a protected environment goes back for those who manage it.
func TestTravelRights(t *testing.T) {
	w := newTravels(t)
	web := w.service("web")
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("")
	token := w.plan(map[string]any{"point": p.ID}).Token
	run := w.goes("back", map[string]any{"point": p.ID, "auto": false}).ID
	w.until(run, "ready")

	stranger, _ := w.h.member(w.owner, w.p, "sam@example.com", "")
	viewer, _ := w.h.member(w.owner, w.p, "vera@example.com", domain.ProjectViewer)
	deployer, _ := w.h.member(w.owner, w.p, "dan@example.com", domain.ProjectDeployer)
	editor, editorID := w.h.member(w.owner, w.p, "eli@example.com", domain.ProjectEditor)
	bearer := func(body map[string]any) *client {
		body["name"], body["expiresAt"] = "t", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		var tok apiTok
		w.owner.ok("POST", "/v1/me/tokens", body, &tok)
		return w.h.bearer(tok.Secret)
	}
	project := bearer(map[string]any{"type": "prj", "projectId": w.p.Project.ID})
	staging := bearer(map[string]any{"type": "pat", "scopes": []string{"read", "stage", "deploy"}})

	type call struct {
		method, path string
		body         map[string]any
	}
	reads := []call{{"GET", w.env + "/time-travel", nil}, {"POST", w.env + "/time-travel/plan", map[string]any{"point": p.ID}}, {"GET", "/v1/time-travel/" + run, nil}}
	points := []call{{"POST", w.env + "/time-travel/points", map[string]any{}}, {"PATCH", w.env + "/time-travel/points/" + p.ID, map[string]any{"keep": true}},
		{"DELETE", w.env + "/time-travel/points/" + p.ID + "?confirm=true", nil}, {"PUT", w.env + "/time-travel", map[string]any{"schedule": "hourly"}}}
	back := []call{{"POST", w.env + "/time-travel/runs", map[string]any{"point": p.ID, "mode": "back", "token": token, "confirm": "production"}},
		{"POST", "/v1/time-travel/" + run + "/switch", nil}, {"POST", "/v1/time-travel/" + run + "/abort", nil}, {"POST", "/v1/time-travel/" + run + "/undo", map[string]any{"confirm": "production"}}}
	copied := []call{{"POST", w.env + "/time-travel/runs", map[string]any{"point": p.ID, "mode": "copy", "token": token}}}
	all := slices.Concat(reads, points, back, copied)
	refused := func(who string, c *client, status int, calls ...call) {
		t.Helper()
		for _, x := range calls {
			var body any
			if x.body != nil {
				body = x.body
			}
			if res := c.do(x.method, x.path, body, nil); res.StatusCode != status {
				t.Errorf("%s: %s %s %v answers %d, want %d", who, x.method, x.path, x.body, res.StatusCode, status)
			}
		}
	}
	may := func(who string, c *client, calls ...call) {
		t.Helper()
		for _, x := range calls {
			var body any
			if x.body != nil {
				body = x.body
			}
			if res := c.do(x.method, x.path, body, nil); res.StatusCode == 403 || res.StatusCode == 404 {
				t.Errorf("%s: %s %s answers %d", who, x.method, x.path, res.StatusCode)
			}
		}
	}

	type rights struct{ CanEdit, CanGoBack, CanCopy bool }
	can := func(who string, c *client, want rights) { // the page offers what is not refused
		t.Helper()
		var got rights
		if c.ok("GET", w.env+"/time-travel", nil, &got); got != want {
			t.Errorf("%s: %+v, want %+v", who, got, want)
		}
	}

	refused("nobody", w.h.client(), 401, all...)
	refused("a stranger", stranger, 404, all...)
	for who, c := range map[string]*client{"a viewer": viewer, "a deployer": deployer, "a token that stages and deploys": staging} {
		may(who, c, reads...)
		refused(who, c, 403, slices.Concat(points, back, copied)...)
		can(who, c, rights{})
	}
	can("the owner", w.owner, rights{true, true, true})
	can("an editor", editor, rights{true, true, true})
	can("a project's token", project, rights{true, true, false})
	// A token of a project makes no environments.
	refused("a project's token", project, 403, copied...)
	may("a project's token", project, reads...)

	// Protected: an editor who may deploy there takes points, and nothing more.
	w.owner.ok("PATCH", w.env, map[string]any{"protected": true, "protection": map[string]any{"users": []string{editorID}}}, nil)
	refused("an editor of a protected one", editor, 403, slices.Concat(back, copied)...)
	can("an editor of a protected one", editor, rights{CanEdit: true})
	refused("a project's token at a protected one", project, 403, slices.Concat(back, copied)...)
	may("an editor of a protected one", editor, slices.Concat(reads, points[:2])...)
	w.owner.ok("PATCH", w.env, map[string]any{"protected": false}, nil)

	if r := w.run(run); r.State != "ready" {
		t.Fatalf("somebody without the right changed the run: %+v", r)
	}
	// Everywhere else an editor may, and what they open is read by who reads the project.
	editor.ok("POST", "/v1/time-travel/"+run+"/abort", nil, nil)
	w.until(run, "aborted")
	plan := w.plan(map[string]any{"point": p.ID})
	var r travelRun
	editor.ok("POST", w.env+"/time-travel/runs", map[string]any{"point": p.ID, "mode": "copy", "token": plan.Token}, &r)
	r = w.until(r.ID, "done")
	viewer.ok("GET", "/v1/environments/"+r.IntoEnvironmentID+"/view", nil, nil)
	refused("a stranger to the copy", stranger, 404, call{"GET", "/v1/environments/" + r.IntoEnvironmentID + "/view", nil}, call{"GET", "/v1/time-travel/" + r.ID, nil})

	// How far a dump is that fills a copy: for whoever reads the source, also before the copy is there.
	x := &store.Restore{Purpose: backup.PurposeTravel, BackupID: "bkp_1", SourceEnvironmentID: w.id, SourceResourceID: "res_1", TargetEnvironmentID: "env_later", TargetResourceID: "res_2", State: store.RestoreRestoring}
	if err := w.h.st.CreateRestore(w.ctx, x); err != nil {
		t.Fatal(err)
	}
	log := []call{{"GET", "/v1/restores/" + x.ID, nil}, {"GET", "/v1/restores/" + x.ID + "/logs", nil}}
	may("a viewer of the source", viewer, log...)
	refused("a stranger to the source", stranger, 404, log...)

	// Whose data a point has: these, or all but these. Each has to be one of the environment.
	var st struct{ Schedule struct{ Resources []string } }
	w.owner.ok("PUT", w.env+"/time-travel", map[string]any{"resources": []string{"-" + web}}, &st)
	if !slices.Equal(st.Schedule.Resources, []string{"-" + web}) {
		t.Errorf("%q", st.Schedule.Resources)
	}
	refused("the owner, with one that is not there", w.owner, 422, call{"PUT", w.env + "/time-travel", map[string]any{"resources": []string{"-res_nothing"}}})
}

// A window that is closed, or an approval, is asked for before anything stops.
// Afterwards neither holds what the run starts itself: the environment is down.
func TestTravelGates(t *testing.T) {
	w := newTravels(t)
	w.service("web")
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("")
	w.write(w.id, "two", "web")
	freeze := []map[string]any{{"name": "Holidays", "kind": "deny", "from": time.Now().Add(-time.Hour), "until": time.Now().Add(time.Hour)}}
	approval := map[string]any{"enabled": true, "required": 2, "triggers": []string{"manual"}, "destructiveOnly": true}
	start := map[string]any{"point": p.ID, "mode": "back", "auto": false, "confirm": "production", "token": w.plan(map[string]any{"point": p.ID}).Token}

	w.owner.ok("PUT", w.env+"/gates", map[string]any{"approval": approval}, nil)
	w.owner.fails(409, "approval_required", "POST", w.env+"/time-travel/runs", start)
	w.owner.ok("PUT", w.env+"/gates", map[string]any{"windows": freeze, "confirmWeaken": true}, nil)
	start["token"] = w.plan(map[string]any{"point": p.ID}).Token
	w.owner.fails(423, "deploys_held", "POST", w.env+"/time-travel/runs", start)
	w.owner.ok("PUT", w.env+"/gates", map[string]any{"windows": []any{}, "confirmWeaken": true}, nil)
	start["token"] = w.plan(map[string]any{"point": p.ID}).Token
	var r travelRun
	w.owner.ok("POST", w.env+"/time-travel/runs", start, &r)
	w.until(r.ID, "ready")
	w.owner.ok("PUT", w.env+"/gates", map[string]any{"windows": freeze}, nil)
	w.owner.fails(423, "deploys_held", "POST", "/v1/time-travel/"+r.ID+"/switch", nil)
	w.owner.ok("PUT", w.env+"/gates", map[string]any{"windows": []any{}, "confirmWeaken": true}, nil)
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/switch", nil, nil)
	w.owner.ok("PUT", w.env+"/gates", map[string]any{"windows": freeze, "approval": approval}, nil) // while it stops
	w.until(r.ID, "done")
	w.settle(w.id)
	w.reads(w.id, "one", "web")
}

// A schedule that was just set takes its first point at once, and not at the next
// look (timetravel.check_interval).
func TestTravelSchedule(t *testing.T) {
	w := newTravels(t)
	w.service("web")
	w.apply()
	w.slow = 10 * time.Second
	w.owner.ok("PUT", w.env+"/time-travel", map[string]any{"schedule": "hourly"}, nil)
	w.wait("the first point of the schedule", func() bool {
		var v struct {
			Points []struct{ Reason, State string }
		}
		w.owner.ok("GET", w.env+"/time-travel", nil, &v)
		return len(v.Points) == 1 && v.Points[0].Reason == "schedule" && v.Points[0].State == "done"
	})
}

// A rotation changes a login in a database and in the settings: a run never
// begins between the two, and a rotation waits until a run is over. One that only
// has to retire the old value is nobody's hurry: it looks first (core/rotation).
func TestTravelRotation(t *testing.T) {
	w := newTravels(t)
	w.h.set("rotation.poll", 1000)
	web := w.service("web")
	w.change(map[string]any{"op": "update", "resourceId": web, "patch": map[string]any{"sealedVariables": map[string]any{"KEY": "one"}}})
	w.apply()
	w.write(w.id, "one", "web")
	p := w.point("")

	half, _ := json.Marshal(rotation.Run{RunView: rotation.RunView{ID: "rot_half", EnvironmentID: w.id, Owner: web, OwnerName: "web", Name: "KEY", Step: rotation.StepTest, State: rotation.StateRunning}})
	if err := w.h.st.PutRecord(w.ctx, &store.Record{Kind: rotation.RecordKind, ID: "rot_half", Scope: "environment", ScopeID: w.id, Data: half}); err != nil {
		t.Fatal(err)
	}
	start := map[string]any{"point": p.ID, "mode": "back", "auto": false, "confirm": "production", "token": w.plan(map[string]any{"point": p.ID}).Token}
	if d := w.owner.fails(409, "resource_busy", "POST", w.env+"/time-travel/runs", start).Detail; !strings.Contains(d, "kild rotation cancel rot_half") {
		t.Fatal(d)
	}
	if err := w.h.st.DeleteRecord(w.ctx, rotation.RecordKind, "rot_half"); err != nil {
		t.Fatal(err)
	}

	var r travelRun
	w.owner.ok("POST", w.env+"/time-travel/runs", start, &r)
	w.until(r.ID, "ready")
	var rot struct{ ID, Step, State, Waiting string }
	w.owner.ok("POST", w.env+"/variables/KEY/rotate?resource="+web, map[string]any{"confirm": true}, &rot)
	w.wait("the rotation to wait", func() bool {
		w.owner.ok("GET", "/v1/rotations/"+rot.ID, nil, &rot)
		return rot.State == "waiting"
	})
	if rot.Step != "create" || !strings.Contains(rot.Waiting, "kild environment travel stop "+r.ID) {
		t.Fatalf("%+v", rot)
	}
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/switch", nil, nil)
	w.until(r.ID, "done")
	w.wait("the rotation to go on", func() bool {
		w.owner.ok("GET", "/v1/rotations/"+rot.ID, nil, &rot)
		return rot.Step == "finish"
	})
	w.settle(w.id)
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	w.until(r.ID, "undone")
}

// A schedule is booked from when the service serves again: nothing between the
// moment and now is caught up, and what was booked before runs nothing.
func TestCronAfterSwitch(t *testing.T) {
	w := newTravels(t)
	job := w.create("job", "service", map[string]any{"cronSchedule": "0 0 1 1 *"})
	w.apply()
	then := time.Now().UTC().Format(time.RFC3339Nano) // it has no data, so it needs no point
	w.change(map[string]any{"op": "update", "resourceId": job, "patch": map[string]any{"source": map[string]any{"image": "nginx:2"}}})
	w.apply()

	type firing struct {
		dep string
		at  time.Time
		id  string
	}
	booked := func() (out []firing) {
		t.Helper()
		l, err := w.h.st.ListJobs(w.ctx, store.JobFilter{Kinds: []string{deploy.JobCron}}, store.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range l.Items {
			var a struct {
				DeploymentID string
				At           int64
			}
			_ = json.Unmarshal(j.Args, &a)
			if j.FinishedAt == nil {
				out = append(out, firing{a.DeploymentID, time.Unix(a.At, 0), j.ID})
			}
		}
		return out
	}
	// Every firing of all deployments but one comes now, as if its time had come.
	fire := func(but string) {
		t.Helper()
		n := 0
		for _, f := range booked() {
			if f.dep != but {
				n++
				if _, err := w.h.st.RetryJob(w.ctx, f.id); err != nil {
					t.Fatal(err)
				}
			}
		}
		if n == 0 {
			t.Fatal("nothing was booked before")
		}
		eventually(t, "the old firings to be over", func() bool {
			return !slices.ContainsFunc(booked(), func(f firing) bool { return f.dep != but })
		})
		var v struct{ Runs []deploy.CronRun }
		if w.owner.ok("GET", "/v1/resources/"+job+"/cron", nil, &v); len(v.Runs) != 0 {
			t.Fatalf("%+v", v.Runs)
		}
		mine := booked()
		if len(mine) != 1 || !mine[0].at.After(time.Now()) {
			t.Fatalf("%+v", mine)
		}
	}

	r := w.goes("back", map[string]any{"at": then, "auto": false})
	w.until(r.ID, "ready")
	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/switch", nil, nil)
	w.until(r.ID, "done")
	w.settle(w.id)
	w.wantImages(w.id, map[string]string{"job": "nginx:1 active"})
	fire(w.serving(w.id)["job"].ID)

	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	w.until(r.ID, "undone")
	w.settle(w.id)
	w.wantImages(w.id, map[string]string{"job": "nginx:2 active"})
	fire(w.serving(w.id)["job"].ID)
}

// TestTravelWorkflows: runs go on after an environment went back, those of a
// service that goes wait for the undo with its analytics and errors, and in a
// copy nothing goes on until a person says so.
func TestTravelWorkflows(t *testing.T) {
	f := newFlows(t)
	for _, k := range []string{"issues.flush.interval", "issues.join.wait"} {
		f.h.set(k, 200)
	}
	w := travelsIn(t, f.h, f.owner, f.p, 30*time.Second)
	w.create("sessions", "kv", nil) // a point is of data
	w.apply()
	f.ready()
	confirm := func(env string) {
		t.Helper()
		w.owner.ok("POST", "/v1/environments/"+env+"/workflows/events", map[string]any{"name": "user.confirmed", "match": "ada"}, nil)
	}
	paused := func() (l struct {
		Paused []struct {
			EnvironmentID, Reason string
			ByKild                bool
		}
	}) {
		t.Helper()
		w.owner.ok("GET", f.base, nil, &l)
		return l
	}
	pin := func(res string) { // a run goes on where Kild knows that it is the same program (deploy.SameCode)
		t.Helper()
		w.change(map[string]any{"op": "update", "resourceId": res, "patch": map[string]any{"source": map[string]any{"image": "nginx:1@sha256:" + strings.Repeat("a", 64)}}})
		w.apply()
		f.ready()
	}
	pin(f.res)
	run := f.start(map[string]any{"service": "api"})
	f.until(run, "waiting")
	p := w.point("then")
	later, drafts := f.service("later"), w.create("drafts", "kv", nil)
	pin(later)
	w.wait("the store of drafts", func() bool { _, err := w.h.api.KV().Record(w.ctx, drafts); return err == nil })
	left := f.start(map[string]any{"service": "later"})
	f.until(left, "waiting")
	w.h.api.PrintLog(later, w.serving(w.id)["later"].ID, "stderr", true, `ERROR: relation "orders" does not exist`)
	if _, err := w.h.api.Requests(w.ctx, w.p.Project.ID, w.id, later, 3); err != nil {
		t.Fatal(err)
	}
	has := func(what string, want bool) {
		t.Helper()
		w.wait(what, func() bool {
			var l issuePage
			w.owner.ok("GET", "/v1/projects/"+w.p.Project.ID+"/issues?status=all", nil, &l)
			n, err := w.h.api.Requests(w.ctx, w.p.Project.ID, w.id, later, 0)
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(l.Items, func(i issueOut) bool { return i.ServiceID == later }) == want && (n == 3) == want
		})
	}
	has("the error and the requests of later", true)
	w.owner.ok("POST", "/v1/services/"+later+"/errors-key", map[string]any{"enabled": true}, nil)

	if d := w.plan(map[string]any{"point": p.ID}); !strings.Contains(strings.Join(d.row("api").Notes, " "), "each waits meanwhile and then goes on with the data of then.") {
		t.Fatalf("the plan: %+v", d.row("api"))
	}
	r := w.until(w.goes("back", map[string]any{"point": p.ID}).ID, "done")
	if l := paused(); len(l.Paused) != 0 {
		t.Fatalf("they stay paused: %+v", l)
	}
	confirm(w.id)
	f.until(run, "done")
	for range 2 { // as when it was deleted, and as when Kild starts
		if err := w.h.api.Deleted(w.ctx, w.id, later); err != nil {
			t.Fatal(err)
		}
		if err := w.h.api.SurveyWorkflows(w.ctx); err != nil {
			t.Fatal(err)
		}
	}
	has("they are gone although an undo brings the service back", true)
	for what, stays := range w.h.api.Stays(w.ctx, w.id, later, drafts) {
		if !stays {
			t.Errorf("the %s would be deleted although an undo needs them", what)
		}
	}
	for what, stays := range w.h.api.Stays(w.ctx, w.id, "res_nothing", "res_nothing") {
		if stays {
			t.Errorf("the %s of what nothing brings back would stay for good", what)
		}
	}
	f.wait(left, "it does not say what it waits for", func(r flowRun) bool {
		return r.Held == "The service is gone. The run goes on if going back in time is undone, and is deleted when that is not possible any more."
	})
	w.h.api.TellWorkflows(workflows.Notice{Event: workflows.EventStuck, Project: w.p.Project.ID, Env: w.id, Service: later})
	w.h.api.TellWorkflows(workflows.Notice{Event: workflows.EventStuck, Project: w.p.Project.ID, Env: w.id, Service: f.res})
	var told struct {
		Items []struct{ Title, Event string }
	}
	w.wait("the notice about api", func() bool {
		w.owner.ok("GET", "/v1/me/notifications", nil, &told)
		told.Items = slices.DeleteFunc(told.Items, func(i struct{ Title, Event string }) bool { return i.Event != workflows.EventStuck })
		return len(told.Items) > 0
	})
	if len(told.Items) != 1 || !strings.Contains(told.Items[0].Title, "of api wait") {
		t.Fatalf("told: %+v", told)
	}

	w.owner.ok("POST", "/v1/time-travel/"+r.ID+"/undo", map[string]any{"confirm": "production"}, nil)
	w.until(r.ID, "undone")
	f.until(left, "done")
	if err := w.h.api.Deleted(w.ctx, w.id, later); err != nil { // the news that it was deleted is late: it runs again
		t.Fatal(err)
	}
	has("they are gone after the undo", true)

	left = f.start(map[string]any{"service": "later"})
	f.until(left, "waiting")
	if d := w.plan(map[string]any{"point": p.ID}); len(d.row("later").Notes) != 1 || !strings.Contains(d.row("later").Notes[0], "Workflow runs in progress: 1. Each waits for an undo") {
		t.Fatalf("the plan: %+v", d.row("later"))
	}
	answers := func(dial func() (net.Conn, error)) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.dial = dial
	}
	asked := make(chan struct{})
	first := sync.OnceFunc(func() { close(asked) })
	answers(func() (net.Conn, error) { // it takes longer to get a request than one pause waits for it
		first()
		for {
			if o, err := w.h.api.Workflows().Overview(w.ctx, w.p.Project.ID, []string{w.id}, 1); err != nil || len(o.Paused) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(2500 * time.Millisecond)
		return nil, errors.New("it does not answer")
	})
	confirm(w.id)
	<-asked
	f.h.set("workflows.send.timeout", 1000) // for the pause, and not for that request any more
	w.until(w.goes("back", map[string]any{"point": p.ID}).ID, "done")
	answers(nil)
	if err := w.h.api.TravelHost().Forget(w.ctx, w.id, []string{later, "res_nothing"}); err != nil {
		t.Fatal(err)
	}
	has("the error and the requests to be gone", false)
	if w.h.api.Stays(w.ctx, w.id, later, drafts)["key for errors"] {
		t.Error("the key for errors stays for good")
	}
	w.owner.fails(404, "run_not_found", "GET", f.base+"/runs/"+left, nil)

	c := w.until(w.goes("copy", map[string]any{"point": p.ID, "name": "copy"}).ID, "done")
	copied, _ := named(t, w.doc(c.IntoEnvironmentID), "api")
	f.mu.Lock()
	f.known = append(slices.DeleteFunc(f.known, func(id string) bool { return id == later }), copied)
	f.mu.Unlock()
	if l := paused(); len(l.Paused) != 1 || l.Paused[0].EnvironmentID != c.IntoEnvironmentID || l.Paused[0].ByKild || l.Paused[0].Reason != "a copy as of an earlier moment" {
		t.Fatalf("the copy: %+v, notes %q", l, c.Notes)
	}
	w.owner.ok("POST", "/v1/environments/"+c.IntoEnvironmentID+"/workflows/resume", nil, nil)
	f.ready()
	confirm(c.IntoEnvironmentID)
	if l := paused(); len(l.Paused) != 0 {
		t.Fatalf("a person can't let them go on: %+v", l)
	}
}

// TestTravelWithoutWorkflows: an environment that has none gets no file for them.
func TestTravelWithoutWorkflows(t *testing.T) {
	w := newTravels(t)
	w.service("web")
	w.apply()
	p := w.point("")
	w.until(w.goes("back", map[string]any{"point": p.ID}).ID, "done")
	w.until(w.goes("copy", map[string]any{"point": p.ID}).ID, "done")
	if l := w.h.api.Workflows().Environments(w.p.Project.ID); len(l) != 0 {
		t.Fatalf("%v", l)
	}
}
