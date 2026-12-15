package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/image"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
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
	check("OCI runtime", rerr == nil, rt, "Install crun (preferred) or runc: apt-get install -y crun")
	shim, serr := exec.LookPath("containerd-shim-runc-v2")
	check("containerd shim", serr == nil, shim, "It ships with containerd: apt-get install -y containerd")
	return connect.NewResponse(res), nil
}

func toImage(in image.Info) *agentv1.Image {
	im := &agentv1.Image{Ref: in.Ref, Digest: in.Digest, SizeBytes: in.SizeBytes, CreatedAtMs: in.CreatedAt.UnixMilli(), InUse: in.InUse}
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
	return connect.NewResponse(res), nil
}

func (s *service) RemoveImage(ctx context.Context, req *connect.Request[agentv1.RemoveImageRequest]) (*connect.Response[agentv1.RemoveImageResponse], error) {
	svc, ctx, err := s.a.images.get(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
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
	removed, bytes, err := svc.Prune(ctx, req.Msg.Keep, age, req.Msg.DryRun)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&agentv1.PruneImagesResponse{Removed: removed, ReclaimedBytes: bytes}), nil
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
