package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestParseMoment(t *testing.T) {
	zone := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		return loc
	}
	rome, ny := zone("Europe/Rome"), zone("America/New_York")
	const winter = "2026-12-21T15:00:30+01:00"
	for _, c := range []struct {
		name, in, now string
		loc           *time.Location
		want, day     string
		code          string
		cmd           []string
	}{
		{name: "date and time", in: "2026-12-21 14:02", now: winter, loc: rome, want: "2026-12-21T14:02:00+01:00"},
		{name: "with seconds", in: " 2026-07-01 14:02:07 ", now: winter, loc: rome, want: "2026-07-01T14:02:07+02:00"},
		{name: "New York", in: "2026-12-21 14:02", now: winter, loc: ny, want: "2026-12-21T14:02:00-05:00"},
		{name: "offset", in: "2026-12-21T14:02:00-08:00", now: winter, loc: rome, want: "2026-12-21T23:02:00+01:00"},
		{name: "UTC", in: "2026-12-21T13:02:00Z", now: winter, loc: rome, want: "2026-12-21T14:02:00+01:00"},
		{name: "offset in the repeated hour", in: "2026-10-25T02:30:00+01:00", now: winter, loc: rome, want: "2026-10-25T02:30:00+01:00"},
		{name: "today", in: "14:02", now: winter, loc: rome, want: "2026-12-21T14:02:00+01:00", day: "today"},
		{name: "yesterday", in: "15:01", now: winter, loc: rome, want: "2026-12-20T15:01:00+01:00", day: "yesterday"},
		{name: "yesterday was last month", in: "23:59:59", now: "2026-12-01T00:10:00+01:00", loc: rome, want: "2026-11-30T23:59:59+01:00", day: "yesterday"},
		{name: "minutes ago", in: "5m ago", now: winter, loc: rome, want: "2026-12-21T14:55:30+01:00"},
		{name: "hours ago over a clock change", in: "2h ago", now: "2026-10-25T03:30:00+01:00", loc: rome, want: "2026-10-25T02:30:00+02:00"},
		{name: "repeated hour", in: "2026-10-25 02:30", now: winter, loc: rome, code: "ambiguous_moment", cmd: []string{"2026-10-25T02:30:00+02:00", "2026-10-25T02:30:00+01:00"}},
		{name: "last second before the repeated hour", in: "2026-10-25 01:59:59", now: winter, loc: rome, want: "2026-10-25T01:59:59+02:00"},
		{name: "first second after it", in: "2026-10-25 03:00", now: winter, loc: rome, want: "2026-10-25T03:00:00+01:00"},
		{name: "repeated hour, New York", in: "2026-11-01 01:30", now: winter, loc: ny, code: "ambiguous_moment", cmd: []string{"2026-11-01T01:30:00-04:00", "2026-11-01T01:30:00-05:00"}},
		{name: "repeated hour, today", in: "02:30", now: "2026-10-25T12:00:00+01:00", loc: rome, code: "ambiguous_moment", cmd: []string{"+02:00", "+01:00"}},
		{name: "skipped hour", in: "2026-03-29 02:30", now: winter, loc: rome, code: "skipped_moment", cmd: []string{"2026-03-29T01:59:59+01:00", "2026-03-29T03:00:00+02:00"}},
		{name: "skipped hour, New York", in: "2026-03-08 02:30", now: winter, loc: ny, code: "skipped_moment", cmd: []string{"2026-03-08T01:59:59-05:00", "2026-03-08T03:00:00-04:00"}},
		{name: "skipped hour, today, still ahead", in: "02:30", now: "2026-03-29T01:00:00+01:00", loc: rome, want: "2026-03-28T02:30:00+01:00", day: "yesterday"},
		{name: "empty", in: "", now: winter, loc: rome, code: "bad_moment"},
		{name: "words", in: "last tuesday", now: winter, loc: rome, code: "bad_moment"},
		{name: "no such day", in: "2026-02-30 10:00", now: winter, loc: rome, code: "bad_moment"},
		{name: "no such hour", in: "25:00", now: winter, loc: rome, code: "bad_moment"},
		{name: "negative", in: "-5m ago", now: winter, loc: rome, code: "bad_moment"},
	} {
		t.Run(c.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, c.now)
			if err != nil {
				t.Fatal(err)
			}
			at, day, err := parseMoment(c.in, now, c.loc)
			if c.code != "" {
				var ce *cliError
				if !errors.As(err, &ce) || ce.Code != c.code {
					t.Fatalf("got %v %v, want %s", at, err, c.code)
				}
				for _, w := range c.cmd {
					if !strings.Contains(ce.Cmd, w) {
						t.Errorf("fix lacks %q:\n%s", w, ce.Cmd)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := at.Format(time.RFC3339); got != c.want || day != c.day {
				t.Errorf("got %s %q, want %s %q", got, day, c.want, c.day)
			}
		})
	}
}

