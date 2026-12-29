package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

const (
	upgradeURL  = "/v1/databases/res_db/upgrade"
	upgradePOST = "POST " + upgradeURL
	upgradeGET  = "GET " + upgradeURL
)

// runDBUpgrade is runBackup (backup_test.go) for `kild db upgrade <args>`.
func runDBUpgrade(t *testing.T, f *fakeKild, jsonOut, yes bool, args ...string) (string, string, error) {
	t.Helper()
	return runDB(t, dbUpgradeCmd(), f, jsonOut, yes, args...)
}

// runDB is the same for any command under `kild db`.
func runDB(t *testing.T, cmd *cobra.Command, f *fakeKild, jsonOut, yes bool, args ...string) (string, string, error) {
	t.Helper()
	return runLinked(t, cmd, f, jsonOut, yes, append(args, "--poll", "1ms")...)
}

// runLinked runs a command in a directory linked to production/db on the fake server.
func runLinked(t *testing.T, cmd *cobra.Command, f *fakeKild, jsonOut, yes bool, args ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := writeLink(dir, &link{Server: f.srv.URL, ProjectID: "prj_1", ProjectName: "shop", EnvironmentID: "env_prod", EnvironmentName: "production", ServiceID: "res_db", ServiceName: "db"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("KILD_CLI_CONFIG", filepath.Join(dir, "cli.json"))
	loadedConfig, flagJSON, flagYes = nil, jsonOut, yes
	var ob, eb bytes.Buffer
	oldOut, oldErr, oldFile := stdout, stderr, os.Stdout
	stdout, stderr = &tw{w: &ob, width: 400, uni: true}, &tw{w: &eb, width: 400, uni: true} // wide: no line is wrapped
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = pw
	got := make(chan []byte)
	go func() { b, _ := io.ReadAll(pr); got <- b }()
	defer func() {
		os.Stdout, stdout, stderr = oldFile, oldOut, oldErr
		loadedConfig, flagJSON, flagYes = nil, false, false
	}()
	cmd.SetArgs(append(args, "--server", f.srv.URL, "--token", "kild_pat_test"))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err = cmd.Execute()
	_ = pw.Close()
	raw := <-got
	t.Logf(cmd.Name()+" %s (err %v)\n--- stdout\n%s--- stderr\n%s", strings.Join(args, " "), err, ob.String()+string(raw), eb.String())
	return ob.String() + string(raw), eb.String(), err
}

type obj = map[string]any

func with(m obj, more obj) obj {
	m = maps.Clone(m)
	maps.Copy(m, more)
	return m
}

var (
	upgradeT0   = time.Date(2026, 12, 21, 14, 2, 0, 0, time.UTC)
	upgradeIdle = obj{"name": "db", "image": "postgres:17-alpine", "major": 17, "supported": true, "phase": "idle", "rehearsal": nil, "run": nil, "revert": nil, "writes": nil, "revertWindowMs": 604800000, "stopLimitMs": 0}
	stepsDone   = []obj{{"name": "check", "state": "done", "message": "Postgres 17.2 to 18.1 with a dump and a restore."}, {"name": "copy", "state": "done"}, {"name": "upgrade", "state": "done"}, {"name": "compare", "state": "done", "message": "2 databases, 41 tables. All match."}}
	rehearsed   = obj{"id": "rst_1", "mode": "rehearsal", "state": "done", "toImage": "postgres:18", "fromMajor": 17, "toMajor": 18, "method": "dump", "steps": stepsDone, "startedAt": upgradeT0, "endedAt": upgradeT0.Add(time.Minute), "estimateMs": 40000, "estimateMaxMs": 60000,
		"findings": []obj{{"code": "text_sorts_differently", "level": "info", "what": "Indexes on text are built again", "why": "The new image sorts text with another library.", "items": []string{}}}}
	upgraded = obj{"id": "rst_2", "mode": "run", "state": "done", "toImage": "postgres:18", "fromMajor": 17, "toMajor": 18, "method": "dump", "steps": stepsDone, "startedAt": upgradeT0.Add(time.Hour), "endedAt": upgradeT0.Add(2 * time.Hour),
		"writesStoppedAt": upgradeT0.Add(time.Hour), "writesResumedAt": upgradeT0.Add(time.Hour + 38*time.Second), "estimateMs": 40000, "estimateMaxMs": 60000, "keptUntil": upgradeT0.Add(7 * 24 * time.Hour), "canRevert": true}
	upgradePlan = obj{"image": "postgres:18", "fromMajor": 17, "toMajor": 18, "method": "dump", "why": "Everything is written again.", "sizeBytes": 2000000000, "needBytes": 4500000000, "freeBytes": 80000000000,
		"findings": []obj{{"code": "replicas", "level": "warn", "what": "Replicas have to be made again", "why": "A replica can't follow.", "fix": "Create each again.", "items": []string{"standby_1"}}}}
	stRehearsed = with(upgradeIdle, obj{"phase": "rehearsed", "rehearsal": rehearsed, "stopLimitMs": 600000})
	stUpgraded  = with(upgradeIdle, obj{"phase": "upgraded", "image": "postgres:18", "major": 18, "rehearsal": rehearsed, "run": upgraded})
)

func problemReply(w http.ResponseWriter, status int, code, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(obj{"title": title, "detail": detail, "status": status, "code": code})
}

// upgradeServer answers GET with states in turn (the last one stays). A POST of
// run, revert or keep needs the confirmation, as on the real server; then act answers.
func upgradeServer(t *testing.T, act func(w http.ResponseWriter, action string), states ...obj) *fakeKild {
	var f *fakeKild
	n := 0
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		upgradeGET: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(states[min(n, len(states)-1)])
			n++
		},
		upgradePOST: func(w http.ResponseWriter, _ *http.Request) {
			b := f.body(t, upgradePOST)
			a, _ := b["action"].(string)
			if (a == "run" || a == "revert" || a == "keep") && b["confirm"] != "db" {
				problemReply(w, 428, "confirm_mismatch", "Type the database's name to confirm", "Writes stop. Fix: Send confirm.")
				return
			}
			act(w, a)
		},
	})
	return f
}

