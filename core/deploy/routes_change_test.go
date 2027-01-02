package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// domains makes the world's service listen for names on ports, as "name:port",
// or on public TCP ports, as "tcp:port". more is the rest of its settings.
func (w *world) domains(more string, of ...string) {
	w.setSpec(domainSpec(more, of...))
}

func domainSpec(more string, of ...string) string {
	var out []string
	for _, x := range of {
		name, port, _ := strings.Cut(x, ":")
		if name == "tcp" {
			out = append(out, fmt.Sprintf(`{"kind":"tcp","port":%s,"publicPort":%s}`, port, port))
		} else {
			out = append(out, fmt.Sprintf(`{"host":%q,"targetPort":%s}`, name, port))
		}
	}
	return `{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health","replicas":1,` + more + `"domains":[` + strings.Join(out, ",") + `]}}`
}

// answers is who a router asks for a name, as "version:port", in any order; one
// that only ends what it has is "version:port leaving". Two routes for one name
// fail the test: nginx refuses such a table, and Caddy takes the first of them.
func (w *world) answers(name string, versions map[string]string) []string {
	w.t.Helper()
	tables, err := w.engine().RouteTables(w.ctx)
	must(w.t, err)
	out, routes := []string{}, []string{}
	for _, tb := range tables {
		for _, rt := range tb.HttpRoutes {
			if slices.Contains(rt.Hosts, name) {
				routes = append(routes, rt.Id)
				out = append(out, askedOf(rt.Endpoints, versions)...)
			}
		}
	}
	if len(routes) > 1 {
		w.t.Errorf("%s has %d routes in one table: %v", name, len(routes), routes)
	}
	slices.Sort(out)
	return out
}

func askedOf(eps []*ingressv1.Endpoint, versions map[string]string) (out []string) {
	for _, ep := range eps {
		_, port, _ := net.SplitHostPort(ep.Address)
		x := versions[ep.DeploymentId] + ":" + port
		if ep.State == ingressv1.EndpointState_ENDPOINT_STATE_DRAINING {
			x += " leaving"
		}
		out = append(out, x)
	}
	return out
}

// gates hold the engine at a step of a deployment until they are opened.
type gates map[string]chan struct{}

