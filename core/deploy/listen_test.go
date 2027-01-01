package deploy_test

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// apps stands in for what listens in the replicas: every connection is refused
// until its port (or one replica's address) is opened.
type apps struct {
	mu    sync.Mutex
	open  map[string]bool // port, or address
	dials map[string]int  // by port
}

func newApps(t *testing.T, open ...string) *apps {
	a := &apps{open: map[string]bool{}, dials: map[string]int{}}
	a.listen(open...)
	deploy.SetDialReplica(t, func(_ context.Context, _, addr string) (net.Conn, error) {
		_, port, _ := net.SplitHostPort(addr)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.dials[port]++
		if a.open[port] || a.open[addr] {
			c, _ := net.Pipe()
			return c, nil
		}
		return nil, &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	})
	return a
}

func (a *apps) listen(ports ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range ports {
		a.open[p] = true
	}
}

func (a *apps) stop(port string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.open, port)
}

func (a *apps) asked(port string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dials[port]
}

// says waits until the deployment's message starts with prefix.
func (w *world) says(id, prefix string) *domain.Deployment {
	w.t.Helper()
	var d *domain.Deployment
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		var err error
		if d, err = w.st.GetDeployment(w.ctx, id); err == nil && strings.HasPrefix(d.Message, prefix) {
			return d
		}
	}
	w.t.Fatalf("it says %q, want %q…", d.Message, prefix)
	return nil
}

// portIs waits until a public port has a state.
func (w *world) portIs(port int, state string) deploy.RoutePort {
	w.t.Helper()
	var p deploy.RoutePort
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		for _, x := range w.engine().RoutePorts(w.resID) {
			if x.Port == port {
				if p = x; p.State == state {
					return p
				}
			}
		}
	}
	w.t.Fatalf("port %d is %q (%s), want %q", port, p.State, p.Message, state)
	return p
}

const game = `{"kind":"tcp","port":25565,"publicPort":16869}`

func (w *world) publish(config string) {
	w.setSpec(`{"source":{"image":"itzg/minecraft-server"},"config":{` + config + `}}`)
}

func contains(t *testing.T, s string, want ...string) {
	t.Helper()
	for _, x := range want {
		if !strings.Contains(s, x) {
			t.Errorf("%q does not say %q", s, x)
		}
	}
}

// A game server that needs a while: starting everywhere from the first moment,
// then what to check, and running by itself once it listens. It is asked again
// only when somebody was refused.
func TestStartingUntilItListens(t *testing.T) {
	app := newApps(t)
	w := newWorld(t)
	w.set("deploy.health.timeout", 2000)
	w.publish(`"domains":[` + game + `]`)
	sink := &logSink{}
	w.bootWithLog(sink)

	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if !strings.HasPrefix(d.Message, "Starting: nothing listens on port 25565 yet") {
		t.Errorf("live with the message %q", d.Message)
	}
	contains(t, w.portIs(16869, deploy.PortStarting).Message, "TCP port 16869", "port 25565", "still starting", "by itself")

	d = w.says(d.ID, "Not answering: ")
	contains(t, d.Message, "nothing listens on port 25565, ", "s after it started", "0.0.0.0", "127.0.0.1", "Settings → Networking", "Health check timeout")
	contains(t, w.portIs(16869, deploy.PortRefusing).Message, "0.0.0.0", "port 25565")

	app.listen("25565")
	if d = w.says(d.ID, "Running"); d.Message != "Running" {
		t.Errorf("it says %q", d.Message)
	}
	w.portIs(16869, deploy.PortListening)
	n := app.asked("25565")
	time.Sleep(500 * time.Millisecond) // five passes
	if again := app.asked("25565"); again != n {
		t.Errorf("an app that answered was asked %d more times", again-n)
	}
	logs := sink.all()
	for _, once := range []string{"nothing listens on port 25565 yet", "Nothing listens on port 25565, ", "The app listens now"} {
		if strings.Count(logs, once) != 1 {
			t.Errorf("%q is %d times in the log:\n%s", once, strings.Count(logs, once), logs)
		}
	}

	// It stops listening while its process runs: that is not starting.
	app.stop("25565")
	w.engine().PortRefused(w.resID, 25565)
	contains(t, w.says(d.ID, "Not answering: ").Message, "any more", "restart it", "by itself")
	contains(t, w.portIs(16869, deploy.PortRefusing).Message, "any more")
	app.listen("25565")
	w.says(d.ID, "Running")
	w.portIs(16869, deploy.PortListening)
}

// The end of the app's output is quoted when it is late, with its secrets masked.
func TestNotAnsweringQuotesTheLog(t *testing.T) {
	newApps(t)
	w := newWorld(t)
	w.set("deploy.health.timeout", 1000)
	w.publish(`"domains":[` + game + `]`)
	w.spy.onSpec = func(s *containerv1.WorkloadSpec) {
		s.RuntimeHints["fake/prints"] = "[init] Resolving type given PAPER, settings"
	}
	w.bootWithLog(&logSink{})
	contains(t, w.says(w.deploy("v1").ID, "Not answering: ").Message, "Its last output: “[init] Resolving type given PAPER, [redacted]”.", "0.0.0.0")
	w.set("deploy.crash.message_chars", 0) // quoting off: no quote, still the fix
	if d := w.says(w.deploy("v2").ID, "Not answering: "); strings.Contains(d.Message, "last output") || !strings.Contains(d.Message, "0.0.0.0") {
		t.Errorf("message %q", d.Message)
	}
}

