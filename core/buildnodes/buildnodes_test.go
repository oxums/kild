package buildnodes

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

const mine = runtime.GOARCH // this server's processor

// other is a processor this server does not have.
var other = map[bool]string{true: "arm64", false: "amd64"}[mine == "amd64"]

// The owner's own case: production here, builds on a machine with another processor.
func TestEmulatedOnTheBuildMachine(t *testing.T) {
	f := newFleet(t, nil)
	m := f.add("b", other, nil)
	o := f.order("dep_1", mine)
	if err := o.build(); err != nil || o.result.Digest != f.stored("dep_1") {
		t.Fatalf("%v, %v", err, o.result)
	}
	if got := m.first().Platforms; got[0] != "linux/"+mine {
		t.Errorf("asked for %v", got)
	}
	has(t, "the log", o.said(), "Building on b (for ", ", emulated)")
	last := o.places[len(o.places)-1]
	if !last.Done || last.Sent == 0 || last.Sent != last.Size || last.Name != "b" || last.Arch != other || !last.Emulated {
		t.Errorf("where it was: %+v", o.places)
	}
}

// The trouble of a machine sends a build to the next one, a mistake in the code does not.
func TestNextMachine(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		next bool
		says string
	}{
		"no space":               {trouble(buildhost.LowDisk, 1<<30, "x"), true, "Its disk is too full: 1 GiB free, and a build needs 4.7 GiB (build.nodes.min_free_disk)"},
		"no space in the build":  {trouble(buildhost.DiskFull, 2<<30, "x"), true, "Its disk ran full during the build: 2 GiB left"},
		"BuildKit":               {trouble(buildhost.NoStart, 0, "exec format error"), true, "BuildKit or the builder did not work there. The agent's log on that machine has more (sudo journalctl -u kild-agent -n 100). It says: exec format error"},
		"its agent stops":        {trouble(buildhost.Stopped, 0, "x"), true, "Its agent was stopped during the build"},
		"no way back":            {trouble(buildhost.NoServer, 0, "x"), true, "Its connection to the server broke"},
		"no cgroups":             {trouble(buildhost.NoCgroups, 0, "read-only"), true, "cgroup v2, which its agent cannot use: read-only"},
		"busy after all":         {trouble(buildhost.Busy, 0, "x"), true, "other builds already"},
		"an old agent":           {connect.NewError(connect.CodeUnimplemented, errors.New("404")), true, "kild nodes update a"},
		"ended there":            {connect.NewError(connect.CodeCanceled, errors.New("killed")), true, "nobody here asked for that"},
		"no result":              {nil, true, "Its answer ended without a result"},
		"no builder there":       {connect.NewError(connect.CodeUnavailable, errors.New("503 Service Unavailable")), true, "Its agent could not start the build. The agent's log on that machine has more (sudo journalctl -u kild-agent -n 100). It says: 503 Service Unavailable"},
		"an image of ours":       {connect.NewError(connect.CodeFailedPrecondition, errors.New("failed to resolve 127.0.0.1:5100/kild/base:1: connection refused")), true, "Kild's own registry"},
		"a command that says so": {connect.NewError(connect.CodeAborted, errors.New(`process "/bin/sh -c curl 127.0.0.1:5100/kild/base:1" did not complete successfully: exit code: 7`)), false, ""},
		"the code":               {connect.NewError(connect.CodeFailedPrecondition, errors.New("npm ERR!")), false, ""},
		"the code, killed":       {connect.NewError(connect.CodeAborted, errors.New("exit code 137")), false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t, nil)
			a := f.add("a", mine, fails(c.err))
			b := f.add("b", mine, nil)
			o := f.order("dep_1", mine)
			err := o.build()
			if c.next != (err == nil) || c.next != (b.count() == 1) || a.count() != 1 {
				t.Fatalf("%v; a was asked %d times, b %d", err, a.count(), b.count())
			}
			if !c.next {
				return
			}
			has(t, "the log", o.said(), "a did not build it. ", c.says, "Building on b", "built by nd_b")
			has(t, "what was tried", o.Tried["nd_a"], c.says)
			if o.packer.times != 1 || f.left() != 0 || o.result.Digest != f.stored("dep_1") {
				t.Errorf("packed %d times, %d left, %v", o.packer.times, f.left(), o.result)
			}
			if name == "no space" { // until it has more, no other build goes there
				f.change(a.id, func(p *nodes.BuildPlace) { p.DiskFree = 1 << 30 })
				o = f.order("dep_2", mine)
				why := f.Choice(t.Context(), o.Job, nil).Why
				if err := o.build(); err != nil || a.count() != 1 || b.count() != 2 {
					t.Errorf("%v; a %d, b %d", err, a.count(), b.count())
				}
				has(t, "why not a", why.Looked[1].Reason, "Its disk has less free space than a build needs: 4.7 GiB (build.nodes.min_free_disk)")
				f.change(a.id, func(p *nodes.BuildPlace) { p.DiskFree = 1 << 41 })
				if c := f.Choice(t.Context(), f.order("dep_3", mine).Job, nil); c.Node != a.id {
					t.Errorf("it has space again, and the next build goes to %q", c.Node)
				}
			}
		})
	}
}