func (g gates) hook(ctx context.Context, step, _ string) error {
	if c := g[step]; c != nil {
		select {
		case <-c:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// TestDomainsSwapPorts: a service gives two of its domains each other's port and
// drops a third. While the old version still serves, and while it ends, each
// name has one route, and each version is asked on the port it has for the name.
func TestDomainsSwapPorts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	g := gates{"draining": make(chan struct{}), "draining.unrouted": make(chan struct{})}
	w.boot(g.hook)
	w.domains("", "a.test:3000", "b.test:4000", "old.test:5000")
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.domains("", "a.test:4000", "b.test:3000")
	v2 := w.waitState(w.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	is := map[string]string{v1.ID: "v1", v2.ID: "v2"}
	w.waitState(v1.ID, domain.DeployDraining, 15*time.Second)

	check := func(when, leaves string) {
		t.Helper()
		for name, want := range map[string][]string{
			"a.test": {"v1:3000" + leaves, "v2:4000"}, "b.test": {"v1:4000" + leaves, "v2:3000"}, "old.test": {},
		} {
			if got := w.answers(name, is); !slices.Equal(got, want) {
				t.Errorf("%s, %s is answered by %v, want %v", when, name, got, want)
			}
		}
	}
	check("while both serve", "")
	close(g["draining"])
	w.eventually("the old version is out of the routes", func() bool {
		d, err := w.st.GetDeployment(w.ctx, v1.ID)
		return err == nil && d.Step == "stopping"
	})
	check("while the old one ends", " leaving")
	close(g["draining.unrouted"])
	w.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
	if got := w.answers("a.test", is); !slices.Equal(got, []string{"v2:4000"}) {
		t.Errorf("in the end a.test is answered by %v", got)
	}
}

// TestPortChangeUnderLoad sends requests to a name while the service listens on
// another port with each deployment, one way and back: none fails.
func TestPortChangeUnderLoad(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.boot(nil)
	w.domains("", host+":8080")
	old := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	w.eventually("it has its route", func() bool { return len(w.spy.endpoints()) > 0 })
	end := w.traffic()
	for i, port := range []string{"3000", "9090"} { // its route's name sorts before the old one's, then after it
		w.domains("", host+":"+port)
		d := w.waitState(w.deploy(fmt.Sprintf("v%d", i+2)).ID, domain.DeployActive, 15*time.Second)
		w.waitState(old.ID, domain.DeployRemoved, 15*time.Second)
		old = d
	}
	end()
}

// TestReleaseWithOtherPorts: while a release waits at a share, each version is
// asked on its own ports, and every name the old one serves still reaches it.
// Without its endpoints in a route the router gives the new version everything,
// at any share. When the release is taken back, the old version's names and
// ports are the service's again.
// A name that the new version drops stays with the old one as long as it serves.
func TestReleaseWithOtherPorts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		before, after []string
		want          map[string][]string
	}{
		"swapped": {[]string{"a.test:3000", "b.test:4000"}, []string{"a.test:4000", "b.test:3000", "new.test:3000"},
			map[string][]string{"a.test": {"v1:3000", "v2:4000"}, "b.test": {"v1:4000", "v2:3000"}}},
		"two ports become one": {[]string{"a.test:3000", "b.test:4000"}, []string{"a.test:3000", "b.test:3000", "new.test:3000"},
			map[string][]string{"a.test": {"v1:3000", "v2:3000"}, "b.test": {"v1:4000", "v2:3000"}}},
		"one is dropped": {[]string{"a.test:3000", "b.test:3000"}, []string{"a.test:3000", "new.test:3000"},
			map[string][]string{"a.test": {"v1:3000", "v2:3000"}, "b.test": {"v1:3000"}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := &relWorld{world: newWorld(t)}
			w.rs = &relSpy{spy: w.spy, shares: map[string][]int{}}
			w.domains("", c.before...)
			w.relBoot()
			v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			w.domains(`"release":`+approvalSteps+`,`, c.after...)
			v2 := w.deploy("v2")
			w.rollout(v2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
			is := map[string]string{v1.ID: "v1", v2.ID: "v2"}
			for name, want := range c.want {
				if got := w.answers(name, is); !slices.Equal(got, want) {
					t.Errorf("at 10%%, %s is answered by %v, want %v", name, got, want)
				}
			}
			w.act(v2.ID, deploy.ActAbort)
			w.waitState(v2.ID, domain.DeployRemoved, 15*time.Second)
			for _, x := range append(c.before, "new.test:") {
				name, port, _ := strings.Cut(x, ":")
				if got := w.answers(name, is); !slices.Equal(got, []string{"v1:" + port}) && (port != "" || len(got) > 0) {
					t.Errorf("taken back, %s is answered by %v, want v1 on %q alone", name, got, port)
				}
			}
		})
	}
}

// TestNameMovesToAnotherService: one change takes a domain and a public port from
// a service and gives them to another one. The first one's old version has them
// until the other one serves. From then on the other one has them alone, also
// while the old version goes on because the first one's own deployment failed:
// nginx refuses the routes of all services when two of them have one name.
func TestNameMovesToAnotherService(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var moving atomic.Bool
	open := make(chan struct{})
	w.boot(func(ctx context.Context, step, _ string) error {
		if step == "deploying.applied" && moving.Load() {
			return gates{step: open}.hook(ctx, step, "")
		}
		return nil
	})
	w.domains("", "a.test:3000", "stays.test:3000", "tcp:5432")
	first := w.resID
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)

	moving.Store(true)
	w.domains("", "stays.test:3000")
	w.resID = domain.NewID("res")
	w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindService, Name: "next", Hostname: "next",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}, Spec: json.RawMessage(domainSpec("", "a.test:4000", "tcp:5432"))}
	next := w.deploy("next")
	is := map[string]string{v1.ID: "before", next.ID: "next"}
	check := func(when, name, port string) {
		t.Helper()
		if got := w.answers("a.test", is); !slices.Equal(got, []string{name}) {
			t.Errorf("%s, a.test is answered by %v, want %s alone", when, got, name)
		}
		if got := w.answers("stays.test", is); !slices.Equal(got, []string{"before:3000"}) {
			t.Errorf("%s, stays.test is answered by %v", when, got)
		}
		if got := w.publicPorts(is); len(got) != 1 || !slices.Equal(got[0], []string{port}) {
			t.Errorf("%s, the public port goes to %v, want %s alone", when, got, port)
		}
	}
	w.waitState(next.ID, domain.DeployDeploying, 15*time.Second)
	check("before the other one serves", "before:3000", "before:5432")
	close(open)
	w.waitState(next.ID, domain.DeployActive, 15*time.Second)
	check("once it serves", "next:4000", "next:5432")

	w.spy.mu.Lock()
	w.spy.onApply = func() error { return connect.NewError(connect.CodeInvalidArgument, errors.New("refused (test)")) }
	w.spy.mu.Unlock()
	w.resID = first
	w.waitState(w.deploy("fails").ID, domain.DeployFailed, 15*time.Second)
	check("when the first one's deployment failed", "next:4000", "next:5432")

	if _, err := w.engine().PauseResource(w.ctx, w.env.ID, next.ResourceID, "somebody", nil); err != nil {
		t.Fatal(err)
	}
	if got := w.answers("a.test", is); len(got) > 0 {
		t.Errorf("paused, a.test is answered by %v, want the Paused page", got)
	}
}

