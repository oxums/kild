package envs

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

func TestSyncPlanKeepsTargetLocalValues(t *testing.T) {
	src := fixture(t)
	target, _ := Copy(src, CopyOptions{DomainSuffix: "staging"})
	// The target has its own sealed value, follows its own branch, and lacks the database.
	web := target.Resources[webID]
	web.Variables["SESSION_KEY"] = domain.Variable{Value: "sealed:staging", Sealed: true}
	sp := specOf(t, web)
	sp["source"].(map[string]any)["branch"] = "staging"
	web.Spec, _ = json.Marshal(sp)
	delete(target.Resources, dbID)
	// It also has a resource the source does not.
	target.Resources["res_09extra"] = &domain.Resource{Kind: domain.KindService, Name: "Extra"}
	// The source changes something real.
	ssp := specOf(t, src.Resources[webID])
	ssp["config"].(map[string]any)["replicas"] = 3
	src.Resources[webID].Spec, _ = json.Marshal(ssp)
	src.Resources[webID].Variables["GREETING"] = domain.Variable{Value: "hi"}

	plan := Plan(src, target, "staging")
	byID := map[string]domain.ResourceDiff{}
	for _, rd := range plan.Diff.Resources {
		byID[rd.ID] = rd
		if rd.Name == "db" {
			byID[dbID] = rd // added resources get a new id in the target
		}
	}
	if byID[dbID].Change != domain.ResourceAdded || byID["res_09extra"].Change != domain.ResourceRemoved || byID[webID].Change != domain.ResourceChanged {
		t.Fatalf("diff: %+v", plan.Diff.Resources)
	}
	paths := map[string]bool{}
	for _, f := range byID[webID].Fields {
		paths[f.Path] = true
	}
	if !paths["/spec/config/replicas"] || !paths["/variables/GREETING/value"] {
		t.Fatalf("web fields: %+v", byID[webID].Fields)
	}
	for p := range paths {
		if p == "/variables/SESSION_KEY/value" || p == "/variables/SESSION_KEY" || p == "/spec/source/branch" || p == "/spec/config/domains" {
			t.Fatalf("sync touches a target-local value: %s", p)
		}
	}
	if _, ok := byID[apiID]; ok {
		t.Fatalf("unchanged resource in plan: %+v", byID[apiID])
	}
	for _, n := range plan.Notes {
		if n.ResourceID == webID && n.Key == "SESSION_KEY" {
			t.Fatalf("note about a sealed value the target keeps: %+v", n)
		}
	}

	// Only the web service, applied to the target, gives the source's values and keeps the local ones.
	patches := plan.Patches([]string{webID}, false)
	if len(patches) != 1 || patches[0].ResourceID != webID {
		t.Fatalf("patches: %+v", patches)
	}
	out, err := domain.ApplyPatches(target, patches)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Validate(); err != nil {
		t.Fatal(err)
	}
	ow := out.Resources[webID]
	if ow.Variables["SESSION_KEY"].Value != "sealed:staging" || ow.Variables["GREETING"].Value != "hi" {
		t.Fatalf("variables after sync: %+v", ow.Variables)
	}
	osp := specOf(t, ow)
	if osp["source"].(map[string]any)["branch"] != "staging" || osp["config"].(map[string]any)["replicas"] != float64(3) {
		t.Fatalf("spec after sync: %v", osp)
	}
	if out.Resources["res_09extra"] == nil || len(out.Resources) != len(target.Resources) {
		t.Fatal("unselected resources changed")
	}
	if got := plan.Removes(nil); len(got) != 1 || got[0] != "Extra" {
		t.Fatalf("removes: %v", got)
	}
	if got := plan.Removes([]string{webID}); len(got) != 0 {
		t.Fatalf("removes for web only: %v", got)
	}
	if all := plan.Patches(nil, true); len(all) < 3 {
		t.Fatalf("all patches: %+v", all)
	}
	// Every resource unpicked, shared variables kept: an empty list is none, not all.
	for _, pt := range plan.Patches([]string{}, true) {
		if pt.ResourceID != "" {
			t.Fatalf("an empty pick synced resource %s", pt.ResourceID)
		}
	}
	if got := plan.Removes([]string{}); len(got) != 0 {
		t.Fatalf("removes for an empty pick: %v", got)
	}
}

