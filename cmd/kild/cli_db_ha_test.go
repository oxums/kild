package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

const (
	haPOST = "POST /v1/databases/res_db/ha"
	haGET  = "GET /v1/databases/res_db/ha"
)

var (
	haSingle  = obj{"enabled": true, "group": false, "offer": obj{"level": "automatic", "replicas": 1, "most": 2, "why": "3 machines: it fails over by itself."}, "members": []obj{}, "voters": []obj{}, "op": nil, "last": nil}
	haWorking = with(haSingle, obj{"group": true, "offer": nil, "health": "moving", "op": obj{"kind": "convert", "title": "Making it highly available", "startedAt": upgradeT0,
		"steps": []obj{{"name": "backup", "title": "Back up", "state": "done"}, {"name": "check", "title": "Check", "state": "running", "message": "Looking into the image"}, {"name": "copy", "title": "Copy to the replicas", "state": "pending"}}}})
	haGroup = obj{"enabled": true, "group": true, "level": "automatic", "health": "ok", "headline": "Healthy", "detail": "Fails over by itself.", "writeAddress": "db.internal:5432", "readAddress": "db-ro.internal:5432", "synchronous": false, "maxLagBytes": 1000000,
		"members": []obj{{"id": "res_db", "name": "db-1", "nodeName": "alpha", "role": "primary", "state": "running"}, {"id": "res_2", "name": "db-2", "nodeName": "beta", "role": "replica", "state": "streaming", "lagBytes": 2048}},
		"voters":  []obj{{"name": "db-g1-voter-1", "nodeName": "alpha", "ok": true}, {"name": "db-g1-voter-2", "nodeName": "beta", "ok": false}}, "needed": 2, "op": nil,
		"last": obj{"kind": "convert", "title": "Making it highly available", "startedAt": upgradeT0, "steps": []obj{}}, "revert": obj{"allowed": true, "until": upgradeT0.Add(7 * 24 * time.Hour)}}
	haPlan = obj{"level": "automatic", "members": []obj{{"nodeName": "alpha"}, {"nodeName": "beta"}}, "voters": []obj{{"nodeName": "alpha"}, {"nodeName": "beta"}, {"nodeName": "gamma"}}, "image": "ghcr.io/x/postgres-ha:18", "sizeBytes": 2000000000, "restarts": true,
		"findings": []obj{{"code": "copies", "what": "Each replica needs another 2 GB", "why": "A replica is a whole copy.", "blocks": false}}}
)

// haServer answers GET with states in turn. A POST needs the confirmation as on the real server; then act answers.
func haServer(t *testing.T, act func(w http.ResponseWriter, action string), states ...obj) *fakeKild {
	var f *fakeKild
	n := 0
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		haGET: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(states[min(n, len(states)-1)])
			n++
		},
		haPOST: func(w http.ResponseWriter, _ *http.Request) {
			b := f.body(t, haPOST)
			if a, _ := b["action"].(string); a == "plan" || b["confirm"] == "db" {
				act(w, a)
			} else {
				problemReply(w, 428, "confirm_mismatch", "Type the database's name to confirm", "db-2 becomes the primary. db-2 lacked 3 MiB of the log. Fix: Send confirm.")
			}
		},
	})
	return f
}

func TestDBHA(t *testing.T) {
	f := haServer(t, func(w http.ResponseWriter, a string) {
		if a == "plan" {
			answer(w, haPlan, haSingle)
		} else {
			answer(w, nil, haWorking)
		}
	}, haWorking, haGroup)
	out, errOut, err := runDB(t, dbHACmd(), f, false, true, "db", "--convert", "--replicas", "1", "--sync")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Fails over by itself", "2 copies", "alpha, beta, gamma", "2.0 GB to copy", "Each replica needs another 2 GB", "db-2 becomes the primary", "Back up", "Done")
	wantOutput(t, out, "Healthy", "db.internal:5432", "db-ro.internal:5432", "may lose up to 1.0 MB", "lacks 2.0 kB", "beta", "silent", "--switchover", "--revert")
	if b := f.body(t, haPOST); b["action"] != "convert" || b["replicas"] != 1.0 || b["synchronous"] != true || b["confirm"] != "db" {
		t.Errorf("it asked for %v", b)
	}

	// Without a person to ask nothing starts, and the answer says what would happen.
	n := f.count(haPOST)
	_, _, err = runDB(t, dbHACmd(), f, true, false, "db", "--promote", "--to", "db-2", "--machine-is-off")
	wantCLIError(t, err, "confirmation_required", "kild db ha db --promote --to db-2 --machine-is-off --yes")
	if f.count(haPOST) != n+1 {
		t.Error("it went on")
	}
}

