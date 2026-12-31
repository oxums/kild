package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes/nodetest"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const builtHere = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// ownBuilder is the server's own builder: it packs a source for other machines,
// and an image that it builds itself exists by name only.
type ownBuilder struct {
	builderv1connect.UnimplementedBuilderServiceHandler
}

func (ownBuilder) PackSource(_ context.Context, r *connect.Request[builderv1.PackSourceRequest], s *connect.ServerStream[builderv1.PackSourceResponse]) error {
	return s.Send(&builderv1.PackSourceResponse{Part: &builderv1.PackSourceResponse_Data{Data: []byte("the files of " + r.Msg.Source.GetGit().GetUrl())}})
}

func (ownBuilder) Build(_ context.Context, r *connect.Request[builderv1.BuildRequest], s *connect.ServerStream[builderv1.BuildResponse]) error {
	return s.Send(result(r.Msg.ImageRef, builtHere))
}

func result(ref, digest string) *builderv1.BuildResponse {
	return &builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: &builderv1.BuildResult{ImageRef: ref, Digest: digest}}}
}

// buildHarness is a server that takes machines, builds and keeps images.
func buildHarness(t *testing.T) *harness {
	h := nodeHarness(t, func(o *api.Options) {
		o.Host.Register(component.Definition{ID: "b/dockerfile", Mode: component.ModeInProc, Factory: func(*sdk.Env) (*sdk.Plugin, error) {
			return &sdk.Plugin{Info: sdk.Info{ID: "b/dockerfile", Kind: "builder", Version: "0.1.0", DisplayName: "Dockerfile", Contracts: map[string][]string{"builder": {"1.0"}}},
				Configure: func(context.Context, json.RawMessage) error { return nil },
				Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
					mux.Handle(builderv1connect.NewBuilderServiceHandler(ownBuilder{}, opts...))
				}}, nil
		}})
	})
	h.fakes()
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
	ctx := store.WithActor(context.Background(), "system")
	snap, err := h.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "b/dockerfile", Name: "b/dockerfile"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.SetDefaultComponentInstance(ctx, "b", snap.ID); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if s, err := h.host.Get(snap.ID); err == nil && s.State == component.StateServing {
			return h
		} else if time.Now().After(end) {
			t.Fatalf("the builder does not serve: %+v %v", s, err)
		}
	}
}

type builtView struct {
	State, ImageDigest, Message string
	BuiltOn                     *struct {
		Node, Name, Architecture, Wait string
		Emulated                       bool
	}
}

// builderNode joins a machine that says that it can build, with this processor and role.
func (c *client) builderNode(name, arch, role string, build func(context.Context, *nodetest.Machine, *builderv1.BuildRequest) (digest string, err error)) *nodetest.Machine {
	c.h.t.Helper()
	var j nodeJoin
	c.ok("POST", "/v1/nodes/join-tokens", map[string]any{"name": name, "role": role}, &j)
	m := nodetest.Join(c.h.t, j.Token, []string{j.Listener.Address}, name+".example", func(m *nodetest.Machine) {
		m.Arch.Store(arch)
		m.Builds.Store(&nodev1.NodeBuilds{DiskFree: 1 << 40})
		m.Build = func(ctx context.Context, r *builderv1.BuildRequest, send func(*builderv1.BuildResponse) error) error {
			digest, err := build(ctx, m, r)
			if err != nil {
				return connect.NewError(connect.CodeAborted, err)
			}
			return send(result("evil.example/other:latest", digest))
		}
	})
	c.waitNode(name, func(n nodeView) bool { return n.Role == role && n.Builds.OK })
	return m
}

// built is a service that is built from a repository, with one secret.
type built struct {
	*client
	env, id string
}

