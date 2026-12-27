package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/containerd/containerd/v2/pkg/namespaces"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/image"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Version is set by the CLI from the build.
var Version = "dev"

type service struct{ a *Agent }

func arch(s string) containerv1.Architecture {
	switch s {
	case "amd64":
		return containerv1.Architecture_ARCHITECTURE_AMD64
	case "arm64":
		return containerv1.Architecture_ARCHITECTURE_ARM64
	case "riscv64":
		return containerv1.Architecture_ARCHITECTURE_RISCV64
	}
	return containerv1.Architecture_ARCHITECTURE_UNSPECIFIED
}

func archName(a containerv1.Architecture) string {
	switch a {
	case containerv1.Architecture_ARCHITECTURE_AMD64:
		return "amd64"
	case containerv1.Architecture_ARCHITECTURE_ARM64:
		return "arm64"
	case containerv1.Architecture_ARCHITECTURE_RISCV64:
		return "riscv64"
	}
	return ""
}

func (s *service) GetInfo(ctx context.Context, _ *connect.Request[agentv1.GetInfoRequest]) (*connect.Response[agentv1.GetInfoResponse], error) {
	host, _ := os.Hostname()
	res := &agentv1.GetInfoResponse{Version: Version, Os: runtime.GOOS, Kernel: kernel(), Architecture: arch(runtime.GOARCH), Hostname: host,
		ImageNamespace: setNamespace.Get(s.a.cfg, config.Instance)}
	if s.a.remote != nil {
		res.Node = s.a.remote.link()
	}
	check := func(name string, ok bool, detail, fix string) {
		res.Checks = append(res.Checks, &agentv1.Check{Name: name, Ok: ok, Detail: detail, Fix: fix})
	}
	_, cerr := os.Stat("/sys/fs/cgroup/cgroup.controllers")
	check("cgroup v2", cerr == nil, "/sys/fs/cgroup", "Workloads need cgroup v2. Boot with systemd.unified_cgroup_hierarchy=1; in WSL2 set kernelCommandLine = cgroup_no_v1=all in .wslconfig")
	if _, _, err := s.a.images.get(ctx); err != nil {
		check("containerd", false, "", err.Error())
	} else {
		check("containerd", true, setContainerd.Get(s.a.cfg, config.Instance), "")
	}
	rt, rerr := exec.LookPath("crun")
	if rerr != nil {
		rt, rerr = exec.LookPath("runc")
	}
	check("OCI runtime", rerr == nil, rt, hostreq.OCIRuntime.Fix())
	shim, serr := exec.LookPath("containerd-shim-runc-v2")
	check("containerd shim", serr == nil, shim, "It ships with containerd. "+hostreq.Containerd.Fix())
	if ok, inWay := dockerLets(ctx); inWay {
		check("docker firewall", ok, "", "Docker drops what Kild's containers send and what comes from other nodes. Run the installer again with --docker-forward, which lets both through and keeps it so")
	}
	return connect.NewResponse(res), nil
}

// dockerLets reports whether Docker's firewall lets Kild's traffic through, and
// whether it is in the way at all: Docker sets the FORWARD policy to DROP, which
// no rule in Kild's own table can overrule.
func dockerLets(ctx context.Context) (ok, inWay bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	s, err := exec.CommandContext(ctx, "iptables", "-w", "-S", "FORWARD").Output()
	if err != nil || !strings.Contains(string(s), "-P FORWARD DROP") {
		return true, false
	}
	for _, dev := range []string{"kild-b+", "kild-m+"} {
		if exec.CommandContext(ctx, "iptables", "-w", "-C", "DOCKER-USER", "-i", dev, "-j", "ACCEPT").Run() != nil { //nolint:gosec // the two above
			return false, true
		}
	}
	return true, true
}

func toImage(in image.Info) *agentv1.Image {
	im := &agentv1.Image{Ref: in.Ref, Digest: in.Digest, SizeBytes: in.SizeBytes, CreatedAtMs: in.CreatedAt.UnixMilli(), InUse: in.InUse, Workloads: in.Workloads}
	for _, a := range in.Architectures {
		if x := arch(a); x != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
			im.Architectures = append(im.Architectures, x)
		}
	}
	return im
}

