package parity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// P3b forgebuild (docs/30, forgebuild builder, D216, D299-D302): a service
// with the "GitLab CI artifact" builder waits for its commit's pipeline on
// a fake GitLab; the job failed, so the deployment is skipped and names the
// pipeline, as b/gh does for a failed workflow run.

// fakeGitLab answers the pipeline and job calls b/gl makes for one project.
func fakeGitLab(t *testing.T, project, status string) (*httptest.Server, *sync.Map) {
	t.Helper()
	seen := &sync.Map{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.EscapedPath(), true)
		w.Header().Set("Content-Type", "application/json")
		pre := "/api/v4/projects/" + strings.ReplaceAll(project, "/", "%2F")
		pipe := map[string]any{"id": 77, "iid": 3, "status": status, "ref": "main", "sha": "0123456789abcdef0123456789abcdef01234567",
			"web_url": srv.URL + "/" + project + "/-/pipelines/77", "created_at": "2026-12-20T10:00:00Z"}
		switch r.URL.EscapedPath() {
		case pre + "/pipelines":
			_ = json.NewEncoder(w).Encode([]any{pipe})
		case pre + "/pipelines/77/jobs":
			_ = json.NewEncoder(w).Encode([]any{map[string]any{"id": 701, "name": "build", "stage": "build", "status": status,
				"web_url": srv.URL + "/" + project + "/-/jobs/701"}})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Not found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func TestForgebuildGitLabSkips(t *testing.T) {
	c := item(t, "forgebuild.gl-builder")
	name := fmt.Sprintf("glapp%d", seq.Add(1))
	gl, seen := fakeGitLab(t, "acme/"+name, "failed")
	newComponent(t, c, "b/gl", "parity-gl-"+name, map[string]any{"apiURL": gl.URL + "/api/v4", "token": "glpat-parity", "pollIntervalSeconds": 1})

	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": name, "kind": "service", "source": map[string]string{"repo": "gitlab.com/acme/" + name, "branch": "main"},
		"config": map[string]any{"builder": "gitlab", "glJob": "build", "ghExecutable": "app"}})
	p.apply(t, true, "parity: b/gl")
	var d deployment
	eventually(t, func() string { return fmt.Sprintf("the b/gl deployment never finished: %+v", d) }, func() bool {
		ds := p.deployments(t, id)
		if len(ds) == 0 {
			return false
		}
		d = ds[0]
		return d.State != "queued" && d.State != "building" && d.State != "deploying"
	})
	if _, ok := seen.Load("/api/v4/projects/acme%2F" + name + "/pipelines/77/jobs"); !ok {
		t.Errorf("b/gl never asked GitLab for the pipeline's jobs (deployment %+v)", d)
	}
	if d.State != "skipped" || !strings.Contains(d.Message, "pipeline #77") || !strings.Contains(d.Message, "failed") {
		t.Errorf("a failed CI job should skip the deployment and name the pipeline; got %s: %q", d.State, d.Message)
	}
}