func (c *client) built(project string) built {
	c.h.t.Helper()
	b := built{client: c, env: "/v1/environments/" + c.project(project).Environment.ID}
	var cs changeset
	c.ok("POST", b.env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{"name": "web", "kind": "service", "source": map[string]string{"repo": "github.com/acme/web"},
		"config": map[string]any{"builder": "dockerfile"}}}, &cs)
	b.id = cs.Changes[0].ResourceID
	c.ok("POST", b.env+"/changeset/changes", map[string]any{"op": "update", "resourceId": b.id, "patch": map[string]any{"sealedVariables": map[string]any{"API_KEY": "sk_live_1"}}}, nil)
	return b
}

// deploy builds it anew.
func (b built) deploy() (id string) {
	b.h.t.Helper()
	b.ok("POST", b.env+"/changeset/changes", map[string]any{"op": "update", "resourceId": b.id, "patch": map[string]any{"config": map[string]any{"dockerfilePath": "Dockerfile." + domain.NewID("x")}}}, nil)
	var out struct {
		Deployments []struct{ ID string }
	}
	b.ok("POST", b.env+"/changeset/apply", map[string]any{"deploy": true}, &out)
	return out.Deployments[0].ID
}

func (b built) see(id, what string, ok func(builtView) bool) (v builtView) {
	b.h.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var out struct{ Deployment builtView }
		b.ok("GET", "/v1/deployments/"+id, nil, &out)
		if v = out.Deployment; ok(v) {
			return v
		} else if time.Now().After(end) {
			b.h.t.Fatalf("%s: %+v, built on %+v", what, v, v.BuiltOn)
		}
	}
}