func answer(w http.ResponseWriter, plan, state any) {
	_ = json.NewEncoder(w).Encode(obj{"plan": plan, "state": state})
}

func working(r obj, steps ...obj) obj {
	return with(r, obj{"state": "running", "endedAt": nil, "steps": steps, "writesResumedAt": nil, "keptUntil": nil, "canRevert": false, "findings": []obj{}})
}

func TestDBUpgradeRehearse(t *testing.T) {
	started := with(upgradeIdle, obj{"phase": "rehearsing", "rehearsal": working(rehearsed, obj{"name": "check", "state": "running", "message": "Trying out postgres:18"}, obj{"name": "copy", "state": "pending"})})
	f := upgradeServer(t, func(w http.ResponseWriter, a string) {
		if a == "plan" {
			answer(w, upgradePlan, upgradeIdle)
		} else {
			answer(w, nil, started)
		}
	}, started, stRehearsed)
	out, errOut, err := runDBUpgrade(t, f, false, false, "db", "--image", "postgres:18", "--method", "dump")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "from Postgres 17 to Postgres 18", "dump and restore", "2.0 GB of data", "4.5 GB more", "80 GB free", "Replicas have to be made again", "standby_1", "A replica can't follow.", "Create each again.",
		"✔ Compare", "All match.", "Indexes on text are built again", "Writes would stop for about 40s", "kild db upgrade db --run")
	if strings.Count(errOut, "Compare") != 1 || out != "" {
		t.Errorf("a step twice, or something on stdout:\n%s%s", errOut, out)
	}
	if b := f.body(t, upgradePOST); b["action"] != "rehearse" || b["image"] != "postgres:18" || b["method"] != "dump" || f.count(upgradePOST) != 2 {
		t.Errorf("%d requests, last %v", f.count(upgradePOST), b)
	}

	gets := f.count(upgradeGET)
	_, errOut, err = runDBUpgrade(t, f, false, false, "db", "--image", "postgres:18", "--detach")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "rst_1", "See how far it is: kild db upgrade db", "kild backup restores logs -f rst_1")
	if f.count(upgradeGET) != gets {
		t.Error("followed with --detach")
	}
}

