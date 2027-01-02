package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dustin/go-humanize"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/buildhost"
	"github.com/oxums/kild/core/buildnodes"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/placement"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/store"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
	"github.com/oxums/kild/gen/kild/builder/v1/builderv1connect"
)

// Builds on other machines (core/buildnodes, docs/36 `buildnodes`, D412 to
// D414). Everything that asks a builder for an image comes through Isolate, and
// from there to choose.

// BuiltOn is where the image of a deployment is or was built. There is none
// while only this server builds: with one machine nobody asks.
type BuiltOn struct {
	Node         string `json:"node,omitempty" doc:"The machine: server for this server's own, else a node's id."`
	Name         string `json:"name,omitempty" doc:"Its name then."`
	Architecture string `json:"architecture,omitempty" doc:"Its processor (amd64, arm64, riscv64)."`
	Emulated     bool   `json:"emulated,omitempty" doc:"The image is for another processor than that, so it was built with emulation, several times slower."`
	Wait         string `json:"wait,omitempty" doc:"While no machine has it: what it waits for."`
	Sent         int64  `json:"sent,omitempty" doc:"With saved: bytes of the image that came from this machine."`
	Saved        int64  `json:"saved,omitempty" doc:"Smart layer transfer: bytes of its base image that did not, because the server has them from their registry."`
	SavedFrom    string `json:"savedFrom,omitempty" doc:"That registry: docker.io. More than one are joined with and."`
}

// BuildOn is the machine that somebody chose for one build (D495).
type BuildOn struct {
	Node   string `json:"node"`
	Anyway bool   `json:"anyway,omitempty"` // an admin chose it although it is for services only
}

// BuildWhy is how the machine of a build was picked.
type BuildWhy struct {
	List   string           `json:"list,omitempty" doc:"The build list it was picked by. Empty: somebody chose the machine for this build."`
	Reason string           `json:"reason" doc:"One sentence."`
	Looked []placement.Look `json:"looked" nullable:"false" doc:"Every machine, and why it was picked or not, as things were then."`
}

// buildJob is a build for the choice of a machine: what another one may get of
// it, and why it has to stay here. unknown is why nobody knows whether its code
// is a fork's.
func (e *Engine) buildJob(ctx context.Context, in build.IsolatedBuild, builder string, b builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, unknown error) *buildnodes.Job {
	component, _ := e.builds(builder)
	j := &buildnodes.Job{IsolatedBuild: in, Component: component, Instance: builder, Builder: b, Request: proto.CloneOf(req), Emulate: build.Emulates(e.cfg, in.Chain),
		Progress: setPullPublishEvery.Get(e.cfg, in.Chain)}
	j.Request.Secrets, j.List = in.Secrets, in.List
	if !req.Cache.GetDisabled() && !req.Cache.GetFresh() {
		j.Warm = e.warmth(in.Project, in.Service, buildnodes.ArchOf(j.Request))
	}
	if CacheOwner != nil { // on this server LayerCache says it
		j.Request.CacheOwner = CacheOwner(ctx, in.Project, in.Environment, in.Service)
	}
	switch setting, vm := build.IsolationFor(e.cfg, in.Chain, in.Untrusted || unknown != nil); {
	case vm:
		j.Stays = "it has to run in a microVM (" + setting + ")"
	case !slices.Contains(buildhost.Builders, component):
		j.Stays = "the builder " + component + " works on the server alone. Dockerfile, Railpack and Nixpacks build on other machines too"
	case len(in.Reads) > 0:
		j.Stays = "it starts from an image in Kild's own registry"
	case !strings.HasPrefix(req.ImageRef, registry.RefHost(e.cfg)+"/"):
		j.Stays = "its image goes to a registry of yours (deploy.build.image_repository), and only the server has the login for it"
	}
	return j
}

// warmth is what the build cache of each machine is worth for a service: 1 right
// after a build of it there, and less the longer that is ago.
func (e *Engine) warmth(project, service, arch string) map[string]float64 {
	if BuildsOf == nil || service == "" {
		return nil
	}
	out, fresh := map[string]float64{}, buildnodes.SetCacheFresh.Get(e.cfg, config.Instance)
	for _, b := range BuildsOf(project, service) {
		if b.Node != "" && b.Architecture == arch {
			out[b.Node] = max(out[b.Node], 1-float64(time.Since(b.Started.Add(b.Duration)))/float64(fresh))
		}
	}
	return out
}

// picks says whether a build has a choice of machines. Where somebody chose another one than
// the server, it has: it is not built here because that one is gone.
func (e *Engine) picks(on string) bool {
	return e.builders.Offers() || e.builders != nil && on != "" && on != placement.Server
}

