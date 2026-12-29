package api_test

import (
	"context"
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
	nfake "github.com/lu2000luk/kild/plugins/network/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// TestDevboxBuildForNode: a dev box's Dockerfile is built for the node that will
// run it, and not at all when that node could not run it or get it. Every
// refusal says what to do.
func TestDevboxBuildForNode(t *testing.T) {
	h := nodeHarness(t)
	set := func(k string, v any) {
		t.Helper()
		if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, ""); err != nil {
			t.Fatal(k, err)
		}
	}
	set("mesh.check.interval", 200)
	// One late answer on a busy machine, and it would stay away for a minute.
	set("cluster.check.retry", 300)
	for id, f := range map[string]sdk.Factory{"c/container": cfake.New, "c/gvisor": cfake.New, "net/bridge": nfake.New} { // what a node's check asks for
		h.host.Register(component.Definition{ID: id, Mode: component.ModeInProc, Factory: f})
	}
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("boxes")
	m := owner.node("berlin") // an arm64 machine
	owner.waitNode("berlin", func(n nodeView) bool { return n.Usable })
	owner.waitMesh("a node joined", func(v meshView) bool { return v.On && v.Direct == 1 })

	ctx := store.WithActor(context.Background(), "system")
	var steps int
	build := func(node string) (string, error) {
		steps = 0
		return h.api.DevboxBuild(ctx, coding.DevBuild{Env: sandbox.Env{ID: p.Environment.ID, ProjectID: p.Project.ID}, Node: node, Repository: "acme/web", Branch: "main",
			Dockerfile: "Dockerfile", Context: ".", Tag: "devbox_1", Log: func(l string) {
				if strings.HasPrefix(l, "> ") {
					steps++
				}
			}})
	}
	refused := func(what string, texts ...string) {
		t.Helper()
		_, err := build(m.ID)
		if err == nil || steps != 0 {
			t.Fatalf("%s: %v after %d steps", what, err, steps)
		}
		for _, x := range texts {
			if !strings.Contains(err.Error(), x) {
				t.Errorf("%s: %q does not say %q", what, err, x)
			}
		}
	}

	// The server's own registry: only over the network between nodes, and only while it is shared.
	set("registry.mesh", false)
	refused("registry.mesh is off", "berlin", "kild config set registry.mesh true")
	set("registry.mesh", true)
	refused("the registry cannot open there (this machine has no such address)", "berlin", "journalctl -u kild")
	set("mesh.enabled", false)
	owner.waitMesh("switched off", func(v meshView) bool { return !v.On })
	refused("the network is off", "berlin", "kild config set mesh.enabled true")
	if img, err := build(""); err != nil || !strings.Contains(img, "/devbox:") {
		t.Fatalf("the server's own dev box needs no other machine: %q %v", img, err)
	}
	// A dev box's build asks for its microVM as a deployment's does (D359).
	set("builder.isolation", "microvm")
	if _, err := build(""); err == nil || steps != 0 || !strings.Contains(err.Error(), "builder.isolation asks for a microVM") {
		t.Fatalf("it was built beside the others: %v after %d steps", err, steps)
	}
	set("builder.isolation", "container")

	// A registry elsewhere needs no way between the machines.
	set("deploy.build.image_repository", "registry.example/team")
	if img, err := build(m.ID); err != nil || steps == 0 || !strings.HasPrefix(img, "registry.example/team/") {
		t.Fatalf("a registry both reach: %q %v", img, err)
	}

	owner.ok("POST", "/v1/nodes/berlin/cordon", nil, nil)
	refused("closed for new work", "berlin")
	owner.ok("POST", "/v1/nodes/berlin/uncordon", nil, nil)

	// A builder that does not build for the node's processor.
	if runtime.GOARCH == "arm64" {
		return // the node has the server's
	}
	i := slices.IndexFunc(h.host.List(), func(s component.Snapshot) bool { return s.Component == "b/fake" })
	if i < 0 {
		t.Fatal("no builder")
	}
	id := h.host.List()[i].ID
	if _, err := h.host.Update(ctx, id, component.UpdateRequest{Config: json.RawMessage(`{"stepSeconds":0.01,"linesPerStep":1,"platforms":["linux/riscv64"]}`)}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) { // it may start again for this
		if s, err := h.host.Get(id); err == nil && s.State == component.StateServing {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the builder does not come back")
		}
	}
	refused("another processor", "berlin", "arm64", "linux/riscv64 only", "Use image")
}
