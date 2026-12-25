package config

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	tStiff = NewFloat("test.wire.stiffness", 180, Range(1, 1000), In(ScopeProject, ScopeUser), ClientVisible())
	tPoll  = NewDuration("test.poll.interval", 2*time.Second, Range(100, 60000))
	tMode  = NewEnum("test.mode", "auto", []string{"auto", "off"})
	tTok   = NewString("test.token", "", IsSecret())
	tKeep  = NewInt("test.keep", 7, In(ScopeWorkspace, ScopeProject, ScopeEnvironment))
)

func TestLayers(t *testing.T) {
	s := NewMemStore()
	r := NewResolver(s, Flatten(map[string]any{"test": map[string]any{"mode": "off"}}))
	r.getenv = func(string) string { return "" }
	proj, user := Ref{ScopeProject, "p1"}, Ref{ScopeUser, "u1"}
	chain := Chain{user, {Scope: ScopeInstance}, proj}

	if got := tStiff.Get(r, chain); got != 180 {
		t.Fatalf("default: %v", got)
	}
	if got := tMode.Get(r, Instance); got != "off" {
		t.Fatalf("file: %v", got)
	}
	if err := r.Set(Ref{Scope: ScopeInstance}, "test.mode", "auto", "x"); err == nil {
		t.Fatal("file value should lock the instance override")
	}
	must(t, r.Set(proj, tStiff.Key, 200, "x"))
	must(t, r.Set(user, tStiff.Key, 250.5, "x"))
	res := r.Resolve(tStiff.Key, chain)
	if res.Value != 250.5 || res.Ref.Scope != ScopeUser {
		t.Fatalf("user should win: %+v", res)
	}
	must(t, r.Reset(user, tStiff.Key))
	if got := tStiff.Get(r, chain); got != 200 {
		t.Fatalf("after reset, project: %v", got)
	}
	if err := r.Set(Ref{ScopeEnvironment, "e"}, tStiff.Key, 3, "x"); err == nil {
		t.Fatal("environment scope not allowed")
	}
	if err := r.Set(proj, tStiff.Key, 5000, "x"); err == nil {
		t.Fatal("range not enforced")
	}
	must(t, r.Set(Ref{Scope: ScopeInstance}, tPoll.Key, "500ms", "x"))
	if got := tPoll.Get(r, Instance); got != 500*time.Millisecond {
		t.Fatalf("duration: %v", got)
	}
	r.getenv = func(k string) string {
		if k == "KILD_TEST_POLL_INTERVAL" {
			return "1s"
		}
		return ""
	}
	r.Invalidate(Ref{Scope: ScopeInstance}, "")
	if res := r.Resolve(tPoll.Key, Instance); res.Value != 1000.0 || res.Locked != "KILD_TEST_POLL_INTERVAL" {
		t.Fatalf("env should lock: %+v", res)
	}
	must(t, r.Set(Ref{Scope: ScopeInstance}, tTok.Key, "hunter2", "x"))
	if res := r.Resolve(tTok.Key, Instance); res.Value != nil || !res.IsSet {
		t.Fatalf("secret leaked: %+v", res)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// racyStore calls during between reading rows and returning them: the window
// in which a concurrent Set lands.
type racyStore struct {
	*MemStore
	during func()
}

func (s *racyStore) ListOverrides(refs []Ref) ([]Override, error) {
	rows, err := s.MemStore.ListOverrides(refs)
	if f := s.during; f != nil {
		s.during = nil
		f()
	}
	return rows, err
}

func TestDurationInDays(t *testing.T) {
	d := Register(Def{Key: "test.days", Kind: Duration, Default: 0})
	for in, want := range map[string]float64{"14d": 14 * 24 * 3600e3, "1.5d": 36 * 3600e3, "36h": 36 * 3600e3} {
		if got, err := d.Normalize(in); err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"d", "1h2d", "infd", "nand", "two d"} {
		if got, err := d.Normalize(in); err == nil {
			t.Errorf("%q is %v", in, got)
		}
	}
}

// A value that a setting cannot have is passed over, and Refused names it, without a secret's value.
func TestRefused(t *testing.T) {
	size := Register(Def{Key: "test.refused.size", Kind: Int, Default: 3})
	pass := Register(Def{Key: "test.refused.pass", Kind: String, Default: "", Secret: true, Check: func(s string) error {
		if s != "" {
			return errors.New("bad: " + s)
		}
		return nil
	}})
	t.Setenv(size.EnvName(), "large")
	r := NewResolver(nil, map[string]any{"test.refused.size": "huge", "test.refused.pass": "hunter2"})
	if got := r.Resolve("test.refused.size", Instance); got.Value != float64(3) || got.Locked != "" {
		t.Errorf("%+v", got)
	}
	if bad := r.Refused(size); len(bad) != 2 || bad[0].Where != "instance.yaml" || bad[1].Where != size.EnvName() {
		t.Errorf("%+v", bad)
	}
	if bad := r.Refused(pass); len(bad) != 1 || bad[0].Value != nil || strings.Contains(bad[0].Err.Error(), "hunter2") {
		t.Errorf("%+v", bad)
	}
}

// A load that read rows before a Set must not cache them after the Set's
// Invalidate, or the new value is lost until the next change.
func TestSetDuringLoadIsNotLost(t *testing.T) {
	s := &racyStore{MemStore: NewMemStore()}
	r := NewResolver(s, nil)
	r.getenv = func(string) string { return "" }
	s.during = func() { must(t, r.Set(Ref{Scope: ScopeInstance}, tMode.Key, "off", "x")) }
	_ = tMode.Get(r, Instance) // the background read that raced the Set
	if got := tMode.Get(r, Instance); got != "off" {
		t.Fatalf("stale cache after Set: %v", got)
	}
}

// Most services name the project and the environment only. What the workspace
// has set counts for them too, below what the project has set.
func TestWorkspaceOfAProjectIsFound(t *testing.T) {
	r := NewResolver(NewMemStore(), nil)
	r.getenv = func(string) string { return "" }
	ws, pr := Ref{Scope: ScopeWorkspace, ID: "ws1"}, Ref{Scope: ScopeProject, ID: "pr1"}
	chain := Chain{{Scope: ScopeInstance}, pr, {Scope: ScopeEnvironment, ID: "env1"}}
	must(t, r.Set(ws, tKeep.Key, 30, "x"))
	if got := tKeep.Get(r, chain); got != 7 {
		t.Fatalf("nobody said whose project it is: %d", got)
	}
	asked, down := 0, true
	r.WorkspacesFrom(func(id string) (string, error) {
		asked++
		if down {
			return "", errors.New("the database is away")
		}
		return map[string]string{"pr1": "ws1"}[id], nil
	})
	if got := tKeep.Get(r, chain); got != 7 {
		t.Fatalf("without an answer: %d", got)
	}
	down, asked = false, 0
	for range 3 {
		if got := r.Resolve(tKeep.Key, chain); got.Value != 30.0 || got.Ref == nil || *got.Ref != ws {
			t.Fatalf("the workspace's value: %+v", got)
		}
	}
	if asked != 1 {
		t.Fatalf("asked %d times for a workspace that never changes", asked)
	}
	if len(chain) != 3 {
		t.Fatal("the caller's chain changed")
	}
	if got := tKeep.Get(r, append(slices.Clone(chain), Ref{Scope: ScopeWorkspace, ID: "ws2"})); got != 7 {
		t.Fatalf("a chain that names its workspace is left alone: %d", got)
	}
	must(t, r.Set(pr, tKeep.Key, 90, "x"))
	if got := tKeep.Get(r, chain); got != 90 {
		t.Fatalf("the project's own value wins: %d", got)
	}
}

// With shows what a change would do, and changes nothing.
func TestWith(t *testing.T) {
	s := NewInt("test.with", 5, In(ScopeProject), Range(0, 100))
	r := NewResolver(NewMemStore(), nil)
	p := Ref{Scope: ScopeProject, ID: "p"}
	chain := Chain{Instance[0], p}
	if err := r.Set(Instance[0], s.Key, 7, ""); err != nil {
		t.Fatal(err)
	}
	at := func(ref Ref, v any) int {
		w, err := r.With(ref, s.Key, v)
		if err != nil {
			t.Fatal(err)
		}
		return s.Get(w, chain)
	}
	if a, b, c := at(p, 3), at(Instance[0], json.RawMessage("9")), at(Instance[0], nil); a != 3 || b != 9 || c != 5 || s.Get(r, chain) != 7 {
		t.Fatalf("%d %d %d, and now %d", a, b, c, s.Get(r, chain))
	}
	if _, err := r.With(p, s.Key, 1000); err == nil {
		t.Fatal("a value the setting can't have")
	}
}
