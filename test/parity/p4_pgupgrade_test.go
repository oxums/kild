package parity

import (
	"strings"
	"testing"
)

// P4 guided Postgres upgrades (docs/33, D364) through the public API: a
// rehearsal that leaves the live database alone, the upgrade, a warning before
// going back, and back. Every pair of versions, Alpine and extensions are
// `just test-pgupgrade`.

type upgradeRun struct {
	ID, State, Method string
	EstimateMs        int64
	Error             any
	CanRevert         bool
}

type upgradeState struct {
	Phase          string
	Major          int
	Rehearsal, Run *upgradeRun
	Writes         *struct {
		Known bool
		Rows  int64
	}
}

func TestBackupPgUpgrade(t *testing.T) {
	c := item(t, "backup.pgupgrade")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", map[string]string{"VERSION": "16"})
	psql := func(sql string) string {
		t.Helper()
		var out struct {
			ExitCode       int
			Stdout, Stderr string
		}
		c.ok(t, "POST", "/v1/resources/"+db+"/exec", map[string]string{"command": `psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "` + sql + `"`}, &out)
		if out.ExitCode != 0 {
			t.Fatalf("psql: exit code %d: %s", out.ExitCode, out.Stderr)
		}
		return strings.TrimSpace(out.Stdout)
	}
	path := "/v1/databases/" + db + "/upgrade"
	var s upgradeState
	act := func(body map[string]any) { t.Helper(); c.ok(t, "POST", path, body, nil) }
	until := func(phase string) {
		t.Helper()
		eventually(t, func() string { return "never " + phase + ": " + toJSON(s) }, func() bool {
			c.ok(t, "GET", path+"?writes=true", nil, &s)
			return s.Phase == phase || s.Phase == "failed"
		})
		if s.Phase == phase {
			return
		}
		for _, r := range []*upgradeRun{s.Rehearsal, s.Run} {
			if r != nil && r.State == "failed" {
				_, _, log, _ := c.raw("GET", "/v1/restores/"+r.ID+"/logs", nil)
				t.Logf("%s:\n%s", r.ID, log)
			}
		}
		t.Fatalf("it failed: %s", toJSON(s))
	}
	psql("CREATE TABLE orders (id serial PRIMARY KEY, note text); INSERT INTO orders (note) SELECT 'n' || g FROM generate_series(1, 100) g")

	c.fails(t, 409, "not_rehearsed", "POST", path, map[string]any{"action": "run", "confirm": "db"})
	c.fails(t, 422, "pg_downgrade", "POST", path, map[string]any{"action": "plan", "image": "postgres:15"})
	act(map[string]any{"action": "rehearse", "image": "postgres:18"})
	psql("INSERT INTO orders (note) VALUES ('while it rehearses')")
	until("rehearsed")
	if s.Rehearsal.EstimateMs <= 0 || psql("SHOW server_version_num")[:2] != "16" || psql("SELECT count(*) FROM orders") != "101" {
		t.Fatalf("after a rehearsal: %s", toJSON(s))
	}

	c.fails(t, 428, "confirm_mismatch", "POST", path, map[string]any{"action": "run"})
	act(map[string]any{"action": "run", "confirm": "db"})
	until("upgraded")
	if v, n := psql("SHOW server_version_num"), psql("SELECT count(*) FROM orders"); v[:2] != "18" || n != "101" {
		t.Fatalf("Postgres %s with %s orders, want 18 with 101", v, n)
	}
	psql("INSERT INTO orders (note) VALUES ('new'), ('newer')")
	if id := psql("SELECT max(id) FROM orders"); id != "103" {
		t.Errorf("the newest order is %s, want 103: the sequence did not come along", id)
	}

	eventually(t, func() string { return "the new rows are not counted: " + toJSON(s) }, func() bool {
		c.ok(t, "GET", path+"?writes=true", nil, &s)
		return s.Writes != nil && s.Writes.Known && s.Writes.Rows >= 2
	})
	if pr := c.fails(t, 428, "confirm_mismatch", "POST", path, map[string]any{"action": "revert"}); !strings.Contains(pr.Detail, "would be missing") {
		t.Errorf("going back does not say what is lost: %q", pr.Detail)
	}
	act(map[string]any{"action": "revert", "confirm": "db"})
	eventually(t, func() string { return "never back: " + toJSON(s) }, func() bool {
		c.ok(t, "GET", path, nil, &s)
		return s.Phase != "reverting"
	})
	if v, n := psql("SHOW server_version_num"), psql("SELECT count(*) FROM orders"); v[:2] != "16" || n != "101" {
		t.Fatalf("Postgres %s with %s orders after going back, want 16 with 101", v, n)
	}
}
