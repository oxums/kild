package domain

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
)

func res(name string) *Resource {
	return &Resource{Kind: KindService, Name: name, Icon: Icon{Kind: IconEmoji, Value: "🚀"}}
}

func upd(id, patch string) Patch {
	return Patch{ResourceID: id, Op: PatchUpdate, Value: json.RawMessage(patch)}
}

func TestIDsSortAndCarryTime(t *testing.T) {
	a, b := NewID(PrefixProject), NewID(PrefixProject)
	if a >= b || !strings.HasPrefix(a, "prj_") {
		t.Fatalf("ids not sortable or unprefixed: %s %s", a, b)
	}
	if _, ok := IDTime(a); !ok {
		t.Fatal("IDTime failed")
	}
}

func TestTokenRoundTrip(t *testing.T) {
	tok, hash := NewSecret(TokenPersonal)
	typ, err := ParseSecret(tok)
	if err != nil || typ != TokenPersonal || hash != HashSecret(tok) {
		t.Fatalf("parse %q: %v %v", tok, typ, err)
	}
	broken := tok[:len(tok)-1] + "x"
	if broken == tok {
		broken = tok[:len(tok)-1] + "y"
	}
	if _, err := ParseSecret(broken); !errors.Is(err, ErrBadToken) {
		t.Fatal("checksum not verified")
	}
}

func TestCanTransition(t *testing.T) {
	ok := [][2]DeploymentState{{DeployQueued, DeployBuilding}, {DeployBuilding, DeployDeploying}, {DeployActive, DeploySleeping}, {DeploySleeping, DeployActive}, {DeployActive, DeployDraining}, {DeployDraining, DeployRemoved}, {DeployBuilding, DeployCancelled},
		{DeployActive, DeployPaused}, {DeploySleeping, DeployPaused}, {DeployDeploying, DeployPaused}, {DeployPaused, DeployActive}, {DeployPaused, DeployDraining}, {DeployPaused, DeployRemoved}, {DeployPaused, DeployCrashed}}
	bad := [][2]DeploymentState{{DeployActive, DeployQueued}, {DeployRemoved, DeployActive}, {DeployFailed, DeployQueued}, {DeployDraining, DeploySkipped}, {DeployQueued, DeployQueued},
		{DeployPaused, DeploySleeping}, {DeployPaused, DeployPaused}, {DeployBuilding, DeployPaused}, {DeployDraining, DeployPaused}, {DeployCrashed, DeployPaused}}
	for _, c := range ok {
		if !CanTransition(c[0], c[1]) {
			t.Errorf("%s → %s should be allowed", c[0], c[1])
		}
	}
	for _, c := range bad {
		if CanTransition(c[0], c[1]) {
			t.Errorf("%s → %s should be refused", c[0], c[1])
		}
	}
}

func TestComposeKeepsOneCanonicalPatch(t *testing.T) {
	base := NewDocument()
	base.Resources["res_a"] = res("api")

	ps, err := ComposePatch(base, nil, upd("res_a", `{"group":"backend"}`))
	if err != nil {
		t.Fatal(err)
	}
	ps, _ = ComposePatch(base, ps, upd("res_a", `{"name":"api2"}`))
	if len(ps) != 1 || !strings.Contains(string(ps[0].Value), "api2") || !strings.Contains(string(ps[0].Value), "backend") {
		t.Fatalf("want one merged patch, got %s", mustJSON(ps))
	}
	// Undoing both changes removes the patch.
	ps, _ = ComposePatch(base, ps, upd("res_a", `{"name":"api","group":null}`))
	if len(ps) != 0 {
		t.Fatalf("undo should drop the patch, got %s", mustJSON(ps))
	}
	// A new resource is a put, and deleting it again leaves nothing.
	raw, _ := json.Marshal(res("db"))
	ps, _ = ComposePatch(base, nil, Patch{ResourceID: "res_b", Op: PatchPut, Value: raw})
	if len(ps) != 1 || ps[0].Op != PatchPut {
		t.Fatalf("want put, got %s", mustJSON(ps))
	}
	ps, _ = ComposePatch(base, ps, Patch{ResourceID: "res_b", Op: PatchDelete})
	if len(ps) != 0 {
		t.Fatalf("create+delete should cancel out, got %s", mustJSON(ps))
	}
}

