package deploy_test

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

// heapOf is how large a heap a variable allows, in bytes: GOMEMLIMIT as it is, Node's flag in MiB. 0: it says nothing.
func heapOf(t *testing.T, of map[string]string, key string) uint64 {
	t.Helper()
	v, unit := of[key], uint64(1)
	if m := regexp.MustCompile(`--max-old-space-size=(\d+)`).FindStringSubmatch(v); m != nil {
		v, unit = m[1], mib
	}
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		t.Fatalf("%s is %q", key, of[key])
	}
	return n * unit
}

// told deploys the service and says what its programs hear: what is set, and what is only advice.
func (w *world) told(config string, own map[string]string) (set, advice map[string]string) {
	w.t.Helper()
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":1` + config + `}}`)
	w.doc.Resources[w.resID].Variables = map[string]domain.Variable{}
	for k, v := range own {
		w.doc.Resources[w.resID].Variables[k] = domain.Variable{Value: v}
	}
	s := w.workloads(w.up("another").ID)[0].Spec
	return s.Env, s.EnvDefaults
}

// TestWhatProgramsPlanFor: a number that is too large gets a program killed, one
// that is too small makes it slow or ends it, and one that hides what the owner
// set does either behind their back (D419).
func TestWhatProgramsPlanFor(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	const limit = 512 * mib
	const limited = `,"memoryLimit":536870912`

	// With a limit every heap is under it, and is advice: in a variable that what the image sets wins over.
	set, advice := w.told(limited, nil)
	for _, k := range []string{"GOMEMLIMIT", "NODE_OPTIONS"} {
		if n := heapOf(t, advice, k); n < limit/4 || n >= limit || set[k] != "" {
			t.Errorf("%s=%q as advice and %q as set, with a limit of %d", k, advice[k], set[k], limit)
		}
	}
	if advice["JAVA_TOOL_OPTIONS"] == "" || advice["KILD_MEMORY_AVAILABLE"] != "" {
		t.Errorf("%v", advice)
	}

	// What the owner set stays as it is. Flags of theirs that say nothing of the heap stay too.
	set, advice = w.told(limited, map[string]string{"NODE_OPTIONS": "--max-old-space-size=200", "JAVA_TOOL_OPTIONS": "-Xmx100m", "GOMEMLIMIT": "99MiB"})
	if set["NODE_OPTIONS"] != "--max-old-space-size=200" || set["JAVA_TOOL_OPTIONS"] != "-Xmx100m" || set["GOMEMLIMIT"] != "99MiB" || advice["NODE_OPTIONS"] != "" || advice["JAVA_TOOL_OPTIONS"] != "" {
		t.Errorf("their own sizes: %v, and the advice: %v", set, advice)
	}
	set, _ = w.told(limited, map[string]string{"NODE_OPTIONS": "--enable-source-maps"})
	if n := heapOf(t, set, "NODE_OPTIONS"); !strings.HasPrefix(set["NODE_OPTIONS"], "--enable-source-maps ") || n == 0 || n >= limit {
		t.Errorf("their flags: %q", set["NODE_OPTIONS"])
	}

	// Without one only Go gets a number, since the others end where theirs does.
	w.host(0, 9000, 4096, 0)
	set, advice = w.told("", nil)
	if n := heapOf(t, advice, "GOMEMLIMIT"); n < 2<<30 || n > 9<<30 || advice["KILD_MEMORY_AVAILABLE"] == "" {
		t.Errorf("of 9 GiB that are free: %v", advice)
	}
	for _, k := range []string{"NODE_OPTIONS", "JAVA_TOOL_OPTIONS", "DOTNET_GCHeapHardLimit", "KILD_MEMORY_LIMIT"} {
		if set[k]+advice[k] != "" {
			t.Errorf("without a limit it is told %s=%s", k, set[k]+advice[k])
		}
	}

	// Nothing at all when that is too little for what it was seen to need.
	w = newWorld(t)
	w.boot(nil)
	w.uses(map[string]int{"alpine": 5000})
	w.told("", nil)
	w.host(0, 5000, 4096, 0)
	if _, advice = w.told("", nil); len(advice) != 0 {
		t.Errorf("it had 5000 MiB, and is told to do with %v", advice)
	}
}

