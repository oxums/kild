package pgupgrade

import (
	"slices"
	"strings"
	"testing"
)

func TestTagMajor(t *testing.T) {
	for img, want := range map[string]int{"postgres:17": 17, "postgres:17.2-alpine": 17, "postgres": 0, "postgres:latest": 0, "postgres:19rc1": 0, "pgvector/pgvector:pg17": 17, "pgvector/pgvector:0.8.0-pg17": 17,
		"timescale/timescaledb:2.19.0-pg17": 17, "timescale/timescaledb:latest-pg16": 16, "postgis/postgis:17-3.5": 17, "localhost:5000/postgres:16": 16, "localhost:5000/postgres": 0, "postgres:18@sha256:17": 18} {
		if got := tagMajor(img); got != want {
			t.Errorf("%s: %d, want %d", img, got, want)
		}
	}
}

func TestOlder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"0.8.0", "0.8.1", true}, {"0.10", "0.9", false}, {"1.6", "1.6", false}, {"3.5", "3.5.1", true}, {"", "1", true}, {"2.31", "2.41", true}} {
		if older(c.a, c.b) != c.want {
			t.Errorf("%s older than %s: %v", c.a, c.b, !c.want)
		}
	}
}

func live17() (*liveInfo, *probeInfo) {
	l := &liveInfo{Version: 170000, Super: "postgres", IsSuper: true, Conf: map[string]setting{"data_directory": {Value: "/d"}}, Ext: map[string]string{}, ExtIn: map[string][]string{}, Types: map[string]string{},
		LibcKind: "glibc", Libc: "2.36", DBs: []database{{Name: "postgres", Allow: true}, {Name: "template1", Allow: true}, {Name: "template0"}}}
	p := &probeInfo{Version: 190000, Settings: map[string]bool{"work_mem": true, "standard_conforming_strings": true}, Ext: map[string]string{}, Types: map[string]bool{"text": true}, LibcKind: "glibc", Libc: "2.36"}
	return l, p
}

// Everything the check can find, one after the other.
func TestJudge(t *testing.T) {
	roomy := room{Used: 1 << 30, Free: 1 << 40}
	codes := func(l *liveInfo, p *probeInfo, r room) []string {
		var out []string
		for _, f := range judge(l, p, r, l.major(), 19, need(MethodDump, r.Used, 0), func(string) []string { return nil }) {
			if f.What == "" || f.Why == "" || f.Fix == "" && f.Level != Info || f.Items == nil {
				t.Errorf("incomplete: %+v", f)
			}
			out = append(out, f.Level+" "+f.Code)
		}
		return out
	}
	if l, p := live17(); len(codes(l, p, roomy)) != 0 {
		t.Fatalf("a plain database: %v", codes(l, p, roomy))
	}
	for want, change := range map[string]func(l *liveInfo, p *probeInfo, r *room){
		"block too_old":               func(l *liveInfo, _ *probeInfo, _ *room) { l.Version = 110000 },
		"block not_superuser":         func(l *liveInfo, _ *probeInfo, _ *room) { l.IsSuper = false },
		"block is_replica":            func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"recovery", "true"}} },
		"block prepared_transactions": func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"prepared", "x", "app"}} },
		"block logical_slots":         func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"slot", "debezium", "logical"}} },
		"warn replicas":               func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"slot", "standby", "physical"}} },
		"block tablespaces":           func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"tablespace", "fast"}} },
		"block wal_elsewhere":         func(l *liveInfo, _ *probeInfo, _ *room) { l.WALLink = true },
		"block invalid_databases":     func(l *liveInfo, _ *probeInfo, _ *room) { l.DBs = append(l.DBs, database{Name: "x", Limit: -2}) },
		"block closed_databases":      func(l *liveInfo, _ *probeInfo, _ *room) { l.DBs = append(l.DBs, database{Name: "x", Quoted: "x"}) },
		"warn subscriptions":          func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"subscription", "app.s", "ALTER"}} },
		"warn invalid_indexes":        func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"badindex", "app.i"}} },
		"block disk_full":             func(_ *liveInfo, _ *probeInfo, r *room) { r.Free = 1 << 30 },
		"block extensions_missing":    func(l *liveInfo, _ *probeInfo, _ *room) { l.Ext["x"], l.ExtIn["x"] = "1", []string{"app"} },
		"block extensions_older":      func(l *liveInfo, p *probeInfo, _ *room) { l.Ext["x"], p.Ext["x"] = "1.2", "1.1" },
		"block timescaledb_version":   func(l *liveInfo, p *probeInfo, _ *room) { l.Ext[timescale], p.Ext[timescale] = "2.1", "2.2" },
		"block libraries_missing":     func(_ *liveInfo, p *probeInfo, _ *room) { p.NoLibs = []string{"pg_cron"} },
		"warn settings_dropped": func(l *liveInfo, _ *probeInfo, _ *room) {
			l.Conf["gone"] = setting{"1", "configuration file", "/d/postgresql.conf"}
		},
		"block settings_removed":      func(l *liveInfo, _ *probeInfo, _ *room) { l.Conf["gone"] = setting{"1", "command line", ""} },
		"block role_settings_removed": func(l *liveInfo, _ *probeInfo, _ *room) { l.lines = []line{{"roleconf", "gone", "ALTER ROLE", "1"}} },
		"block types_removed":         func(l *liveInfo, _ *probeInfo, _ *room) { l.Types["abstime"] = "app.t.c" },
		"block locale_missing":        func(_ *liveInfo, p *probeInfo, _ *room) { p.NoLocales = []string{"app (de_DE)"} },
		"info text_sorts_differently": func(_ *liveInfo, p *probeInfo, _ *room) { p.Libc = "2.41" },
	} {
		l, p := live17()
		r := roomy
		change(l, p, &r)
		if got := codes(l, p, r); !slices.Equal(got, []string{want}) {
			t.Errorf("%v, want %s", got, want)
		}
	}
	// A slot of core/pitr is Kild's own: it is made again.
	l, p := live17()
	l.lines = []line{{"slot", "kild_pitr_1", "physical"}}
	if got := codes(l, p, roomy); len(got) != 0 {
		t.Error(got)
	}
	// 19 has no other strings than standard ones.
	l.lines = []line{{"roleconf", "standard_conforming_strings", "ALTER", "off"}}
	if got := codes(l, p, roomy); !slices.Equal(got, []string{"block role_settings_removed"}) {
		t.Error(got)
	}
	// A volume with a limit that can't grow for a while.
	l, p = live17()
	if got := codes(l, p, room{Used: 1 << 30, Free: 1 << 40, Limit: 2 << 30, Enforced: true}); !slices.Equal(got, []string{"block disk_full"}) {
		t.Error(got)
	}
}

