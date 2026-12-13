package api

import (
	"testing"

	"github.com/lu2000luk/kild/core/quota"
)

func TestQuotaReportUsesMeasuredDatabaseSizes(t *testing.T) {
	s, _ := newInternal(t)
	fresh := &quota.Report{WorkspaceID: "ws_1"}
	if s.withDBSizes(fresh); len(fresh.Unmeasured) != 1 || fresh.Unmeasured[0] != quota.DatabaseBytes {
		t.Fatalf("before the first measurement: %+v", fresh)
	}
	s.data.mu.Lock()
	s.data.sizes = map[string]dbSize{
		"res_a": {Project: "prj_1", Workspace: "ws_1", Bytes: 100},
		"res_b": {Project: "prj_1", Workspace: "ws_1", Bytes: 50},
		"res_c": {Project: "prj_2", Workspace: "ws_1", Bytes: 7},
		"res_d": {Project: "prj_9", Workspace: "ws_other", Bytes: 1000},
	}
	s.data.mu.Unlock()
	rep := &quota.Report{WorkspaceID: "ws_1", Usage: quota.Usage{quota.CPU: 2}, Projects: map[string]quota.ProjectUse{"prj_1": {Usage: quota.Usage{quota.CPU: 1}}}}
	s.withDBSizes(rep)
	if rep.Usage[quota.DatabaseBytes] != 157 || rep.Usage[quota.CPU] != 2 {
		t.Fatalf("workspace: %v", rep.Usage)
	}
	if rep.Projects["prj_1"].Usage[quota.DatabaseBytes] != 150 || rep.Projects["prj_1"].Usage[quota.CPU] != 1 || rep.Projects["prj_2"].Usage[quota.DatabaseBytes] != 7 {
		t.Fatalf("projects: %+v", rep.Projects)
	}
	if _, ok := rep.Projects["prj_9"]; ok {
		t.Fatal("another workspace's database counted")
	}
}