// Every machine gets one try, the server last, and the error has a line for each.
func TestAllFailed(t *testing.T) {
	f := newFleet(t, nil)
	f.add("a", mine, fails(trouble(buildhost.Stopped, 0, "x")))
	f.add("b", mine, fails(trouble(buildhost.NoStart, 0, "no space")))
	o := f.order("dep_1", mine)
	if err := o.build(); err != nil || o.result.Digest != "sha256:server" {
		t.Fatalf("%v, %v", err, o.result)
	}
	has(t, "the log", o.said(), "a did not build it", "b did not build it", "Building on the server", "built by the server")

	f = newFleet(t, map[string]any{"build.nodes.use_server": false})
	f.add("a", mine, fails(trouble(buildhost.Stopped, 0, "x")))
	err := f.order("dep_1", mine).build()
	if n := new(Nothing); !errors.As(err, &n) {
		t.Fatalf("%v", err)
	}
	has(t, "the error", err.Error(), "Nothing was built. No machine can build it.", "server: it does not build (build.nodes.use_server)", "a: it was tried: its agent was stopped during the build", "let the server build: kild config set build.nodes.use_server true")
}

// The server's builder starts again: who asked tries it again, and the others stay tried.
func TestServerIsTriedAgain(t *testing.T) {
	f := newFleet(t, nil)
	a := f.add("a", mine, fails(trouble(buildhost.Stopped, 0, "x")))
	o := f.order("dep_1", mine)
	o.Server = func() error { return connect.NewError(connect.CodeUnavailable, errors.New("connection refused")) }
	for range 3 {
		if err := o.build(); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatal(err)
		}
	}
	if a.count() != 1 {
		t.Errorf("a was asked %d times", a.count())
	}
}

// Builds wait for the machine that is right for them, in order. None goes to the server because others are first.
func TestQueue(t *testing.T) {
	f := newFleet(t, nil)
	end := make(chan struct{})
	a := f.add("a", mine, func(ctx context.Context, c *call) error {
		select {
		case <-end:
		case <-ctx.Done():
			return ctx.Err()
		}
		return good(ctx, c)
	})
	orders, errs := []*order{}, make(chan error, 4)
	stop := func() {}
	for i, id := range []string{"dep_1", "dep_2", "dep_3", "dep_4"} {
		o := f.order(id, mine)
		orders = append(orders, o)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if i == 1 {
			stop = cancel
		}
		go func() { errs <- f.Build(ctx, o.Job) }()
		eventually(t, id+" is where it should be", func() bool {
			return i == 0 && a.count() == 1 || i > 0 && strings.Contains(o.said(), "Waiting for a: "+[]string{"", "1st", "2nd", "3rd"}[i]+" in the queue")
		})
	}
	if r := f.Running(); len(r) != 1 || r[0].Deployment != "dep_1" || r[0].Name != "shop" || r[0].Node != a.id {
		t.Errorf("running: %+v", r)
	}
	if p := orders[2].seen(); p[len(p)-1].Wait != "Waiting for a: 2nd in the queue" {
		t.Errorf("%+v", p)
	}
	stop() // the second one is cancelled while it waits
	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	eventually(t, "the third is first", func() bool { return strings.Contains(orders[2].said(), "1st in the queue") })
	close(end)
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if a.count() != 3 || len(f.Running()) != 0 || f.left() != 0 {
		t.Errorf("a built %d, running %v, %d sources left", a.count(), f.Running(), f.left())
	}
	for _, o := range orders {
		if strings.Contains(o.said(), "the server") {
			t.Errorf("it went to the server:\n%s", o.said())
		}
	}
}

