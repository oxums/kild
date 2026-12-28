package layers

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return t0.Add(-d) }

const day = 24 * time.Hour

func table(t *testing.T, more map[string][]string) Table {
	t.Helper()
	k, err := NewTable(more)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKinds(t *testing.T) {
	k := table(t, map[string][]string{"system": {"nix-env  -i"}, "app": {"npm install --prefix tools"}})
	for _, c := range []struct {
		typ, desc string
		want      Kind
		label     string
	}{
		{"regular", "pulled from docker.io/library/node:24-slim@sha256:abc", Base, "node:24-slim"},
		{"regular", "pulled from ghcr.io/railwayapp/railpack-builder:latest@sha256:abc", Base, "ghcr.io/railwayapp/railpack-builder:latest"},
		{"regular", "mount / from exec /bin/sh -c apt-get update && apt-get install -y curl", System, "apt-get update && apt-get install -y curl"},
		{"regular", "mount / from exec /bin/bash -o pipefail -c npm ci", Deps, "npm ci"},
		{"regular", "mount / from exec sh -c 'bun install --frozen-lockfile'", Deps, "bun install --frozen-lockfile"},
		{"regular", "mount / from exec /bin/sh -c npm init -y", App, "npm init -y"}, // not "npm i"
		{"regular", "mount / from exec /bin/sh -c ./myapt install x", App, "./myapt install x"},
		{"regular", "mount / from exec /bin/sh -c nix-env -i hello", System, "nix-env -i hello"},
		{"regular", "mount / from exec /bin/sh -c npm install --prefix tools", App, "npm install --prefix tools"}, // the setting wins
		{"regular", "mount / from exec /bin/sh -c make", App, "make"},
		{"regular", "[stage-0 4/7] COPY package.json ./", App, "COPY package.json ./"},
		{"exec.cachemount", "cached mount /app/.next/cache from exec /bin/sh -c npm run build", Folder, ".next/cache"},
		{"exec.cachemount", "cached mount /root/.npm from exec /bin/sh -c npm ci", Folder, "root/.npm"},
		{"source.local", "local source for context", Source, "Build context"},
		{"source.local", "local source for dockerfile", Source, "Dockerfile"},
		{"source.git.checkout", "git snapshot for https://example.com/a.git#main", Source, "git checkout"},
		{"frontend", "pulled from docker.io/docker/dockerfile:1@sha256:abc", Own, "FROM docker/dockerfile:1"},
		{"internal", "", Own, "BuildKit"},
	} {
		if got := k.Of(c.typ, c.desc); got != c.want {
			t.Errorf("%s: %s, want %s", c.desc, got, c.want)
		}
		if got := Label(c.want, c.desc); got != c.label {
			t.Errorf("%s: label %q, want %q", c.desc, got, c.label)
		}
	}
	for _, bad := range []string{`{"base": ["x"]}`, `[]`, `{`} {
		if CheckTable(bad) == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

func TestStepMeetsRecord(t *testing.T) {
	for step, record := range map[string]string{
		"[stage-0 5/7] RUN --mount=type=cache,target=/root/.npm --network=none npm ci": "mount / from exec /bin/sh -c npm ci",
		"[build 2/3] RUN apt-get update &&   apt-get install -y git":                   "mount / from exec /bin/sh -c apt-get update &&   apt-get install -y git",
		"[stage-0 2/7] COPY . .": "[stage-0 2/7] COPY . .",
		"[stage-0 1/7] FROM docker.io/library/alpine:3.20@sha256:abc": "pulled from docker.io/library/alpine:3.20@sha256:abc",
		"[linux/arm64 build 4/7] RUN make":                            "mount / from exec /bin/sh -c make",
		`sh -c 'npm run build'`:                                       `mount / from exec sh -c 'npm run build'`,
	} {
		if a, b := Parse(step).Command, Parse(record).Command; a != b || a == "" {
			t.Errorf("%q and %q do not meet: %q, %q", step, record, a, b)
		}
	}
	if f := Parse("[a 1/2] RUN --mount=type=cache,target=/x --mount=type=secret,id=k,target=/y make").Folders; !slices.Equal(f, []string{"/x"}) {
		t.Errorf("folders %v", f)
	}
}

func rec(id string, size int64, unused time.Duration, desc string, parents ...string) Record {
	return Record{ID: id, Size: size, Created: ago(unused + time.Hour), LastUsed: ago(unused), Type: "regular", Description: "mount / from exec /bin/sh -c " + desc, Parents: parents}
}

func by(r Record, os ...Owner) Record {
	for _, o := range os {
		r.Owners = append(r.Owners, Use{Owner: o, At: r.LastUsed})
	}
	return r
}

func sweep(p *Policy, sets ...*Set) string {
	var out []string
	for _, ls := range Sweep(p, sets, t0) {
		out = append(out, ids(ls))
	}
	return strings.Join(out, " / ")
}

func ids(ls []*Layer) string {
	var out []string
	for _, l := range ls {
		out = append(out, l.ID)
	}
	return strings.Join(out, " ")
}

const (
	webA = Owner("shop/prod/web")
	webB = Owner("api/prod/web")
)

func TestJoin(t *testing.T) {
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	r := func(id string, used int, desc string, parents ...string) Record {
		return Record{ID: id, Created: at(-100), LastUsed: at(used), Description: "mount / from exec /bin/sh -c " + desc, Parents: parents}
	}
	owners := func(rs []Record) string {
		var out []string
		for _, r := range rs {
			var os []string
			for _, u := range r.Owners {
				os = append(os, u.Owner.Project())
			}
			slices.Sort(os)
			out = append(out, r.ID+":"+strings.Join(os, "+"))
		}
		return strings.Join(out, " ")
	}
	a := Build{ID: "1", Owner: webA, Start: at(0), End: at(10), Steps: []string{"[1/2] RUN npm ci", "[2/2] RUN make shop"}}
	b := Build{ID: "2", Owner: webB, Start: at(20), End: at(30), Steps: []string{"[1/2] RUN npm ci", "[2/2] RUN make api"}}

	// The same commands on the same base, one build after the other. A build that
	// reused everything touches its last layer only.
	rs := []Record{r("base", -50, "x"), r("ciA", -50, "npm ci", "base"), r("topA", 5, "make shop", "ciA"), r("ciB", 21, "npm ci", "base"), r("topB", 25, "make api", "ciB"), r("old", -50, "npm ci")}
	Join(rs, nil, []Build{a, b}, 10)
	if got := owners(rs); got != "base:api+shop ciA:shop topA:shop ciB:api topB:api old:" {
		t.Error("alone:", got)
	}
	// At the same time: only a command one of them has tells.
	b.Start, b.End = at(3), at(12)
	rs = []Record{r("ciA", 4, "npm ci"), r("ciB", 5, "npm ci"), r("topA", 6, "make shop", "ciA"), r("topB", 7, "make api")}
	Join(rs, nil, []Build{a, b}, 10)
	if got := owners(rs); got != "ciA:shop ciB: topA:shop topB:api" {
		t.Error("overlapping:", got)
	}
	// One of them still runs, and its steps are not known: nobody is named, and once it ended they are.
	b.End = time.Time{}
	rs = []Record{r("topA", 6, "make shop")}
	Join(rs, nil, []Build{a, b}, 10)
	if got := owners(rs); got != "topA:" {
		t.Error("running:", got)
	}
	// What was found before stays, and running it again changes nothing.
	known := map[string][]Use{"topA": {{Owner: webB, Build: "0", At: at(-9)}}}
	for range 2 {
		Join(rs, known, []Build{a}, 10)
		if got := owners(rs); got != "topA:api+shop" {
			t.Error("again:", got)
		}
		known["topA"] = rs[0].Owners
	}
	// Two builds of one service overlap: still that service.
	a2 := a
	a2.ID, a2.Start = "3", at(2)
	rs = []Record{r("ciA", 4, "npm ci")}
	Join(rs, nil, []Build{a, a2}, 10)
	if got := owners(rs); got != "ciA:shop" {
		t.Error("same service:", got)
	}
}

func TestPlan(t *testing.T) {
	busy := rec("busy", 1, 40*day, "make x", "base")
	busy.InUse = true
	rs := []Record{
		rec("base", 100, 60*day, "FROM"), by(rec("deps", 50, 60*day, "npm ci", "base"), webA), by(rec("app", 10, 40*day, "make", "deps"), webA),
		busy, by(rec("pin", 5, 50*day, "cargo fetch"), webA), rec("free", 7, 90*day, "echo"), rec("new", 3, time.Hour, "echo 2"),
	}
	s := NewSet("m", rs, table(t, nil), t0)
	if u := s.Get("base").Used; !u.Equal(ago(40 * day)) {
		t.Errorf("what is used by a layer on top is used: %s", u)
	}
	p := &Policy{Rules: []Rule{{ID: "p", Never: true, Service: "web", Step: "cargo fetch"}}}
	plan := s.Plan(p, false, func(l *Layer) bool { return l.Used.Before(ago(30 * day)) })
	if got := ids(plan.Go); got != "free app deps" {
		t.Error("goes:", got)
	}
	if plan.Bytes() != 67 {
		t.Error("frees", plan.Bytes())
	}
	var why []string
	for _, st := range plan.Stay {
		why = append(why, st.Layer.ID+"="+st.Why)
	}
	slices.Sort(why)
	if got := strings.Join(why, " "); got != "base=busy busy=busy pin=rule" {
		t.Error("stays:", got)
	}
	// One layer: what stands on it goes too, or it stays.
	one := func(l *Layer) bool { return l.ID == "deps" }
	if got := ids(func() []*Layer { p := s.Plan(p, true, one); return p.Go }()); got != "app deps" {
		t.Error("with above:", got)
	}
	if pl := s.Plan(p, false, one); len(pl.Go) != 0 || pl.Stay[0].Why != StayBelow {
		t.Error("without above it must stay")
	}
}

func TestSweep(t *testing.T) {
	folder := func(id string, size int64, unused time.Duration, o Owner) Record {
		r := by(rec(id, size, unused, ""), o)
		r.Type, r.Description = "exec.cachemount", "cached mount /"+id+" from exec /bin/sh -c x"
		return r
	}
	rs := []Record{
		by(rec("deps1", 10, 5*day, "npm ci --a"), webA), by(rec("deps2", 10, 4*day, "npm ci --b"), webA), by(rec("depsB", 10, 9*day, "npm ci"), webB),
		by(rec("app", 5, 3*day, "make"), webA), by(rec("prev", 5, 3*day, "make"), webA+"/p"), folder("f1", 40, 50*day, webB), rec("nobody", 1, 31*day, "x"),
		by(rec("both", 2, 3*day, "make both"), webA, webB),
	}
	s := NewSet("m", rs, table(t, nil), t0)
	for _, c := range []struct {
		name string
		p    Policy
		want string
	}{
		{"nothing set", Policy{}, ""},
		{"everything else", Policy{MaxAge: 30 * day}, "f1 nobody"},
		{"never wins", Policy{MaxAge: 30 * day, Rules: []Rule{{ID: "a", Never: true, Kind: Folder, Project: "api"}}}, "nobody"},
		{"first rule counts", Policy{Rules: []Rule{{ID: "a", Kind: Deps, Hours: 24 * 365}, {ID: "b", Hours: 24}}}, "f1 nobody app prev both"},
		{"previews", Policy{Rules: []Rule{{ID: "a", Previews: true, Hours: 24}}}, "prev"},
		{"another project keeps a shared layer", Policy{Rules: []Rule{{ID: "a", Project: "shop", Kind: App, Hours: 24}}}, "app prev"},
		{"up to, per project", Policy{Rules: []Rule{{ID: "a", Kind: Deps, MaxBytes: 10, PerProject: true}}}, "deps1"},
		{"up to, together", Policy{Rules: []Rule{{ID: "a", Kind: Deps, MaxBytes: 10}}}, "depsB deps1"},
		{"a kind's limit", Policy{Limits: []Limit{{Kind: Deps, Bytes: 20}}}, "depsB"},
		{"a project's limit leaves shared ones", Policy{Limits: []Limit{{Project: "shop", Kind: App, Bytes: 1}}}, "app prev"},
		{"whole cache", Policy{MaxBytes: 40}, "f1 nobody depsB"},
		{"other machine", Policy{Rules: []Rule{{ID: "a", Machine: "x", Hours: 1}}}, ""},
	} {
		if got := sweep(&c.p, s); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Layers stand on each other: a service whose lock file changes every five days,
// ten times 1000 of dependencies with a small step on each.
func TestSweepTakesWhatStandsOnALayer(t *testing.T) {
	base := by(rec("base", 100, 0, "x"), webA)
	base.Description = "pulled from docker.io/library/node:22"
	rs := []Record{base}
	for i := range 10 {
		n, unused := fmt.Sprint(i), time.Duration(i)*5*day
		rs = append(rs, by(rec("d"+n, 1000, unused, "npm ci", "base"), webA), by(rec("a"+n, 1, unused, "make", "d"+n), webA))
	}
	s := NewSet("m", rs, table(t, nil), t0)
	pin := Rule{ID: "pin", Never: true, Project: "shop", Service: "web", Step: "make"}
	for _, c := range []struct {
		name string
		p    Policy
		want string
	}{
		{"an age for dependencies", Policy{MaxAge: 60 * day, Rules: []Rule{{ID: "a", Kind: Deps, Hours: 40 * 24}}}, "a9 d9 a8 d8"},
		{"a longer rule for what stands on them", Policy{MaxAge: 60 * day, Rules: []Rule{{ID: "a", Kind: Deps, Hours: 40 * 24}, {ID: "b", Kind: App, Hours: 42 * 24}}}, "a9 d9"},
		{"a limit for dependencies", Policy{MaxAge: 60 * day, Limits: []Limit{{Kind: Deps, Bytes: 8000}}}, "a9 d9 a8 d8"},
		{"a rule with a limit", Policy{MaxAge: 60 * day, Rules: []Rule{{ID: "a", Kind: Deps, MaxBytes: 8000, PerProject: true}}}, "a9 d9 a8 d8"},
		{"all together, from the top", Policy{MaxAge: 60 * day, MaxBytes: 9109}, "a9 d9"},
		{"a pin on top keeps what is below", Policy{Rules: []Rule{pin}, Limits: []Limit{{Kind: Deps, Bytes: 1}}}, "a9 d9 a8 d8 a7 d7 a6 d6 a5 d5 a4 d4 a3 d3 a2 d2 a1 d1"},
		{"the base image itself", Policy{MaxAge: 60 * day, Limits: []Limit{{Kind: Base, Bytes: 1}}}, "a0 d0 a1 d1 a2 d2 a3 d3 a4 d4 a5 d5 a6 d6 a7 d7 a8 d8 a9 d9 base"},
	} {
		if got := sweep(&c.p, s); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// The screens show the same day the sweep keeps to.
	p := Policy{MaxAge: 60 * day, Rules: []Rule{{ID: "a", Kind: Deps, Hours: 40 * 24}}}
	if v := p.Judge(s)[s.byID["a9"]]; !v.Goes.Equal(ago(5*day)) || !v.Expires.Equal(ago(-15*day)) {
		t.Errorf("a9 goes %s", v.Goes)
	}
	p.Rules = []Rule{pin}
	if v := p.Judge(s)[s.byID["d0"]]; !v.Goes.IsZero() {
		t.Errorf("below a pin: %s", v.Goes)
	}
	// A project's age is no rule somebody made for a layer.
	p.Rules = []Rule{{ID: "a", Kind: Deps, Hours: 40 * 24}, {ID: "age", Project: "shop", Hours: 90 * 24, Rest: true}}
	if got := sweep(&p, s); got != "a9 d9 a8 d8" {
		t.Errorf("with a project's age: %q", got)
	}
}

// Limits are for a machine, however many caches it has.
func TestSweepOfAMachine(t *testing.T) {
	set := func(machine, id string, unused time.Duration) *Set {
		s := NewSet(machine, []Record{by(rec(id+"1", 10, unused+2*day, "npm ci"), webA), by(rec(id+"2", 10, unused, "npm ci 2"), webA)}, table(t, nil), t0)
		s.Limit = 10
		return s
	}
	sets := []*Set{set("m", "a", day), set("m", "b", 2*day), set("n", "c", 9*day)}
	for _, c := range []struct {
		name string
		p    Policy
		want string
	}{
		{"a kind", Policy{Limits: []Limit{{Kind: Deps, Bytes: 20}}}, "a1 / b1 / "},
		{"all", Policy{MaxBytes: 30}, " / b1 / "},
		{"a rule", Policy{Rules: []Rule{{ID: "a", MaxBytes: 10}}}, "a1 / b1 b2 / c1"},
		{"the builder's own is for each cache", Policy{MaxBytes: -1}, "a1 / b1 / c1"},
	} {
		if got := sweep(&c.p, sets...); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestPinKeepsTheNewest(t *testing.T) {
	old, now := by(rec("old", 1, 90*day, "npm ci"), webA), by(rec("now", 1, 80*day, "npm ci"), webA)
	other := by(rec("other", 1, 90*day, "npm ci"), webB)
	s := NewSet("m", []Record{old, now, other}, table(t, nil), t0)
	p := Policy{MaxAge: day, Rules: []Rule{{ID: "a", Never: true, Service: "web", Project: "shop", Step: "npm ci"}}}
	if got := sweep(&p, s); got != "old other" {
		t.Error(got)
	}
	// A change that was taken back: the older layer is the one in use.
	old.LastUsed = ago(70 * day)
	if got := sweep(&p, NewSet("m", []Record{old, now, other}, table(t, nil), t0)); got != "other now" {
		t.Error("taken back:", got)
	}
}

func TestGC(t *testing.T) {
	show := func(p Policy) string {
		var out []string
		for _, g := range p.GC() {
			out = append(out, fmt.Sprintf("%s %s %d %d", strings.Join(g.Filters, ","), g.KeepFor, g.MaxUsed, g.MinFree))
		}
		return strings.Join(out, "; ")
	}
	for _, c := range []struct {
		name string
		p    Policy
		want string
	}{
		{"what Kild had", Policy{MaxAge: 30 * day, MaxBytes: 10, MinFree: 5},
			"type==exec.cachemount 720h0m0s 0 0; type==source.local,type==source.git.checkout 720h0m0s 0 0; type==regular 720h0m0s 0 0;  0s 10 0;  0s 1152921504606846976 5"},
		{"never for folders: BuildKit may not cap either", Policy{MaxAge: 30 * day, MaxBytes: 10, MinFree: 5, Rules: []Rule{{ID: "a", Never: true, Kind: Folder}}},
			"type==source.local,type==source.git.checkout 720h0m0s 0 0; type==regular 720h0m0s 0 0;  0s 1152921504606846976 5"},
		{"the longest counts", Policy{MaxAge: day, MinFree: 5, Rules: []Rule{{ID: "a", Kind: Deps, Hours: 48}, {ID: "b", Kind: Source, MaxBytes: 1}}},
			"type==exec.cachemount 24h0m0s 0 0;  0s 1152921504606846976 5"},
		{"the builder's own limit", Policy{MaxBytes: -1}, " 0s -1 0;  0s 1152921504606846976 1"},
		{"no ages", Policy{}, " 0s 1152921504606846976 1"},
	} {
		if got := show(c.p); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestCheckRules(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "[]": "", `[{"id":"a","never":true}]`: "",
		`[{"id":"a"}]`: "neither how long", `[{"never":true}]`: "no id", `[{"id":"a","never":true},{"id":"a","never":true}]`: "two rules",
		`[{"id":"a","kind":"x","hours":1}]`: "not a kind", `[{"id":"a","never":true,"hours":1}]`: "never deletes", `[{"id":"a","hours":-1}]`: "negative",
		`[{"id":"a","never":true,"step":"x"}]`: "which service", `{}`: "want a list", `[{"id":"a","hours":9999999}]`: "100 years",
	} {
		err := CheckRules(in)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", in, err)
		}
	}
	if _, err := ParseLimits(`{"deps": 5}`); err != nil {
		t.Error(err)
	}
	if _, err := ParseLimits(`{"dep": 5}`); err == nil {
		t.Error("an unknown kind was taken")
	}
}

func TestLargeCache(t *testing.T) {
	var rs []Record
	for i := range 20000 {
		r := by(rec(fmt.Sprint("r", i), 10, time.Duration(i%1000)*time.Hour, fmt.Sprint("npm ci ", i%50)), Owner(fmt.Sprintf("p%d/e/s%d", i%20, i%100)))
		if i%10 != 0 {
			r.Parents = []string{fmt.Sprint("r", i-1)}
		}
		rs = append(rs, r)
	}
	start := time.Now()
	s := NewSet("m", rs, table(t, nil), t0)
	p := Policy{MaxAge: 10 * day, MaxBytes: 50000, Rules: []Rule{{ID: "a", Kind: Deps, Hours: 100, MaxBytes: 1000, PerProject: true}, {ID: "b", Never: true, Project: "p1", Service: "s1", Step: "npm ci 1"}}}
	got := Sweep(&p, []*Set{s}, t0)[0]
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("20,000 layers took %s", d)
	}
	gone := map[string]bool{}
	for _, l := range got {
		for _, a := range s.Above(l) {
			if !gone[a.ID] {
				t.Fatalf("%s goes before %s, which stands on it", l.ID, a.ID)
			}
		}
		gone[l.ID] = true
	}
}