func TestDBHAProblems(t *testing.T) {
	blocked := with(haPlan, obj{"findings": []obj{{"code": "image_missing", "what": "The group's image can't be started", "why": "not found", "fix": "Build it.", "blocks": true}}})
	f := haServer(t, func(w http.ResponseWriter, a string) { answer(w, blocked, haSingle) }, haSingle)
	_, errOut, err := runDB(t, dbHACmd(), f, false, true, "db", "--convert")
	wantCLIError(t, err, "image_missing", "kild db ha db --convert")
	wantOutput(t, errOut, "The group's image can't be started", "Build it.")
	if f.count(haPOST) != 1 {
		t.Error("it converts although something is in the way")
	}

	failed := with(haSingle, obj{"last": obj{"kind": "convert", "title": "Making it highly available", "startedAt": upgradeT0, "steps": []obj{}, "error": obj{"code": "late", "what": "The voters did not start", "why": "Two are silent.", "fix": "Look at their logs."}}})
	f = haServer(t, func(w http.ResponseWriter, a string) {
		if a == "plan" {
			answer(w, haPlan, haSingle)
		} else {
			answer(w, nil, haWorking)
		}
	}, failed)
	_, _, err = runDB(t, dbHACmd(), f, false, true, "db", "--convert")
	wantCLIError(t, err, "late", "")

	// An older failure is not this command's: turning synchronous on takes no steps.
	was := with(haGroup, obj{"last": failed["last"]})
	f = haServer(t, func(w http.ResponseWriter, a string) {
		if a == "plan" {
			answer(w, haPlan, was)
		} else {
			answer(w, nil, was)
		}
	}, was)
	if _, _, err = runDB(t, dbHACmd(), f, false, true, "db", "--convert", "--sync"); err != nil {
		t.Fatal(err)
	}

	out, _, err := runDB(t, dbHACmd(), haServer(t, nil, haSingle), false, true, "db")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, "a single Postgres", "3 machines", "kild db ha db --convert")
	down := with(haGroup, obj{"health": "down", "headline": "No primary: writes fail", "detail": "db-1 does not answer."})
	out, _, _ = runDB(t, dbHACmd(), haServer(t, nil, down), false, true, "db")
	wantOutput(t, out, "No primary", "--promote", "may be lost")
}

func TestDBHAFlags(t *testing.T) {
	f := newFakeKild(t, nil) // nothing may reach the server
	for _, c := range []struct {
		args []string
		cmd  string
	}{
		{[]string{"db", "--convert", "--revert"}, "kild db ha db --convert\nkild db ha db --revert"},
		{[]string{"db", "--convert", "--sync", "--async"}, "--convert --async"},
		{[]string{"db", "--replicas", "2"}, "--convert --replicas 2"},
		{[]string{"db", "--switchover", "--machine-is-off"}, "--promote --machine-is-off"},
		{[]string{"db", "--revert", "--to", "db-2"}, "--switchover --to"},
		{[]string{"db", "--detach"}, "--detach"},
	} {
		_, _, err := runDB(t, dbHACmd(), f, false, true, c.args...)
		wantCLIError(t, err, "usage", c.cmd)
	}
	t.Setenv("KILD_PROMOTE", "true") // the environment never starts anything
	f = haServer(t, nil, haGroup)
	if _, _, err := runDB(t, dbHACmd(), f, false, true, "db"); err != nil || f.count(haPOST) != 0 {
		t.Errorf("%v, %d actions", err, f.count(haPOST))
	}
}