// Two builds that start in the same moment do not meet on one machine.
func TestTwoAtTheSameMoment(t *testing.T) {
	f := newFleet(t, map[string]any{"build.nodes.concurrency": 4})
	var at atomic.Int32
	both := make(chan struct{})
	meet := func(ctx context.Context, c *call) error {
		if at.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return good(ctx, c)
		case <-time.After(10 * time.Second):
			return errors.New("the other one is not building")
		}
	}
	a, b := f.add("a", mine, meet), f.add("b", mine, meet)
	errs := make(chan error, 2)
	for _, id := range []string{"dep_1", "dep_2"} {
		go func() { errs <- f.Build(t.Context(), f.order(id, mine).Job) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if a.count() != 1 || b.count() != 1 {
		t.Errorf("a %d, b %d", a.count(), b.count())
	}
}

func say(ev string) *builderv1.BuildResponse {
	return &builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: ev}}}
}

// The connection breaks in the middle, and the build goes on when it is back.
func TestConnectionBreaks(t *testing.T) {
	f := newFleet(t, nil)
	var a *machine
	a = f.add("a", mine, func(ctx context.Context, c *call) error {
		for _, l := range []string{"one", "two"} {
			_ = c.send(say(l))
		}
		if c.n == 0 {
			go func() { a.lose(); time.Sleep(50 * time.Millisecond); a.away.Store(false) }()
			<-ctx.Done()
			return ctx.Err()
		}
		_ = c.send(say("three"))
		return good(ctx, c)
	})
	o := f.order("dep_1", mine)
	if err := o.build(); err != nil {
		t.Fatal(err)
	}
	if a.calls[0].req.Remote.Attach || !a.calls[len(a.calls)-1].req.Remote.Attach || a.calls[0].req.Remote.Right != a.calls[1].req.Remote.Right {
		t.Error("it was not asked for the same build again")
	}
	text := o.said()
	if strings.Count(text, "one") != 1 || strings.Count(text, "two") != 1 || strings.Count(text, "three") != 1 {
		t.Errorf("said twice or not at all:\n%s", text)
	}
	has(t, "the log", text, "The connection to a is lost", "a is back, and the build goes on")
}

// It comes back without the build, or not at all, or it was removed: the next one
// builds, and what the first one hands in later is not taken.
func TestMachineIsLost(t *testing.T) {
	for name, says := range map[string]string{"its agent started again": "the build is gone there", "it stays away": "did not come back within 1s (build.nodes.reconnect_timeout)", "removed": "It was removed from Kild"} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t, map[string]any{"build.nodes.reconnect_timeout": 1000})
			var a *machine
			var old *call
			a = f.add("a", mine, func(ctx context.Context, c *call) error {
				if c.req.Remote.Attach {
					return trouble(buildhost.Gone, 0, "x")
				}
				old = c
				c.layer([]byte("half of it"))
				go func() {
					a.removed.Store(name == "removed")
					a.lose()
					time.Sleep(50 * time.Millisecond)
					a.away.Store(name == "it stays away")
				}()
				<-ctx.Done()
				return ctx.Err()
			})
			f.add("b", mine, nil)
			f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 1 << 40 }) // a is first
			o := f.order("dep_1", mine)
			if err := o.build(); err != nil {
				t.Fatal(err)
			}
			has(t, "what was tried", o.Tried[a.id], says)
			was := f.stored("dep_1")
			for _, x := range [][2]string{{"POST", "/v2/kild/prj_1/svc_1/blobs/uploads/"}, {"PUT", "/v2/kild/prj_1/svc_1/manifests/dep_1"}, {"GET", "/source"}} {
				if w := old.ask(x[0], x[1], []byte("{}")); w.Code != 403 {
					t.Errorf("the old build may still %v: %d", x, w.Code)
				}
			}
			if was == "" || f.stored("dep_1") != was || o.result.Digest != was {
				t.Errorf("%q, then %q", was, f.stored("dep_1"))
			}
		})
	}
}

