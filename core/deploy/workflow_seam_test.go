package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// TestRunsBeginInTheVersionThatStays: while a release waits for somebody, new
// runs of workflows begin in the old version, which stays if it is aborted.
func TestRunsBeginInTheVersionThatStays(t *testing.T) {
	t.Parallel()
	w, v1 := newRelWorld(t, nil)
	current := func(what, want string) {
		t.Helper()
		d, err := w.engine().Current(w.ctx, w.env.ID, w.resID)
		must(t, err)
		if d.ID != want {
			t.Fatalf("%s: runs begin in %s, want %s (the old version is %s)", what, d.ID, want, v1.ID)
		}
	}
	current("one version", v1.ID)
	w.release(approvalSteps)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
	current("10% of the traffic goes to the new one", v1.ID)
	w.act(v2.ID, deploy.ActPromoteFull)
	w.rollout(v2.ID, 15*time.Second, "done", state(deploy.RolloutDone))
	current("the release is done", v2.ID)
	if _, err := w.engine().Current(w.ctx, w.env.ID, "res_none"); !errors.Is(err, deploy.ErrNotServing) {
		t.Fatalf("a service that never ran: %v", err)
	}
}

// TestLongStepKeepsServiceAwake: a step that runs for long makes no traffic,
// and the service does not fall asleep under it.
func TestLongStepKeepsServiceAwake(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.set("deploy.sleep.idle_timeout", 10_000)
	w.boot(nil)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},
		"config":{"healthcheckPath":"/health","sleepWhenIdle":true,"sleepAfter":0.2,"domains":[{"host":"` + host + `","port":8080}]}}`)
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	idle := func() domain.DeploymentState {
		t.Helper()
		must(t, w.engine().CheckIdle(w.ctx))
		time.Sleep(300 * time.Millisecond)
		must(t, w.engine().CheckIdle(w.ctx))
		got, err := w.st.GetDeployment(w.ctx, d.ID)
		must(t, err)
		return got.State
	}
	one, two := w.engine().Busy(d.ID), w.engine().Busy(d.ID)
	if s := idle(); s != domain.DeployActive {
		t.Fatalf("two steps run and the service is %s", s)
	}
	one()
	if s := idle(); s != domain.DeployActive {
		t.Fatalf("one step still runs and the service is %s", s)
	}
	two()
	if s := idle(); s != domain.DeploySleeping {
		t.Fatalf("nothing runs and the service is %s", s)
	}
	addr, err := w.engine().AddressOf(w.ctx, d.ID, 8080, "run_1")
	must(t, err)
	if addr == "" {
		t.Fatal("no address")
	}
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
}

// TestSameKeySameReplica: what is asked again reaches the replica that was
// asked before, and different runs spread over all of them.
func TestSameKeySameReplica(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	seen := map[string]bool{}
	for i := range 20 {
		first := ""
		for range 3 {
			addr, err := w.engine().AddressOf(w.ctx, d.ID, 8080, fmt.Sprintf("run_%d", i))
			must(t, err)
			if first == "" {
				first = addr
			}
			if addr != first {
				t.Fatalf("run %d is asked at %s and then at %s", i, first, addr)
			}
		}
		seen[first] = true
	}
	if len(seen) != 2 {
		t.Fatalf("20 runs are asked at %v, and the service has two replicas", seen)
	}
}

// TestEndedWhileFunctionIsReplaced: the runner of a function ends the calls of
// the old version itself, before the old deployment has another state.
func TestEndedWhileFunctionIsReplaced(t *testing.T) {
	iso, dep := deploy.IsolateFunction, deploy.DeployIsolate
	t.Cleanup(func() { deploy.IsolateFunction, deploy.DeployIsolate = iso, dep })
	deploy.IsolateFunction = func(*domain.Resource) bool { return true }
	w := newWorld(t)
	old, said := "", ""
	deploy.DeployIsolate = func(context.Context, *domain.Deployment, *domain.Resource, map[string]string) (string, error) {
		if old != "" {
			why, err := w.engine().Ended(w.ctx, old)
			said = fmt.Sprint(why, err)
		}
		return "", nil
	}
	version := func(code string) {
		w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindFunction, Name: "web", Hostname: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
			Spec: json.RawMessage(`{"function":{"tier":"isolate","entry":"i.ts","files":[{"path":"i.ts","content":"` + code + `"}]}}`)}
	}
	version("a")
	w.boot(nil)
	old = w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second).ID
	version("b")
	now := w.waitState(w.deploy("v2").ID, domain.DeployActive, 15*time.Second).ID
	if !strings.Contains(said, "replaced") {
		t.Errorf("while the runner has both, the old one ended because %q", said)
	}
	for end := time.Now().Add(5 * time.Second); w.engine().Restarting("swap/"+w.resID) && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
	}
	if why, err := w.engine().Ended(w.ctx, now); why != "" || err != nil {
		t.Errorf("the new one runs, and ended because %q, %v", why, err)
	}
}

// TestEndedOnPurpose: whenever Kild itself stops the containers of a service it
// can say so before the first one is gone, so a step that breaks off there does
// not count as a failure of the app.
func TestEndedOnPurpose(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	e := w.engine()
	var mu sync.Mutex
	var said []string // when each container was stopped
	w.spy.mu.Lock()
	w.spy.onStop = func(workload string) {
		why, err := e.Ended(w.ctx, workload[:strings.LastIndexByte(workload, '-')])
		mu.Lock()
		defer mu.Unlock()
		said = append(said, fmt.Sprint(why, err))
	}
	w.spy.mu.Unlock()
	stopped := func(what, want string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(said) == 0 {
			t.Errorf("%s: nothing was stopped", what)
		}
		for _, s := range said {
			if !strings.Contains(s, want) {
				t.Errorf("%s: when it was stopped the reason was %q, want one with %q", what, s, want)
			}
		}
		said = nil
	}
	now := func(what, dep, want string) {
		t.Helper()
		if why, err := e.Ended(w.ctx, dep); err != nil || (why == "") != (want == "") || !strings.Contains(why, want) {
			t.Errorf("%s: %q, %v, want one with %q", what, why, err, want)
		}
	}
	now("it runs", v1.ID, "")
	now("nobody knows it", "dep_none", "deleted")

	must(t, e.Restart(w.ctx, w.st, v1))
	now("a restart", v1.ID, "restarted")
	for end := time.Now().Add(10 * time.Second); e.Restarting(w.resID) && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	stopped("a restart", "restarted")
	now("after the restart", v1.ID, "")

	_, err := e.SleepResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	stopped("sleep", "put to sleep")
	_, err = e.AddressOf(w.ctx, v1.ID, 8080, "run_1")
	must(t, err)
	w.waitState(v1.ID, domain.DeployActive, 10*time.Second)
	now("awake again", v1.ID, "")

	v2 := w.waitState(w.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	w.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
	stopped("a new version", "replaced")
	now("long after", v1.ID, "replaced")

	_, err = e.PauseResource(w.ctx, w.env.ID, w.resID, "Ada", nil)
	must(t, err)
	stopped("a pause", "paused")
	now("it stays paused", v2.ID, "paused")
}

// TestSameCode: what makes two deployments the same program for a workflow, and what does not.
func TestSameCode(t *testing.T) {
	t.Parallel()
	dep := func(digest, snap string) *domain.Deployment {
		return &domain.Deployment{ID: domain.NewID(domain.PrefixDeployment), ImageDigest: digest, Snapshot: []byte(snap)}
	}
	const one, two = "127.0.0.1:5000/web@sha256:1111", "127.0.0.1:5000/web@sha256:2222"
	built := dep(one, `{"env":{"A":"1"},"resource":{"kind":"service","spec":{"config":{"startCommand":"node a.js"}}}}`)
	fn := `{"resource":{"kind":"function","spec":{"function":{"tier":"isolate","entry":"i.ts","limits":{"timeoutMs":%d},"files":[{"path":"i.ts","content":"%s"}]}}}}`
	mounted := `{"files":[{"path":"/a.js","mode":420,"content":"%s","size":3},{"path":"/key","mode":384,"sealed":"%s","size":%d}],"resource":{"kind":"service"}}`
	for _, c := range []struct {
		what string
		a, b *domain.Deployment
		want bool
	}{
		{"another variable", built, dep(one, `{"env":{"A":"2"},"resource":{"kind":"service","spec":{"config":{"startCommand":"node a.js","memoryLimit":5}}}}`), true},
		{"a rollback keeps the image in its snapshot", built, dep("", `{"image":"`+one+`","resource":{"kind":"service","spec":{"config":{"startCommand":"node a.js"}}}}`), true},
		{"the registry has another address", built, dep("registry.internal/web@sha256:1111", string(built.Snapshot)), true},
		{"another image", built, dep(two, string(built.Snapshot)), false},
		{"another command", built, dep(one, `{"resource":{"kind":"service","spec":{"config":{"startCommand":"node b.js"}}}}`), false},
		{"an image by its tag", dep("", `{"image":"acme/web:1"}`), dep("", `{"image":"acme/web:1"}`), false},
		{"a tag with its digest", dep("", `{"image":"acme/web:1@sha256:1111"}`), dep("", `{"image":"acme/web:2@sha256:1111"}`), true},
		{"another mounted file", dep(one, fmt.Sprintf(mounted, "YWJj", "x", 1)), dep(one, fmt.Sprintf(mounted, "YWJk", "x", 1)), false},
		{"another mounted secret", dep(one, fmt.Sprintf(mounted, "YWJj", "x", 1)), dep(one, fmt.Sprintf(mounted, "YWJj", "y", 2)), true},
		{"a function with other limits", dep("", fmt.Sprintf(fn, 1, "a")), dep("", fmt.Sprintf(fn, 2, "a")), true},
		{"a function with other files", dep("", fmt.Sprintf(fn, 1, "a")), dep("", fmt.Sprintf(fn, 1, "b")), false},
		{"nothing is known", dep("", ``), dep("", ``), false},
	} {
		if got := deploy.SameCode(c.a, c.b); got != c.want {
			t.Errorf("%s: same code is %v, want %v", c.what, got, c.want)
		}
	}
}
