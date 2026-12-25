package iac

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// oneDoc holds what the file form cannot say: who waits for whom, how a secret
// rotates, how a file is reloaded.
func oneDoc() *domain.Document {
	d := domain.NewDocument()
	d.SharedVariables = map[string]domain.Variable{"LOG_LEVEL": {Value: "info"}}
	d.Resources["res_01"] = &domain.Resource{Kind: domain.KindService, Name: "Web", Spec: json.RawMessage(`{"source":{"image":"nginx:1"},"config":{"replicas":2}}`),
		Variables:       map[string]domain.Variable{"A": {Value: "1"}, "KEY": {Value: "sealed", Sealed: true, Rotation: &domain.VariableRotation{}}},
		SharedVariables: []string{"LOG_LEVEL"},
		Files:           []domain.FileMount{{ID: "file_1", Path: "/etc/app.conf", Content: "x", OnChange: "signal", ReloadSignal: "SIGHUP"}},
		DependsOn:       []domain.Dependency{{Service: "res_02"}}}
	d.Resources["res_02"] = &domain.Resource{Kind: domain.KindDatabase, Name: "db", Volumes: []domain.VolumeAttachment{{Volume: "res_03", MountPath: "/data"}}, Spec: json.RawMessage(`{"source":{"image":"postgres:17"}}`)}
	d.Resources["res_03"] = &domain.Resource{Kind: domain.KindVolume, Name: "data"}
	d.Resources["res_04"] = &domain.Resource{Kind: domain.KindService, Name: "Web!", Spec: json.RawMessage(`{"source":{"image":"nginx:1"}}`)}
	return d
}

func planOne(t *testing.T, live *domain.Document, key string, v any) (EnvPlan, string) {
	t.Helper()
	r, ps := Merged(live, key, v)
	if len(ps) > 0 {
		t.Fatalf("%s: %+v", key, ps)
	}
	ep, id, missing, ps := PlanOne("production", "env_1", 1, live, key, r, Options{})
	if len(ps) > 0 || len(missing) > 0 {
		t.Fatalf("%s: %+v %+v", key, ps, missing)
	}
	return ep, id
}

func TestOneResourceChangesNothingElse(t *testing.T) {
	live := oneDoc()
	if err := live.Validate(); err != nil {
		t.Fatal(err)
	}
	before := live.Clone()
	ep, id := planOne(t, live, "web", map[string]any{"variables": map[string]any{"B": "2", "A": nil}, "spec": map[string]any{"config": map[string]any{"replicas": 3}}})
	if !reflect.DeepEqual(live, before) {
		t.Error("planning changed the live document")
	}
	if len(ep.Resources) != 1 || ep.Resources[0].Key != "web" || len(ep.Resources[0].Fields) != 3 || len(ep.Fields) != 0 {
		t.Errorf("plan %+v", ep)
	}
	for rid, r := range before.Resources {
		if rid != id && !reflect.DeepEqual(ep.Document.Resources[rid], r) {
			t.Errorf("%s changed: %+v, was %+v", rid, ep.Document.Resources[rid], r)
		}
	}
	got := ep.Document.Resources[id]
	if len(got.DependsOn) != 1 || got.Variables["KEY"].Rotation == nil || got.Variables["KEY"].Value != "sealed" || got.Files[0].OnChange != "signal" || got.Files[0].ReloadSignal != "SIGHUP" {
		t.Errorf("what the file form cannot say got lost: %+v", got)
	}
	// The same again is no change.
	if again, _ := planOne(t, ep.Document, "web", map[string]any{"variables": map[string]any{"B": "2"}}); again.Changed() {
		t.Errorf("again: %+v", again.Resources)
	}
}

// A whole file keeps it too: kild apply used to drop every dependsOn of the environment.
func TestBuildKeepsWhatTheFileCannotSay(t *testing.T) {
	live := oneDoc()
	body := Export(live)
	delete(body.Resources, "web-2")
	doc, _, _, ps := Build(body, live, Options{})
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	w := doc.Resources["res_01"]
	if len(w.DependsOn) != 1 || w.Variables["KEY"].Rotation == nil || w.Files[0].OnChange != "signal" {
		t.Errorf("lost: %+v", w)
	}
	delete(body.Resources, "db")
	if doc, _, _, _ = Build(body, live, Options{}); len(doc.Resources["res_01"].DependsOn) != 0 {
		t.Error("it waits for a database that is gone")
	}
}