// A cancel, and the build's own time, reach the machine and free the place.
func TestCancelReachesTheMachine(t *testing.T) {
	f := newFleet(t, nil)
	started := make(chan *call, 1)
	a := f.add("a", mine, func(ctx context.Context, c *call) error { started <- c; <-ctx.Done(); return ctx.Err() })
	o := f.order("dep_1", mine)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- o.within(ctx) }()
	c := <-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) && connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatal(err)
	}
	if e := a.ended(); len(e) != 1 || e[0] != c.req.BuildId || len(f.Running()) != 0 || f.left() != 0 || len(o.Tried) != 0 {
		t.Errorf("ended %v, running %v, %d sources left, tried %v", e, f.Running(), f.left(), o.Tried)
	}
	if w := c.ask("GET", "/source", nil); w.Code != 403 {
		t.Errorf("it may still ask: %d", w.Code)
	}
}

// A cancel before the build has said a word ends it too, and the machine gets the next one.
func TestCancelBeforeTheFirstWord(t *testing.T) {
	f := newFleet(t, nil)
	a := f.add("a", mine, nil)
	o := f.order("dep_1", mine)
	o.packer.hangs = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- o.within(ctx) }()
	<-o.packer.hangs
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) && connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatal(err)
	}
	if err := f.order("dep_2", mine).build(); err != nil || a.count() != 1 || len(f.Running()) != 0 || f.left() != 0 {
		t.Errorf("%v; a built %d, running %v, %d sources left", err, a.count(), f.Running(), f.left())
	}
}

// Emptying a machine ends its builds there, and they start again elsewhere.
func TestEvict(t *testing.T) {
	f := newFleet(t, nil)
	started := make(chan struct{}, 1)
	a := f.add("a", mine, func(ctx context.Context, c *call) error { started <- struct{}{}; <-ctx.Done(); return ctx.Err() })
	o := f.order("dep_1", mine)
	done := make(chan error, 1)
	go func() { done <- f.Build(t.Context(), o.Job) }()
	<-started
	if n := f.Evict("nd_b"); n != 0 {
		t.Errorf("%d", n)
	}
	if n := f.Evict(a.id); n != 1 {
		t.Errorf("%d", n)
	}
	if err := <-done; err != nil || o.result.Digest != "sha256:server" || len(a.ended()) != 1 {
		t.Fatalf("%v, %v, ended %v", err, o.result, a.ended())
	}
	has(t, "the log", o.said(), "a did not build it. It is being emptied", "Building on the server")
}

// Nobody can build now: wait for one that may come back, and not for ever.
func TestWaitForAMachine(t *testing.T) {
	f := newFleet(t, map[string]any{"build.nodes.use_server": false, "build.nodes.look_interval": 60_000})
	a := f.add("a", mine, nil)
	f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away = "It is unreachable", true })
	o := f.order("dep_1", mine)
	done := make(chan error, 1)
	go func() { done <- f.Build(t.Context(), o.Job) }()
	eventually(t, "it waits", func() bool { return strings.Contains(o.said(), "Waiting for a machine to build on.") })
	has(t, "the log", o.said(), "server: it does not build (build.nodes.use_server)", "a: it is unreachable")
	for free := range int64(5) { // it is back, with too little memory, and says every few seconds how much
		f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away, p.MemoryFree = "", false, free<<20 })
		eventually(t, "its reason is a new one", func() bool {
			return strings.Contains(o.said(), "a: it has less free memory than a build needs: 512 MiB (build.nodes.min_free_memory)")
		})
	}
	if n := strings.Count(o.said(), "Waiting for"); n != 2 {
		t.Errorf("%d lines for two reasons:\n%s", n, o.said())
	}
	f.change(a.id, func(p *nodes.BuildPlace) { p.MemoryFree = 1 << 30 }) // noticed at once
	if err := <-done; err != nil || a.count() != 1 {
		t.Fatal(err)
	}

	f = newFleet(t, map[string]any{"build.nodes.use_server": false, "build.nodes.wait": 300})
	a = f.add("a", mine, nil)
	f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away = "It is unreachable", true })
	err := f.order("dep_1", mine).build()
	if n := new(Nothing); !errors.As(err, &n) {
		t.Fatalf("%v", err)
	}
	has(t, "the error", err.Error(), "Nothing was built: Kild waited 300ms for a machine (build.nodes.wait).", "a: it is unreachable", "kild config set build.nodes.use_server true")
	f.change(a.id, func(p *nodes.BuildPlace) { p.Away, p.Role = false, nodes.RoleServices })
	err = f.order("dep_2", mine).build() // nothing to wait for
	has(t, "the error", err.Error(), "Nothing was built. No machine can build it.", "a: it is for services only", "let a node build too: kild nodes role a both")
}

