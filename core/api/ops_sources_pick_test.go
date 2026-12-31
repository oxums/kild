package api_test

import (
	"net/url"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/domain"
)

// The pickers list what somebody may use in the project, and a coding task follows the same setting.
func TestSourcePickers(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	h.fakes()
	p := owner.project("web")
	viewer, _ := h.member(owner, p, "vera@example.com", domain.ProjectViewer)
	editor, _ := h.member(owner, p, "ed@example.com", domain.ProjectEditor)
	stranger, _ := h.member(owner, p, "sam@example.com", "")

	list := "/v1/sources/repositories?projectId=" + p.Project.ID
	var repos api.SourceRepos
	editor.ok("GET", list, nil, &repos)
	if len(repos.Items) == 0 || repos.Sources != 1 || len(repos.Problems) != 0 || !repos.Items[0].PullRequests || repos.Items[0].Component != "g/fake" {
		t.Fatalf("repositories %+v", repos)
	}
	r := repos.Items[0]
	branches := "/v1/sources/" + r.InstanceID + "/branches?projectId=" + p.Project.ID + "&repository=" + url.QueryEscape(r.FullName)
	var b api.SourceBranches
	editor.ok("GET", branches, nil, &b)
	if b.DefaultBranch != r.DefaultBranch || !slices.Contains(b.Names, r.DefaultBranch) || b.More {
		t.Errorf("branches %+v", b)
	}
	if editor.ok("GET", branches+"&q=release", nil, &b); !slices.Equal(b.Names, []string{"release/1.x"}) {
		t.Errorf("found %+v", b)
	}
	for _, path := range []string{list, branches} {
		viewer.fails(403, "", "GET", path, nil)
		stranger.fails(404, "", "GET", path, nil)
	}

	h.set("sources.github.share", "admins")
	task := map[string]any{"prompt": "Fix it", "repository": r.FullName, "headless": true}
	for _, path := range []string{list, branches} {
		editor.fails(403, "source_not_shared", "GET", path, nil)
	}
	editor.fails(403, "source_not_shared", "POST", "/v1/environments/"+p.Environment.ID+"/coding-tasks", task)
	task["repository"] = "web"
	editor.fails(422, "", "POST", "/v1/environments/"+p.Environment.ID+"/coding-tasks", task)
}