func TestWindowText(t *testing.T) {
	for in, want := range map[string]string{"7d": "7d", "24h": "1d", "36h": "36h", "90m": "1h30m", "10h": "10h"} {
		ms, err := parseWindow(in)
		if err != nil || windowText(ms) != want {
			t.Errorf("%s: got %s %v, want %s", in, windowText(ms), err, want)
		}
	}
	for _, in := range []string{"", "7", "0d", "-1h", "week"} {
		if _, err := parseWindow(in); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
}

const (
	pitrURL  = "/v1/environments/env_prod/resources/res_db/pitr"
	pitrOffs = `{"resourceId":"res_db","state":"off","enabled":false,"available":true,"windowMs":604800000,"destinationId":"bkd_1","destination":"nas","warnings":[],
		"estimate":{"logPerDay":1000000000,"baseBytes":2000000000,"perDay":3000000000,"total":26000000000}}`
	pitrOns = `{"resourceId":"res_db","state":"protected","enabled":true,"available":true,"windowMs":1209600000,"destinationId":"bkd_1","destination":"nas","warnings":[]}`
)

var pitrDB = rawReply(`{"resources":[{"id":"res_db","kind":"database","name":"db","source":{"image":"postgres:17"}},{"id":"res_web","kind":"service","name":"web"},
	{"id":"res_cache","kind":"database","name":"cache","source":{"image":"redis:7"}}]}`)

func wantCLIError(t *testing.T, err error, code, cmd string) (why string) {
	t.Helper()
	var ce *cliError
	if !errors.As(err, &ce) || ce.Code != code || !strings.Contains(ce.Cmd, cmd) {
		t.Fatalf("got %v, want %s with %q", err, code, cmd)
	}
	return ce.Why
}

func wantOutput(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestPitrOn(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET /v1/backup-destinations":        rawReply(`{"items":[{"id":"bkd_2","name":"r2"}]}`),
		"GET " + pitrURL:                     rawReply(pitrOffs),
		"PUT " + pitrURL:                     rawReply(pitrOns),
	})
	_, errOut, err := runBackup(t, f, false, false, "pitr", "on", "db", "--window", "14d")
	wantCLIError(t, err, "confirmation_required", "kild backup pitr on db --window 14d --yes")
	wantOutput(t, errOut, "1.0 GB of log a day", "2.0 GB for each base backup", "about 47 GB once", "14d is full", "before compression")
	if f.count("PUT "+pitrURL) != 0 {
		t.Fatal("turned on without asking")
	}
	if _, _, err := runBackup(t, f, false, true, "pitr", "on", "db", "--window", "14d", "--destination", "r2"); err != nil {
		t.Fatal(err)
	}
	if b := f.body(t, "PUT "+pitrURL); b["enabled"] != true || b["windowMs"] != 1209600000.0 || b["destinationId"] != "bkd_2" || b["confirm"] != nil {
		t.Errorf("body %v", b)
	}
	if _, _, err := runBackup(t, f, false, true, "pitr", "on", "db"); err != nil {
		t.Fatal(err)
	}
	if b := f.body(t, "PUT "+pitrURL); b["windowMs"] != nil || b["destinationId"] != nil {
		t.Errorf("sent what was not given: %v", b)
	}
}

func TestPitrOnWithoutEstimateKeepsWindow(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET " + pitrURL:                     rawReply(pitrOns),
		"PUT " + pitrURL:                     rawReply(pitrOns),
	})
	_, errOut, err := runBackup(t, f, false, true, "pitr", "on", "db")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Not enough writes measured yet to estimate the cost.")
	if b := f.body(t, "PUT "+pitrURL); b["windowMs"] != nil {
		t.Errorf("a window of its own was reset: %v", b)
	}
}