// Emulation is off, and no machine has the processor.
func TestNoMachineOfTheProcessor(t *testing.T) {
	f := newFleet(t, nil)
	f.add("a", mine, nil)
	o := f.order("dep_1", other)
	o.Emulate = false
	err := o.build()
	has(t, "the error", err.Error(), "building for other processors is off (build.nodes.emulate)", "kild config set build.nodes.emulate true")
	f.add("b", other, nil)
	if err := o.build(); err != nil || !strings.Contains(o.said(), "built by nd_b") {
		t.Errorf("%v\n%s", err, o.said())
	}
}

// What only the server can build stays there.
func TestStaysOnTheServer(t *testing.T) {
	f := newFleet(t, nil)
	a := f.add("a", mine, nil)
	o := f.order("dep_1", mine)
	o.Stays = "it has to run in a microVM (builder.isolation)"
	if err := o.build(); err != nil || a.count() != 0 || o.packer.times != 0 {
		t.Fatalf("%v; a was asked %d times", err, a.count())
	}
	has(t, "why", f.Choice(t.Context(), o.Job, nil).Why.Looked[1].Reason, "Only the server can build this: it has to run in a microVM")
}

func TestOffers(t *testing.T) {
	var none *Manager
	f := newFleet(t, nil)
	if none.Offers() || none.Running() != nil || none.Evict("x") != 0 || f.Offers() {
		t.Error("there is no choice with one machine")
	}
	none.Kick()
	a := f.add("a", mine, nil)
	if !f.Offers() {
		t.Error("a machine that builds is a choice")
	}
	f.change(a.id, func(p *nodes.BuildPlace) { p.Role = nodes.RoleServices })
	if f.Offers() {
		t.Error("one for services only is none")
	}
	if g := newFleet(t, map[string]any{"build.nodes.use_server": false}); !g.Offers() {
		t.Error("the server does not build, so somebody has to say so")
	}
}

// The nodes cannot be read: the server builds as if it were alone. In the first
// moments nobody knows, so a build waits for that.
func TestNodesAreNotKnown(t *testing.T) {
	f := newFleet(t, nil)
	f.unknown = errors.New("The nodes could not be read: the disk is broken") //nolint:staticcheck // as core/nodes says it
	if f.Offers() {
		t.Error("the server is a choice of one")
	}
	if o := f.order("dep_1", mine); o.build() != nil || o.result.Digest != "sha256:server" {
		t.Errorf("%v\n%s", o.result, o.said())
	}
	g := newFleet(t, map[string]any{"build.nodes.use_server": false})
	g.unknown = f.unknown
	err := g.order("dep_1", mine).build()
	has(t, "the error", err.Error(), "server: it does not build (build.nodes.use_server). The nodes could not be read: the disk is broken", "kild config set build.nodes.use_server true")

	a := g.add("a", mine, nil)
	g.unknown = nodes.ErrNotYet
	o := g.order("dep_2", mine)
	done := make(chan error, 1)
	go func() { done <- g.Build(t.Context(), o.Job) }()
	eventually(t, "it waits", func() bool { return strings.Contains(o.said(), "still being read from the database") })
	g.mu.Lock()
	g.unknown = nil
	g.mu.Unlock()
	if err := <-done; err != nil || a.count() != 1 {
		t.Errorf("%v, a was asked %d times", err, a.count())
	}
}

