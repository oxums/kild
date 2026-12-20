package dbx

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// sqlLog is a Client that records statements and answers queries from a table.
type sqlLog struct {
	stmts   []string
	answers map[string][][]any // query prefix → rows
	fail    string             // a statement prefix that errors, echoing the statement
}

func (s *sqlLog) Objects(context.Context) ([]Object, error)              { return nil, nil }
func (s *sqlLog) Browse(context.Context, BrowseRequest) (*Result, error) { return nil, nil }
func (s *sqlLog) Close() error                                           { return nil }
func (s *sqlLog) Query(_ context.Context, text string, write bool) (*Result, error) {
	if s.fail != "" && strings.HasPrefix(text, s.fail) {
		return nil, errors.New("syntax error at or near: " + text)
	}
	if write {
		s.stmts = append(s.stmts, text)
		return &Result{}, nil
	}
	for p, rows := range s.answers {
		if strings.HasPrefix(text, p) {
			return &Result{Rows: rows}, nil
		}
	}
	return &Result{}, nil
}

// Edge case 13 (statements): Postgres alternates with a member role that
// acts as the base; MySQL 8.0.14+ keeps two passwords; older MySQL and
// MariaDB copy the base login's grants to a second login.
func TestEngineStrategy(t *testing.T) {
	for _, c := range []struct {
		engine  Engine
		version string
		admin   bool
		want    string
	}{
		{Postgres, "PostgreSQL 16.4", false, StrategyAlternate},
		{Postgres, "PostgreSQL 12.1", true, StrategySingle},
		{MySQL, "8.0.14", false, StrategyDual},
		{MySQL, "8.4.3", true, StrategyDual},
		{MySQL, "8.0.13", false, StrategyCopy},
		{MySQL, "5.7.44-log", true, StrategySingle},
		{MySQL, "10.11.6-MariaDB-1:10.11.6+maria~ubu2204", false, StrategyCopy},
		{MySQL, "11.4.2-MariaDB", true, StrategySingle},
		{Mongo, "7.0", false, ""},
	} {
		if got := RotationStrategy(c.engine, c.version, c.admin); got != c.want {
			t.Errorf("%s %s admin=%v: %q, want %q", c.engine, c.version, c.admin, got, c.want)
		}
	}

	ctx := context.Background()
	pg := &sqlLog{}
	if err := NewLoginRotator(pg, Postgres).Set(ctx, StrategyAlternate, "app", "app_kild", "pw1"); err != nil {
		t.Fatal(err)
	}
	if len(pg.stmts) != 3 || !strings.HasPrefix(pg.stmts[0], `CREATE ROLE "app_kild" WITH LOGIN PASSWORD 'SCRAM-SHA-256$4096:`) ||
		!strings.HasSuffix(pg.stmts[0], `' IN ROLE "app"`) || strings.Contains(strings.Join(pg.stmts, ""), "pw1") ||
		pg.stmts[1] != `GRANT "app" TO "app_kild"` || pg.stmts[2] != `ALTER ROLE "app_kild" SET role = 'app'` {
		t.Fatalf("postgres (the password goes as a SCRAM verifier, never in clear):\n%s", strings.Join(pg.stmts, "\n"))
	}
	// Checked against Python's hashlib.pbkdf2_hmac and hmac (RFC 5802 keys).
	if v, _ := scramVerifier("pencil", "abcdefghijklmnop"); v != "SCRAM-SHA-256$4096:YWJjZGVmZ2hpamtsbW5vcA==$j6GTBkglg39UfTqAJaZnrGNs120R15pdrpXjflJ82nc=:ftSBgFy4Uu0AIM2nwApDpfp98OR8gk16MGxqLMfFtag=" {
		t.Fatalf("verifier %s", v)
	}

	my := &sqlLog{answers: map[string][][]any{
		"SELECT Host FROM mysql.user": {{"%"}},
		"SHOW GRANTS FOR": {
			{"GRANT USAGE ON *.* TO `app`@`%` IDENTIFIED BY PASSWORD '*94BDCEBE19083CE2A1F959FD02F964C7AF4CFC29'"},
			{"GRANT SELECT, INSERT ON `app`.* TO `app`@`%` WITH GRANT OPTION"},
			{"GRANT `reader`@`%` TO `app`@`%`"},
		},
	}}
	if err := NewLoginRotator(my, MySQL).Set(ctx, StrategyCopy, "app", "app_kild", "pw2"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"CREATE USER IF NOT EXISTS 'app_kild'@'%' IDENTIFIED BY 'pw2'",
		"ALTER USER 'app_kild'@'%' IDENTIFIED BY 'pw2'",
		"GRANT USAGE ON *.* TO 'app_kild'@'%'",
		"GRANT SELECT, INSERT ON `app`.* TO 'app_kild'@'%' WITH GRANT OPTION",
		"GRANT `reader`@`%` TO 'app_kild'@'%'",
	}
	if !slices.Equal(my.stmts, want) {
		t.Fatalf("mysql copy:\n%s", strings.Join(my.stmts, "\n"))
	}

	dual := &sqlLog{answers: map[string][][]any{"SELECT Host FROM mysql.user": {{"%"}, {"localhost"}}}}
	r := NewLoginRotator(dual, MySQL)
	if err := r.Set(ctx, StrategyDual, "app", "app", "pw3"); err != nil {
		t.Fatal(err)
	}
	if err := r.Retire(ctx, StrategyDual, "app"); err != nil {
		t.Fatal(err)
	}
	want = []string{
		"ALTER USER 'app'@'%' IDENTIFIED BY 'pw3' RETAIN CURRENT PASSWORD",
		"ALTER USER 'app'@'localhost' IDENTIFIED BY 'pw3' RETAIN CURRENT PASSWORD",
		"ALTER USER 'app'@'%' DISCARD OLD PASSWORD",
		"ALTER USER 'app'@'localhost' DISCARD OLD PASSWORD",
	}
	if !slices.Equal(dual.stmts, want) {
		t.Fatalf("mysql dual:\n%s", strings.Join(dual.stmts, "\n"))
	}

	// A refused statement never carries the password into the error.
	bad := &sqlLog{fail: "ALTER ROLE"}
	err := NewLoginRotator(bad, Postgres).Set(ctx, StrategySingle, "postgres", "postgres", "s3cret-pw")
	if err == nil || strings.Contains(err.Error(), "s3cret-pw") {
		t.Fatalf("error %v", err)
	}

	// Names Kild will not put in SQL, and clone names that fit.
	for _, n := range []string{`app"; DROP ROLE x; --`, "", "a b", strings.Repeat("x", 64)} {
		if CheckLogin(Postgres, n) == nil {
			t.Errorf("login %q accepted", n)
		}
	}
	if got := CloneName(MySQL, strings.Repeat("u", 32), "_kild"); len(got) != 32 || !strings.HasSuffix(got, "_kild") {
		t.Fatalf("clone %q", got)
	}
	if _, ok := CopyGrant("GRANT SELECT ON *.* TO `other`@`%`", "app", "%", "app_kild"); ok {
		t.Fatal("copied another account's grant")
	}
}