// TestBuildOnAnotherMachine is the owner's case over real connections: the
// services run on this processor, and a machine with another one builds for them.
// Nobody set anything but what that machine is for.
func TestBuildOnAnotherMachine(t *testing.T) {
	h := buildHarness(t)
	owner := h.setupOwner()
	other := map[bool]string{true: "arm64", false: "amd64"}[runtime.GOARCH == "amd64"]
	type job struct {
		r     *builderv1.BuildRequest
		files string
		end   chan bool // hand the image in; closed: never
	}
	jobs := make(chan job, 1)
	made := make(chan string, 1)
	m := owner.builderNode("x64", other, "builds", func(ctx context.Context, m *nodetest.Machine, r *builderv1.BuildRequest) (string, error) {
		status, _, files, err := m.Ask(ctx, "GET", "/build/"+r.GetRemote().GetRight()+"/source", "", nil)
		if err != nil || status != http.StatusOK {
			return "", errors.Join(err, errors.New("no source: "+files))
		}
		j := job{r, files, make(chan bool)}
		jobs <- j
		select {
		case <-j.end:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		digest, err := m.HandIn(ctx, r, runtime.GOARCH, "a layer")
		made <- digest
		return "sha256:" + strings.Repeat("e", 64), err // not what it handed in
	})
	next := func() job {
		t.Helper()
		select {
		case j := <-jobs:
			return j
		case <-time.After(20 * time.Second):
			t.Fatal("the machine was never asked to build")
			return job{}
		}
	}
	caches := deploy.ToolCacheSecrets // api.New sets it
	deploy.ToolCacheSecrets = func(context.Context, *domain.Deployment, string, string, time.Duration) (map[string]string, *builderv1.FolderCaches, []string) {
		return map[string]string{"TURBO_TOKEN": "of the server's cache"}, nil, nil
	}
	t.Cleanup(func() { deploy.ToolCacheSecrets = caches })

	web := owner.built("shop")
	first := web.deploy()
	j := next()
	if j.files != "the files of https://git.example.com/acme/web.git" || !slices.Equal(j.r.Platforms, []string{"linux/" + runtime.GOARCH}) || strings.Contains(j.r.String(), "git.example.com") {
		t.Fatalf("it got %q and %s", j.files, j.r)
	}
	if s := j.r.Secrets; len(s) != 1 || s[0].Id != "API_KEY" || s[0].Value != "sk_live_1" {
		t.Errorf("it gets the secrets of what it builds and no others: %v", s)
	}
	v := web.see(first, "its page says where it is built", func(v builtView) bool { return v.State == "building" && v.BuiltOn != nil })
	if b := v.BuiltOn; b.Node != m.ID || b.Name != "x64" || b.Architecture != other || !b.Emulated || b.Wait != "" {
		t.Errorf("built on %+v", b)
	}
	n := owner.waitNode("x64", func(n nodeView) bool { return len(n.Work) == 1 })
	if w := n.Work[0]; w.Kind != "build" || w.Name != "web" || w.ID != first || !w.Running {
		t.Errorf("its work: %+v", w)
	}
	if q := owner.fails(http.StatusPreconditionRequired, "confirmation_required", "POST", "/v1/nodes/x64/drain", nil); !strings.Contains(q.Detail, "Built there, and waited for: web") {
		t.Errorf("emptying it asks %q", q.Detail)
	}
	// What it is for changes under the build, which goes on.
	owner.ok("PUT", "/v1/nodes/x64/role", map[string]any{"role": "services"}, nil)
	close(j.end)
	v = web.see(first, "it runs what was handed in", func(v builtView) bool { return v.State == "active" })
	if digest := <-made; !strings.HasSuffix(v.ImageDigest, "@"+digest) || strings.Contains(v.ImageDigest, "evil") || v.BuiltOn.Name != "x64" {
		t.Errorf("handed in %s, running %q, built on %+v", digest, v.ImageDigest, v.BuiltOn)
	}
	owner.waitNode("x64", func(n nodeView) bool { return len(n.Work) == 0 })

	// The right ended with the build, and who tries it again is written down.
	right := "/build/" + j.r.GetRemote().GetRight()
	for _, path := range []string{right + "/source", right + "/v2/" + strings.SplitN(j.r.ImageRef, "/", 2)[1] + "/manifests/latest", "/build/x/source"} {
		if status, _, body, err := m.Ask(t.Context(), "GET", path, "", nil); err != nil || status != http.StatusForbidden && status != http.StatusNotFound || strings.Contains(body, "the files") {
			t.Errorf("%s after the build: %d %s %v", path, status, body, err)
		}
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var log struct {
			Items []struct{ TargetName string }
		}
		owner.ok("GET", "/v1/audit?action=node.build.refused&limit=10", nil, &log)
		if len(log.Items) >= 2 && log.Items[0].TargetName == "x64" {
			break
		} else if time.Now().After(end) {
			t.Fatalf("the audit log does not say what it tried: %+v", log.Items)
		}
	}

	// A machine for services only builds no more, so the server does.
	second := web.deploy()
	if v := web.see(second, "the server builds", func(v builtView) bool { return v.State == "active" }); !strings.HasSuffix(v.ImageDigest, "@"+builtHere) || v.BuiltOn != nil {
		t.Errorf("with one machine that builds nobody asks where, and it says %+v, %q", v.BuiltOn, v.ImageDigest)
	}

	// A machine that is removed in the middle of a build: the next one takes it.
	owner.ok("PUT", "/v1/nodes/x64/role?confirm=true", map[string]any{"role": "builds"}, nil)
	third := web.deploy()
	next()
	owner.ok("DELETE", "/v1/nodes/x64?confirm=x64&work=leave", nil, nil)
	if v := web.see(third, "the server takes over", func(v builtView) bool { return v.State == "active" }); !strings.HasSuffix(v.ImageDigest, "@"+builtHere) || v.BuiltOn == nil || v.BuiltOn.Name != "server" {
		t.Errorf("after the machine was removed: %+v, %q", v.BuiltOn, v.ImageDigest)
	}
}

// TestBaseImagesOfAMachine: this server looks for newer versions of what a build
// started from. When a node names it, that must not lead into the server's own network.
func TestBaseImagesOfAMachine(t *testing.T) {
	buildHarness(t)
	var asked atomic.Int32
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Docker-Content-Digest", builtHere)
	}))
	t.Cleanup(inside.Close)
	for i, on := range []*deploy.BuiltOn{{Node: "node_1"}, {Node: "server"}, nil} {
		deploy.ResultObserver(t.Context(), &domain.Deployment{ID: "dep_1", ResourceID: "res_1", EnvironmentID: "env_1"}, &deploy.Snapshot{BuiltOn: on}, "",
			&builderv1.BuildResult{BaseImages: []*builderv1.BaseImage{{Ref: strings.TrimPrefix(inside.URL, "http://") + "/app:1"}}})
		if n := asked.Load(); n != int32(i) { //nolint:gosec // 0 to 2
			t.Fatalf("built on %+v, and %d requests so far", on, n)
		}
	}
}