func TestPitrShorterWindow(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET " + pitrURL:                     rawReply(pitrOns), // 14 days
	})
	_, _, err := runBackup(t, f, false, false, "pitr", "on", "db", "--window", "1d")
	if why := wantCLIError(t, err, "confirmation_required", "--window 1d --yes"); !strings.Contains(why, "older than 1d can't be restored any more") || !strings.Contains(why, "deleted") {
		t.Fatalf("does not say what is deleted: %q", why)
	}
}

func TestPitrOnSlotLimit(t *testing.T) {
	const detail = "Postgres applies that to every slot: standby_1."
	puts := 0
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET " + pitrURL:                     rawReply(pitrOffs),
		"PUT " + pitrURL: func(w http.ResponseWriter, _ *http.Request) {
			if puts++; puts == 3 { // the first run is refused; the second is refused, then accepted
				_, _ = w.Write([]byte(pitrOns))
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(w).Encode(map[string]any{"title": "This database has replication slots of its own", "detail": detail, "status": 428, "code": "confirmation_required"})
		},
	})
	_, _, err := runBackup(t, f, false, true, "pitr", "on", "db")
	if why := wantCLIError(t, err, "confirmation_required", "--accept-slot-limit"); why != detail {
		t.Errorf("why %q", why)
	}
	if b := f.body(t, "PUT "+pitrURL); b["confirm"] != nil || puts != 1 {
		t.Fatalf("--yes accepted the slot limit: %v, %d requests", b, puts)
	}
	_, errOut, err := runBackup(t, f, false, true, "pitr", "on", "db", "--accept-slot-limit")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "standby_1")
	if b := f.body(t, "PUT "+pitrURL); b["confirm"] != "yes" || b["enabled"] != true {
		t.Errorf("body %v", b)
	}
}

func TestPitrOffAsks(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET " + pitrURL:                     rawReply(pitrOns),
		"PUT " + pitrURL:                     rawReply(pitrOffs),
	})
	_, errOut, err := runBackup(t, f, false, false, "pitr", "off", "db")
	wantCLIError(t, err, "confirmation_required", "kild backup pitr off db --yes")
	wantOutput(t, errOut, "stays restorable until it leaves the window (14d)")
	if f.count("PUT "+pitrURL) != 0 {
		t.Fatal("turned off without asking")
	}
	if _, _, err := runBackup(t, f, false, true, "pitr", "off", "db"); err != nil {
		t.Fatal(err)
	}
	if b := f.body(t, "PUT "+pitrURL); b["enabled"] != false {
		t.Errorf("body %v", b)
	}
	f = newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET " + pitrURL:                     rawReply(pitrOns),
		"PUT " + pitrURL:                     rawReply(strings.Replace(pitrOffs, `"warnings":[]`, `"warnings":["Its slot is still there."]`, 1)),
	})
	if _, errOut, err = runBackup(t, f, false, true, "pitr", "off", "db"); err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Its slot is still there.")
}

func TestPitrStatus(t *testing.T) {
	covered := time.Now().Add(-10 * time.Minute)
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"GET /v1/environments/env_prod/backup-policies": rawReply(`{"items":[{"resourceId":"res_db","resourceName":"db","policy":{"detected":{"engine":"postgres"}}},
			{"resourceId":"res_cache","resourceName":"cache","policy":{"detected":{"engine":"redis"}}},{"resourceId":"res_vol","resourceName":"uploads","policy":{"detected":{"method":"archive"}}}]}`),
		"GET " + pitrURL: reply(map[string]any{"resourceId": "res_db", "state": "behind", "enabled": true, "available": true, "windowMs": 604800000, "destination": "nas",
			"coveredAt": covered, "earliest": covered.Add(-48 * time.Hour), "keep": map[string]any{"bytes": 1 << 30, "source": "kild"}, "storedBytes": 5000000000,
			"problem": map[string]any{"code": "archive_failed", "what": "The destination is full", "why": "nas has 0 B free.", "fix": "Free space on it."}, "warnings": []string{"A warning."},
			"nextBaseAt": time.Now().Add(time.Hour)}),
		"GET " + pitrURL + "/timeline": rawReply(`{"windows":[],"bases":[],"marks":[],"gaps":[{"from":"2026-12-20T10:00:00Z","to":"2026-12-20T11:00:00Z","code":"slot_lost","reason":"The archive was behind for too long."}]}`),
	})
	out, _, err := runBackup(t, f, false, false, "pitr", "status", "db")
	if err != nil {
		t.Fatal(err)
	}
	gap := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	wantOutput(t, out, "db", "behind", localMoment(covered), "10m ago", "2d ago", "7d", "nas", "at most 1.1 GB", "set by Kild", "5.0 GB", "next base backup", "The destination is full", "nas has 0 B free.",
		"Free space on it.", "A warning.", localMoment(gap)+" to "+localMoment(gap.Add(time.Hour)), "The archive was behind for too long.")

	out, _, err = runBackup(t, f, true, false, "pitr", "status", "db")
	if err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("%v, not one JSON document:\n%s", err, out)
	}
	wantOutput(t, out, `"slot_lost"`, `"behind"`)

	out, _, err = runBackup(t, f, false, false, "pitr", "status")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, out, "DATABASE", "behind", "5.0 GB")
	if strings.Contains(out, "cache") || strings.Contains(out, "uploads") {
		t.Errorf("not Postgres, but listed:\n%s", out)
	}
}

