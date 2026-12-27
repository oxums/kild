package deploy

import (
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The router's word and the app's: a failed connection from before the app
// listened is out of date, one after it makes Kild ask once, also when the
// router's clock runs ahead.
func TestRouterErrorsAndListening(t *testing.T) {
	now := time.Now()
	in := routeInfo{resID: "r1", kind: "tcp", port: 16869, router: "n_caddy", appPort: 25565, deployments: []string{"d1"}}
	at := func(failed time.Time) *ingressv1.RouteStatus {
		return &ingressv1.RouteStatus{State: ingressv1.RouteState_ROUTE_STATE_READY, UpstreamHealthy: true,
			L4: &ingressv1.L4Status{Listening: true, Endpoints: 1, LastDialError: "connection refused", LastDialErrorMs: failed.UnixMilli()}}
	}
	var s listenState
	l := s.of(&domain.Deployment{ID: "d1", ResourceID: "r1"}, []int{25565}, now)
	p := l.ports[25565]
	state := func(failed time.Time) string {
		phase, heard := s.port(in.deployments, in.appPort)
		return portOf(in, at(failed), now, phase, heard).State
	}
	for _, c := range []struct {
		name string
		set  func()
		at   time.Duration
		want string
	}{
		{"not asked yet: the router's word", func() {}, 0, PortRefusing},
		{"refused", func() { p.refused = true }, 0, PortStarting},
		{"refused for too long", func() { p.late = true }, 0, PortRefusing},
		{"answered after it", func() { p.refused, p.late, p.settled, p.okAt = false, false, true, now }, -time.Second, PortListening},
		{"failed again since", func() {}, time.Second, PortRefusing},
	} {
		if c.set(); state(now.Add(c.at)) != c.want {
			t.Errorf("%s: %s, want %s", c.name, state(now.Add(c.at)), c.want)
		}
	}
	ahead := now.Add(3 * time.Hour).Truncate(time.Millisecond)
	if s.doubt("r1", 25565, now.Add(-time.Minute)); !p.settled {
		t.Error("asked again for a connection that failed before it listened")
	}
	if s.doubt("r1", 25565, ahead); p.settled {
		t.Error("not asked again after a failed connection")
	}
	p.settled, p.cleared = true, p.doubt // it answered
	if s.doubt("r1", 25565, ahead); !p.settled || state(ahead) != PortListening {
		t.Errorf("the same failed connection is held against it again: %s", state(ahead))
	}
	// Beside a deployment that is not asked (the old one, still serving).
	p.settled, p.refused, p.okAt, p.cleared = false, true, time.Time{}, time.Time{}
	in.deployments = []string{"d0", "d1"}
	if got := state(now); got != PortListening {
		t.Errorf("the old deployment serves, the port is %s", got)
	}
}

// A pass that began before a deployment was active leaves what is known of it.
func TestForgetAfterTwoPasses(t *testing.T) {
	var s listenState
	l := s.of(&domain.Deployment{ID: "d1"}, []int{25565}, time.Now())
	l.asking, l.was = true, "Running (woke up in 3s)"
	none, d1 := func(string) bool { return false }, func(id string) bool { return id == "d1" }
	s.forget(none)
	s.forget(none)
	l.asking = false
	s.forget(none)
	if s.deps["d1"] != l {
		t.Fatal("forgotten while it became active")
	}
	s.forget(d1)
	s.forget(none)
	if s.deps["d1"] != l {
		t.Fatal("one pass without it was enough")
	}
	if s.forget(none); len(s.deps) != 0 {
		t.Error("kept after it was gone")
	}
}

func TestShortDur(t *testing.T) {
	for d, want := range map[time.Duration]string{45 * time.Second: "45s", 5 * time.Minute: "5m", 80 * time.Minute: "1h20m", 2 * time.Hour: "2h"} {
		if got := shortDur(d); got != want {
			t.Errorf("%s: %s, want %s", d, got, want)
		}
	}
}