// TestBuildWaitsForAMachine: with the server for services only, a build waits for
// a machine that is away, says so, and fails at once when none may build.
func TestBuildWaitsForAMachine(t *testing.T) {
	h := buildHarness(t)
	owner := h.setupOwner()
	m := owner.builderNode("x64", runtime.GOARCH, "services_and_builds", func(ctx context.Context, m *nodetest.Machine, r *builderv1.BuildRequest) (string, error) {
		return m.HandIn(ctx, r, runtime.GOARCH, "a layer")
	})
	owner.ok("PUT", "/v1/nodes/server/role", map[string]any{"role": "services"}, nil)
	m.Cut()
	owner.waitNode("x64", func(n nodeView) bool { return n.Stale })
	web := owner.built("shop")
	id := web.deploy()
	if v := web.see(id, "it waits", func(v builtView) bool { return v.State == "building" && v.BuiltOn != nil }); !strings.HasPrefix(v.BuiltOn.Wait, "Waiting for a machine to build on. ") || v.BuiltOn.Name != "" {
		t.Errorf("it waits, and says %+v", v.BuiltOn)
	}
	m.Connect()
	if v := web.see(id, "the machine is back", func(v builtView) bool { return v.State == "active" }); v.BuiltOn.Name != "x64" || v.BuiltOn.Emulated || v.BuiltOn.Wait != "" {
		t.Errorf("built on %+v", v.BuiltOn)
	}
	owner.ok("PUT", "/v1/nodes/x64/role?confirm=true", map[string]any{"role": "services"}, nil)
	v := web.see(web.deploy(), "nobody may build", func(v builtView) bool { return v.State == "failed" })
	for _, want := range []string{"Nothing was built. ", "kild nodes role x64 both", "kild config set build.nodes.use_server true"} {
		if !strings.Contains(v.Message, want) {
			t.Errorf("%q does not say %q", v.Message, want)
		}
	}
	if v.BuiltOn != nil {
		t.Errorf("no machine built it, and it says %+v", v.BuiltOn)
	}
}