// TestWhoRanWellIsLeftAlone: a heap that is smaller than what a service grew to
// ends it. So one that ran within its limit without a size gets none, with a
// deployment or when it wakes, until somebody asks. One that was told keeps its
// size, or that would change with every deployment.
func TestWhoRanWellIsLeftAlone(t *testing.T) {
	t.Parallel()
	const limited = `,"memoryLimit":536870912`
	heaps := []string{"NODE_OPTIONS", "JAVA_TOOL_OPTIONS", "DOTNET_GCHeapHardLimit"}
	// ran is a service that grew to 450 MiB without being told anything, as before an update of Kild.
	ran := func(t *testing.T, limits string) *world {
		w := newWorld(t)
		w.boot(nil)
		w.uses(map[string]int{"alpine": 500})
		w.told(limits+`,"memorySizeRuntimes":false`, nil)
		w.host(0, 9000, 4096, 0)
		return w
	}
	none := func(t *testing.T, what string, of map[string]string) {
		t.Helper()
		for _, k := range heaps {
			if of[k] != "" {
				t.Errorf("%s: it used 450 MiB, and is told %s=%s", what, k, of[k])
			}
		}
	}
	t.Run("deployed, asleep and awake", func(t *testing.T) {
		t.Parallel()
		w := ran(t, limited)
		_, advice := w.told(limited, nil)
		none(t, "deployed again", advice)
		w.host(100, 9000, 4096, 0)
		d, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
		must(t, err)
		w.eventually("it sleeps", func() bool { return len(w.workloads(d.ID)) == 0 })
		w.host(200, 9000, 4096, 0) // services are measured every minute
		_, err = w.engine().WakeNow(w.ctx, w.env.ID, w.resID)
		must(t, err)
		w.waitState(d.ID, domain.DeployActive, 15*time.Second)
		none(t, "awake again", w.workloads(d.ID)[0].Spec.EnvDefaults)
	})
	t.Run("with a kill line", func(t *testing.T) {
		t.Parallel()
		const soft = limited + `,"memoryKillThreshold":true,"memoryKillAt":"+50%"`
		_, advice := ran(t, soft).told(soft, nil)
		none(t, "deployed again", advice)
	})
	t.Run("after one that crashed", func(t *testing.T) { // what it was told when it started has run nowhere
		t.Parallel()
		w := ran(t, limited)
		w.spy.onSpec = func(s *containerv1.WorkloadSpec) {
			s.RuntimeHints["fake/exitAfter"], s.RuntimeHints["fake/exitCode"] = "0s", "1"
		}
		w.setSpec(`{"source":{"image":"alpine"},"config":{"memoryLimit":536870912,"memorySizeRuntimes":true}}`)
		bad := w.waitState(w.deploy("asks for a size").ID, domain.DeployCrashed, 15*time.Second)
		if deploy.ReadSnapshot(bad).Heaps["NODE_OPTIONS"] == "" {
			t.Fatal("the test wants one that was told a size")
		}
		w.spy.onSpec = nil
		_, advice := w.told(limited, nil)
		none(t, "deployed after it", advice)
	})
	t.Run("with a kill line that its backend cannot keep", func(t *testing.T) { // as Docker: the old Kild told it nothing then
		t.Parallel()
		const soft = limited + `,"memoryKillThreshold":true`
		w := newWorld(t)
		w.spy.can = func(c *containerv1.Capabilities) { c.MemorySoftLimit = false }
		w.boot(nil)
		w.told(soft, nil)
		w.older(w.state().ID)
		_, advice := w.told(soft, nil)
		none(t, "deployed again", advice)
	})
	t.Run("told before", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.boot(nil)
		w.uses(map[string]int{"alpine": 500})
		_, first := w.told(limited, nil)
		w.host(0, 9000, 4096, 0)
		_, second := w.told(limited, nil)
		if first["NODE_OPTIONS"] == "" || first["NODE_OPTIONS"] != second["NODE_OPTIONS"] || first["JAVA_TOOL_OPTIONS"] != second["JAVA_TOOL_OPTIONS"] {
			t.Errorf("first %v, then %v", first, second)
		}
	})
	t.Run("its limit taken away and put back", func(t *testing.T) { // that is no new limit, to either of them
		t.Parallel()
		w := ran(t, limited)
		w.told("", nil)
		_, advice := w.told(limited, nil)
		none(t, "with its limit again", advice)

		w = newWorld(t)
		w.boot(nil)
		w.told(limited, nil)
		w.told("", nil)
		if _, advice = w.told(limited, nil); heapOf(t, advice, "NODE_OPTIONS") == 0 {
			t.Errorf("it was told a size with this limit, and hears only %v now", advice)
		}
	})
	t.Run("switched on before the update, then left to the default", func(t *testing.T) { // the old Kild told nothing without a kill line, whatever the setting
		t.Parallel()
		w := newWorld(t)
		w.boot(nil)
		const on = limited + `,"memorySizeRuntimes":true`
		w.told(on, nil)
		w.older(w.state().ID)
		_, advice := w.told(on, nil)
		none(t, "deployed again", advice)
		_, advice = w.told(limited, nil)
		none(t, "with the default", advice)
	})
	t.Run("rolled back to a version that never served", func(t *testing.T) { // nobody decided what that one hears
		t.Parallel()
		w := newWorld(t)
		w.boot(nil)
		_, first := w.told(limited, nil)
		_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
		must(t, err)
		never := w.waitState(w.deploy("made while it is paused").ID, domain.DeployPaused, 15*time.Second)
		var back *domain.Deployment
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
			back, err = w.engine().Rollback(w.ctx, tx, never, "back")
			return err
		}))
		w.waitState(back.ID, domain.DeployPaused, 15*time.Second)
		_, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
		must(t, err)
		if n, was := heapOf(t, w.workloads(back.ID)[0].Spec.EnvDefaults, "NODE_OPTIONS"), heapOf(t, first, "NODE_OPTIONS"); n == 0 || n != was {
			t.Errorf("it was told a heap of %d MiB, and hears of %d now", was/mib, n/mib)
		}
	})
}