// TestNameMovesIntoARelease: the service that gets the name, and the public port,
// rolls them out as a release that waits for somebody's yes. Until it has that,
// the service that serves them keeps them: the version before the release never
// had them, and nobody has approved the new one.
func TestNameMovesIntoARelease(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		steps string
		names []string
	}{
		"canary":     {approvalSteps, []string{"a.test"}},
		"blue-green": {`{"strategy":"blue-green","blueGreen":{"autoSwitch":false}}`, []string{"a.test", "tcp"}},
	} {
		for _, yes := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, approved %v", name, yes), func(t *testing.T) {
				t.Parallel()
				w := &relWorld{world: newWorld(t)}
				w.rs = &relSpy{spy: w.spy, shares: map[string][]int{}}
				w.relBoot()
				moves := func(port string) (out []string) {
					for _, n := range c.names {
						out = append(out, n+":"+port)
					}
					return out
				}
				first := w.resID
				w.domains("", append(moves("3000"), "x.test:3000")...)
				w.resID = domain.NewID("res")
				second := w.resID
				w.doc.Resources[second] = &domain.Resource{Kind: domain.KindService, Name: "next", Hostname: "next",
					Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}, Spec: json.RawMessage(domainSpec("", "y.test:3000"))}
				w.resID = first
				x := w.waitState(w.deploy("x").ID, domain.DeployActive, 15*time.Second)
				w.domains("", "x.test:3000") // its own deployment comes later, or fails
				w.resID = second
				y1 := w.waitState(w.deploy("y1").ID, domain.DeployActive, 15*time.Second) // the newer one: its age says nothing here
				w.domains(`"release":`+c.steps+`,`, append(moves("3000"), "y.test:3000")...)
				y2 := w.deploy("y2")
				w.rollout(y2.ID, 15*time.Second, "waiting", state(deploy.RolloutWaiting))
				is := map[string]string{x.ID: "x", y1.ID: "y1", y2.ID: "y2"}
				check := func(when, who string) {
					t.Helper()
					if got := w.answers("a.test", is); !slices.Equal(got, []string{who + ":3000"}) {
						t.Errorf("%s, a.test is answered by %v, want %s alone", when, got, who)
					}
					if got := w.publicPorts(is); len(c.names) > 1 && (len(got) != 1 || !slices.Equal(got[0], []string{who + ":3000"})) {
						t.Errorf("%s, the public port goes to %v, want %s alone", when, got, who)
					}
				}
				check("before anybody said yes", "x")
				if yes {
					w.act(y2.ID, deploy.ActPromoteFull)
					w.waitState(y1.ID, domain.DeployRemoved, 15*time.Second)
					check("promoted", "y2")
				} else {
					w.act(y2.ID, deploy.ActAbort)
					w.waitState(y2.ID, domain.DeployRemoved, 15*time.Second)
					check("taken back", "x")
				}
			})
		}
	}
}