func TestDBUpgradeBlocked(t *testing.T) {
	plan := with(upgradePlan, obj{"findings": []obj{
		{"code": "logical_slots", "level": "block", "what": "Something reads this database's changes", "why": "The slots don't come along.", "fix": "Drop the slot.", "items": []string{"cdc"}},
		{"code": "disk_full", "level": "block", "what": "There is not enough free disk space", "why": "1 GB is free.", "fix": "Free space.", "items": []string{}}}})
	f := upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, plan, upgradeIdle) }, upgradeIdle)
	_, errOut, err := runDBUpgrade(t, f, false, false, "db", "--image", "postgres:18")
	why := wantCLIError(t, err, "logical_slots", "kild db upgrade db --image postgres:18")
	wantOutput(t, why, "2 things", "Nothing was started or changed")
	wantOutput(t, errOut, "Something reads this database's changes · cdc", "The slots don't come along.", "Drop the slot.", "There is not enough free disk space", "Free space.")
	if f.count(upgradePOST) != 1 {
		t.Error("it went on")
	}
	out, _, err := runDBUpgrade(t, f, true, false, "db", "--image", "postgres:18")
	if why := wantCLIError(t, err, "logical_slots", "--image"); why != "The slots don't come along. (cdc)" || !json.Valid([]byte(out)) {
		t.Errorf("why %q, stdout %s", why, out)
	}
}

func TestDBUpgradeSkipRehearsal(t *testing.T) {
	stopped := with(upgradeIdle, obj{"phase": "running", "run": working(upgraded, obj{"name": "check", "state": "running"})})
	h := func(w http.ResponseWriter, a string) {
		if a == "plan" {
			answer(w, with(upgradePlan, obj{"skipLimitMs": 6 * 3_600_000}), upgradeIdle)
		} else {
			answer(w, nil, stopped)
		}
	}
	f := upgradeServer(t, h, upgradeIdle)
	_, _, err := runDBUpgrade(t, f, false, false, "db", "--image", "postgres:18", "--skip-rehearsal")
	wantOutput(t, wantCLIError(t, err, "confirmation_required", "kild db upgrade db --image postgres:18 --skip-rehearsal --yes"), "nobody knows how long", "whether its data loads into Postgres 18", "longer than 6h", "starts again with all its data")
	if b := f.body(t, upgradePOST); b["action"] != "run" || b["skipRehearsal"] != true || b["image"] != "postgres:18" || b["confirm"] != nil {
		t.Errorf("%v", b)
	}
	f = upgradeServer(t, h, stopped, stUpgraded)
	_, errOut, err := runDBUpgrade(t, f, false, true, "db", "--image", "postgres:18", "--skip-rehearsal")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "db runs Postgres 18")
}

func TestDBUpgradeRun(t *testing.T) {
	stopped := with(stRehearsed, obj{"phase": "running", "run": working(upgraded, obj{"name": "check", "state": "done"}, obj{"name": "copy", "state": "running", "message": "Copying"})})
	f := upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, stopped) }, stRehearsed)
	_, _, err := runDBUpgrade(t, f, false, false, "db", "--run")
	wantOutput(t, wantCLIError(t, err, "confirmation_required", "kild db upgrade db --run --yes"), "stop for about 40s", "After 10m Kild gives up", "starts Postgres 17 again", "go back for 7d")
	if b := f.body(t, upgradePOST); b["confirm"] != nil || f.count(upgradePOST) != 1 {
		t.Fatalf("started without asking: %v", b)
	}

	f = upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, stopped) }, stRehearsed, stopped, stUpgraded)
	_, errOut, err := runDBUpgrade(t, f, false, true, "db", "--run")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Writes to db stop for about 40s", "Writes to db are stopped now, for about 40s", "db runs Postgres 18", "Writes had stopped for 38s", "kild db upgrade db --back", "kild db upgrade db --keep")

	out, errOut, err := runDBUpgrade(t, f, true, true, "db", "--run")
	if err != nil {
		t.Fatal(err)
	}
	var st obj
	if json.Unmarshal([]byte(out), &st) != nil || st["phase"] != "upgraded" || errOut != "" {
		t.Errorf("stdout is not the state alone:\n%s%s", out, errOut)
	}
}

