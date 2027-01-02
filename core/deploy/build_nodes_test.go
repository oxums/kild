package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// A build has its whole time once it has a machine, however long it waited for
// one before or between two.
func TestBuildClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, c, stop := startClock(t.Context(), 10*time.Minute)
		defer stop()
		time.Sleep(6 * time.Minute)
		c.run(false)
		c.run(false)
		time.Sleep(5 * time.Hour)
		c.run(true)
		time.Sleep(3 * time.Minute)
		c.run(true)
		if synctest.Wait(); ctx.Err() != nil {
			t.Fatalf("9 of 10 minutes of building: %v", context.Cause(ctx))
		}
		time.Sleep(time.Minute)
		if synctest.Wait(); !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			t.Fatalf("after 10 minutes of building: %v", context.Cause(ctx))
		}
	})
}

// How much of an image has come from the machine that built it, as the page and the log say it.
func TestImageFromTheBuildMachine(t *testing.T) {
	tr, t0 := newPullTracker(&domain.Deployment{ID: "d1"}, ""), time.UnixMilli(1_000_000)
	tr.st.To = "the server"
	tr.sent(t0, time.Second, build.Place{Sent: 1_000_000, Size: 4_000_000})
	st := tr.sent(t0.Add(time.Second), time.Second, build.Place{Sent: 3_000_000, Size: 9_000_000})
	if st.Phase != PullDownloading || st.DoneBytes != 3_000_000 || st.TotalBytes != 9_000_000 || st.BytesPerSec != 2_000_000 || st.LayersUnknown == 0 || st.EtaMs != -1 {
		t.Errorf("on the way, and more layers may come: %+v", st)
	}
	st = tr.sent(t0.Add(4*time.Second), time.Second, build.Place{Sent: 9_000_000, Size: 9_000_000, Done: true})
	if got := pullLine(st); st.Phase != PullDone || got != "Sent the image to the server (9.0 MB) in 4s" {
		t.Errorf("%s: %q", st.Phase, got)
	}
	if got := pullLine(PullState{To: "the server", TotalBytes: 9_000_000, StartedAt: t0, FinishedAt: new(t0.Add(300 * time.Millisecond))}); got != "Sent the image to the server (9.0 MB) in under a second" {
		t.Errorf("a quick one: %q", got)
	}
	tr = newPullTracker(&domain.Deployment{ID: "d2"}, "")
	tr.st.To = "the server"
	if got := pullLine(tr.sent(t0, time.Second, build.Place{Done: true})); got != "The image is already on the server: nothing to send" {
		t.Errorf("nothing had to come: %q", got)
	}
}

type noStore struct{ store.Store }

func (noStore) Tx(context.Context, func(store.Tx) error) error { return nil }

// Whoever sees an image come in hears when no more of it comes: another machine
// builds it now, or nobody does. One that is here is not taken back.
func TestSendingEnds(t *testing.T) {
	var last PullState
	e := &Engine{st: noStore{}, cfg: config.NewResolver(config.NewMemStore(), nil), log: slog.New(slog.DiscardHandler),
		logs: func(string, string, string, ...string) {}, onPull: func(_ string, st PullState) { last = st }}
	ctx, clock, stop := startClock(t.Context(), time.Minute)
	defer stop()
	at, _, over := e.placed(ctx, &domain.Deployment{ID: "d1"}, &Snapshot{}, clock)
	send := func(p build.Place) {
		t.Helper()
		if at(p); last.Phase != PullDownloading || last.To != "the server" || last.DoneBytes != uint64(p.Sent) {
			t.Fatalf("on the way: %+v", last)
		}
	}
	ended := func(want string) {
		t.Helper()
		if _, kept := e.Pull("d1"); last.Phase != want || last.FinishedAt == nil || kept {
			t.Fatalf("want %s and nothing kept, got %+v, kept %t", want, last, kept)
		}
	}
	at(build.Place{Name: "node-1"})
	send(build.Place{Name: "node-1", Sent: 5, Size: 9})
	at(build.Place{Name: "node-2"})
	ended(PullFailed)
	send(build.Place{Name: "node-2", Sent: 3, Size: 9})
	if on := over(); on == nil || on.Name != "node-2" {
		t.Errorf("it was built on %+v", on)
	}
	ended(PullFailed)
	send(build.Place{Name: "node-2", Sent: 4, Size: 9})
	at(build.Place{Name: "node-2", Sent: 9, Size: 9, Done: true})
	over()
	ended(PullDone)
}