// choose has a build done by the machine that is right for it. With one machine,
// and for builders that build somewhere else, everything is as without it.
func (e *Engine) choose(ctx context.Context, in build.IsolatedBuild, builder string, b builderv1connect.BuilderServiceClient, req *builderv1.BuildRequest, run func(builderv1connect.BuilderServiceClient) error, unknown error) error {
	here := func() error {
		return e.isolate(ctx, in, builder, b, req, func() error { return run(b) }, unknown)
	}
	offers, from := e.picks(in.On), time.Now()
	if !offers && e.memoryShort("") == "" {
		return here()
	}
	if _, forge := e.builds(builder); forge != "" {
		return here()
	}
	if !offers {
		if err := e.waitToBuild(ctx, in, build.Place{}, from); err != nil {
			return err
		}
		return here()
	}
	j := e.buildJob(ctx, in, builder, b, req, unknown)
	var on build.Place
	if in.At != nil {
		j.At = func(p build.Place) {
			switch {
			case p.Node == placement.Server:
				on = p
			case p.Node != "":
				from = time.Now() // another machine builds it. If that fails, the wait for this one is a new one
			}
			in.At(p)
		}
	}
	j.Server, j.Node = func() error {
		if err := e.waitToBuild(ctx, in, on, from); err != nil {
			return err
		}
		return here()
	}, run
	return e.builders.Build(ctx, j)
}

// buildClock ends a build after its time, which stands still while the build waits for a machine.
type buildClock struct {
	mu        sync.Mutex
	all, left time.Duration
	from      time.Time // zero while it stands still
	t         *time.Timer
}

func startClock(ctx context.Context, d time.Duration) (_ context.Context, c *buildClock, stop func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	c = &buildClock{all: d, left: d, from: time.Now(), t: time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })}
	return ctx, c, func() { c.t.Stop(); cancel(nil) }
}

// ran is how long the build has run, without its waits.
func (c *buildClock) ran() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.all - c.left
	if !c.from.IsZero() {
		d += time.Since(c.from)
	}
	return d
}

func (c *buildClock) run(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case on && c.from.IsZero():
		c.from = time.Now()
		c.t.Reset(c.left)
	case !on && !c.from.IsZero():
		c.t.Stop()
		c.left, c.from = c.left-time.Since(c.from), time.Time{}
	}
}

