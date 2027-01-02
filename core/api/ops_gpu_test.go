package api_test

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
)

type gpusOut struct {
	Machines []struct {
		Name, Reason string
		GPUs         []struct {
			ID, Driver, State, Reason string
			Use                       *struct{ Name, ResourceID string }
		}
	}
}

// gpus is the answer of GET /v1/gpus, and its text.
func (c *client) gpus() (out gpusOut, raw string) {
	c.h.t.Helper()
	res := c.do("GET", "/v1/gpus", nil, &out)
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		c.h.t.Fatalf("GET /v1/gpus: %d %s", res.StatusCode, b)
	}
	return out, string(b)
}

// cardState is what the only GPU there is does, for this user.
func (c *client) cardState() string {
	c.h.t.Helper()
	out, raw := c.gpus()
	if len(out.Machines) != 1 || len(out.Machines[0].GPUs) != 1 {
		c.h.t.Fatalf("one machine with one GPU, not %s", raw)
	}
	return out.Machines[0].GPUs[0].State
}

// oneCard gives the machine of the fake components one GPU.
func (h *harness) oneCard() {
	h.t.Helper()
	for _, x := range h.host.List() {
		if x.Component == "c/fake" {
			raw, _ := json.Marshal(map[string]any{"gpus": []string{"nvidia/GeForce RTX 4090/24"}, "pullSeconds": 0.01, "startSeconds": 0.05, "stopSeconds": 0.01, "healthSeconds": 0.2, "logLinesPerMinute": 0, "tickMillis": 20})
			if _, err := h.host.Update(context.Background(), x.ID, component.UpdateRequest{Config: raw}); err != nil {
				h.t.Fatal(err)
			}
			return
		}
	}
	h.t.Fatal("no container backend")
}

func withGPU(name string) map[string]any {
	return map[string]any{"op": "create", "input": map[string]any{"name": name, "kind": "service", "source": map[string]string{"image": "nginx:1"},
		"config": map[string]any{"gpu": map[string]any{"count": 1}}, "position": map[string]float64{"x": 10, "y": 20}}}
}

// Only who may use GPUs hears of them, and nobody hears whose service of another
// project has one: not from the list, the options, or why their own one waits.
// Nobody but an admin gives a project the right, and a sandbox cannot ask for one.
func TestGPUsOfOthers(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	h.oneCard()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "gpu.inventory.ttl", 1000, ""); err != nil { // the list may be that old
		t.Fatal(err)
	}
	owner := h.setupOwner()
	ada := owner.project("ada")
	bob := h.user(owner, "bob@example.com", "user")
	his := bob.project("bob")
	allow := func(c *client, project string) int {
		return c.do("PUT", "/v1/config/project/gpu.allowed?id="+project, map[string]any{"value": true, "confirm": true}, nil).StatusCode
	}

	if got := allow(bob, his.Project.ID); got != 403 {
		t.Fatalf("who owns a project allowed it GPUs: %d", got)
	}
	changes := "/v1/environments/" + his.Environment.ID + "/changeset/changes"
	bob.fails(403, "gpu_not_allowed", "POST", changes, withGPU("mine"))
	if out, raw := bob.gpus(); len(out.Machines) != 0 {
		t.Fatalf("a stranger to GPUs hears %s", raw)
	}
	res := bob.do("POST", "/v1/environments/"+his.Environment.ID+"/sandboxes?wait=true", map[string]any{"name": "s", "image": "alpine", "gpu": true, "GPU": true, "gpus": 1, "resources": map[string]any{"gpus": 1}}, nil)
	if got := owner.cardState(); got != "free" {
		t.Fatalf("after a sandbox asked for a GPU (%d) it is %s", res.StatusCode, got)
	}

	if got := allow(owner, ada.Project.ID); got >= 300 {
		t.Fatalf("an admin cannot allow GPUs: %d", got)
	}
	var cs changeset
	owner.ok("POST", "/v1/environments/"+ada.Environment.ID+"/changeset/changes", withGPU("hush-model"), &cs)
	id := cs.Changes[len(cs.Changes)-1].ResourceID
	owner.ok("POST", "/v1/environments/"+ada.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	owner.waitStatus(ada.Environment.ID, id, func(s statusOut) bool { return s.State == "active" })
	for end := time.Now().Add(10 * time.Second); owner.cardState() != "used"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the GPU of a service that runs is %s", owner.cardState())
		}
	}
	options := "/v1/projects/" + his.Project.ID + "/gpus/options?count=1"
	says := func(what, path string) {
		t.Helper()
		res := bob.do("GET", path, nil, nil)
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", what, res.StatusCode, raw)
		}
		for _, secret := range []string{"hush-model", id, ada.Project.ID, ada.Environment.ID} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("%s names %s: %s", what, secret, raw)
			}
		}
	}
	if out, raw := bob.gpus(); len(out.Machines) != 0 {
		t.Fatalf("a stranger to GPUs hears %s", raw)
	}
	if raw, _ := io.ReadAll(bob.do("GET", options, nil, nil).Body); strings.Contains(string(raw), "4090") {
		t.Errorf("the options of a project without GPUs: %s", raw)
	}

	if got := allow(owner, his.Project.ID); got >= 300 {
		t.Fatalf("an admin cannot allow GPUs: %d", got)
	}
	if out, raw := bob.gpus(); bob.cardState() != "used" || out.Machines[0].GPUs[0].Use != nil || out.Machines[0].GPUs[0].Driver != "" {
		t.Errorf("of somebody else's GPU one hears %s", raw)
	}
	says("the list", "/v1/gpus")
	says("the options", options)
	bob.ok("POST", changes, withGPU("mine"), &cs)
	mine := cs.Changes[len(cs.Changes)-1].ResourceID
	bob.ok("POST", "/v1/environments/"+his.Environment.ID+"/changeset/apply", map[string]any{"deploy": true}, nil)
	waits := bob.waitStatus(his.Environment.ID, mine, func(s statusOut) bool {
		return strings.Contains(s.Message, "GPU") || strings.Contains(s.Message, "4090")
	})
	says("the environment", "/v1/environments/"+his.Environment.ID+"/view")
	says("the deployment that waits", "/v1/deployments/"+waits.DeploymentID)
	says("its logs", "/v1/resources/"+mine+"/logs")
}

