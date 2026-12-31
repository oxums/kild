package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
	"time"
)

type staticUploadOut struct {
	Deploy       string
	Missing      []string
	MissingBytes int64
	Files        int
}

func sha(b string) string {
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

func (c *client) putBlob(hash, deploy, body string) int {
	c.h.t.Helper()
	req, _ := http.NewRequest("PUT", c.h.srv.URL+"/v1/static/blobs/"+hash+"?deploy="+deploy, bytes.NewReader([]byte(body)))
	res, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func (c *client) waitDeployment(id string) string {
	c.h.t.Helper()
	var out struct {
		Deployment struct{ State, Message string }
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		c.ok("GET", "/v1/deployments/"+id, nil, &out)
		switch out.Deployment.State {
		case "active", "failed", "crashed", "cancelled", "superseded":
			return out.Deployment.State
		}
	}
	c.h.t.Fatalf("deployment %s never settled: %+v", id, out)
	return ""
}

// Every static route answers (the Huma embedded-input gotcha would 404 them):
// an upload sends only what is missing, commit refuses until all is sent,
// the file list follows the live deployment, and rollback picks kept ones only.
func TestStaticAPI(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("docs")
	env := p.Environment.ID
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Docs", "kind": "static", "config": map[string]any{"spa": true, "domains": []map[string]any{{"kind": "custom", "host": "panel.example.com"}}}}}, nil)
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	site := resourcesOrDraft(owner, env)["Docs"]
	if site == "" {
		t.Fatal("the static site was not created")
	}
	base := "/v1/static/" + site

	var view struct {
		ID          string
		Deployments []struct{ ID string }
	}
	owner.ok("GET", base, nil, &view)
	if view.ID != site {
		t.Fatalf("site view %+v", view)
	}

	owner.fails(400, "bad_files", "POST", base+"/deploys", map[string]any{"files": []map[string]any{{"path": "../etc/passwd", "hash": sha("x"), "size": 1}}})
	owner.fails(400, "bad_files", "POST", base+"/deploys", map[string]any{"files": []map[string]any{
		{"path": "A.html", "hash": sha("a"), "size": 1}, {"path": "a.html", "hash": sha("a"), "size": 1}}})

	deploy := func(index string) string {
		t.Helper()
		files := []map[string]any{{"path": "index.html", "hash": sha(index), "size": len(index)}, {"path": "assets/app.3f2a9c1d.js", "hash": sha("js"), "size": 2}}
		var u staticUploadOut
		owner.ok("POST", base+"/deploys", map[string]any{"files": files, "message": "v " + index}, &u)
		owner.ok("GET", base+"/deploys/"+u.Deploy, nil, &u)
		if len(u.Missing) > 0 {
			owner.fails(409, "missing_files", "POST", base+"/deploys/"+u.Deploy+"/commit", nil)
		}
		for _, m := range u.Missing {
			body := map[string]string{sha(index): index, sha("js"): "js"}[m]
			if got := owner.putBlob(m, u.Deploy, body+"!"); got < 400 {
				t.Fatalf("a blob with the wrong bytes was taken: %d", got)
			}
			if got := owner.putBlob(m, u.Deploy, body); got != http.StatusCreated {
				t.Fatalf("put blob: %d", got)
			}
		}
		var c struct {
			Deployment struct{ ID string }
			PreviewURL string
		}
		owner.ok("POST", base+"/deploys/"+u.Deploy+"/commit", nil, &c)
		if !strings.HasPrefix(c.PreviewURL, "https://") || !strings.Contains(c.PreviewURL, strings.TrimPrefix(c.Deployment.ID, "dep_")+"--docs.") {
			t.Fatalf("commit's preview URL %q", c.PreviewURL)
		}
		if st := owner.waitDeployment(c.Deployment.ID); st != "active" {
			t.Fatalf("deployment %s: %s", c.Deployment.ID, st)
		}
		return c.Deployment.ID
	}
	first := deploy("<h1>one</h1>")
	owner.ok("POST", "/v1/environments/"+env+"/changeset/changes", portChange(site), nil) // it gives its name away
	owner.ok("POST", "/v1/environments/"+env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	// The second upload shares the asset: only the new page is missing.
	var u staticUploadOut
	owner.ok("POST", base+"/deploys", map[string]any{"files": []map[string]any{
		{"path": "index.html", "hash": sha("<h1>two</h1>"), "size": 12}, {"path": "assets/app.3f2a9c1d.js", "hash": sha("js"), "size": 2}}}, &u)
	if len(u.Missing) != 1 || u.Missing[0] != sha("<h1>two</h1>") {
		t.Fatalf("second upload asks for %v", u.Missing)
	}
	second := deploy("<h1>two</h1>")

	// Every kept deployment has its own preview address, the live one too (D304).
	var pv struct {
		Deployments []struct {
			DeploymentID, PreviewURL string
			Live                     bool
		}
		PreviewsOff string
	}
	owner.ok("GET", base, nil, &pv)
	urls := map[string]string{}
	for _, d := range pv.Deployments {
		urls[d.DeploymentID] = d.PreviewURL
	}
	if pv.PreviewsOff != "" || urls[first] == "" || urls[second] == "" || urls[first] == urls[second] {
		t.Fatalf("preview URLs %+v", pv)
	}

	var files struct {
		Files []struct {
			Path      string
			Immutable bool
		}
	}
	owner.ok("GET", base+"/files", nil, &files)
	if len(files.Files) != 2 || files.Files[0].Path != "/assets/app.3f2a9c1d.js" || !files.Files[0].Immutable {
		t.Fatalf("files %+v", files)
	}
	owner.ok("GET", base+"/files?deployment="+first, nil, &files)

	owner.fails(404, "", "POST", base+"/rollback", map[string]any{"deployment": second + "x"})
	h.set("server.public_url", "https://panel.example.com") // which is the dashboard's now
	owner.fails(409, "domain_taken", "POST", base+"/rollback", map[string]any{"deployment": first})
	h.set("server.public_url", "")
	var rb struct{ ID string }
	owner.ok("POST", base+"/rollback", map[string]any{"deployment": first}, &rb)
	if st := owner.waitDeployment(rb.ID); st != "active" {
		t.Fatalf("rollback: %s", st)
	}

	// Detection needs a repository; a missing one is refused by the schema, which proves the route.
	owner.fails(422, "", "POST", "/v1/static/detect", map[string]any{"projectId": p.Project.ID})
}
