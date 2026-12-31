package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// kild environment travel: the plan comes before the question, its token starts
// the run, and an ending nobody asked for is an error.

const travelRoot = "/v1/environments/env_prod/time-travel"

var (
	travelT0    = time.Date(2026, 12, 21, 14, 2, 0, 0, time.UTC)
	travelEarly = travelT0.Add(-32 * time.Minute)
	travelPlanA = obj{"environmentId": "env_prod", "at": travelT0, "what": "everything", "token": "tok_1", "same": travelEarly, "revision": 3, "head": 5, "undoKeepMs": 604800000, "copyNotes": []string{"API_KEY is sealed: set it again."}, "rotated": []string{"web.TOKEN"},
		"back": obj{"ok": true, "problems": []obj{}}, "copy": obj{"ok": true, "problems": []obj{}}, "rows": []obj{
			{"resourceId": "res_db", "name": "db", "kind": "database", "does": "returns", "inCopy": "returns", "source": "moment", "at": travelT0, "runs": "same", "starts": "running"},
			{"resourceId": "res_web", "name": "web", "kind": "service", "does": "returns", "inCopy": "returns", "source": "point", "at": travelEarly, "runs": "then", "commitSha": "a1b2c3d4e5", "starts": "running"},
			{"resourceId": "res_new", "name": "newest", "kind": "service", "does": "removed", "inCopy": "absent"},
			{"resourceId": "res_old", "name": "worker", "kind": "service", "does": "left_out", "inCopy": "absent", "why": "It was deleted 4 minutes before that.", "before": travelT0.Add(-4 * time.Minute)},
			{"resourceId": "res_q", "name": "jobs", "kind": "queue", "does": "stays", "inCopy": "empty"}}}
	travelRunA = obj{"id": "trv_1", "mode": "back", "at": travelT0, "state": "preparing", "auto": true, "intoName": "production", "notes": []string{}, "services": []obj{{"resourceId": "res_web", "name": "web", "state": "waiting"}},
		"items": []obj{{"resourceId": "res_db", "name": "db", "source": "moment", "at": travelT0, "state": "copying"}}}
	travelDone = with(travelRunA, obj{"state": "done", "downFrom": travelT0, "downTo": travelT0.Add(42 * time.Second), "undoUntil": time.Now().Add(time.Hour), "items": []obj{{"resourceId": "res_db", "name": "db", "source": "moment", "at": travelT0, "state": "ready"}}})
)

// travelServer answers the run with states in turn (the last one stays).
func travelServer(t *testing.T, plan, state obj, runs ...obj) *fakeKild {
	n := 0
	var f *fakeKild
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/projects":               reply(obj{"projects": []obj{{"id": "prj_1", "name": "shop"}}, "environments": []obj{{"id": "env_prod", "projectId": "prj_1", "name": "production"}}}),
		"GET " + travelRoot:              reply(state),
		"PUT " + travelRoot:              reply(state),
		"POST " + travelRoot + "/plan":   reply(plan),
		"POST " + travelRoot + "/runs":   reply(runs[0]),
		"POST " + travelRoot + "/points": reply(obj{"id": "pit_2", "at": travelT0, "state": "done"}),
		"PATCH " + travelRoot + "/points/pit_1": func(w http.ResponseWriter, _ *http.Request) {
			in := f.body(t, "PATCH "+travelRoot+"/points/pit_1")
			if in["keep"] == false && in["confirmDelete"] != true {
				problemReply(w, 428, "confirmation_required", "This deletes what is kept today", "The schedule has no room for this point, and deletes it at once. That can't be undone. Repeat the request with \"confirmDelete\": true to confirm.")
				return
			}
			_ = json.NewEncoder(w).Encode(obj{"id": "pit_1", "at": travelEarly, "state": "done", "kept": in["keep"]})
		},
		"GET /v1/time-travel/trv_1": func(w http.ResponseWriter, _ *http.Request) {
			n = min(n+1, len(runs)-1)
			_ = json.NewEncoder(w).Encode(obj{"run": runs[n], "since": obj{"revisions": 1, "resources": []string{"web"}, "added": []string{"newest"}, "stays": []string{"cache", "web"}, "drops": []string{"cache"}, "undoKeepMs": 604800000, "problem": state["cannot"]}})
		},
		"POST /v1/time-travel/trv_1/undo": reply(with(travelRunA, obj{"state": "undoing"})),
	})
	return f
}