// placed tells the page of a deployment where its image is built, and how much
// of it has come back from there. queued is for its place in the queue of the
// server's own builder. over is for when the build has ended, and answers where
// that was.
func (e *Engine) placed(ctx context.Context, d *domain.Deployment, snap *Snapshot, c *buildClock) (at func(build.Place), queued func(place uint32), over func() *BuiltOn) {
	d = &domain.Deployment{ID: d.ID, ResourceID: d.ResourceID, EnvironmentID: d.EnvironmentID} // the rest is changed while this is asked
	// The server started again while it waited.
	if snap.BuiltOn != nil && snap.BuiltOn.Wait != "" {
		snap.BuiltOn = nil
		e.saveBuiltOn(ctx, d.ID, nil, nil)
	}
	window := setPullSpeedWindow.Get(e.cfg, e.chain(snap.ProjectID, ""))
	var mu sync.Mutex
	var sending *pullTracker
	var on *BuiltOn
	show := func(st PullState) {
		if e.onPull != nil {
			e.onPull(d.EnvironmentID, st)
		}
		if st.FinishedAt != nil {
			sending = nil
			e.mu.Lock()
			delete(e.pulls, d.ID) // the next one is of the machine it runs on
			e.mu.Unlock()
		}
	}
	over = func() *BuiltOn {
		mu.Lock()
		defer mu.Unlock()
		if sending != nil {
			show(sending.gone(time.Now()))
		}
		return on
	}
	queued = func(place uint32) {
		mu.Lock()
		defer mu.Unlock()
		c.run(place == 0)
		var b BuiltOn
		if on != nil {
			b = *on
		}
		if b.Wait = ""; place > 0 {
			b.Wait = "Waiting for other builds: " + humanize.Ordinal(int(place)) + " in the queue"
		}
		if on = &b; b == (BuiltOn{}) { // there is one machine only
			on = nil
		}
		e.saveBuiltOn(ctx, d.ID, on, nil)
	}
	return func(p build.Place) {
		if p.Sent == 0 && !p.Done {
			over() // what another machine sent before is worth nothing now
			mu.Lock()
			defer mu.Unlock()
			c.run(p.Wait == "")
			if on = nil; p != (build.Place{}) { // else it waited for memory, and there is one machine only
				on = &BuiltOn{Node: p.Node, Name: p.Name, Architecture: p.Arch, Emulated: p.Emulated, Wait: p.Wait}
			}
			var why *BuildWhy
			if p.Why != nil {
				why = &BuildWhy{List: p.List, Reason: p.Why.Reason, Looked: p.Why.Looked}
			}
			e.saveBuiltOn(ctx, d.ID, on, why)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if sending == nil {
			sending, _ = e.startPull(d, "", "the server")
			e.logs(d.ResourceID, d.ID, "build", logmark.Step("Sending the image from "+p.Name+" to the server"))
		}
		st := sending.sent(time.Now(), window, p)
		show(st)
		if p.Done {
			e.logs(d.ResourceID, d.ID, "build", pullLine(st))
			if p.Saved > 0 && on != nil {
				b := *on
				b.Sent, b.Saved, b.SavedFrom = p.Sent, p.Saved, p.SavedFrom
				on = &b
				e.saveBuiltOn(ctx, d.ID, on, nil)
			}
		}
	}, queued, over
}

// sent takes how much of an image has come from the machine that built it.
func (t *pullTracker) sent(now time.Time, window time.Duration, p build.Place) PullState {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := &t.st
	if st.StartedAt.IsZero() {
		st.StartedAt, st.Layers = now, []PullLayer{}
	}
	// Four layers come at a time, and the size of the others is not known before.
	st.Phase, st.DoneBytes, st.TotalBytes, st.LayersUnknown = PullDownloading, uint64(p.Sent), uint64(p.Size), 1 //nolint:gosec // never negative
	if p.Done {
		st.Phase, st.LayersUnknown, st.Cached, st.FinishedAt = PullDone, 0, p.Sent == 0 && p.Saved == 0, &now
		st.SavedBytes, st.SavedFrom = uint64(max(0, p.Saved)), p.SavedFrom //nolint:gosec // never negative
		st.DoneBytes += st.SavedBytes
		st.TotalBytes += st.SavedBytes
	}
	t.sample(now, window)
	return *st
}

// gone is the last word about an image whose rest will not come.
func (t *pullTracker) gone(now time.Time) PullState {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := &t.st
	st.Phase, st.BytesPerSec, st.EtaMs, st.FinishedAt = PullFailed, 0, -1, &now
	st.Error, st.Reason = "The build ended before its image was here. The build log says why", "other"
	return *st
}

// saveBuiltOn writes down where it is built, and why there unless that is nil.
func (e *Engine) saveBuiltOn(ctx context.Context, id string, on *BuiltOn, why *BuildWhy) {
	var d *domain.Deployment
	err := e.st.Tx(ctx, func(tx store.Tx) (err error) {
		if d, err = tx.GetDeployment(ctx, id); err != nil {
			return err
		}
		snap := ReadSnapshot(d)
		if snap.BuiltOn = on; why != nil {
			snap.BuildWhy = why
		}
		if d.Snapshot, err = json.Marshal(&snap); err != nil {
			return err
		}
		return tx.SetDeploymentSnapshot(ctx, id, d.Snapshot)
	})
	switch {
	case err == nil:
		e.publish(ctx, d)
	case ctx.Err() == nil:
		e.log.Warn("could not write down where a deployment is built; the build goes on", "deployment", id, "err", err)
	}
}

// sentTo names the machines that get an image from Kild's own registry, "" when
// it is pulled from somewhere else, or only by this server.
func (e *Engine) sentTo(depID, image string) string {
	if !e.fleet.On() || !strings.HasPrefix(image, registry.RefHost(e.cfg)+"/") {
		return ""
	}
	var names []string
	on := e.nodesOf(depID)
	for _, n := range e.fleet.List() {
		if n.ID != placement.Server && slices.Contains(on, n.ID) {
			names = append(names, n.Name)
		}
	}
	if len(names) > 1 {
		return fmt.Sprintf("%d machines", len(names))
	}
	return strings.Join(names, "")
}

// sentLine is the line of the log for an image that is where it was sent.
func sentLine(st PullState) string {
	if st.Cached {
		return "The image is already on " + st.To + ": nothing to send"
	}
	took := "under a second"
	if st.FinishedAt != nil && st.FinishedAt.Sub(st.StartedAt) >= time.Second {
		took = st.FinishedAt.Sub(st.StartedAt).Round(time.Second).String()
	}
	if st.SavedBytes > 0 {
		return fmt.Sprintf("Sent %s to %s in %s, %s came from %s", humanize.Bytes(st.TotalBytes-min(st.SavedBytes, st.TotalBytes)), st.To, took, humanize.Bytes(st.SavedBytes), st.SavedFrom) + reusedLayers(st, "there")
	}
	return fmt.Sprintf("Sent the image to %s (%s) in %s", st.To, humanize.Bytes(st.TotalBytes), took) + reusedLayers(st, "there")
}
