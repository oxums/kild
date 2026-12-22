package parity

import (
	"strings"
	"testing"
	"time"
)

// P4 point-in-time recovery (docs/33, D351) through the public API: on, rows,
// a restore to between two of them, a look at the copy, and off. The proof
// with kills, crashes and a blocked destination is `just test-pitr`.

type pitrStatus struct {
	State     string     `json:"state"`
	Enabled   bool       `json:"enabled"`
	Available bool       `json:"available"`
	WindowMs  int64      `json:"windowMs"`
	CoveredAt *time.Time `json:"coveredAt"`
	Earliest  *time.Time `json:"earliest"`
	Problem   any        `json:"problem"`
}

func TestBackupPitr(t *testing.T) {
	c := item(t, "backup.pitr")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", nil)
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
	path := "/v1/environments/" + p.Env + "/resources/" + db + "/pitr"
	var s pitrStatus
	c.ok(t, "GET", path, nil, &s)
	if s.Enabled || !s.Available || s.State != "off" {
		t.Fatalf("a new Postgres database: %s", toJSON(s))
	}
	c.ok(t, "PUT", path, map[string]any{"enabled": true, "windowMs": (24 * time.Hour).Milliseconds()}, &s)
	get := func() pitrStatus { c.ok(t, "GET", path, nil, &s); return s }
	eventually(t, func() string { return "never protected: " + toJSON(s) }, func() bool { return get().State == "protected" })
	if slots := psql("SELECT count(*) FROM pg_replication_slots WHERE active"); slots != "1" {
		t.Errorf("%s active replication slots while the archive runs", slots)
	}

	now := func() time.Time {
		at, err := time.Parse(time.RFC3339Nano, psql(`SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')`))
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	psql("CREATE TABLE orders (id int); INSERT INTO orders VALUES (1), (2)")
	good := now()
	psql("DELETE FROM orders")
	bad := now()
	eventually(t, func() string { return "the archive never reached " + bad.String() + ": " + toJSON(s) }, func() bool {
		get()
		return s.CoveredAt != nil && s.CoveredAt.After(bad)
	})

	restore := map[string]string{"sourceEnvironmentId": p.Env, "sourceResourceId": db, "targetEnvironmentId": p.Env}
	restore["targetTime"] = s.Earliest.Add(-time.Hour).Format(time.RFC3339Nano)
	if pr := c.fails(t, 422, "target_before_window", "POST", "/v1/restores", restore); !strings.Contains(pr.Detail, "earliest") {
		t.Errorf("a moment before the archive should name the first one that works: %q", pr.Detail)
	}
	restore["targetTime"] = good.Format(time.RFC3339Nano)
	var r struct {
		ID, State string
		Error     any
	}
	c.ok(t, "POST", "/v1/restores", restore, &r)
	eventually(t, func() string { return "restore " + r.ID + " never got ready; last " + toJSON(r) }, func() bool {
		c.ok(t, "GET", "/v1/restores/"+r.ID, nil, &r)
		return r.State == "ready" || r.State == "failed"
	})
	if r.State != "ready" {
		_, _, logBody, _ := c.raw("GET", "/v1/restores/"+r.ID+"/logs", nil)
		t.Fatalf("the restore failed: %s\nrun log:\n%s", toJSON(r.Error), logBody)
	}
	var rows struct{ Rows [][]any }
	c.ok(t, "POST", "/v1/restores/"+r.ID+"/database/query", map[string]string{"query": "SELECT count(*)::text FROM orders"}, &rows)
	if len(rows.Rows) != 1 || rows.Rows[0][0] != "2" {
		t.Errorf("the copy from before the DELETE holds %s orders, want 2", toJSON(rows.Rows))
	}
	if live := psql("SELECT count(*) FROM orders"); live != "0" {
		t.Errorf("the live database has %s orders: a restore must not touch it before the swap", live)
	}
	c.ok(t, "POST", "/v1/restores/"+r.ID+"/abort", nil, nil)

	c.ok(t, "PUT", path, map[string]any{"enabled": false}, &s)
	if s.Enabled || s.Earliest == nil {
		t.Errorf("after turning it off, what is archived must stay: %s", toJSON(s))
	}
	if slots := psql("SELECT count(*) FROM pg_replication_slots"); slots != "0" {
		t.Errorf("%s replication slots are left after turning it off", slots)
	}
}