// publicPorts are who each route of a public port asks, as askedOf says it.
func (w *world) publicPorts(versions map[string]string) (out [][]string) {
	w.t.Helper()
	tables, err := w.engine().RouteTables(w.ctx)
	must(w.t, err)
	for _, tb := range tables {
		for _, rt := range tb.L4Routes {
			out = append(out, askedOf(rt.Endpoints, versions))
		}
	}
	return out
}

// TestNameOfADeletedService: a service is deleted and another one takes its
// domain and its public port. The first one still ends its work, for as long as
// its grace period, and must not hold either of them.
func TestNameOfADeletedService(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	g := gates{"draining.unrouted": make(chan struct{})}
	w.boot(g.hook)
	w.domains("", "a.test:3000", "tcp:5432")
	v1 := w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) error { return w.engine().Teardown(w.ctx, tx, w.env.ID, w.resID) }))
	w.eventually("the deleted one is out of the routes", func() bool {
		d, err := w.st.GetDeployment(w.ctx, v1.ID)
		return err == nil && d.Step == "stopping"
	})

	delete(w.doc.Resources, w.resID)
	w.resID = domain.NewID("res")
	w.doc.Resources[w.resID] = &domain.Resource{Kind: domain.KindService, Name: "next", Hostname: "next",
		Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"}, Spec: json.RawMessage(domainSpec("", "a.test:4000", "tcp:5432"))}
	v2 := w.waitState(w.deploy("next").ID, domain.DeployActive, 15*time.Second)
	is := map[string]string{v1.ID: "deleted", v2.ID: "next"}
	if got := w.answers("a.test", is); !slices.Equal(got, []string{"next:4000"}) {
		t.Errorf("a.test is answered by %v, want the new service alone", got)
	}
	if ports := w.publicPorts(is); len(ports) != 1 || !slices.Equal(ports[0], []string{"next:5432"}) {
		t.Errorf("the public port goes to %v, want the new service alone", ports)
	}
	close(g["draining.unrouted"])
	w.waitState(v1.ID, domain.DeployRemoved, 15*time.Second)
}

// traffic sends requests to the test host through a model of a router until end
// is called, and fails the test when one got no answer. The table and who was
// stopped are read at the same moment: requests on their way are deploy.cutover.settle's.
func (w *world) traffic() (end func()) {
	w.t.Helper()
	stop, done, sent, why := make(chan struct{}), make(chan struct{}), 0, map[string]int{}
	go func() {
		defer close(done)
		for ; ; sent++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
			if err := w.spy.ask(sent); err != nil {
				why[err.Error()]++
			}
		}
	}()
	return func() {
		w.t.Helper()
		close(stop)
		<-done
		if len(why) > 0 {
			w.t.Errorf("of %d requests, some failed: %v", sent, why)
		}
		if v := w.spy.violations(); len(v) > 0 {
			w.t.Errorf("stopped too early: %v", v)
		}
	}
}

// ask is one request: the first route that has the host, as in Caddy, and its endpoints in turn.
func (s *spy) ask(i int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.table.GetHttpRoutes() {
		if !slices.Contains(r.Hosts, host) {
			continue
		}
		open := slices.DeleteFunc(slices.Clone(r.Endpoints), func(e *ingressv1.Endpoint) bool {
			return e.State != ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE
		})
		if len(open) == 0 {
			return errors.New("502: no endpoint takes new requests")
		}
		if e := open[i%len(open)]; s.dead[e.DeploymentId+"-"+e.Replica] {
			return errors.New("502: connection refused, it was stopped")
		}
		return nil
	}
	return errors.New("404: no route")
}
