//go:build linux

package microvm

// Builds in a VM of their own (builder.isolation, D359), with BuildKit's real
// image: see kvm_test.go. The images come through the gate and the registry's
// pull-through cache, as the VM's network here leads nowhere else.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// buildParts are the components a build needs: this c/microvm, and a network of one namespace.
type buildParts struct {
	networkv1connect.NetworkServiceClient
	v     vmTest
	join  *containerv1.NetworkJoin
	freed []string
}

func (p *buildParts) List() []component.Snapshot          { return nil }
func (p *buildParts) Conn(string) (component.Conn, error) { return p.v.Conn(), nil }
func (p *buildParts) Container(string) (containerv1connect.ContainerServiceClient, error) {
	return p.v.c(), nil
}
func (p *buildParts) Network(string) (networkv1connect.NetworkServiceClient, error) { return p, nil }
func (p *buildParts) Instances(_ context.Context, kind string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: kind, Kind: kind, Component: map[string]string{"c": ID, "net": "net/bridge"}[kind], Enabled: true}}, nil
}
func (p *buildParts) EnsureNetwork(context.Context, *connect.Request[networkv1.EnsureNetworkRequest]) (*connect.Response[networkv1.EnsureNetworkResponse], error) {
	return connect.NewResponse(&networkv1.EnsureNetworkResponse{Network: &networkv1.Network{GatewayIpv4: "10.97.1.1"}}), nil
}
func (p *buildParts) Attach(context.Context, *connect.Request[networkv1.AttachRequest]) (*connect.Response[networkv1.AttachResponse], error) {
	return connect.NewResponse(&networkv1.AttachResponse{Attachment: &networkv1.Attachment{NetnsPath: p.join.NetnsPath}}), nil
}
func (p *buildParts) DeleteNetwork(_ context.Context, r *connect.Request[networkv1.DeleteNetworkRequest]) (*connect.Response[networkv1.DeleteNetworkResponse], error) {
	p.freed = append(p.freed, r.Msg.Id)
	return connect.NewResponse(&networkv1.DeleteNetworkResponse{}), nil
}

const (
	builtRepo = "kild/prj_a/svc_a"
	baseImage = "docker.io/library/busybox:1.37"
)

// inBuildVM starts the VM of a build. do runs a Dockerfile there and pushes it
// to a repository of the registry reg, as a builder does: with buildctl on this
// machine, through the build's socket.
func inBuildVM(t *testing.T, set map[string]any, f func(v vmTest, vm *build.Isolated, reg http.Handler, do func(dockerfile, repo string) (string, error))) {
	t.Setenv("KILD_CONFORMANCE_SCENARIO_TIMEOUT", "10m") // it fetches BuildKit and a base image
	onVMs(t, nil, func(v vmTest) {
		cfg := config.NewResolver(nil, set)
		reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: cfg})
		v.Must(err, "the registry")
		v.Cleanup(func() { _ = reg.Close(context.Background()) })
		dir, err := os.MkdirTemp("", "kvm-build")
		v.Must(err, "a directory")
		v.Cleanup(func() { _ = os.RemoveAll(dir) })
		parts := &buildParts{v: v, join: v.ns(1)}
		iso := &build.Isolator{Config: cfg, Comps: parts, Dir: filepath.Join(dir, "s"), Log: slog.New(slog.NewTextHandler(t.Output(), nil)),
			Registry: func() (http.Handler, string, string) { return reg.Handler(), "", "" }}
		vm, err := iso.Start(v.Context(), build.IsolatedBuild{Deployment: "dep_1", Project: "prj_a", Environment: "env_1", ImageRef: "127.0.0.1:5100/" + builtRepo + ":dep_1", Repository: "127.0.0.1:5100/kild",
			Chain: config.Instance, Log: func(l string) { fmt.Printf("::notice title=%s::%s\n", t.Name(), l) }})
		v.Must(err, "start the build's VM")
		v.Cleanup(func() {
			vm.Close()
			if len(parts.freed) != 1 || parts.freed[0] != vm.ID {
				v.Errorf("networks given back: %v", parts.freed)
			}
		})
		all, err := v.c().List(v.Context(), connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{build.LabelBuild: "dep_1"}}))
		v.Must(err, "List")
		if len(all.Msg.Workloads) != 1 {
			v.Fatalf("%d VMs have the build's label", len(all.Msg.Workloads))
		}
		handle := all.Msg.Workloads[0].Handle
		buildctl := filepath.Join(dir, "buildctl")
		v.fetch(handle, "/usr/bin/buildctl", buildctl)
		f(v, vm, reg.Handler(), func(dockerfile, repo string) (string, error) {
			src := filepath.Join(dir, "src")
			v.Must(os.MkdirAll(src, 0o700), "the context")
			v.Must(os.WriteFile(filepath.Join(src, "Dockerfile"), []byte(dockerfile), 0o600), "the Dockerfile")
			cmd := exec.CommandContext(v.Context(), buildctl, "--addr", vm.Address, "build", "--progress", "plain", "--frontend", "dockerfile.v0",
				"--local", "context="+src, "--local", "dockerfile="+src, "--output", "type=image,name=127.0.0.1:5100/"+repo+":dep_1,push=true")
			cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("BuildKit in the VM:\n%s", v.logs(handle))
				return string(out), errors.New(string(out))
			}
			return string(out), nil
		})
	})
}