// Memory ran out: whose limit it was, and what to do.
func TestOutOfMemory(t *testing.T) {
	usage := func(over bool) func(context.Context, *call) error {
		return func(_ context.Context, c *call) error {
			_ = c.send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Usage{Usage: &builderv1.BuildUsage{MemoryPeakBytes: 1 << 30, CpuUsec: 3_000_000, DurationMs: 2000, Killed: 1, OverLimit: over}}})
			return connect.NewError(connect.CodeAborted, errors.New("process \"npm run build\" did not complete successfully: exit code: 137"))
		}
	}
	f := newFleet(t, map[string]any{"builder.limits.memory": 1 << 30})
	b := f.add("a", mine, usage(true))
	o := f.order("dep_1", mine)
	err := o.build()
	has(t, "the error", err.Error(), "exit code: 137. The build ran out of memory", "It may have 1 GiB (builder.limits.memory)", "builder.limits.memory: 2147483648 in instance.yaml") // where it was set
	has(t, "the log", o.said(), "The build used at most 1 GiB of 1 GiB of memory, and 1.5 vCPUs on average")
	if b.count() != 1 || strings.Contains(o.said(), "the server") {
		t.Error("the next machine would not have more")
	}

	f = newFleet(t, nil)
	f.add("a", mine, usage(false))
	f.change("nd_a", func(p *nodes.BuildPlace) { p.Role = nodes.RoleBoth })
	err = f.order("dep_1", mine).build()
	has(t, "the error", err.Error(), "All builds on a together may use 50% of its 8 GiB (build.nodes.memory_percent)", "kild config set build.nodes.memory_percent 70")
}

// The disk of the server: it says so before the build, during it, and never blames the machine.
func TestServerDiskIsFull(t *testing.T) {
	f := newFleet(t, nil)
	a := f.add("a", mine, nil)
	f.room.Store(1 << 30)
	o := f.order("dep_1", mine)
	err := o.build()
	has(t, "the error", err.Error(), "the disk of the server is full: 1 GiB free", "build.nodes.min_free_disk")
	if a.count() != 0 || connect.CodeOf(err) == connect.CodeUnavailable || f.left() != 0 || o.packer.times != 0 {
		t.Errorf("asked %d times, %v, packed %d times", a.count(), connect.CodeOf(err), o.packer.times)
	}

	f.room.Store(1 << 40)
	f.desk.Store(1 << 30) // the sources have a disk of their own
	err = f.order("dep_1", mine).build()
	has(t, "the error", err.Error(), "the disk of the server is full: 1 GiB free at "+f.dir)
	f.desk.Store(1 << 40)
	a.build = func(_ context.Context, c *call) error {
		f.room.Store(1 << 30)
		w := c.layer([]byte("x"))
		return connect.NewError(connect.CodeUnavailable, errors.New("push: "+w.Body.String()))
	}
	err = f.order("dep_2", mine).build()
	has(t, "the error", err.Error(), "the server did not take the image: ", "the disk of the server is full")

	f = newFleet(t, map[string]any{"build.nodes.upload_max": 1 << 20})
	f.add("a", mine, func(_ context.Context, c *call) error {
		w := c.layer(make([]byte, 2<<20))
		return connect.NewError(connect.CodeUnknown, errors.New("push: "+w.Body.String()))
	})
	err = f.order("dep_1", mine).build()
	has(t, "the error", err.Error(), "the server did not take the image: it is larger than 1 MiB", "kild config set build.nodes.upload_max 2097152")
}

// Nothing of a build stays on the server's disk, whatever ends it.
func TestSourcesAreDeleted(t *testing.T) {
	f := newFleet(t, nil)
	f.add("a", mine, nil)
	o := f.order("dep_1", mine)
	o.packer.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("git fetch: not found"))
	if err := o.build(); err == nil || !strings.Contains(err.Error(), "git fetch: not found") || f.left() != 0 {
		t.Errorf("%v, %d left", err, f.left())
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "source-1"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	New(f.o) // the server was killed and starts again
	if f.left() != 0 {
		t.Error("a source of before the restart is still there")
	}
	o = f.order("dep_2", mine) // a Dockerfile without files
	o.Request.Source = &builderv1.Source{DockerfileInline: "FROM scratch"}
	if err := o.build(); err != nil || o.packer.times != 0 || f.machines["nd_a"].first().Source.DockerfileInline != "FROM scratch" || f.machines["nd_a"].first().Source.Kind != nil {
		t.Errorf("%v, packed %d times", err, o.packer.times)
	}
}

