package live

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
)

func TestEncode(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_123)
	base := domain.Event{Seq: 9, Topic: "env.e", Kind: "resource.updated", SubjectID: "res_1", Time: now}

	e := base
	e.Payload = json.RawMessage(`{"name":"api"}`)
	if w := Encode(e); w.Seq != 9 || w.Topic != "env.e" || w.Kind != "resource.updated" || w.Id != "res_1" || w.TimeMs != now.UnixMilli() || string(w.GetJson()) != `{"name":"api"}` {
		t.Fatalf("json: %+v", w)
	}

	e = base
	e.Kind = KindResourceStatus
	e.Payload = json.RawMessage(`{"resourceId":"res_1","deploymentId":"dep_1","state":"running","message":"ok","extra":1}`)
	if s := Encode(e).GetStatus(); s.GetResourceId() != "res_1" || s.GetDeploymentId() != "dep_1" || s.GetState() != "running" || s.GetMessage() != "ok" {
		t.Fatalf("status: %+v", s)
	}
	e.Payload = json.RawMessage(`"not an object"`)
	if w := Encode(e); string(w.GetJson()) != `"not an object"` {
		t.Fatalf("bad status falls back to json: %+v", w)
	}

	e = base
	e.Data = &livev1.WireTraffic{Wires: []*livev1.Wire{{A: "a", B: "b", AToBBps: 5}}}
	e.Payload = json.RawMessage(`{"ignored":true}`)
	if w := Encode(e); w.GetWires().GetWires()[0].GetAToBBps() != 5 {
		t.Fatalf("wires: %+v", w)
	}
	e.Data = &livev1.LogLines{ResourceId: "r"}
	if Encode(e).GetLogs().GetResourceId() != "r" {
		t.Fatal("logs")
	}
	e.Data = &livev1.MetricsSample{}
	if Encode(e).GetMetrics() == nil {
		t.Fatal("metrics")
	}
	e.Data = &livev1.StatusChange{State: "failed"}
	if Encode(e).GetStatus().GetState() != "failed" {
		t.Fatal("typed status")
	}
	if w := Encode(domain.Event{Topic: "instance"}); w.Payload != nil || w.TimeMs != 0 {
		t.Fatalf("empty: %+v", w)
	}
}

func TestValidTopic(t *testing.T) {
	for topic, want := range map[string]bool{
		"instance": true, "audit": true, "user": true, "workspace.ws_1": true, "project.prj_01jf": true, "env.e1": true,
		"project.p1.automations": true, "project.p1.issues": true, "project.p1.logs": false, "env.e1.metrics": true, "env.e1.wires": true, "resource.r1.logs": true, "component.c-1": true,
		"config.instance": true, "config.project.p1": true, "config.user.u1": true,
		"": false, "instance.x": false, "user.u2": false, "env": false, "env.": false, "env.e1.logs": false,
		"resource.r1": false, "config.galaxy": false, "config.project.p1.x": false, "env.e 1": false,
		"workspace.a.b": false, "nope": false, "env.e/1": false, "audit.x": false,
	} {
		if validTopic(topic, 200) != want {
			t.Errorf("%q: want %v", topic, want)
		}
	}
	if validTopic("env.abcdef", 8) {
		t.Error("length limit ignored")
	}
}