func TestDBUpgradeRunRefused(t *testing.T) {
	for code, state := range map[string]obj{"not_rehearsed": upgradeIdle, "rehearsal_stale": with(stRehearsed, obj{"phase": "stale"})} {
		f := newFakeKild(t, map[string]http.HandlerFunc{
			upgradeGET:  reply(state),
			upgradePOST: func(w http.ResponseWriter, _ *http.Request) { problemReply(w, 409, code, "Rehearse first", "Why.") },
		})
		_, errOut, err := runDBUpgrade(t, f, false, true, "--run") // the linked database
		image := map[string]string{"not_rehearsed": "postgres:18-alpine", "rehearsal_stale": "postgres:18"}[code]
		wantCLIError(t, err, code, "kild db upgrade db --image "+image)
		if strings.Contains(errOut, "stop") {
			t.Errorf("announced a stop that does not come:\n%s", errOut)
		}
	}
}

func TestDBUpgradeRunFails(t *testing.T) {
	steps := []obj{{"name": "check", "state": "done"}, {"name": "copy", "state": "done"}, {"name": "upgrade", "state": "done"}, {"name": "compare", "state": "failed", "message": "The upgraded copy is not the same"}, {"name": "switch", "state": "pending"}}
	bad := obj{"code": "compare_failed", "what": "The upgraded copy is not the same", "why": "1 thing differs", "fix": "The log lists all of them."}
	undoing := with(stRehearsed, obj{"phase": "running", "run": with(working(upgraded, steps...), obj{"undoing": true, "error": bad})})
	for _, noHarm := range []bool{true, false} {
		failed := with(stRehearsed, obj{"phase": "failed", "run": with(upgraded, obj{"state": "failed", "steps": steps, "error": bad, "noHarm": noHarm, "canRevert": false, "keptUntil": nil})})
		f := upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, undoing) }, stRehearsed, undoing, failed)
		_, errOut, err := runDBUpgrade(t, f, false, true, "db", "--run")
		why := wantCLIError(t, err, "compare_failed", "kild backup restores logs rst_2")
		wantOutput(t, errOut, "Starting Postgres 17 again", "✖ Compare")
		if noHarm {
			wantOutput(t, why, "1 thing differs. Postgres 17 runs again with all its data. Nothing was lost.")
		} else {
			wantOutput(t, why, "was not brought back", "may be down")
			wantCLIError(t, err, "compare_failed", "kild logs db")
		}
		out, _, err := runDBUpgrade(t, f, false, false, "db") // looking again is no failure
		if err != nil {
			t.Fatal(err)
		}
		wantOutput(t, out, "the newest try did not work", "1 thing differs", "kild db upgrade db --image postgres:18")
	}
}

