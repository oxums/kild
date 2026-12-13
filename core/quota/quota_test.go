package quota_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/quota"
	"github.com/lu2000luk/kild/core/teams/teamstest"
)

func service(name string, cpu, mem, replicas float64) *domain.Resource {
	spec, _ := json.Marshal(map[string]any{"config": map[string]any{"cpuLimit": cpu, "memoryLimit": mem, "replicas": replicas}})
	return &domain.Resource{Kind: domain.KindService, Name: name, Spec: spec}
}

func volume(name string, size float64) *domain.Resource {
	spec, _ := json.Marshal(map[string]any{"config": map[string]any{"sizeBytes": size}})
	return &domain.Resource{Kind: domain.KindVolume, Name: name, Spec: spec}
}

// ids maps a test's short resource keys to stable valid resource ids.
var ids = map[string]string{}

func id(k string) string {
	if ids[k] == "" {
		ids[k] = domain.NewID(domain.PrefixResource)
	}
	return ids[k]
}

func doc(rs map[string]*domain.Resource) *domain.Document {
	d := domain.NewDocument()
	d.Resources = map[string]*domain.Resource{}
	for k, r := range rs {
		d.Resources[id(k)] = r
	}
	return d
}

func TestAllow(t *testing.T) {
	e := teamstest.New(t)
	q := quota.New(e.Cfg)
	s := quota.Scope{WorkspaceID: e.WS.ID, ProjectID: "prj_x"}
	if err := q.Allow(context.Background(), s, quota.CPU, quota.Use{Workspace: 100, Project: 100}, 50); err != nil {
		t.Fatalf("unlimited by default: %v", err)
	}
	e.Set(t, config.Ref{Scope: config.ScopeWorkspace, ID: e.WS.ID}, "quota.workspace.cpu", 4)
	e.Set(t, config.Ref{Scope: config.ScopeProject, ID: "prj_x"}, "quota.project.cpu", 2)
	err := q.Allow(context.Background(), s, quota.CPU, quota.Use{Workspace: 1, Project: 1.5}, 1)
	var qe *quota.Error
	if !quota.IsExceeded(err) || !asErr(err, &qe) || qe.Level != "project" || qe.Setting != "quota.project.cpu" {
		t.Fatalf("project limit: %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "2 vCPU") || !strings.Contains(msg, "quota.project.cpu") {
		t.Fatalf("message does not explain: %s", msg)
	}
	if err := q.Allow(context.Background(), s, quota.CPU, quota.Use{Workspace: 3.5, Project: 0}, 1); !asErr(err, &qe) || qe.Level != "workspace" {
		t.Fatalf("workspace limit: %v", err)
	}
	if err := q.Allow(context.Background(), s, quota.CPU, quota.Use{Workspace: 99, Project: 99}, -1); err != nil {
		t.Fatalf("lowering usage must always pass: %v", err)
	}
	if err := q.Allow(context.Background(), s, "nope", quota.Use{}, 1); err == nil {
		t.Fatal("unknown dimension accepted")
	}
	// Workspace-level default for its projects.
	e.Set(t, config.Ref{Scope: config.ScopeWorkspace, ID: e.WS.ID}, "quota.project.replicas", 3)
	if _, prj := q.Limit(quota.Scope{WorkspaceID: e.WS.ID, ProjectID: "prj_other"}, quota.Replicas); prj != 3 {
		t.Fatalf("workspace default for projects: %v", prj)
	}
}

func asErr(err error, target **quota.Error) bool {
	e, ok := err.(*quota.Error)
	if ok {
		*target = e
	}
	return ok
}

func TestDocumentUsageCountsUnsetLimitsAndGroups(t *testing.T) {
	e := teamstest.New(t)
	q := quota.New(e.Cfg)
	d := doc(map[string]*domain.Resource{
		"a": service("api", 0.5, 512<<20, 2),
		"b": service("worker", 0, 0, 0), // no limits: quota.unset.* (1 vCPU, 1 GiB), one replica
		"v": volume("data", 10<<30),
		"g": {Kind: domain.KindVolume, Name: "grouped", VolumeGroup: "grp", Spec: json.RawMessage(`{"config":{"sizeBytes":5}}`)},
	})
	d.VolumeGroups = map[string]domain.VolumeGroup{"grp": {MaxBytes: 1 << 30}}
	u := q.DocumentUsage(quota.Scope{WorkspaceID: e.WS.ID}, d)
	if u[quota.CPU] != 2 || u[quota.Memory] != float64(1<<30+1<<30) || u[quota.Replicas] != 3 || u[quota.Services] != 2 ||
		u[quota.Volumes] != 2 || u[quota.VolumeBytes] != float64(10<<30+1<<30) {
		t.Fatalf("usage: %v", u)
	}
}

func TestAdmitDocument(t *testing.T) {
	e := teamstest.New(t)
	q := quota.New(e.Cfg)
	ctx := context.Background()
	other := doc(map[string]*domain.Resource{"o": service("other", 2, 1<<30, 1)})
	e.Project(t, "other", other)
	d := doc(map[string]*domain.Resource{"a": service("api", 1, 1<<30, 1), "v": volume("v", 1<<30)})
	prj, env := e.Project(t, "mine", d)
	if err := q.AdmitDocument(ctx, e.St, prj, env.ID, d, id("a")); err != nil {
		t.Fatalf("no quota: %v", err)
	}
	e.Set(t, config.Ref{Scope: config.ScopeWorkspace, ID: e.WS.ID}, "quota.workspace.cpu", 3)
	if err := q.AdmitDocument(ctx, e.St, prj, env.ID, d, id("a")); err != nil {
		t.Fatalf("at the limit (3 of 3) must pass: %v", err)
	}
	bigger := doc(map[string]*domain.Resource{"a": service("api", 1, 1<<30, 2), "v": volume("v", 1<<30)})
	err := q.AdmitDocument(ctx, e.St, prj, env.ID, bigger, id("a"))
	if !quota.IsExceeded(err) || !strings.Contains(err.Error(), "api uses 2 vCPU") {
		t.Fatalf("scale-up past the limit: %v", err)
	}
	if err := q.AdmitDocument(ctx, e.St, prj, env.ID, bigger, id("v")); err != nil {
		t.Fatalf("a volume does not use CPU: %v", err)
	}
	e.Set(t, config.Ref{Scope: config.ScopeProject, ID: prj.ID}, "quota.project.volumes", 1)
	two := doc(map[string]*domain.Resource{"a": service("api", 1, 1<<30, 1), "v": volume("v", 1<<30), "w": volume("w", 1)})
	if err := q.AdmitDocument(ctx, e.St, prj, env.ID, two, id("w")); !quota.IsExceeded(err) {
		t.Fatalf("second volume: %v", err)
	}
	rep, err := q.Measure(ctx, e.St, e.WS.ID)
	if err != nil || rep.Usage[quota.CPU] != 3 || rep.Projects[prj.ID].Limits[quota.Volumes] != 1 || rep.Limits[quota.CPU] != 3 || len(rep.Dims) != len(quota.Dims) {
		t.Fatalf("report: %+v %v", rep, err)
	}
}