// A template, a Compose file and an import stage whole services in one step, past
// the form that asks first. None of them gets a GPU into a project without the right.
func TestGPUsThroughTemplates(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	bob := h.user(owner, "bob@example.com", "user")
	his := bob.project("bob")
	env := "/v1/environments/" + his.Environment.ID
	asks := map[string]any{"templateId": "ollama", "values": map[string]string{"GPU": "nvidia"}}
	own := "services:\n  mine:\n    image: nginx:1\n    x-kild: { gpu: { count: 1 } }\n"
	compose := "services:\n  theirs:\n    image: nginx:1\n    gpus: all\n"
	staged := func() (services, gpus int) {
		t.Helper()
		var cs struct {
			Changes []struct {
				Op    string
				After json.RawMessage
			}
		}
		bob.ok("GET", env+"/changeset", nil, &cs)
		for _, c := range cs.Changes {
			if c.Op == "create" {
				services++
				gpus += strings.Count(string(c.After), `"gpu"`)
			}
		}
		return services, gpus
	}

	bob.fails(403, "gpu_not_allowed", "POST", env+"/templates/render", asks)
	bob.fails(403, "gpu_not_allowed", "POST", env+"/templates/deploy", asks)
	bob.fails(403, "gpu_not_allowed", "POST", env+"/templates/deploy", map[string]any{"source": own})
	bob.fails(403, "gpu_not_allowed", "POST", env+"/imports/stage", map[string]any{"source": own})
	bob.fails(422, "import_config", "POST", env+"/imports/stage", map[string]any{"source": "services: { mine: { image: nginx:1 } }", "config": map[string]any{"mine": map[string]any{"gpu": map[string]any{"count": 1}}}})
	bob.ok("POST", env+"/templates/deploy", map[string]any{"source": compose}, nil) // made for another machine: the rest of it works
	bob.ok("POST", env+"/imports/stage", map[string]any{"source": strings.Replace(compose, "theirs", "moved", 1)}, nil)
	if services, gpus := staged(); services != 2 || gpus != 0 {
		t.Fatalf("without the right: %d of %d services have a GPU", gpus, services)
	}

	owner.ok("PUT", "/v1/config/project/gpu.allowed?id="+his.Project.ID, map[string]any{"value": true, "confirm": true}, nil)
	bob.ok("POST", env+"/templates/deploy", asks, nil)
	if _, gpus := staged(); gpus != 1 {
		t.Fatalf("with the right, %d services have a GPU, not the template's one", gpus)
	}
}

// A change is merged into the settings a service has, but a GPU is one choice: with
// "any" the model from before must not stay, and null takes the GPU away. The web
// and kild service set both send it like that.
func TestGPUChoiceIsTakenWhole(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("ada")
	owner.ok("PUT", "/v1/config/project/gpu.allowed?id="+p.Project.ID, map[string]any{"value": true, "confirm": true}, nil)
	changes := "/v1/environments/" + p.Environment.ID + "/changeset/changes"
	type staged struct {
		Changes []struct {
			ResourceID string
			After      struct{ Config map[string]any }
		}
	}
	var first staged
	service := withGPU("model")
	service["input"].(map[string]any)["config"] = map[string]any{"gpu": map[string]any{"count": 1, "vendor": "nvidia", "model": "RTX 4090"}}
	owner.ok("POST", changes, service, &first)
	id := first.Changes[0].ResourceID
	set := func(gpu any) any {
		t.Helper()
		var cs staged
		owner.ok("POST", changes, map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"gpu": gpu}}}, &cs)
		return cs.Changes[0].After.Config["gpu"]
	}
	if got := set(map[string]any{"count": 2}); !reflect.DeepEqual(got, map[string]any{"count": 2.0}) {
		t.Errorf("any two GPUs: %v", got)
	}
	if got := set(nil); got != nil {
		t.Errorf("taken away: %v", got)
	}
}