func TestDBUpgradeBack(t *testing.T) {
	reverting := working(obj{"id": "rst_3", "mode": "revert", "toImage": "postgres:17", "fromMajor": 18, "toMajor": 17, "startedAt": upgradeT0.Add(3 * time.Hour)}, obj{"name": "check", "state": "done"}, obj{"name": "save", "state": "running"}, obj{"name": "switch", "state": "pending"})
	started := with(stUpgraded, obj{"phase": "reverting", "revert": reverting})
	done := with(upgradeIdle, obj{"run": with(upgraded, obj{"canRevert": false, "keptUntil": nil}), "revert": with(reverting, obj{"state": "done", "backupId": "bak_9", "keptUntil": upgradeT0.Add(8 * 24 * time.Hour)})})
	var query string
	for want, writes := range map[string]any{
		"1204 changed rows since then would be missing.": obj{"known": true, "rows": 1204},
		"1 changed row since":                            obj{"known": true, "rows": 1},
		"Nothing was written since then.":                obj{"known": true, "rows": 0},
		"can't be told: assume that something was":       obj{"known": false, "rows": 0},
		"can't be told":                                  nil,
	} {
		f := newFakeKild(t, map[string]http.HandlerFunc{
			"GET /v1/environments/env_prod/view": pitrDB,
			upgradeGET: func(w http.ResponseWriter, r *http.Request) {
				query = r.URL.RawQuery
				_ = json.NewEncoder(w).Encode(with(stUpgraded, obj{"writes": writes}))
			},
			upgradePOST: func(w http.ResponseWriter, _ *http.Request) { problemReply(w, 428, "confirm_mismatch", "Type it", "") },
		})
		_, _, err := runDBUpgrade(t, f, false, false, "db", "--back")
		why := wantCLIError(t, err, "confirmation_required", "kild db upgrade db --back --save-first --yes\nkild db upgrade db --back --yes")
		wantOutput(t, why, want, localMoment(upgradeT0.Add(time.Hour)))
		if want != "Nothing was written since then." && strings.Contains(why, "Nothing was written") {
			t.Errorf("said nothing would be lost: %s", why)
		}
		if query != "writes=true" {
			t.Errorf("query %q", query)
		}
	}

	f := upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, started) }, with(stUpgraded, obj{"writes": obj{"known": true, "rows": 5}}), done)
	_, errOut, err := runDBUpgrade(t, f, false, true, "db", "--back", "--save-first")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "5 changed rows", "backed up first", "db is back on Postgres 17", "bak_9", "kild db upgrade db --keep")
	if b := f.body(t, upgradePOST); b["saveFirst"] != true || b["confirm"] != "db" || b["action"] != "revert" {
		t.Errorf("body %v", b)
	}
}

func TestDBUpgradeStopAndKeep(t *testing.T) {
	running := with(stRehearsed, obj{"phase": "running", "run": working(upgraded, obj{"name": "check", "state": "done"}, obj{"name": "copy", "state": "running"})})
	ended := with(stRehearsed, obj{"phase": "idle", "run": with(upgraded, obj{"state": "stopped", "noHarm": true, "canRevert": false, "keptUntil": nil, "error": obj{"code": "stopped", "what": "Stopped"}})})
	f := upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, running) }, running, ended)
	_, errOut, err := runDBUpgrade(t, f, false, false, "db", "--stop")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Stopped. db runs as before")

	f = upgradeServer(t, func(http.ResponseWriter, string) { t.Error("asked to stop nothing") }, upgradeIdle)
	if _, errOut, err = runDBUpgrade(t, f, false, false, "db", "--stop"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Nothing runs that could be stopped")

	f = upgradeServer(t, func(w http.ResponseWriter, _ string) { answer(w, nil, upgradeIdle) }, stUpgraded)
	_, _, err = runDBUpgrade(t, f, false, false, "db", "--keep")
	wantOutput(t, wantCLIError(t, err, "confirmation_required", "kild db upgrade db --keep --yes"), "Postgres 17 is deleted now", "no way back")
	if _, errOut, err = runDBUpgrade(t, f, false, true, "db", "--keep"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "The kept volume is deleted")
}