var travelStateA = obj{"environmentId": "env_prod", "enabled": true, "usedBytes": 2000000, "nextAt": travelT0.Add(time.Hour), "paused": nil, "failed": nil, "runs": []obj{travelDone},
	"schedule":  obj{"schedule": "hourly", "resources": []string{}, "keepLast": 10, "keepHourly": 24, "keepDaily": 7, "keepWeekly": 4, "beforeDeploy": true, "undoKeepMs": 604800000},
	"abilities": []obj{{"resourceId": "res_db", "name": "db", "way": "moment"}, {"resourceId": "res_files", "name": "files", "way": "none", "why": "Its volume is on v/dir, which takes no snapshots.", "fix": "Move it to v/btrfs or v/zfs."}},
	"points":    []obj{{"id": "pit_1", "at": travelEarly, "reason": "manual", "name": "before the import", "kept": true, "state": "done", "parts": []obj{{"name": "db", "bytes": 2000000}}, "missed": []obj{{"name": "files", "why": "x"}}}}}

func TestTravelBackCommand(t *testing.T) {
	f := travelServer(t, travelPlanA, travelStateA, travelRunA, travelDone)
	_, errOut, err := runDB(t, travelCommand(), f, false, true, "back", "--to", travelT0.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "production as of", "db · exactly", "32m earlier, runs the version of then (a1b2c3d)", "newest · goes away", "worker · stays out", "It was deleted 4 minutes before that.", "It was there until", "--to 2026-12-21T13:58:00Z", "jobs · stays as it is", "Revision 3; today is 5", "--to 2026-12-21T13:30:00Z", "web.TOKEN · rotated since", "kild rotation now",
		"production stops for a while", "an undo brings it back for 7d", "db is ready", "It was down for 42s", "kild environment travel undo trv_1")
	if strings.Index(errOut, "goes away") > strings.Index(errOut, "stops for a while") {
		t.Error("the plan comes after the question")
	}
	if strings.Contains(errOut, "API_KEY") {
		t.Error("the notes of a copy, for going back in place")
	}
	if b := f.body(t, "POST "+travelRoot+"/runs"); b["token"] != "tok_1" || b["confirm"] != "production" || b["mode"] != "back" || b["auto"] != true || b["at"] == nil {
		t.Errorf("%v", b)
	}

	// Without a terminal nobody is asked, and nothing starts.
	f = travelServer(t, travelPlanA, travelStateA, travelRunA)
	_, _, err = runDB(t, travelCommand(), f, false, false, "back", "--point", "before the import", "--data-only")
	wantCLIError(t, err, "confirmation_required", "kild environment travel back --point pit_1 --data-only --yes")
	if f.count("POST "+travelRoot+"/runs") != 0 || f.body(t, "POST "+travelRoot+"/plan")["what"] != "data" {
		t.Error("it started, or planned something else")
	}

	// What went back by itself is not a success.
	f = travelServer(t, travelPlanA, travelStateA, travelRunA, with(travelRunA, obj{"state": "undoing", "step": "stop", "error": obj{"code": "not_started", "what": "web did not start", "why": "It crashed.", "fix": "Look at its logs."}}),
		with(travelRunA, obj{"state": "failed", "error": obj{"code": "not_started", "what": "web did not start", "why": "It crashed.", "fix": "Look at its logs."},
			"notStarted": obj{"resourceId": "res_web", "name": "web", "state": "failed", "deploymentId": "dep_9"}}))
	_, errOut, err = runDB(t, travelCommand(), f, false, true, "back", "--to", "1h ago")
	if why := wantCLIError(t, err, "not_started", "kild logs production/web --deployment dep_9"); !strings.Contains(why, "It crashed. The environment is as it was before.") {
		t.Error(why)
	}
	wantOutput(t, errOut, "web did not start. production goes back to how it was")
}