// fetch copies a program out of a VM.
func (v vmTest) fetch(handle, from, to string) {
	s, err := v.c().ReadFile(v.Context(), connect.NewRequest(&filesv1.ReadFileRequest{Target: handle, Path: from}))
	v.Must(err, "ReadFile")
	defer func() { _ = s.Close() }()
	f, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	v.Must(err, "create "+to)
	for s.Receive() {
		_, err := f.Write(s.Msg().GetData())
		v.Must(err, "write "+to)
	}
	v.Must(s.Err(), "read "+from)
	v.Must(f.Close(), "close "+to)
}

func TestBuildInMicrovm(t *testing.T) {
	inBuildVM(t, nil, func(v vmTest, _ *build.Isolated, reg http.Handler, do func(string, string) (string, error)) {
		pushed := func(repo string) int {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", "/v2/"+repo+"/manifests/dep_1", nil)
			r.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.v2+json")
			reg.ServeHTTP(w, r)
			return w.Code
		}
		// The step has a cgroup of its own with a memory controller, on an overlay of the VM's own disk.
		began := time.Now()
		out, err := do("FROM "+baseImage+"\nRUN test -f /sys/fs/cgroup/memory.max && grep -q ' / overlay ' /proc/mounts && echo built-in-$(uname -r) | tee /built\n", builtRepo)
		if err != nil {
			v.Fatalf("the build: %v", err)
		}
		fmt.Printf("::notice title=%s::a build of one step took %.1f s\n", t.Name(), time.Since(began).Seconds())
		if !strings.Contains(out, "built-in-") || pushed(builtRepo) != 200 {
			v.Errorf("pushed: %d\n%s", pushed(builtRepo), out)
		}
		out, err = do("FROM "+baseImage+"\nRUN echo mine > /x\n", "kild/prj_b/svc_b")
		if err == nil || !strings.Contains(out, "a build in a microVM only reaches its own images") || pushed("kild/prj_b/svc_b") != 404 {
			v.Errorf("another project's repository: %d, %v\n%s", pushed("kild/prj_b/svc_b"), err, out)
		}
	})
}

func TestRealBuildMicrovmOom(t *testing.T) {
	inBuildVM(t, map[string]any{"builder.microvm.memory": 512 << 20}, func(v vmTest, vm *build.Isolated, _ http.Handler, do func(string, string) (string, error)) {
		_, err := do("FROM "+baseImage+"\nRUN tail /dev/zero\n", builtRepo) // it keeps all it reads, for a line that never ends
		if err == nil {
			v.Fatalf("a step took more memory than its VM has, and the build went on")
		}
		if err = vm.Explain(v.Context(), err); !strings.Contains(err.Error(), "It has 512 MiB (builder.microvm.memory)") {
			v.Errorf("it does not say that the memory was full: %v", err)
		}
	})
}
