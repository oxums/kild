package parity

import (
	"strings"
	"testing"
	"time"
)

// P4 Postgres high availability (docs/33, D360) through the public API, on the
// one machine there is: the honest label, the conversion, a switchover and the
// way back. Primaries that are killed under load are `just test-pgha`.

type haState struct {
	Group         bool
	Level, Health string
	Headline      string
	Primary       string
	WriteAddress  string
	Offer         *struct{ Level string }
	Members       []struct{ ID, Name, Role, State string }
	Op            any
	Last          *struct{ Error any }
}

func TestDataPgHA(t *testing.T) {
	c := item(t, "data.pgha")
	p := newProject(t, c)
	db := p.quickAdd(t, "postgres", "db", map[string]string{"VERSION": "17"})
	path := "/v1/databases/" + db + "/ha"
	var s haState
	c.ok(t, "GET", path, nil, &s)
	if s.Group || s.Offer == nil {
		t.Fatalf("a single Postgres: %s", toJSON(s))
	}
	if s.Offer.Level != "process" {
		t.Skipf("this server has several machines (level %q); this test is for one", s.Offer.Level)
	}
	sqlOn := func(id, sql string) string {
		t.Helper()
		var out struct {
			ExitCode       int
			Stdout, Stderr string
		}
		c.ok(t, "POST", "/v1/resources/"+id+"/exec", map[string]string{"command": `PGPASSWORD="$POSTGRES_PASSWORD" psql -X -qAt -v ON_ERROR_STOP=1 -h db.internal -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "` + sql + `"`}, &out)
		if out.ExitCode != 0 {
			t.Fatalf("psql: exit code %d: %s", out.ExitCode, out.Stderr)
		}
		return strings.TrimSpace(out.Stdout)
	}
	psql := func(sql string) string { t.Helper(); return sqlOn(db, sql) }
	psql("CREATE TABLE orders (id serial PRIMARY KEY); INSERT INTO orders SELECT FROM generate_series(1, 100)")

	var act struct {
		Plan struct {
			Level    string
			Findings []struct {
				Code, Fix string
				Blocks    bool
			}
		}
	}
	missing := func() (fix string) {
		c.ok(t, "POST", path, map[string]any{"action": "plan"}, &act)
		for _, f := range act.Plan.Findings {
			if f.Code == "image_missing" {
				return f.Fix
			}
			if f.Blocks {
				t.Fatalf("something is in the way: %s", toJSON(act.Plan))
			}
		}
		return ""
	}
	// A slow download is not a missing image: the plan says so and is asked again.
	fix := missing()
	for end := time.Now().Add(5 * time.Minute); strings.Contains(toJSON(act.Plan), "image_unchecked") && time.Now().Before(end); time.Sleep(5 * time.Second) {
		fix = missing()
	}
	if act.Plan.Level != "process" {
		t.Errorf("one machine is called %q", act.Plan.Level)
	}
	if pr := c.fails(t, 428, "confirm_mismatch", "POST", path, map[string]any{"action": "convert"}); !strings.Contains(pr.Detail, "restarts once") {
		t.Errorf("it does not say what happens: %q", pr.Detail)
	}
	until := func(group bool) {
		t.Helper()
		eventually(t, func() string { return "it never ends: " + toJSON(s) }, func() bool {
			c.ok(t, "GET", path, nil, &s)
			return s.Op == nil && s.Last != nil
		})
		if s.Last.Error != nil || s.Group != group {
			t.Fatalf("it did not work: %s", toJSON(s))
		}
	}
	if fix != "" { // the image is not published yet: nothing may be stopped for that
		if !strings.Contains(fix, "docker build") {
			t.Errorf("the way to an image is not named: %q", fix)
		}
		before := p.deployments(t, db)[0].ID
		c.ok(t, "POST", path, map[string]any{"action": "convert", "confirm": "db"}, nil)
		eventually(t, func() string { return "it never ends: " + toJSON(s) }, func() bool {
			c.ok(t, "GET", path, nil, &s)
			return s.Op == nil && s.Last != nil
		})
		if s.Group || s.Last.Error == nil || p.deployments(t, db)[0].ID != before || psql("SELECT count(*) FROM orders") != "100" {
			t.Fatalf("without an image: %s", toJSON(s))
		}
		t.Skip("the group's image can't be started here. Build it (just build-postgres-ha 17) and name it: kild config set pgha.image kild-postgres-ha:{major}")
	}

	c.ok(t, "POST", path, map[string]any{"action": "convert", "confirm": "db"}, nil)
	until(true)
	healthy := func() {
		t.Helper()
		eventually(t, func() string { return "never healthy: " + toJSON(s) }, func() bool { c.ok(t, "GET", path, nil, &s); return s.Health == "ok" })
	}
	healthy()
	if s.Level != "process" || s.WriteAddress != "db.internal:5432" || s.Primary != db || len(s.Members) != 2 {
		t.Fatalf("the group: %s", toJSON(s))
	}
	psql("INSERT INTO orders DEFAULT VALUES")
	other := s.Members[1].ID
	c.fails(t, 409, "part_of_group", "POST", "/v1/resources/"+other+"/pause", nil)

	c.ok(t, "POST", path, map[string]any{"action": "switchover", "confirm": "db"}, nil)
	until(true)
	healthy()
	if s.Primary != other || sqlOn(other, "SELECT pg_is_in_recovery()") != "f" || psql("SELECT count(*) FROM orders") != "101" {
		t.Fatalf("after switching over: %s", toJSON(s))
	}
	psql("INSERT INTO orders DEFAULT VALUES")

	c.fails(t, 428, "confirm_mismatch", "POST", path, map[string]any{"action": "revert"})
	c.ok(t, "POST", path, map[string]any{"action": "revert", "confirm": "db"}, nil)
	until(false)
	if n := psql("SELECT count(*) FROM orders"); n != "102" {
		t.Fatalf("%s orders after going back, want 102", n)
	}
}