func TestPitrBaseWait(t *testing.T) {
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"POST " + pitrURL + "/base":          reply(map[string]any{"id": "bak_b", "resourceName": "db", "state": "queued", "createdAt": hoursAgo}),
		"GET /v1/backups/{id}":               reply(map[string]any{"id": "bak_b", "resourceName": "db", "state": "succeeded", "storedBytes": 3000000, "createdAt": hoursAgo}),
	})
	_, errOut, err := runBackup(t, f, false, false, "pitr", "base", "db", "--wait", "--poll", "1ms")
	if err != nil {
		t.Fatal(err)
	}
	wantOutput(t, errOut, "Base backup of db done", "3.0 MB")
}

func TestBackupRestoreTo(t *testing.T) {
	until := time.Now().Add(24 * time.Hour)
	f := newFakeKild(t, map[string]http.HandlerFunc{
		"GET /v1/environments/env_prod/view": pitrDB,
		"POST /v1/restores": reply(map[string]any{"id": "rst_1", "backupId": "bak_b", "targetEnvironmentId": "env_prod", "targetResourceName": "db", "state": "ready",
			"targetTime": "2026-12-21T13:02:00Z", "previewUntil": until}),
		"POST /v1/restores/{id}/swap": reply(map[string]any{"restore": map[string]any{"id": "rst_1", "state": "swapped"}, "changesetId": "chg_1"}),
	})
	_, errOut, err := runBackup(t, f, false, false, "restore", "db", "--to", "2026-12-21T14:02:00+01:00", "--archive", "pch_1")
	if err != nil {
		t.Fatal(err)
	}
	b := f.body(t, "POST /v1/restores")
	at, err := time.Parse(time.RFC3339, b["targetTime"].(string))
	if err != nil || !at.Equal(time.Date(2026, 12, 21, 13, 2, 0, 0, time.UTC)) {
		t.Errorf("targetTime %v", b["targetTime"])
	}
	if _, ok := b["backupId"]; ok || b["chainId"] != "pch_1" || b["sourceEnvironmentId"] != "env_prod" || b["sourceResourceId"] != "res_db" || b["targetEnvironmentId"] != nil {
		t.Errorf("body %v", b)
	}
	wantOutput(t, errOut, "2026-12-21 13:02:00 UTC", localMoment(until), "kild backup restores swap rst_1", "kild backup restores abort rst_1")
	if f.count("POST /v1/restores/{id}/swap") != 0 {
		t.Error("swapped without --swap")
	}

	if _, _, err := runBackup(t, f, false, true, "restore", "db", "--to", "5m ago", "--swap"); err != nil {
		t.Fatal(err)
	}
	if got := f.body(t, "POST /v1/restores/{id}/swap")["confirm"]; got != "db" {
		t.Errorf("swap confirm %v", got)
	}

	n := f.count("POST /v1/restores")
	_, _, err = runBackup(t, f, false, false, "restore", "bak_1", "--to", "5m ago")
	wantCLIError(t, err, "usage", "kild backup restore bak_1")
	_, _, err = runBackup(t, f, false, false, "restore", "db", "--to", "soon")
	wantCLIError(t, err, "bad_moment", "5m ago")
	if f.count("POST /v1/restores") != n {
		t.Error("a refused moment started a restore")
	}
}
