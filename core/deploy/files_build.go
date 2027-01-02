package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

// FunctionFile is one file of a function: Encoding base64, or text.
type FunctionFile = functionFile

// FilesBuild is a build outside of a deployment: a Dockerfile with a few files
// beside it (under FunctionFilesDir). A function is compiled this way (D363).
type FilesBuild struct {
	ID         string // the build's id, new for every build
	Dockerfile string
	Files      []FunctionFile
	Repo, Tag  string        // where the image goes in Kild's own registry
	Timeout    time.Duration // with its wait for other builds; 0: the builder's own
	// Whose code it is, for builder.isolation (D359). Empty: Kild's own.
	Project, Environment string
	Reads                []string // images in Kild's registry it starts from
}

var setStopWait = config.NewDuration("functions.wasm.build.stop_wait", 10*time.Second, config.UnitOf("ms"), config.Range(100, 120_000), config.GroupOf("Functions"), config.IsAdvanced(),
	config.Desc("Stopping a compile", "How long Kild waits for the builder to end a compile that was stopped, before the next one of the same function starts."))

// ErrNoBuilder: nothing here builds Dockerfiles.
var ErrNoBuilder = errors.New("no builder is set up that builds Dockerfiles: add or turn on b/dockerfile in Settings → Components, then try again")

// BuildFiles builds b and returns the image with its digest. on gets the
// builder's events. When ctx ends the build is stopped, not only left: it has
// ended when BuildFiles returns, unless the builder takes longer than setStopWait.
func (e *Engine) BuildFiles(ctx context.Context, b FilesBuild, on func(*builderv1.BuildResponse)) (string, error) {
	id, err := e.anyDockerfileBuilder(ctx)
	if err != nil {
		return "", err
	}
	c, err := e.comps.Builder(id)
	if err != nil {
		return "", err
	}
	src, done, err := filesSource(b.Files)
	if err != nil {
		return "", err
	}
	defer done()
	src.DockerfileInline = b.Dockerfile
	req := &builderv1.BuildRequest{BuildId: b.ID, Source: src, ImageRef: registry.RefHost(e.cfg) + "/" + b.Repo + ":" + b.Tag,
		Resources: &builderv1.BuildResources{TimeoutMs: uint32(min(b.Timeout.Milliseconds(), 1<<31))}} //nolint:gosec // bounded
	var result *builderv1.BuildResult
	run := func(c builderv1connect.BuilderServiceClient) error {
		return follow(ctx, c, req, func(ev *builderv1.BuildResponse) error {
			if r := ev.GetResult(); r != nil {
				result = r
			}
			if h := ev.GetHold(); h != nil {
				return e.Hold(ctx, req, h)
			}
			on(ev)
			return nil
		})
	}
	in := build.IsolatedBuild{Deployment: b.ID, Project: b.Project, Environment: b.Environment, Reads: b.Reads, Log: func(l string) {
		on(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: l}}})
	}}
	err = retryUnavailable(ctx, e.retry(&Snapshot{}), func() error {
		if b.Project == "" { // Kild's own code needs no microVM, and takes the server's limits like every build
			in.Chain = config.Instance
			e.giveLogins(ctx, build.IsolatedBuild{Log: func(string) {}}, req)
			return jobs.Aside(ctx, func() error { return e.limited(ctx, in, id, c, req, func() error { return run(c) }) })
		}
		return e.Isolate(ctx, in, id, c, req, run)
	})
	switch {
	case ctx.Err() != nil:
		stopBuild(ctx, c, req.BuildId, setStopWait.Get(e.cfg, config.Instance))
		return "", context.Cause(ctx)
	case err != nil:
		return "", errors.New(connectMsg(err))
	case result.GetDigest() == "":
		return "", fmt.Errorf("the builder %s finished without an image: check its log in Settings → Components", id)
	}
	return registry.RefHost(e.cfg) + "/" + b.Repo + "@" + result.Digest, nil
}

func follow(ctx context.Context, c builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, on func(*builderv1.BuildResponse) error) error {
	st, err := c.Build(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		if err := on(st.Msg()); err != nil {
			return err
		}
	}
	return st.Err()
}

// stopBuild cancels a build and waits until it ended: a builder goes on for a
// while when its caller only hangs up.
func stopBuild(ctx context.Context, c builderv1connect.BuilderServiceClient, id string, wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	if res, err := c.Cancel(ctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: id})); err == nil && res.Msg.Cancelled {
		_ = follow(ctx, c, &builderv1.BuildRequest{BuildId: id}, func(*builderv1.BuildResponse) error { return nil }) // attaches to it: its end is all that is wanted
	}
}

// anyDockerfileBuilder is b/dockerfile (the default instance first), else the
// default builder: b/railpack and b/fake build Dockerfiles too.
func (e *Engine) anyDockerfileBuilder(ctx context.Context) (string, error) {
	list, err := e.comps.Instances(ctx, KindBuilder)
	if err != nil {
		return "", err
	}
	pick, best := "", 0
	for _, ci := range list {
		rank := 1
		if ci.Component == "b/dockerfile" {
			rank = 3
		}
		if ci.IsDefault {
			rank++
		}
		if ci.Enabled && rank > best {
			pick, best = ci.ID, rank
		}
	}
	if pick == "" {
		return "", ErrNoBuilder
	}
	return pick, nil
}
