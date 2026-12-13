package api_test

import (
	"io"
	"testing"
)

type fileView struct {
	ID, Path, Source string
	Sealed           bool
	SizeBytes        int64
	Content          *string
}

// TestFilesPortsCronThroughAPI: file mounts are validated, listed and
// downloaded (secret content never inlined); TCP/UDP public ports are
// allocated on create, kept on edits without one, and refused when taken;
// run-now on a service without a schedule explains itself.
func TestFilesPortsCronThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	p := owner.project("rt")
	env := "/v1/environments/" + p.Environment.ID
	web, _ := owner.stageService(p.Environment.ID, "web")
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil) // /v1/resources/{id} finds applied resources
	change := func(patch map[string]any) map[string]any {
		return map[string]any{"op": "update", "resourceId": web, "patch": patch}
	}

	// Validation at the trust boundary.
	owner.fails(422, "invalid", "POST", env+"/changeset/changes", change(map[string]any{"files": []map[string]any{{"path": "etc/x", "content": "a"}}}))
	owner.fails(409, "mount_path_taken", "POST", env+"/changeset/changes", change(map[string]any{"files": []map[string]any{
		{"path": "/etc/a.conf", "content": "a"}, {"path": "/etc/a.conf", "content": "b"}}}))

	owner.ok("POST", env+"/changeset/changes", change(map[string]any{"files": []map[string]any{
		{"path": "/etc/app.conf", "content": "port=${{ PORT }}", "template": true},
		{"path": "/run/secret.key", "content": "hunter2", "sealed": true},
	}}), nil)
	var fs []fileView
	owner.ok("GET", "/v1/resources/"+web+"/files", nil, &fs)
	if len(fs) != 2 || fs[0].Path != "/etc/app.conf" || fs[0].Content == nil || *fs[0].Content != "port=${{ PORT }}" || !fs[1].Sealed || fs[1].Content != nil || fs[1].SizeBytes != 0 {
		t.Fatalf("files: %+v", fs)
	}
	res := owner.do("GET", "/v1/resources/"+web+"/files/"+fs[1].ID+"/content", nil, nil)
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || string(b) != "hunter2" {
		t.Fatalf("secret download for an editor: %d %q", res.StatusCode, b)
	}

	// Ports: allocated on create, kept by an edit that sends none, refused when taken.
	var cs changeset
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "echo", "kind": "service",
		"source": map[string]string{"image": "python:3-alpine"}, "config": map[string]any{"domains": []map[string]any{{"kind": "tcp", "port": 7000}, {"kind": "udp", "port": 7001}}}}}, &cs)
	var echo string
	for _, c := range cs.Changes {
		if c.Op == "create" && c.ResourceID != web {
			echo = c.ResourceID
		}
	}
	ports := func() (tcp, udp float64) {
		var v struct {
			Resources []struct {
				ID     string
				Config map[string]any
			}
		}
		owner.ok("GET", env+"/view", nil, &v)
		for _, r := range v.Resources {
			if r.ID != echo {
				continue
			}
			ds, _ := r.Config["domains"].([]any)
			for _, d := range ds {
				m := d.(map[string]any)
				pp, _ := m["publicPort"].(float64)
				if m["kind"] == "tcp" {
					tcp = pp
				} else {
					udp = pp
				}
			}
		}
		return
	}
	tcp, udp := ports()
	if tcp == 0 || udp == 0 {
		t.Fatalf("no public ports allocated on create: tcp %v udp %v", tcp, udp)
	}
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "update", "resourceId": echo, "patch": map[string]any{"config": map[string]any{
		"domains": []map[string]any{{"kind": "tcp", "port": 7000}, {"kind": "udp", "port": 7001}}}}}, nil)
	if t2, u2 := ports(); t2 != tcp || u2 != udp {
		t.Fatalf("an edit without publicPort moved the ports: %v/%v → %v/%v", tcp, udp, t2, u2)
	}
	owner.fails(409, "port_taken", "POST", env+"/changeset/changes", change(map[string]any{"config": map[string]any{
		"domains": []map[string]any{{"kind": "tcp", "port": 80, "publicPort": tcp}}}}))

	// Cron: nothing scheduled yet.
	owner.fails(409, "no_cron", "POST", "/v1/resources/"+web+"/cron/run", nil)
}