func (s *service) PullImage(ctx context.Context, req *connect.Request[agentv1.PullImageRequest], stream *connect.ServerStream[agentv1.PullImageResponse]) error {
	svc, ctx, err := s.a.images.get(ctx)
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	var auth *image.Auth
	if a := req.Msg.Auth; a != nil {
		auth = &image.Auth{Username: a.Username, Password: a.Password}
	}
	progress := make(chan image.Progress, 16)
	done := make(chan error, 1)
	go func() {
		_, err := svc.Ensure(ctx, req.Msg.Ref, archName(req.Msg.Architecture), auth, func(p image.Progress) {
			select {
			case progress <- p:
			default: // a slow client skips progress lines, never the result
			}
		})
		done <- err
	}()
	for {
		select {
		case p := <-progress:
			if err := stream.Send(&agentv1.PullImageResponse{Status: p.Status, DoneBytes: p.DoneBytes, TotalBytes: p.TotalBytes}); err != nil {
				return err
			}
		case err := <-done:
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition, err)
			}
			name, _ := image.Normalize(req.Msg.Ref)
			list, _ := svc.List(ctx)
			last := &agentv1.PullImageResponse{Status: "done"}
			for _, in := range list {
				if in.Ref == name {
					last.Image = toImage(in)
					last.DoneBytes, last.TotalBytes = in.SizeBytes, in.SizeBytes
				}
			}
			return stream.Send(last)
		}
	}
}