type noComponents struct{ Components }

func (noComponents) List() []component.Snapshot { return nil }

// Another machine's builder deletes what a service ignores now, and for that it
// has to know whose build it is.
func TestJobSaysWhose(t *testing.T) {
	defer func(was func(context.Context, string, string, string) string) { CacheOwner = was }(CacheOwner)
	CacheOwner = func(_ context.Context, project, env, service string) string {
		return project + "/" + env + "/" + service
	}
	e := &Engine{comps: noComponents{}, cfg: config.NewResolver(config.NewMemStore(), nil)}
	j := e.buildJob(t.Context(), build.IsolatedBuild{Project: "p", Environment: "e", Service: "s"}, "b", nil, &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{DropBefore: "k"}}, nil)
	if j.Request.CacheOwner != "p/e/s" || j.Request.Cache.DropBefore != "k" {
		t.Errorf("%v", j.Request)
	}
}

type threeMachines struct{ Machines }

func (threeMachines) Exists() bool { return true }
func (threeMachines) List() []placement.Node {
	return []placement.Node{{ID: placement.Server, Name: "server"}, {ID: "nd_1", Name: "node-1"}, {ID: "nd_2", Name: "node-2"}}
}

// An image from Kild's own registry is sent to the machine it runs on by itself,
// and the page and the log name that machine. One from elsewhere is pulled, as
// before, and so is one that runs on this server.
func TestImageIsSentToItsMachine(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := placement.NewBook(st)
	if err := book.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	var last PullState
	var line string
	e := &Engine{cfg: cfg, fleet: &Fleet{Book: book, Machines: threeMachines{}}, onPull: func(_ string, st PullState) { last = st },
		logs: func(_, _, _ string, lines ...string) { line = lines[0] }}
	own := registry.RefHost(cfg) + "/kild/shop/web:1"
	for i, c := range []struct {
		image     string
		on        []string
		to, first string
		last      string
	}{
		{own, []string{"nd_1"}, "node-1", "[kild:step]Sending the image to node-1", "Sent the image to node-1 (9.0 MB) in 4s"},
		{own, []string{"nd_1", placement.Server, "nd_2"}, "2 machines", "[kild:step]Sending the image to 2 machines", "Sent the image to 2 machines (9.0 MB) in 4s"},
		{own, []string{placement.Server}, "", "[kild:step]Pulling " + own, "Pulled " + own + " (9.0 MB) in 4s"},
		{"web:1", []string{"nd_1"}, "", "[kild:step]Pulling web:1", "Pulled web:1 (9.0 MB) in 4s"},
	} {
		d := &domain.Deployment{ID: fmt.Sprint("dep_", i), ImageDigest: c.image}
		for r, node := range c.on {
			if _, err := book.Place(t.Context(), store.Placement{Workload: fmt.Sprint(d.ID, "-", r), DeploymentID: d.ID, EnvironmentID: "env", ResourceID: "res", Replica: r, Node: node, Backend: "container"}, placement.Detail{}); err != nil {
				t.Fatal(err)
			}
		}
		w := e.watchPull(d, &Snapshot{})
		for _, step := range []struct {
			p    *containerv1.ImagePull
			line string
		}{
			{&containerv1.ImagePull{Phase: PullDownloading, StartedAtMs: 1000, Layers: []*containerv1.PullLayer{{Id: "a", Status: "downloading", Current: 1, Total: 9_000_000}}}, c.first},
			{&containerv1.ImagePull{Phase: PullDone, StartedAtMs: 1000, FinishedAtMs: 5000, Layers: []*containerv1.PullLayer{{Id: "a", Status: "done", Total: 9_000_000}}}, c.last},
		} {
			if e.observePull(d, w, []*containerv1.ImagePull{step.p}, time.Now()); last.To != c.to || last.Phase != step.p.Phase || line != step.line {
				t.Errorf("%s on %v: sent to %q (%s), and the log says %q", c.image, c.on, last.To, last.Phase, line)
			}
		}
	}
}