// Volumes only grow: one whose size is left out keeps it, or its size group's when it leaves that.
func TestVolumeKeepsItsSize(t *testing.T) {
	live := oneDoc()
	live.VolumeGroups = map[string]domain.VolumeGroup{"vgr_1": {Name: "Disks", MaxBytes: 50 << 30}}
	own, vol := json.RawMessage(`{"config":{"sizeBytes":8589934592}}`), live.Resources["res_03"]
	for _, c := range []struct {
		name  string
		live  json.RawMessage
		group string // the live one; the file has none
		file  map[string]any
		want  string
	}{
		{"left out", own, "", nil, `{"config":{"sizeBytes":8589934592}}`},
		{"out of the group", own, "vgr_1", nil, `{"config":{"sizeBytes":53687091200}}`},
		{"said", own, "vgr_1", map[string]any{"config": map[string]any{"sizeBytes": 9 << 30}}, `{"config":{"sizeBytes":9663676416}}`},
		{"never had one", nil, "", nil, ""},
	} {
		vol.Spec, vol.VolumeGroup = c.live, c.group
		body := Export(live)
		body.Resources["data"].VolumeGroup, body.Resources["data"].Spec = "", c.file
		doc, _, _, ps := Build(body, live, Options{})
		if got := string(doc.Resources["res_03"].Spec); len(ps) > 0 || got != c.want {
			t.Errorf("%s: %s, want %s %v", c.name, got, c.want, ps)
		}
	}
}

func TestDeleteKeepsHostnames(t *testing.T) {
	live := oneDoc()
	live.Resources["res_01"].DependsOn = nil
	ep, id, _, _ := PlanOne("production", "env_1", 1, live, "web", nil, Options{})
	if id != "res_01" || ep.Destroy != 1 || len(ep.Resources) != 1 {
		t.Fatalf("plan %+v", ep)
	}
	if h := domain.EffectiveHostnames(ep.Document)["res_04"]; h != "web-2" {
		t.Errorf("web-2.internal became %s.internal", h)
	}
}

func TestOneResourceProblems(t *testing.T) {
	live := oneDoc()
	for name, c := range map[string]struct {
		key  string
		v    any
		want string
	}{
		"kind":     {"data", map[string]any{"kind": "service"}, "cannot change"},
		"key":      {"No Key", map[string]any{"kind": "service"}, "not a valid resource key"},
		"unknown":  {"web", map[string]any{"colour": "red"}, "Unknown field"},
		"enum":     {"new", map[string]any{"kind": "spaceship"}, "not allowed"},
		"name":     {"new", map[string]any{"kind": "service", "name": "DB"}, "also used"},
		"cycle":    {"web", map[string]any{"variables": map[string]any{"A": "${{ web.A }}"}}, "cycle"},
		"generate": {"web", map[string]any{"variables": map[string]any{"A": "${{ secret(8) }}"}}, "generates a value"},
	} {
		r, ps := Merged(live, c.key, c.v)
		if len(ps) == 0 {
			_, _, _, ps = PlanOne("production", "env_1", 1, live, c.key, r, Options{})
		}
		if len(ps) == 0 || !strings.Contains(ps[0].Message, c.want) || strings.HasPrefix(ps[0].Path, "/resources") {
			t.Errorf("%s: %+v", name, ps)
		}
	}
}

func TestReferenceToMissing(t *testing.T) {
	live := oneDoc()
	r, ps := Merged(live, "api", map[string]any{"kind": "service", "variables": map[string]any{"DB": "${{ cache.REDIS_URL }}", "OK": "${{ db.ANYTHING }}", "S": "${{ shared.NO }}"},
		"volumes": []any{map[string]any{"volume": "disk", "mountPath": "/x"}}, "sharedVariables": []any{"NOPE", "LOG_LEVEL"}})
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	ep, id, missing, ps := PlanOne("production", "env_1", 1, live, "api", r, Options{})
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	var got []string
	for _, m := range missing {
		got = append(got, m.Kind+" "+m.Name)
	}
	if want := []string{"volume disk", "sharedVariable NOPE", "reference cache.REDIS_URL", "reference shared.NO"}; !reflect.DeepEqual(got, want) {
		t.Errorf("missing %v, want %v", got, want)
	}
	if d := ep.Document.Resources[id]; len(d.Volumes) != 0 || !reflect.DeepEqual(d.SharedVariables, []string{"LOG_LEVEL"}) {
		t.Errorf("document %+v", d)
	}
}

func TestOneSharedVariable(t *testing.T) {
	live := oneDoc()
	ep, _, ps := PlanShared("production", "env_1", 1, live, "REGION", &Var{Value: "eu"}, Options{})
	if len(ps) > 0 || len(ep.Fields) != 1 || len(ep.Resources) != 0 || ep.Document.SharedVariables["REGION"].Value != "eu" || len(live.SharedVariables) != 1 {
		t.Errorf("set: %+v %+v", ep, ps)
	}
	if _, _, ps := PlanShared("production", "env_1", 1, live, "LOG_LEVEL", nil, Options{}); len(ps) != 1 || !strings.Contains(ps[0].Message, "attached to web") {
		t.Errorf("deleted while attached: %+v", ps)
	}
}