func (s *service) ListImages(ctx context.Context, _ *connect.Request[agentv1.ListImagesRequest]) (*connect.Response[agentv1.ListImagesResponse], error) {
	svc, ctx, err := s.a.images.get(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	list, err := svc.List(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	res := &agentv1.ListImagesResponse{}
	for _, in := range list {
		res.Images = append(res.Images, toImage(in))
	}
	for _, ns := range s.a.imageNamespaces(ctx) { // sandboxes' images (c/gvisor)
		more, err := svc.List(namespaces.WithNamespace(ctx, ns))
		if err != nil {
			s.a.log.Warn("listing the images of another containerd namespace", "namespace", ns, "err", err)
			continue
		}
		for _, in := range more {
			im := toImage(in)
			im.Namespace = ns
			res.Images = append(res.Images, im)
		}
	}
	return connect.NewResponse(res), nil
}

func (s *service) RemoveImage(ctx context.Context, req *connect.Request[agentv1.RemoveImageRequest]) (*connect.Response[agentv1.RemoveImageResponse], error) {
	svc, ctx, err := s.a.images.get(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if ctx, err = s.a.inImageNamespace(ctx, req.Msg.Namespace); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := svc.Remove(ctx, req.Msg.Ref); err != nil {
		if errors.Is(err, image.ErrInUse) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewResponse(&agentv1.RemoveImageResponse{}), nil
}

func (s *service) PruneImages(ctx context.Context, req *connect.Request[agentv1.PruneImagesRequest]) (*connect.Response[agentv1.PruneImagesResponse], error) {
	svc, ctx, err := s.a.images.get(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	age := time.Duration(req.Msg.MinAgeMs) * time.Millisecond
	if req.Msg.MinAgeMs == 0 {
		age = setGCMinAge.Get(s.a.cfg, config.Instance)
	}
	needed, err := s.a.keptImages()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	keep := slices.Concat(req.Msg.Keep, needed)
	last := !req.Msg.DryRun && setGCNeeded.Get(s.a.cfg, config.Instance)
	res := &agentv1.PruneImagesResponse{}
	// The agent's own namespace, then its c/container and c/gvisor instances' (sandboxes' images), as ListImages.
	spaces := append([]string{""}, s.a.imageNamespaces(ctx)...)
	in := func(ns string) context.Context {
		if ns == "" {
			return ctx
		}
		return namespaces.WithNamespace(ctx, ns)
	}
	failed := func(ns string, err error) error {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("pruning namespace %s: %w", cmp.Or(ns, setNamespace.Get(s.a.cfg, config.Instance)), err))
	}
	for _, ns := range spaces {
		removed, bytes, used, err := svc.Prune(in(ns), keep, age, req.Msg.DryRun)
		res.Removed, res.ReclaimedBytes = append(res.Removed, removed...), res.ReclaimedBytes+bytes
		for _, in := range used {
			im := toImage(in)
			im.Namespace = ns
			res.InUse = append(res.InUse, im)
		}
		if err != nil {
			return nil, failed(ns, err)
		}
	}
	for _, ns := range spaces {
		if !last { // only when the disk is full and nothing unused is left in any of them
			break
		}
		removed, bytes, err := svc.PruneNeeded(in(ns), needed, age)
		res.Removed, res.ReclaimedBytes = append(res.Removed, removed...), res.ReclaimedBytes+bytes
		if err != nil {
			return nil, failed(ns, err)
		}
	}
	if len(needed) > 0 {
		list, err := svc.List(ctx)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		is := image.Kept(needed)
		for _, in := range list {
			if !in.InUse && is(in.Ref, in.Digest) {
				res.Needed = append(res.Needed, in.Ref)
			}
		}
	}
	return connect.NewResponse(res), nil
}

// KeepImages stores the list, so that a prune at the node's own terminal knows
// it too, also while the server is away.
func (s *service) KeepImages(_ context.Context, req *connect.Request[agentv1.KeepImagesRequest]) (*connect.Response[agentv1.KeepImagesResponse], error) {
	raw, err := json.Marshal(req.Msg.Refs)
	if err == nil {
		path := s.a.keptImagesPath()
		if err = os.WriteFile(path+".new", raw, 0o600); err == nil { // whole or not at all
			err = os.Rename(path+".new", path)
		}
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("remember which images services need: %w. Check the free space and the permissions of %s", err, StateDir(s.a.cfg)))
	}
	return connect.NewResponse(&agentv1.KeepImagesResponse{}), nil
}

func (a *Agent) keptImagesPath() string { return filepath.Join(StateDir(a.cfg), "images-kept.json") }

// keptImages is the last list of KeepImages; none before the first.
func (a *Agent) keptImages() (refs []string, err error) {
	raw, err := os.ReadFile(a.keptImagesPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &refs)
	}
	if err != nil { // not pruned without it: it says what must stay
		return nil, fmt.Errorf("read which images sleeping services need (%s): %w. Restart the Kild server, which writes it anew within a minute, or delete the file to prune without it", a.keptImagesPath(), err)
	}
	return refs, nil
}

func (s *service) toInstance(ctx context.Context, snap component.Snapshot) *agentv1.ComponentInstance {
	out := &agentv1.ComponentInstance{Name: snap.Name, Component: snap.Component, State: string(snap.State), Reason: snap.Reason, Healthy: snap.Healthy, Kind: snap.Kind}
	// The server shows it on the component page and edits it through PutComponent (secrets redacted, as the server's own components).
	if c, err := s.a.host.Config(ctx, snap.ID); err == nil {
		out.Config, out.SecretsSet = c.Config, c.SecretsSet
	}
	return out
}

func (s *service) ListComponents(ctx context.Context, _ *connect.Request[agentv1.ListComponentsRequest]) (*connect.Response[agentv1.ListComponentsResponse], error) {
	res := &agentv1.ListComponentsResponse{}
	for _, snap := range s.a.host.List() {
		res.Components = append(res.Components, s.toInstance(ctx, snap))
	}
	return connect.NewResponse(res), nil
}

func (s *service) PutComponent(ctx context.Context, req *connect.Request[agentv1.PutComponentRequest]) (*connect.Response[agentv1.PutComponentResponse], error) {
	if req.Msg.Name == "" || len(req.Msg.Name) > 63 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required (at most 63 characters); it becomes the path /components/<name>/"))
	}
	snap, err := s.a.put(ctx, req.Msg.Name, req.Msg.Component, req.Msg.Config)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&agentv1.PutComponentResponse{Component: s.toInstance(ctx, snap)}), nil
}

