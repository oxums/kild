package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	_ "github.com/lu2000luk/kild/plugins/function/source"
)

// A container function comes from a project file: checked and planned by its runner as when it is saved in Kild,
// quiet when nothing changed, planned again when its code did.
func TestApplyBuildsFunctions(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("shop")
	base := "/v1/projects/" + p.Project.ID
	file := func(content string) string {
		return `version: 1
environments: { production: {}, extra: {} }
resources:
  hello:
    kind: function
    spec:
      function:
        preset: node
        entry: index.js
        files: [{ path: index.js, content: "` + content + `" }]
`
	}
	type plan struct {
		Hash     string
		Changes  bool
		Warnings []string
	}
	planned := func(content string) (out plan) {
		t.Helper()
		owner.ok("POST", base+"/iac/plan", map[string]any{"content": content}, &out)
		return out
	}
	apply := func(content string) {
		t.Helper()
		owner.ok("POST", base+"/iac/apply", map[string]any{"content": content, "hash": planned(content).Hash, "createEnvironments": true}, nil)
	}
	fn := func(env string) *domain.Resource {
		t.Helper()
		ctx := context.Background()
		list, err := h.st.ListEnvironments(ctx, p.Project.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range list {
			if e.Name == env {
				rev, err := h.st.GetRevision(ctx, e.ID, 0)
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rev.Document.Resources {
					return r
				}
			}
		}
		t.Fatalf("no function in %s", env)
		return nil
	}

	// Without a runner it is saved as before, and the plan says that it cannot run.
	code := "export default { fetch() { return new Response('one') } }"
	if pl := planned(file(code)); !strings.Contains(fmt.Sprint(pl.Warnings), "no function runner") {
		t.Errorf("no runner: %v", pl.Warnings)
	}

	snap, err := h.host.Create(store.WithActor(context.Background(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "f/source", Name: "source"})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := h.host.Get(snap.ID); err == nil && s.State == component.StateServing {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("f/source does not serve: %+v %v", s, err)
		}
	}

	apply(file(code))
	for _, env := range []string{"production", "extra"} { // the second one is made by the apply
		r := fn(env)
		if spec := string(r.Spec); !strings.Contains(spec, "dockerfileInline") || !strings.Contains(spec, `"tier":"process"`) || r.Bindings["runner"] != snap.ID || r.Variables["PORT"].Value == "" {
			t.Errorf("%s has no build plan: %+v %s", env, r, spec)
		}
	}
	if pl := planned(file(code)); pl.Changes {
		t.Errorf("planned again it changes: %+v", pl)
	}
	var pulled struct{ Content string }
	owner.ok("GET", base+"/iac/pull", nil, &pulled)
	if pl := planned(pulled.Content); pl.Changes || strings.Contains(pulled.Content, "dockerfileInline") {
		t.Errorf("pulled, it changes %+v:\n%s", pl, pulled.Content)
	}

	// Another language is another Dockerfile.
	before := string(fn("production").Spec)
	bun := strings.Replace(file(code), "preset: node", "preset: bun", 1)
	apply(bun)
	if after := string(fn("production").Spec); after == before || !strings.Contains(after, `"preset":"bun"`) || !strings.Contains(after, "bun") {
		t.Errorf("after the change: %s", after)
	}

	// What the runner refuses is refused by the plan, with its line, and a typo is named.
	var pb map[string]any
	owner.do("POST", base+"/iac/plan", map[string]any{"content": strings.Replace(bun, "preset: bun", "preset: cobol", 1)}, &pb)
	if got := fmt.Sprint(pb); pb["code"] != "iac_invalid" || !strings.Contains(got, "cobol") || !strings.Contains(got, "line ") {
		t.Errorf("a preset there is none of: %v", got)
	}
	if pl := planned(strings.Replace(bun, "preset: bun", "preset: bun\n        filez: 1", 1)); !strings.Contains(fmt.Sprint(pl.Warnings), "filez") {
		t.Errorf("a typo: %v", pl.Warnings)
	}
}

// The same through the API that Terraform uses.
func TestOneFunctionIsPlanned(t *testing.T) {
	h, runner := artifactHarness(t)
	owner := h.setupOwner()
	o := oneEnv{owner, owner.project("shop").Environment.ID}
	res := func(content string) iacMap {
		return iacMap{"resource": iacMap{"kind": "function", "bindings": iacMap{"runner": runner["f/fake"]},
			"spec": iacMap{"function": iacMap{"entry": "index.ts", "files": []iacMap{{"path": "index.ts", "content": content}}}}}}
	}
	o.put("fn", res("export default {}"))
	var got struct {
		Resource struct {
			Spec struct{ Function struct{ Tier string } }
		}
	}
	o.ok("GET", o.at("fn"), nil, &got)
	if got.Resource.Spec.Function.Tier != "isolate" {
		t.Errorf("not prepared: %+v", got)
	}
	if again := o.put("fn", res("export default {}")); again.Change != "none" {
		t.Errorf("the same again is %+v", again)
	}
	var pb map[string]any
	o.do("PUT", o.at("fn"), iacMap{"resource": iacMap{"kind": "function", "bindings": iacMap{"runner": runner["f/fake"]},
		"spec": iacMap{"function": iacMap{"entry": "gone.ts", "files": []iacMap{{"path": "index.ts", "content": "x"}}}}}}, &pb)
	if !strings.Contains(fmt.Sprint(pb), "gone.ts") {
		t.Errorf("an entry that is not there: %v", pb)
	}
}