func TestPickMethod(t *testing.T) {
	const big, small, limit = 30 << 30, 1 << 30, 20 << 30
	l, p := live17()
	alpine := *p
	alpine.LibcKind = "musl"
	stale := *p
	stale.Libc = "2.31"
	ts := *l
	ts.Ext = map[string]string{timescale: "2.1"}
	for _, c := range []struct {
		name    string
		want    string
		l       *liveInfo
		p       *probeInfo
		used    int64
		method  string
		blocked bool
	}{
		{"small", "", l, p, small, MethodDump, false},
		{"large", "", l, p, big, MethodLink, false},
		{"large, other libc", "", l, &alpine, big, MethodDump, false},
		{"large, older libc", "", l, &stale, big, MethodDump, false},
		{"chosen", MethodLink, l, p, small, MethodLink, false},
		{"chosen, impossible", MethodLink, l, &alpine, small, MethodLink, true},
		{"timescale", "", &ts, p, small, MethodLink, false},
		{"timescale by dump", MethodDump, &ts, p, small, MethodDump, true},
		{"timescale, other libc", "", &ts, &alpine, small, MethodLink, true},
		{"before the image was seen", "", l, nil, big, MethodLink, false},
	} {
		m, _, no := pickMethod(c.want, c.l, c.p, c.used, limit)
		if m != c.method || (no != nil) != c.blocked {
			t.Errorf("%s: %s, %+v", c.name, m, no)
		}
	}
	l.lines = []line{{"textpart", "app.events"}} // rows may belong into another partition now
	p.Libc = "2.41"
	if m, why, _ := pickMethod("", l, p, big, limit); m != MethodDump || !strings.Contains(why, "app.events") {
		t.Errorf("partitioned by text: %s, %s", m, why)
	}
}