func TestTravelBlockedCommand(t *testing.T) {
	plan := with(travelPlanA, obj{"back": obj{"ok": false, "problems": []obj{{"name": "files", "code": "can_not_go_back", "why": "files can't go back.", "fix": "Move it to v/btrfs."}}}})
	f := travelServer(t, plan, travelStateA, travelRunA)
	_, errOut, err := runDB(t, travelCommand(), f, false, true, "back", "--to", "1h ago")
	wantCLIError(t, err, "can_not_go_back", "kild environment travel copy --to '1h ago'")
	wantOutput(t, errOut, "files can't go back.", "Move it to v/btrfs.")
	if f.count("POST "+travelRoot+"/runs") != 0 {
		t.Error("it started")
	}
	out, _, err := runLinked(t, travelCommand(), f, false, false, "plan", "--to", "1h ago")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, "It can't go back in place", "files can't go back.", "kild environment travel copy --to '1h ago'")
	if strings.Contains(out, "kild environment travel back") {
		t.Error("it offers what can't be done")
	}
	_, _, err = runLinked(t, travelCommand(), f, false, false, "plan")
	wantCLIError(t, err, "usage", "kild environment travel plan --point <point>")
}

func TestTravelUndoAndListCommand(t *testing.T) {
	f := travelServer(t, travelPlanA, travelStateA, travelDone, travelDone, with(travelDone, obj{"state": "undone", "undoUntil": nil}))
	_, errOut, err := runDB(t, travelCommand(), f, false, true, "undo") // the newest that can be undone
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "beside it for 7d.", "Taken back with it: 1 change of settings, and what was changed or deployed since (web)", "Removes what was added since: newest.", "Marked since, so left as it is now: cache, web. What cache had before is deleted after 7d.", "production is as it was before.")
	if f.body(t, "POST /v1/time-travel/trv_1/undo")["confirm"] != "production" {
		t.Error("not confirmed")
	}

	// One that can't be undone says why, before it asks. One that was given up is no success.
	why := obj{"code": "undo_gone", "what": "It can't be undone", "why": "The data from before is not all there any more: pgdata.", "fix": "Go back to a point from before instead."}
	f = travelServer(t, travelPlanA, with(travelStateA, obj{"cannot": why}), travelDone, travelDone)
	_, errOut, err = runDB(t, travelCommand(), f, false, true, "undo")
	if wantCLIError(t, err, "undo_gone", ""); f.count("POST /v1/time-travel/trv_1/undo") != 0 || strings.Contains(errOut, "stops for a while") {
		t.Errorf("it asked, or began: %s", errOut)
	}
	out, _, err := runLinked(t, travelCommand(), f, false, false, "show", "trv_1")
	if err != nil {
		t.Fatal(err)
	}
	if wantOutput(t, out, "It can't be undone", "not all there any more: pgdata"); strings.Contains(out, "travel undo") {
		t.Error("it offers the undo")
	}
	f = travelServer(t, travelPlanA, travelStateA, travelDone, travelDone, with(travelDone, obj{"error": obj{"code": "not_stopped", "what": "db could not be stopped", "why": "It did not end.", "fix": "Stop it yourself."}}))
	_, _, err = runDB(t, travelCommand(), f, false, true, "undo")
	if said := wantCLIError(t, err, "not_stopped", ""); !strings.Contains(said, "It did not end. The environment is as it was before the undo.") {
		t.Error(said)
	}
	f = travelServer(t, travelPlanA, travelStateA, with(travelRunA, obj{"state": "undone", "keptUntil": time.Now().Add(time.Hour)}))
	if out, _, err = runLinked(t, travelCommand(), f, false, false, "show", "trv_1"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, "What was written in between stays in volumes beside the rest until")

	out, _, err = runLinked(t, travelCommand(), f, false, false)
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, "points hourly, and before every deployment", "the newest 10, 24 hourly, 7 daily, 4 weekly", "2.0 MB used", "db to any second", "files · Its volume is on v/dir", "Move it to v/btrfs or v/zfs.", "pit_1", "before the import", "by hand, kept, without files", "trv_1", "went back")

	// What points leave out can't go to one, and four zeros keep them all.
	f = travelServer(t, travelPlanA, with(travelStateA, obj{"schedule": obj{"schedule": "hourly", "resources": []string{"-res_media"}, "undoKeepMs": 604800000},
		"abilities": []obj{{"resourceId": "res_db", "name": "db", "way": "moment", "points": true}, {"resourceId": "res_media", "name": "media", "way": "points", "points": true}}}), travelRunA)
	if out, _, err = runLinked(t, travelCommand(), f, false, false); err != nil {
		t.Fatal(err)
	}
	if wantOutput(t, out, "every point", "db to any second", "Left out of points: media"); strings.Contains(out, "media to") {
		t.Errorf("it can go to no point: %s", out)
	}

	if _, _, err = runLinked(t, travelCommand(), f, false, false, "schedule", "*/15 * * * *", "--of", "DB", "--keep-daily", "3", "--undo-keep", "36h"); err != nil {
		t.Fatal(err)
	}
	b := f.body(t, "PUT "+travelRoot)
	if r, _ := b["resources"].([]any); b["schedule"] != "*/15 * * * *" || len(r) != 1 || r[0] != "res_db" || b["keepDaily"] != 3.0 || b["undoKeepMs"] != 129600000.0 || b["keepHourly"] != nil || b["beforeDeploy"] != nil {
		t.Errorf("%v", b)
	}
	_, _, err = runLinked(t, travelCommand(), f, false, false, "schedule", "--of", "nothing")
	wantCLIError(t, err, "not_found", "")
	if _, _, err = runLinked(t, travelCommand(), f, false, false, "schedule", "--without", "db"); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.body(t, "PUT "+travelRoot)["resources"].([]any); len(r) != 1 || r[0] != "-res_db" {
		t.Errorf("without db: %v", r)
	}
	_, _, err = runLinked(t, travelCommand(), f, false, false, "schedule", "--of", "db", "--without", "files")
	wantCLIError(t, err, "usage", "--all")
	for arg, want := range map[string]bool{"--name=mine": true, "--keep=false": false} {
		if _, _, err = runLinked(t, travelCommand(), f, false, false, "point", arg); err != nil || f.body(t, "POST "+travelRoot+"/points")["keep"] != want {
			t.Errorf("point %s: keep is not %v, %v", arg, want, err)
		}
	}
	_, _, err = runLinked(t, travelCommand(), f, false, false, "point", "delete", "pit_1")
	wantCLIError(t, err, "confirmation_required", "--yes")

	// So does a point that goes at once when nobody keeps it any longer.
	if _, _, err = runLinked(t, travelCommand(), f, false, false, "point", "keep", "pit_1"); err != nil {
		t.Fatal(err)
	}
	_, _, err = runLinked(t, travelCommand(), f, false, false, "point", "keep", "pit_1", "--off")
	if why := wantCLIError(t, err, "confirmation_required", "--yes"); !strings.HasPrefix(why, "The schedule has no room for this point, and deletes it at once.") || strings.Contains(why, "confirmDelete") {
		t.Error(why)
	}
	if _, _, err = runLinked(t, travelCommand(), f, false, true, "point", "keep", "pit_1", "--off"); err != nil || f.body(t, "PATCH "+travelRoot+"/points/pit_1")["confirmDelete"] != true {
		t.Errorf("with --yes: %v", err)
	}
}