func TestSyncPlanIdentical(t *testing.T) {
	src := fixture(t)
	target, _ := Copy(src, CopyOptions{DomainSuffix: "staging"})
	plan := Plan(target, target, "x")
	if !plan.Diff.Empty() {
		t.Fatalf("self-sync not empty: %+v", plan.Diff)
	}
}

func TestSyncPairsByName(t *testing.T) {
	src := fixture(t)
	target, m := Rekey(src, FreshIDs)         // another environment: other ids, same names
	target.Resources[m[webID]].Name = "web"   // names pair case-insensitively
	src.Resources[apiID].Name = "API gateway" // a rename shows as remove + add
	plan := Plan(src, target, "staging")
	got := map[string]domain.ResourceChange{}
	for _, rd := range plan.Diff.Resources {
		got[rd.Name] = rd.Change
	}
	if got["API gateway"] != domain.ResourceAdded || got["API"] != domain.ResourceRemoved || len(got) != 3 {
		t.Fatalf("diff by name: %v", got)
	}
	for _, rd := range plan.Diff.Resources {
		if rd.Name == "Web" && rd.ID != m[webID] {
			t.Fatalf("web paired with %s, want %s", rd.ID, m[webID])
		}
	}
	// A preview and the later apply plan the same ids for added resources, so a picked subset still matches.
	again := Plan(src, target, "staging")
	for i, rd := range plan.Diff.Resources {
		if again.Diff.Resources[i].ID != rd.ID {
			t.Fatalf("unstable id for %s: %s then %s", rd.Name, rd.ID, again.Diff.Resources[i].ID)
		}
		if rd.Change == domain.ResourceAdded {
			if rd.ID == apiID || !strings.HasPrefix(rd.ID, "res_") {
				t.Fatalf("added resource got id %s: must be new and well-formed", rd.ID)
			}
			if names := plan.Removes([]string{rd.ID}); len(names) != 0 {
				t.Fatalf("picking the added resource removes %v", names)
			}
			if len(plan.Patches([]string{rd.ID}, false)) == 0 {
				t.Fatal("picking the added resource by its preview id stages nothing")
			}
		}
	}
	if StableID(apiID, "staging") == StableID(apiID, "prod") {
		t.Fatal("StableID ignores the salt")
	}
}

// TestSyncKeepsTokens: a sync neither revokes the target's tokens nor makes old ones valid again.
func TestSyncKeepsTokens(t *testing.T) {
	doc := func(config string) *domain.Document {
		return &domain.Document{Resources: map[string]*domain.Resource{"res_01kv": {Kind: domain.KindKV, Name: "cache", Spec: json.RawMessage(`{"config":{` + config + `}}`)}}}
	}
	for _, c := range []struct {
		from, to string
		want     int64
	}{{``, `"tokenGeneration":3`, 3}, {`"tokenGeneration":3`, ``, 0}, {`"tokenGeneration":3`, `"tokenGeneration":1`, 1}} {
		if p := Plan(doc(c.from), doc(c.to), ""); len(p.Diff.Resources) > 0 {
			t.Errorf("%q into %q: %+v", c.from, c.to, p.Diff.Resources)
		}
		p := Plan(doc(strings.TrimPrefix(c.from+`,"defaultTtl":5`, ",")), doc(c.to), "")
		if r := p.desired.Resources["res_01kv"]; len(p.Diff.Resources) != 1 || r.TokenGeneration() != c.want {
			t.Errorf("%q into %q: %s, want generation %d", c.from, c.to, r.Spec, c.want)
		}
	}
}