// TestWhatAMachineIsFor: nothing changes by itself when a machine joins, whoever
// lets one build hears what it will see, and one that only builds is no place for
// anything else.
func TestWhatAMachineIsFor(t *testing.T) {
	h := nodeHarness(t)
	h.fakes()
	owner := h.setupOwner()
	owner.node("berlin")
	owner.fails(http.StatusUnprocessableEntity, "", "POST", "/v1/nodes/join-tokens", map[string]any{"name": "rome", "role": "everything"})
	for to, only := range map[string]bool{"builds": true, "services_and_builds": false} { // the installer asks for containerd only where services run
		var j nodeJoin
		if owner.ok("POST", "/v1/nodes/join-tokens", map[string]any{"name": "rome", "role": to}, &j); strings.HasSuffix(j.Command, " --only-builds") != only || strings.Contains(j.Rejoin, "--only-builds") {
			t.Errorf("for %s: %q, %q", to, j.Command, j.Rejoin)
		}
	}
	role := func(ref string) string { return owner.waitNode(ref, func(nodeView) bool { return true }).Role }
	set := func(ref, to string) {
		t.Helper()
		owner.ok("PUT", "/v1/nodes/"+ref+"/role?confirm=true", map[string]any{"role": to}, nil)
		if got := role(ref); got != to {
			t.Fatalf("%s is for %s, not %s", ref, got, to)
		}
	}
	asks := func(ref, to string, want ...string) {
		t.Helper()
		was := role(ref)
		q := owner.fails(http.StatusPreconditionRequired, "confirmation_required", "PUT", "/v1/nodes/"+ref+"/role", map[string]any{"role": to})
		for _, w := range append(want, "?confirm=true") {
			if !strings.Contains(q.Detail, w) {
				t.Errorf("%s to %s asks %q, without %q", ref, to, q.Detail, w)
			}
		}
		if got := role(ref); got != was {
			t.Errorf("%s was changed to %s without an answer", ref, got)
		}
	}
	server := func() string {
		s, b := placement.SetUseServer.Get(h.cfg, config.Instance), buildnodes.SetUseServer.Get(h.cfg, config.Instance)
		return map[bool]string{true: "services "}[s] + map[bool]string{true: "builds"}[b]
	}
	if a, b := role("berlin"), role("server"); a != "services" || b != "services_and_builds" || server() != "services builds" {
		t.Fatalf("berlin %s, the server %s, %s", a, b, server())
	}
	owner.fails(http.StatusUnprocessableEntity, "", "PUT", "/v1/nodes/berlin/role", map[string]any{"role": "none"})
	owner.fails(http.StatusNotFound, "node_not_found", "PUT", "/v1/nodes/nobody/role", map[string]any{"role": "builds"})
	owner.ok("PUT", "/v1/nodes/berlin/role", map[string]any{"role": "services"}, nil) // as it is: nothing to ask

	asks("berlin", "services_and_builds", "source code", "build secrets", "private base images", "every project")
	set("berlin", "services_and_builds")
	asks("server", "builds", "What runs on the server stays there")
	set("server", "builds")
	if server() != "builds" {
		t.Errorf("the settings of the server: %s", server())
	}
	asks("berlin", "builds", "No other machine runs services")
	set("server", "services")
	if server() != "services " {
		t.Errorf("the settings of the server: %s", server())
	}
	asks("berlin", "services", "No other machine may build images")

	// Only builds: with it alone everything else is as with one machine.
	var opts struct{ On bool }
	owner.waitMesh("they are connected", func(v meshView) bool { return v.On })
	if owner.ok("GET", "/v1/placement", nil, &opts); !opts.On {
		t.Error("services have a choice of two machines, and nobody offers it")
	}
	asks("berlin", "builds", "What runs on berlin stays there")
	set("berlin", "builds")
	if owner.ok("GET", "/v1/placement", nil, &opts); opts.On {
		t.Error("a machine that only builds is offered for services")
	}
	owner.waitMesh("it needs no private network", func(v meshView) bool { return !v.On && len(v.Members) == 0 })
	owner.ok("PUT", "/v1/nodes/berlin/role", map[string]any{"role": "services_and_builds"}, nil) // it builds already
	owner.waitMesh("they are connected again", func(v meshView) bool { return v.On })

	t.Setenv("KILD_BUILD_NODES_USE_SERVER", "false")
	h.cfg.Invalidate(config.Ref{Scope: config.ScopeInstance}, "")
	if p := owner.fails(http.StatusConflict, "setting_locked", "PUT", "/v1/nodes/server/role?confirm=true", map[string]any{"role": "builds"}); !strings.Contains(p.Detail, "KILD_BUILD_NODES_USE_SERVER") || server() != "services " {
		t.Errorf("%s, and %q", p.Detail, server())
	}
	var log struct {
		Items []struct {
			TargetName string
			Meta       map[string]string
		}
	}
	owner.ok("GET", "/v1/audit?action=node.role&limit=50", nil, &log)
	if len(log.Items) != 5 || log.Items[4].TargetName != "berlin" || log.Items[4].Meta["from"] != "services" || log.Items[4].Meta["to"] != "services_and_builds" {
		t.Errorf("%d changes in the audit log: %+v", len(log.Items), log.Items)
	}
}