// What gets another volume with older settings is named: its data is another then.
func TestEnvironmentRestoreCommand(t *testing.T) {
	const path = "/v1/environments/env_prod/history/41/restore"
	defer func() { root.SetArgs(nil); root.SetOut(nil); root.SetErr(nil) }()
	cmd, _, err := root.Find([]string{"environment", "restore"})
	if err != nil {
		t.Fatal(err)
	}
	for want, plan := range map[string]obj{"": {"swapped": []string{}, "empty": []string{}}, "Get another one, with its data: api, db": {"swapped": []string{"api", "db"}},
		"Back, maybe without their old data: files": {"empty": []string{"files"}}} {
		f := newFakeKild(t, map[string]http.HandlerFunc{
			"GET /v1/projects": reply(obj{"projects": []obj{{"id": "prj_1", "name": "shop"}}, "environments": []obj{{"id": "env_prod", "projectId": "prj_1", "name": "production"}}}),
			"GET " + path:      reply(plan),
			"POST " + path:     reply(obj{}),
		})
		cmd.SetContext(t.Context()) // cobra keeps the first run's context, which has ended
		out, _, err := runLinked(t, root, f, false, false, "environment", "restore", "41")
		if err != nil {
			t.Fatal(err)
		}
		if wantOutput(t, out, "revision 41 of production is in your draft", want); want == "" && (strings.Contains(out, "Get another") || strings.Contains(out, "Back,")) {
			t.Error("it names nothing")
		}
	}
}