func (s *service) TestComponent(ctx context.Context, req *connect.Request[agentv1.TestComponentRequest]) (*connect.Response[agentv1.TestComponentResponse], error) {
	snap, ok := s.a.instanceByName(req.Msg.Name)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the agent runs no component named %s", req.Msg.Name))
	}
	res, err := s.a.host.TestConfig(ctx, snap.Component, snap.ID, req.Msg.Config)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&agentv1.TestComponentResponse{Result: res}), nil
}

func (s *service) GetRegistryAuth(_ context.Context, req *connect.Request[agentv1.GetRegistryAuthRequest]) (*connect.Response[agentv1.GetRegistryAuthResponse], error) {
	snap, ok := s.a.instanceByName(req.Msg.Name)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the agent runs no component called %q", req.Msg.Name))
	}
	_, raw, err := s.a.host.SecretConfig(snap.ID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var c struct {
		RegistryAuth string `json:"registryAuth"`
	}
	_ = json.Unmarshal(raw, &c) // another component's settings: it has none
	return connect.NewResponse(&agentv1.GetRegistryAuthResponse{DockerConfig: c.RegistryAuth}), nil
}

func (s *service) DeleteComponent(ctx context.Context, req *connect.Request[agentv1.DeleteComponentRequest]) (*connect.Response[agentv1.DeleteComponentResponse], error) {
	if err := s.a.del(ctx, req.Msg.Name); err != nil {
		code := connect.CodeInternal
		if slices.Contains(defaultNames, req.Msg.Name) || errors.Is(err, component.ErrInUse) {
			code = connect.CodeFailedPrecondition
		} else if _, ok := s.a.instanceByName(req.Msg.Name); !ok {
			code = connect.CodeNotFound
		}
		return nil, connect.NewError(code, err)
	}
	return connect.NewResponse(&agentv1.DeleteComponentResponse{}), nil
}

// CheckRequirements checks what the host-side components declare they need on this host (D114). It only describes
// components the agent runs and only looks up their declared programs: it never runs a command it was sent.
func (s *service) CheckRequirements(ctx context.Context, req *connect.Request[agentv1.CheckRequirementsRequest]) (*connect.Response[agentv1.CheckRequirementsResponse], error) {
	ids := req.Msg.Components
	if len(ids) == 0 {
		ids = HostSide
	}
	res := &agentv1.CheckRequirementsResponse{Facts: FactsToProto(s.a.host.HostFacts(req.Msg.Fresh))}
	for _, id := range ids {
		cr := &agentv1.ComponentRequirements{Component: id}
		if !Runs(id) {
			cr.Error = id + " is not a component the kild agent runs; the server checks it on its own host"
		} else if reqs, found, err := s.a.host.CheckRequirements(ctx, id, req.Msg.Fresh); err != nil {
			cr.Error = err.Error()
		} else {
			for i, f := range found {
				cr.Found = append(cr.Found, &agentv1.RequirementFound{Name: reqs[i].Name, Met: f.Met, Path: f.Path, Version: f.Version, Problem: f.Problem})
			}
			if isRouter(id) {
				cr.Found = append(cr.Found, s.a.routerFound(ctx, id)...)
			}
		}
		res.Components = append(res.Components, cr)
	}
	return connect.NewResponse(res), nil
}

// FactsToProto and FactsFromProto carry host facts over kild.agent.v1.
func FactsToProto(f require.HostFacts) *agentv1.HostFacts {
	return &agentv1.HostFacts{Goos: f.GOOS, Arch: f.Arch, OsId: f.OSID, OsLike: f.OSLike, OsName: f.OSName, OsVersion: f.OSVersion, Root: f.Root, Managers: f.Managers}
}

func FactsFromProto(p *agentv1.HostFacts) require.HostFacts {
	return require.HostFacts{GOOS: p.GetGoos(), Arch: p.GetArch(), OSID: p.GetOsId(), OSLike: p.GetOsLike(), OSName: p.GetOsName(), OSVersion: p.GetOsVersion(),
		Root: p.GetRoot(), Managers: append([]string{}, p.GetManagers()...)}
}
