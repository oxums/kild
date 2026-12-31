package railpack

import (
	"encoding/json"
	"testing"
)

func TestFolderPlan(t *testing.T) {
	const plan = `{"caches":{"apt":{"directory":"/var/cache/apt","type":"locked"}},"deploy":{"x":1},"steps":[
		{"name":"install","caches":["apt"],"variables":{"A":"1"},"commands":[{"cmd":"mix deps.get"}]},{"name":"build","caches":[]}]}`
	out, mounts, err := folderPlan([]byte(plan), "elixir", []string{"hex", "bundler"})
	if err != nil || len(mounts) != 2 || mounts[1].ID != "r-hex-packages" || mounts[1].Target != "/root/.hex/packages" {
		t.Fatalf("%+v %v", mounts, err)
	}
	var got struct {
		Caches map[string]struct{ Directory, Type string }
		Deploy map[string]int
		Steps  []struct {
			Name      string
			Caches    []string
			Variables map[string]string
			Commands  []map[string]string
		}
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if s := got.Steps[0]; got.Caches["apt"].Type != "locked" || got.Caches["hex-packages"].Type != "shared" || got.Deploy["x"] != 1 || len(s.Caches) != 2 || s.Variables["A"] != "1" || s.Commands[0]["cmd"] != "mix deps.get" || len(got.Steps[1].Caches) != 0 {
		t.Errorf("%s", out)
	}
	// The tool is off, another language, or a plan that has it already: as Railpack wrote it.
	for _, x := range [][2]string{{"elixir", "npm"}, {"node", "hex"}} {
		if out, mounts, err := folderPlan([]byte(plan), x[0], []string{x[1]}); out != nil || len(mounts) != 1 || err != nil {
			t.Errorf("%v: %s %v %v", x, out, mounts, err)
		}
	}
	out, _, err = folderPlan([]byte(`{"steps":[{"name":"install"}]}`), "ruby", []string{"bundler"})
	if err != nil || json.Unmarshal(out, &got) != nil || got.Steps[0].Variables["BUNDLE_GLOBAL_GEM_CACHE"] != "true" {
		t.Errorf("a plan without caches: %s %v", out, err)
	}
	for _, bad := range []string{"", "[]", `{"caches":[]}`, `{"steps":{}}`} {
		if out, mounts, err := folderPlan([]byte(bad), "ruby", []string{"bundler"}); err == nil || out != nil || mounts != nil {
			t.Errorf("%q: %s %v", bad, out, mounts)
		}
	}
}