func TestInitArgs(t *testing.T) {
	l := &liveInfo{Conf: map[string]setting{"wal_segment_size": {Value: "67108864"}, "data_checksums": {Value: "off"}}, DBs: []database{{Name: "app"}, {Name: "template0", Encoding: "UTF8", Collate: "C", Ctype: "C", Provider: "i", Locale: "de"}}}
	got := strings.Join(initArgs(l, 18, MethodLink), " ")
	if got != "--encoding=UTF8 --lc-collate=C --lc-ctype=C --locale-provider=icu --icu-locale=de --wal-segsize=64 --no-data-checksums" {
		t.Error(got)
	}
	// A dump writes every page again, so it takes the new default. Older versions don't know the switch.
	for _, x := range []string{strings.Join(initArgs(l, 18, MethodDump), " "), strings.Join(initArgs(l, 17, MethodLink), " ")} {
		if strings.Contains(x, "checksums") {
			t.Error(x)
		}
	}
	l.Conf["data_checksums"] = setting{Value: "on"}
	if x := initArgs(l, 17, MethodLink); !slices.Contains(x, "--data-checksums") {
		t.Error(x)
	}
}

func TestCarried(t *testing.T) {
	p := &probeInfo{Version: 190000, Settings: map[string]bool{"work_mem": true, "search_path": true, "data_directory": true}}
	rows := []line{{"conf", "/d/postgresql.conf", "work_mem", "1MB"}, {"conf", "/d/postgresql.conf", "work_mem", "2MB"}, {"conf", "/d/postgresql.conf", "data_directory", "/d"},
		{"conf", "/d/postgresql.conf", "gone", "1"}, {"conf", "/d/postgresql.conf", "my.note", `it's a \ here`}, {"conf", "/d/postgresql.auto.conf", "search_path", "app"}}
	text, dropped := carried(rows, p, false)
	if text != "my.note = 'it''s a \\\\ here'\nwork_mem = '2MB'\n" || !slices.Equal(dropped, []string{"gone"}) {
		t.Errorf("%q, dropped %v", text, dropped)
	}
	if text, _ = carried(rows, p, true); text != "search_path = 'app'\n" {
		t.Errorf("%q", text)
	}
}

func TestScrub(t *testing.T) {
	for _, in := range []string{
		"pg_restore: error: could not execute query: ERROR:  no\nCommand was: ALTER ROLE app WITH PASSWORD 'hunter2-pw';\n more hunter2-pw\n",
		"psql:<stdin>:4: ERROR:  syntax error\nLINE 1: ALTER ROLE app PASSWORD 'hunter2-pw';\n                 ^ hunter2-pw",
		"ERROR: STATEMENT: CREATE USER MAPPING OPTIONS (password 'hunter2-pw')",
		"connection string password=hunter2-pw failed",
		"role app has SCRAM-SHA-256$4096:hunter2-pw",
		"x PASSWORD 'it''s hunter2-pw' y",
	} {
		if out := scrub(in); strings.Contains(out, "hunter2") {
			t.Errorf("%q\nbecame\n%q", in, out)
		}
	}
	if got := scrub("Command was: secret\npg_restore: error: next"); got != "pg_restore: error: next" {
		t.Errorf("what comes after is hidden too: %q", got)
	}
}

func TestCompare(t *testing.T) {
	f := func(ls ...line) facts { x := facts{}; x.add("app", ls); return x }
	a := f(line{"rows", "public.t", "5", "99"}, line{"sequence", "public.s", "7 true"}, line{"role", "app", "f md5secret"}, line{"rows", "public.big", "9", ""})
	if c := compare(a, a); len(c.Differences) != 0 || c.Tables != 2 || c.Rows != 14 || c.Sequences != 1 || c.Hashed != 1 {
		t.Fatalf("%+v", c)
	}
	b := f(line{"rows", "public.t", "5", "98"}, line{"sequence", "public.s", "6 true"}, line{"role", "app", "f md5other"}, line{"rows", "public.big", "9", "1"}, line{"extension", "x", ""})
	c := compare(a, b)
	all := strings.Join(c.Differences, "\n")
	if len(c.Differences) != 4 || strings.Contains(all, "secret") {
		t.Fatal(all)
	}
	for _, w := range []string{"not the same contents", `"7 true" before, "6 true" after`, "its password are different", "was not there"} {
		if !strings.Contains(all, w) {
			t.Errorf("%q is not in %s", w, all)
		}
	}
	many := facts{}
	for i := range 80 {
		many.add("app", []line{{"schema", strings.Repeat("x", i+1)}})
	}
	if c := compare(many, facts{}); len(c.Differences) != maxDifferences || c.Differences[maxDifferences-1] != "and 31 more" {
		t.Errorf("%d, %q", len(c.Differences), c.Differences[len(c.Differences)-1])
	}
}