// older makes a deployment one from before Kild kept what it tells.
func (w *world) older(id string) {
	w.t.Helper()
	d, err := w.st.GetDeployment(w.ctx, id)
	must(w.t, err)
	snap := deploy.ReadSnapshot(d)
	snap.Heaps = nil
	raw, err := json.Marshal(snap)
	must(w.t, err)
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) error { return tx.SetDeploymentSnapshot(w.ctx, id, raw) }))
}

// TestOldVersionHearsWhatItHeard: a version from before an update of Kild that
// starts again is the same version, whatever the one after it was told. With
// another heap it could end where it ran well, and a rollback would not help.
func TestOldVersionHearsWhatItHeard(t *testing.T) {
	t.Parallel()
	const limit = 256 * mib // small: the old Kild gave Node three quarters, and this one leaves 128 MiB beside the heap
	const limited = `,"memoryLimit":268435456`
	for name, kill := range map[string]string{"without a kill line": "", "with one": `,"memoryKillThreshold":true`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.boot(nil)
			same := func(what, id string) *domain.Deployment {
				t.Helper()
				d := w.waitState(id, domain.DeployActive, 15*time.Second)
				s := w.workloads(id)[0].Spec // the old Kild set it for the service, also over what the image says
				n := max(heapOf(t, s.Env, "NODE_OPTIONS"), heapOf(t, s.EnvDefaults, "NODE_OPTIONS"))
				if kill == "" && n != 0 || kill != "" && (n < limit*7/10 || n > limit*8/10) {
					t.Errorf("%s: it hears of a heap of %d MiB now", what, n/mib)
				}
				return d
			}
			again := func(f func(tx store.Tx) (*domain.Deployment, error)) (id string) {
				t.Helper()
				must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
					d, err := f(tx)
					if err == nil {
						id = d.ID
					}
					return err
				}))
				return id
			}
			w.told(limited+kill, nil)
			v1 := w.state()
			w.older(v1.ID)
			_, err := w.engine().PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
			must(t, err)
			_, err = w.engine().ResumeResource(w.ctx, w.env.ID, w.resID, nil)
			must(t, err)
			v1 = same("resumed", v1.ID)

			_, next := w.told(limited+`,"memorySizeRuntimes":true`, nil)
			if n := heapOf(t, next, "NODE_OPTIONS"); n == 0 || n > limit*6/10 {
				t.Fatalf("the test wants a next version that hears something else, and not %d MiB", n/mib)
			}
			back := same("rolled back to", again(func(tx store.Tx) (*domain.Deployment, error) { return w.engine().Rollback(w.ctx, tx, v1, "back") }))
			same("moved to other machines", again(func(tx store.Tx) (*domain.Deployment, error) { return w.engine().Redeploy(w.ctx, tx, back, "move") }))
		})
	}
}

