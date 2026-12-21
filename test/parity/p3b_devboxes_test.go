package parity

import (
	"strings"
	"testing"
)

// P3b dev boxes (docs/30, workspaces builder, D212, D291-D294): a dev box
// from a repository answers at once with its sandbox and sets itself up in
// the background. On a backend with a shell (c/gvisor) the setup reaches
// running: devcontainer.json's create command is in its log and its
// forwarded port is served, privately (the owner's URL carries the token).
// c/fake's pretend shell cannot run the setup scripts, so there the setup
// ends in setup_failed with what, why and how to fix it; the core test
// TestDevboxSetup (core/coding) checks the full setup on a scripted backend.
// Either way the dev box stops, starts again and is deleted only when confirmed.

func TestDevboxesLifecycle(t *testing.T) {
	c := item(t, "devboxes.lifecycle")
	p := newProject(t, c)
	base := "/v1/projects/" + p.ID + "/devboxes"
	type port struct {
		Port                int
		URL, OpenURL, State string
		Editor              bool
	}
	type box struct {
		ID, State, Message, SandboxID string
		Ports                         []port
	}
	var b box
	c.ok(t, "POST", base, map[string]any{"repository": "acme/docs", "name": "docs"}, &b)
	if b.State != "creating" || b.SandboxID == "" {
		t.Fatalf("create: %+v: want state creating with its sandbox", b)
	}
	var v struct {
		Devbox box
		Log    []string
		Owner  bool
	}
	eventually(t, func() string {
		return "the dev box never finished its setup: " + v.Devbox.State + " " + v.Devbox.Message
	}, func() bool {
		c.ok(t, "GET", "/v1/devboxes/"+b.ID, nil, &v)
		return v.Devbox.State == "running" || v.Devbox.State == "setup_failed"
	})
	if !v.Owner || len(v.Log) == 0 {
		t.Fatalf("get: owner %v, log %v", v.Owner, v.Log)
	}
	if v.Devbox.State == "running" {
		served := false
		for _, pt := range v.Devbox.Ports {
			served = served || pt.URL != "" && strings.Contains(pt.OpenURL, "kild_token=")
		}
		if !served {
			t.Fatalf("ports: %+v: want a forwarded port with the owner's URL", v.Devbox.Ports)
		}
	} else if !strings.Contains(v.Devbox.Message, "Rebuild") {
		t.Fatalf("setup failed without the way out: %q", v.Devbox.Message)
	}

	c.ok(t, "POST", "/v1/devboxes/"+b.ID+"/stop", nil, &b)
	if b.State != "stopped" {
		t.Fatalf("stop: %+v", b)
	}
	c.ok(t, "POST", "/v1/devboxes/"+b.ID+"/start", nil, &b)
	if b.State != "starting" && b.State != "running" {
		t.Fatalf("start: %+v", b)
	}
	c.fails(t, 428, "confirmation_required", "DELETE", "/v1/devboxes/"+b.ID, nil)
	c.ok(t, "DELETE", "/v1/devboxes/"+b.ID+"?confirm=true", nil, nil)
	c.fails(t, 404, "not_found", "GET", "/v1/devboxes/"+b.ID, nil)
}