func TestRebase(t *testing.T) {
	base := NewDocument()
	base.Resources["res_a"] = res("api")
	head := base.Clone()
	head.Resources["res_a"].Group = "theirs"

	// Touching a different field replays cleanly and keeps their change.
	out, err := Rebase(base, head, 2, []Patch{upd("res_a", `{"name":"api2"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if out.Resources["res_a"].Name != "api2" || out.Resources["res_a"].Group != "theirs" {
		t.Fatalf("bad replay: %s", mustJSON(out))
	}
	// Same field, different value: conflict with the path.
	_, err = Rebase(base, head, 2, []Patch{upd("res_a", `{"group":"mine"}`)})
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Conflicts[0].Path != "/group" {
		t.Fatalf("want conflict on /group, got %v", err)
	}
	// Same field, same value: no conflict.
	if _, err = Rebase(base, head, 2, []Patch{upd("res_a", `{"group":"theirs"}`)}); err != nil {
		t.Fatal(err)
	}
	// Updating a resource someone deleted conflicts.
	gone := base.Clone()
	delete(gone.Resources, "res_a")
	if _, err = Rebase(base, gone, 2, []Patch{upd("res_a", `{"name":"x"}`)}); !errors.As(err, &ce) {
		t.Fatal("want conflict for deleted resource")
	}
}

func TestDiffAndValidate(t *testing.T) {
	a := NewDocument()
	a.Resources["res_a"] = res("api")
	b := a.Clone()
	b.Resources["res_a"].Name = "web"
	b.Resources["res_b"] = res("db")
	d := Diff(a, b)
	if len(d.Resources) != 2 || d.Resources[0].Change != ResourceChanged || d.Resources[0].Fields[0].Path != "/name" || d.Resources[1].Change != ResourceAdded {
		t.Fatalf("bad diff: %s", mustJSON(d))
	}
	b.Resources["res_c"] = res("WEB")
	if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "also used") {
		t.Fatalf("duplicate name not caught: %v", err)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// TestKeepTokens: tokens that somebody revoked stay revoked, whatever the older settings say.
func TestKeepTokens(t *testing.T) {
	for name, c := range map[string]struct {
		was, now string
		want     int64
	}{
		"never rotated":            {`{}`, `{"a":1}`, 0},
		"as it was":                {`{"tokenGeneration":2}`, `{"tokenGeneration":2}`, 2},
		"from before the rotation": {`{"tokenGeneration":2}`, `{"tokenGeneration":1,"a":1}`, 2},
		"from before the first":    {`{"tokenGeneration":1}`, `{"a":1}`, 1},
		"rotated now":              {`{"tokenGeneration":2}`, `{"tokenGeneration":3,"a":1}`, 3},
		"not a number":             {`{"tokenGeneration":2}`, `{"tokenGeneration":"9"}`, 2},
		"too big for one":          {`{"tokenGeneration":2}`, `{"tokenGeneration":1e30}`, 2},
		"past the highest number":  {`{"tokenGeneration":9223372036854775807}`, `{"tokenGeneration":-9223372036854775808}`, math.MinInt64},
		"back from there":          {`{"tokenGeneration":-9223372036854775808}`, `{"tokenGeneration":5}`, math.MinInt64},
	} {
		was := &Document{Resources: map[string]*Resource{"res_a": {Kind: KindKV, Name: "a", Spec: json.RawMessage(`{"config":` + c.was + `}`)}, "res_gone": {Kind: KindKV, Name: "gone"}}}
		older := &Resource{Kind: KindKV, Name: "a", Spec: json.RawMessage(`{"config":` + c.now + `}`)}
		before := string(older.Spec)
		doc := &Document{Resources: map[string]*Resource{"res_a": older, "res_new": {Kind: KindQueue, Name: "new"}}}
		doc.KeepTokens(was)
		r := doc.Resources["res_a"]
		if r.TokenGeneration() != c.want || len(doc.Resources) != 2 || doc.Resources["res_new"].TokenGeneration() != 0 {
			t.Errorf("%s: generation %d, want %d: %+v", name, r.TokenGeneration(), c.want, doc.Resources)
		}
		if strings.Contains(c.now, `"a"`) && r.config()["a"] != 1.0 {
			t.Errorf("%s: another setting changed: %s", name, r.Spec)
		}
		if string(older.Spec) != before {
			t.Errorf("%s: it changed what another document may have too", name)
		}
	}
}