// TestReplicasHearTheSameAfterAStop: Kild stops between two replicas, as for an
// update, and has other numbers when it goes on. All replicas of a version are alike.
func TestReplicasHearTheSameAfterAStop(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var first atomic.Pointer[containerv1.WorkloadSpec] // a real backend leaves it running when only advice changed, the fake one does not
	w.spy.onSpec = func(s *containerv1.WorkloadSpec) { first.CompareAndSwap(nil, proto.CloneOf(s)) }
	w.boot(nil)
	w.setSpec(`{"source":{"image":"alpine"},"config":{"replicas":2,"memoryLimit":536870912}}`)
	var applied atomic.Int32
	second := make(chan struct{})
	refuse := func(f func() error) {
		w.spy.mu.Lock()
		defer w.spy.mu.Unlock()
		w.spy.onApply = f
	}
	refuse(func() error {
		switch applied.Add(1) {
		case 1:
			return nil
		case 2:
			close(second)
		}
		return connect.NewError(connect.CodeUnavailable, errKilled)
	})
	d := w.deploy("v1")
	select {
	case <-second:
	case <-time.After(15 * time.Second):
		t.Fatal("the second replica never started")
	}
	w.kill()
	w.set("memory.runtime.node_percent", 40)
	refuse(nil)
	w.boot(nil)
	w.waitState(d.ID, domain.DeployActive, 15*time.Second)
	ws := w.workloads(d.ID)
	if len(ws) != 2 {
		t.Fatalf("%d replicas", len(ws))
	}
	before := heapOf(t, first.Load().EnvDefaults, "NODE_OPTIONS")
	for _, x := range ws {
		if n := heapOf(t, x.Spec.EnvDefaults, "NODE_OPTIONS"); n == 0 || n != before {
			t.Errorf("before the stop a replica heard of a heap of %d MiB, and %s after it of %d", before/mib, x.WorkloadId, n/mib)
		}
	}
}

// TestPlansForItsOwnMachine: what is free on a large server is nothing to a service on a small node. That holds for the runs of a cron service too.
func TestPlansForItsOwnMachine(t *testing.T) {
	t.Parallel()
	c := newCluster(t, "berlin")
	c.world.set("deploy.fake.task_runtime", 3000)
	c.boot(nil)
	free := func(n uint64) hostmem.Answer {
		return hostmem.Answer{HostMemory: hostmem.HostMemory{At: time.Now(), TotalBytes: 64 << 30, AvailableBytes: n, PSI: true}}
	}
	c.change("berlin", func(m *machine) { m.memory = free(3 << 30) })
	told := func(what string, is func(*containerv1.Workload) bool) {
		t.Helper()
		conn, err := c.of("berlin").host.Conn("container")
		must(t, err)
		var w *containerv1.Workload
		c.until(what+" runs on berlin", 15*time.Second, func() bool {
			res, err := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL).List(c.ctx, connect.NewRequest(&containerv1.ListRequest{}))
			must(t, err)
			i := slices.IndexFunc(res.Msg.Workloads, is)
			if i >= 0 {
				w = res.Msg.Workloads[i]
			}
			return i >= 0
		})
		n, _ := strconv.ParseUint(cmp.Or(w.Spec.EnvDefaults["KILD_MEMORY_AVAILABLE"], "0"), 10, 64)
		if n < 1<<30 || n > 3<<30 {
			t.Errorf("%s is told %d MiB on a machine with 3 GiB free", what, n/mib)
		}
	}
	c.service(c.only("nd_berlin"), false)
	d := c.up("web")
	told("the service", func(w *containerv1.Workload) bool { return w.Spec.Labels[deploy.LabelDeployment] == d.ID })

	cfg := c.only("nd_berlin")
	cfg["cronSchedule"], cfg["healthcheckPath"], cfg["domains"] = "0 0 1 1 *", "", []any{}
	c.service(cfg, false)
	c.up("cron")
	must(t, c.st.Tx(c.ctx, func(tx store.Tx) error {
		_, err := c.engine().RunCronNow(c.ctx, tx, c.env.ID, c.resID)
		return err
	}))
	told("the cron run", func(w *containerv1.Workload) bool { return w.Spec.Labels[deploy.LabelCron] == "1" })
}