func TestDBUpgradeStatus(t *testing.T) {
	for _, c := range []struct {
		name  string
		state obj
		want  []string
	}{
		{"idle", upgradeIdle, []string{"no upgrade under way", "kild db upgrade db --image postgres:18-alpine"}},
		{"rehearsed", stRehearsed, []string{"17 to 18", "Writes would stop for about 40s", "kild db upgrade db --run"}},
		{"stale", with(stRehearsed, obj{"phase": "stale"}), []string{"too old", "kild db upgrade db --image postgres:18"}},
		{"upgraded", stUpgraded, []string{"go back to Postgres 17 until " + localMoment(upgradeT0.Add(7*24*time.Hour)), "kild db upgrade db --back", "kild db upgrade db --keep"}},
		{"failed revert", with(stUpgraded, obj{"phase": "failed", "revert": obj{"id": "rst_3", "mode": "revert", "state": "failed", "fromMajor": 18, "toMajor": 17, "noHarm": true, "steps": []obj{}, "startedAt": upgradeT0.Add(3 * time.Hour)}}), []string{"Postgres 18 runs again", "kild db upgrade db --back"}},
		{"running", with(stRehearsed, obj{"phase": "running", "run": working(upgraded, obj{"name": "copy", "state": "running", "message": "Dumping shop"})}), []string{"Dumping shop", "Writes stopped at", "kild db upgrade db --stop", "logs -f rst_2"}},
		{"unsupported", with(upgradeIdle, obj{"supported": false, "reason": "db is not running. Start it."}), []string{"can't be upgraded now. db is not running. Start it."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := upgradeServer(t, nil, c.state)
			out, _, err := runDBUpgrade(t, f, false, false, "db")
			if err != nil {
				t.Fatal(err)
			}
			wantOutput(t, out, c.want...)
			if c.name == "unsupported" && strings.Contains(out, "--image") {
				t.Errorf("offers what can't be done:\n%s", out)
			}
			out, _, err = runDBUpgrade(t, f, true, false, "db")
			var st obj
			if err != nil || json.Unmarshal([]byte(out), &st) != nil || st["phase"] != c.state["phase"] {
				t.Errorf("%v, not the state:\n%s", err, out)
			}
		})
	}
}

func TestNewerImage(t *testing.T) {
	for in, want := range map[string]string{"postgres:17": "postgres:18", "postgres:17.2-alpine3.20": "postgres:18-alpine3.20", "pgvector/pgvector:pg17": "pgvector/pgvector:pg18", "timescale/timescaledb:2.17.2-pg17": "timescale/timescaledb:2.17.2-pg18",
		"postgis/postgis:17-3.5": "postgis/postgis:18-3.7", "host:5000/postgres": "postgres:<version>", "postgres:17@sha256:17ab": "postgres:18"} {
		if got := newerImage(&apiUpgradeState{Image: in, Major: 17}); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestDBUpgradeFlags(t *testing.T) {
	f := newFakeKild(t, nil) // nothing may reach the server
	for _, c := range []struct {
		args []string
		cmd  string
	}{
		{[]string{"db", "--run", "--stop"}, "kild db upgrade db --run\nkild db upgrade db --stop"},
		{[]string{"db", "--image", "postgres:18", "--run"}, "kild db upgrade db --image postgres:18\nkild db upgrade db --run"},
		{[]string{"db", "--back", "--keep"}, "kild db upgrade db --keep"},
		{[]string{"db", "--run", "--method", "dump"}, "--image postgres:18 --method dump"},
		{[]string{"db", "--run", "--save-first"}, "kild db upgrade db --back --save-first"},
		{[]string{"db", "--run", "--skip-rehearsal"}, "kild db upgrade db --image postgres:18 --skip-rehearsal"},
		{[]string{"db", "--detach"}, "--detach"},
		{[]string{"db", "--image", "postgres:18", "--method", "copy"}, "--method pg_upgrade"},
	} {
		_, _, err := runDBUpgrade(t, f, false, true, c.args...)
		wantCLIError(t, err, "usage", c.cmd)
	}

	t.Setenv("KILD_RUN", "true") // the environment never starts anything
	t.Setenv("KILD_IMAGE", "postgres:18")
	f = upgradeServer(t, nil, upgradeIdle)
	if _, _, err := runDBUpgrade(t, f, false, true, "db"); err != nil || f.count(upgradePOST) != 0 {
		t.Errorf("%v, %d actions", err, f.count(upgradePOST))
	}
}