// Blue-green: a new version that never listens is told of in the log while the old
// one gets the visitors, and on the card once it gets them.
func TestReleaseOfASilentVersion(t *testing.T) {
	app := newApps(t, "8080")
	w, v1 := newRelWorld(t, map[string]any{"deploy.health.timeout": 3000}) // a slow machine has to see it before and after
	sink := &logSink{}
	w.logs = sink.add
	w.rs.mu.Lock()
	w.rs.backend = w.inst["c"]
	w.rs.mu.Unlock()
	w.restart()
	app.stop("8080")
	w.doc.Resources[w.resID].Spec = []byte(`{"source":{"image":"example/web:2"},"config":{"domains":[{"host":"` + host + `","targetPort":8080}],"release":{"strategy":"blue-green","blueGreen":{"keep":60}}}}`)
	v2 := w.deploy("v2")
	w.rollout(v2.ID, 15*time.Second, "waiting for the switch", state(deploy.RolloutWaiting))
	for end := time.Now().Add(10 * time.Second); !strings.Contains(sink.all(), "Nothing listens on port 8080, ") && time.Now().Before(end); {
		time.Sleep(20 * time.Millisecond)
	}
	contains(t, sink.all(), "nothing listens on port 8080 yet", "Nothing listens on port 8080, ")
	if d, _ := w.st.GetDeployment(w.ctx, v2.ID); !strings.HasPrefix(d.Message, "Blue-green: ") {
		t.Errorf("nobody gets it yet, and it says %q", d.Message)
	}
	w.act(v2.ID, deploy.ActSwitch)
	w.says(v2.ID, "Not answering: ")
	if d, _ := w.st.GetDeployment(w.ctx, v1.ID); domain.ListenWord(d.State, d.Message) != "" {
		t.Errorf("the old version says %q", d.Message)
	}
	if s := sink.all(); strings.Contains(s, "listens now") || strings.Count(s, "Nothing listens on port 8080, ") != 1 {
		t.Errorf("the log says:\n%s", s)
	}
}

// Restart from the menu: the restart's end does not call an app running that loads again.
func TestStartingAfterRestartButton(t *testing.T) {
	app := newApps(t, "25565")
	w := newWorld(t)
	w.publish(`"domains":[` + game + `]`)
	w.bootWithLog(&logSink{})
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	app.stop("25565")
	must(t, w.engine().Restart(w.ctx, w.st, d))
	w.says(d.ID, "Starting: ")
	app.listen("25565")
	if d = w.says(d.ID, "Running"); d.Message != "Running" {
		t.Errorf("it says %q", d.Message)
	}
}

// Asked all the time, a port that never listens would be the traffic that keeps
// a service from going to sleep.
func TestSilentPortIsAskedSeldom(t *testing.T) {
	app := newApps(t)
	w := newWorld(t)
	w.set("deploy.health.timeout", 1000)
	w.set("deploy.supervise.silent_interval", 600_000)
	w.publish(`"domains":[` + game + `]`)
	w.bootWithLog(&logSink{})
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.says(d.ID, "Not answering: ")
	n := app.asked("25565")
	time.Sleep(500 * time.Millisecond) // five passes
	if again := app.asked("25565") - n; again != 0 || n < 3 {
		t.Errorf("asked %d times until it was late, and %d times after it", n, again)
	}
	// A process that starts again is asked at once.
	app.listen("25565")
	w.reports(func(ws []*containerv1.Workload) {
		for _, x := range ws {
			x.StartedAtMs = time.Now().Add(time.Hour).UnixMilli()
		}
	})
	w.says(d.ID, "Running")
}

// Woken, and nothing listens yet: starting, with the message of the wake after it.
func TestStartingAfterAWake(t *testing.T) {
	app := newApps(t, "25565")
	w := newWorld(t)
	w.set("deploy.sleep.listen_wait", 0)
	w.publish(`"sleepWhenIdle":true,"domains":[` + game + `]`)
	w.bootWithLog(&logSink{})
	d := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	_, err := w.engine().SleepResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	n := app.asked("25565")
	time.Sleep(300 * time.Millisecond)
	if d, _ = w.st.GetDeployment(w.ctx, d.ID); d.State != domain.DeploySleeping || app.asked("25565") != n {
		t.Fatalf("%s (%s) after %d questions while it sleeps", d.State, d.Message, app.asked("25565")-n)
	}
	app.stop("25565")
	_, err = w.engine().WakeResource(w.ctx, w.env.ID, w.resID)
	must(t, err)
	w.says(d.ID, "Starting: ")
	app.listen("25565")
	w.says(d.ID, "Running (woke up in ")
}
