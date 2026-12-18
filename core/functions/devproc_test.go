package functions

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func TestDevState(t *testing.T) {
	for st, want := range map[domain.DeploymentState]string{
		domain.DeployQueued: DevWaiting, domain.DeployWaiting: DevWaiting, domain.DeployBuilding: DevBuilding, domain.DeployDeploying: DevStarting,
		domain.DeployActive: DevReady, domain.DeploySleeping: DevReady, domain.DeployFailed: DevFailed, domain.DeployCrashed: DevFailed,
		domain.DeploySkipped: DevCancelled, domain.DeployCancelled: DevCancelled, domain.DeployDraining: DevNone, domain.DeployRemoved: DevNone,
	} {
		if got := devState(st); got != want {
			t.Errorf("devState(%s) = %s, want %s", st, got, want)
		}
	}
}

func TestIsDevCopy(t *testing.T) {
	for _, c := range []struct {
		res, title string
		want       bool
	}{
		{DevID("fn"), devTitle + "abc", true},
		{DevID("fn"), "Deploy", false},       // a real resource named *-dev
		{"fn", devTitle + "abc", false},      // a real function titled like one
		{"fn-devx", devTitle + "abc", false}, // suffix only at the end
	} {
		if got := isDevCopy(c.res, c.title); got != c.want {
			t.Errorf("isDevCopy(%q, %q) = %v, want %v", c.res, c.title, got, c.want)
		}
	}
}

func TestDevCopyVersion(t *testing.T) {
	base := func() *domain.Resource {
		return &domain.Resource{Kind: domain.KindFunction, Spec: json.RawMessage(`{"function":{"entry":"main.py"}}`),
			Variables: map[string]domain.Variable{"A": {Value: "1"}}, Bindings: map[string]string{Aspect: "f-source"}}
	}
	v := DevCopyVersion(base())
	if v != DevCopyVersion(base()) || len(v) != 16 {
		t.Fatalf("version not stable or not 16 hex: %q", v)
	}
	for name, change := range map[string]func(r *domain.Resource){
		"spec":     func(r *domain.Resource) { r.Spec = json.RawMessage(`{"function":{"entry":"app.py"}}`) },
		"variable": func(r *domain.Resource) { r.Variables["A"] = domain.Variable{Value: "2"} },
		"binding":  func(r *domain.Resource) { r.Bindings[Aspect] = "f-oci" },
	} {
		r := base()
		change(r)
		if DevCopyVersion(r) == v {
			t.Errorf("changing the %s kept the version", name)
		}
	}
	r := base()
	r.Name = "Renamed" // not what runs
	if DevCopyVersion(r) != v {
		t.Error("the name changed the version")
	}
}

func TestDevResource(t *testing.T) {
	doc := &domain.Document{Resources: map[string]*domain.Resource{
		"fn":    {Kind: domain.KindFunction, Name: "Hello"},
		"other": {Kind: domain.KindService, Name: "x", Hostname: "hello-dev"},
	}}
	r := &domain.Resource{Kind: domain.KindFunction, Name: "Hello",
		Spec: json.RawMessage(`{"config":{"domains":[{"kind":"generated","host":"a.example"}],"cronSchedule":"* * * * *","replicas":3,"sleepWhenIdle":true,"cpuLimit":1}}`)}
	out := devResource(doc, "fn", r)
	if out.Name != "Hello (development)" || out.Hostname != "hello-dev2" {
		t.Errorf("name %q hostname %q", out.Name, out.Hostname)
	}
	var sp struct {
		Config map[string]any `json:"config"`
	}
	if err := json.Unmarshal(out.Spec, &sp); err != nil {
		t.Fatal(err)
	}
	c := sp.Config
	if c["domains"] != nil || c["cronSchedule"] != nil || c["replicas"] != 1.0 || c["sleepWhenIdle"] != false || c["cpuLimit"] != 1.0 {
		t.Errorf("config %v", c)
	}
	if r.Name != "Hello" || !strings.Contains(string(r.Spec), "domains") {
		t.Error("the real resource was changed")
	}
}

func TestDevNotReadyExplains(t *testing.T) {
	err := error(&DevNotReady{Copy: DevCopy{State: DevBuilding, Version: "v1", Message: "Building"}, Version: "v1"})
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), "it is building: Building") || !strings.Contains(err.Error(), "POST /v1/functions/{id}/workcopy/dev") {
		t.Errorf("%v", err)
	}
	if msg := (&DevNotReady{Copy: DevCopy{State: DevReady, Version: "old"}, Version: "v1"}).Error(); !strings.Contains(msg, "runs other code") {
		t.Errorf("%s", msg)
	}
}