// How much of the image has come is told while it comes.
func TestSending(t *testing.T) {
	f := newFleet(t, nil)
	var o *order
	f.add("a", mine, func(ctx context.Context, c *call) error {
		c.layer(make([]byte, 5000))
		eventually(t, "the page hears of it", func() bool {
			p := o.seen()
			return len(p) > 0 && p[len(p)-1].Sent == 5000 && p[len(p)-1].Size == 5000 && !p[len(p)-1].Done
		})
		return good(ctx, c)
	})
	o = f.order("dep_1", mine)
	if err := o.build(); err != nil {
		t.Fatal(err)
	}
	if p := o.places[len(o.places)-1]; !p.Done || p.Sent <= 5000 {
		t.Errorf("%+v", p)
	}
}

// No build starts where memory is short while another machine can take it. A machine that
// is short is worth a wait, and a server that is alone waits by itself (D417).
func TestShortOfMemory(t *testing.T) {
	f := newFleet(t, nil)
	f.add("a", mine, nil)
	short := map[string]string{}
	f.o.Short = func(node string) string { return short[node] }
	at := func(want string) {
		t.Helper()
		got := f.Choice(t.Context(), f.order("dep_1", mine).Job, nil)
		if got.Node != want {
			t.Errorf("%v short: built on %q, want %q: %+v", short, got.Node, want, got.Why.Looked)
		}
	}
	at("nd_a")
	short["nd_a"] = "almost no memory is left"
	at("server")
	short[""] = "programs wait for memory"
	at("server")
	delete(short, "nd_a")
	at("nd_a")
	if why := f.Choice(t.Context(), f.order("dep_1", mine).Job, nil).Why.Looked; !slices.ContainsFunc(why, func(l placement.Look) bool { return l.Reason == "It is short of memory" }) {
		t.Errorf("nobody says why it is not the server: %+v", why)
	}

	// Short for longer than a build waits: it starts anyway, and the numbers that change write nothing down.
	f = newFleet(t, map[string]any{"build.nodes.use_server": false, "build.nodes.wait": 300})
	a := f.add("a", mine, nil)
	var left atomic.Int64
	f.o.Short = func(string) string { return fmt.Sprintf("%d MiB of 8 GiB left", left.Add(1)) }
	o := f.order("dep_1", mine)
	if err := o.build(); err != nil || a.count() != 1 || left.Load() < 2 {
		t.Errorf("it was not built (asked %d times): %v", left.Load(), err)
	}
	if n := strings.Count(o.said(), "short of memory"); n != 1 {
		t.Errorf("%d lines for one reason:\n%s", n, o.said())
	}
	f.add("b", mine, nil)
	o = f.order("dep_2", mine)
	o.Stays = "it needs the server's files"
	f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away = "It is unreachable", true })
	if err := o.build(); err == nil || !strings.Contains(err.Error(), "No machine can build it") || strings.Contains(o.said(), "Waiting for a machine") {
		t.Errorf("waiting helps nobody here: %v\n%s", err, o.said())
	}
}

// A build that waited long enough for memory and then for another build keeps its place when the
// connection to the machine breaks for a moment.
func TestLateAndCutOff(t *testing.T) {
	f := newFleet(t, map[string]any{"build.nodes.use_server": false, "build.nodes.wait": 400})
	f.o.Short = func(string) string { return "little memory is left" }
	end := make(chan struct{})
	a := f.add("a", mine, func(ctx context.Context, c *call) error {
		select {
		case <-end:
		case <-ctx.Done():
			return ctx.Err()
		}
		return good(ctx, c)
	})
	first, second := f.order("dep_1", mine), f.order("dep_2", mine)
	errs := make(chan error, 2)
	go func() { errs <- first.build() }()
	eventually(t, "the first is built", func() bool { return a.count() == 1 })
	go func() { errs <- second.build() }()
	eventually(t, "the second is next", func() bool { return strings.Contains(second.said(), "1st in the queue") })
	time.Sleep(500 * time.Millisecond) // longer than build.nodes.wait
	f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away = "It is unreachable", true })
	eventually(t, "it is seen", func() bool { return strings.Contains(second.said(), "a: it is unreachable") })
	f.change(a.id, func(p *nodes.BuildPlace) { p.Out, p.Away = "", false })
	close(end)
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if a.count() != 2 {
		t.Errorf("%d builds", a.count())
	}
}
