package functions

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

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
