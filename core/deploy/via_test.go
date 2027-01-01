package deploy_test

import (
	"cmp"
	"maps"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/store"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// Public ports through another server (D436), with machines that run the real
// component host and fake routers. None of them accepts public traffic.

const openPort = 16869

func viaCluster(t *testing.T, nodes ...string) *cluster {
	t.Helper()
	c := newCluster(t, nodes...)
	c.routers = &testRouters{c: c, portsOnly: true, errs: map[string]error{}, unreached: map[string]string{}}
	return c
}

// opens makes these the service's newest settings: its TCP port open on the
// machine via ("": the server), and it runs on the machine runs.
func (c *cluster) opens(via, runs string, more map[string]any) {
	c.t.Helper()
	port := map[string]any{"kind": "tcp", "host": "tcp.test", "port": 25565, "publicPort": openPort}
	if via != "" {
		port["via"] = c.of(via).id
	}
	maps.Copy(port, more)
	cfg := c.only(runs)
	cfg["domains"] = []map[string]any{{"host": host, "port": 8080}, port}
	c.service(cfg, false)
	c.revise(c.doc.Resources[c.resID])
	c.engine().ResyncRoutes() // as core/api does after every new revision
}

// ports are the public ports a machine's router has open.
func (c *cluster) ports(name string) []*ingressv1.L4Route {
	if name == "server" {
		c.spy.mu.Lock()
		defer c.spy.mu.Unlock()
		return c.spy.table.GetL4Routes()
	}
	return c.table(name).L4Routes
}

// openAt waits until the port says it is open on a machine ("": the server). It
// says so a moment after that machine's router has it.
func (c *cluster) openAt(name string) (p deploy.RoutePort) {
	c.t.Helper()
	c.until("the port says it is open on "+cmp.Or(name, "the server"), 10*time.Second, func() bool {
		p = c.portIs(openPort, deploy.PortListening)
		return p.ViaName == name
	})
	return p
}

// sends reports whether a machine has the port open and sends to replicas on that one only.
func (c *cluster) sends(from, to string) bool {
	l := c.ports(from)
	return len(l) == 1 && l[0].Port == openPort && len(l[0].Endpoints) > 0 &&
		!slices.ContainsFunc(l[0].Endpoints, func(e *ingressv1.Endpoint) bool { return c.machineOf(e) != to })
}

// shut reports that a machine sends to no replica there. It looks twice: the file may be on its way.
func (c *cluster) shut(from, to string) bool {
	for range 2 {
		if c.sends(from, to) {
			return false
		}
	}
	return true
}

// TestViaFollowsTheService (edges 10 and 11): the port opens on the server that
// was named and on no other, wherever the service runs, on that one too. Changing
// where it opens restarts nothing, and a server that carries it gets that port alone.
func TestViaFollowsTheService(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra", "nyc")
	c.boot(nil)
	c.opens("", "nyc", nil)
	v1 := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on the server, as without via", 10*time.Second, func() bool { return c.sends("server", "nyc") && len(c.ports("fra")) == 0 })

	c.opens("fra", "nyc", nil)
	c.until("open on fra alone", 10*time.Second, func() bool { return c.sends("fra", "nyc") && len(c.ports("server")) == 0 && len(c.ports("nyc")) == 0 })
	p := c.openAt("fra")
	if p.Via != "nd_fra" || p.ViaName != "fra" || p.Address != "fra.example.com:16869" || p.Endpoints != 1 {
		t.Errorf("the port says %+v", p)
	}
	contains(t, p.Message, "the router of fra listens on TCP port 16869")
	if tb := c.table("fra"); len(tb.HttpRoutes) != 0 || len(tb.Certificates) != 0 {
		t.Errorf("fra got more than its port: %v", tb)
	}
	c.routers.mu.Lock()
	if got := c.routers.routed; len(got) != 1 || !slices.Equal(got["nd_fra"], []string{c.env.ID}) {
		t.Errorf("these machines may send into these environments: %v", got)
	}
	c.routers.mu.Unlock()
	if got := c.engine().CarriedPorts()["nd_fra"]; len(got) != 1 || got[0].Port != openPort || got[0].Kind != "tcp" || got[0].Name != "web" || got[0].State != deploy.PortListening {
		t.Errorf("fra carries %+v", got)
	}
	if d, err := c.st.GetDeployment(c.ctx, v1.ID); err != nil || d.State != domain.DeployActive || len(c.runs("nyc")) != 1 {
		t.Errorf("changing where the port opens touched the service: %v %v", d, err)
	}

	c.opens("fra", "fra", nil) // it moves to the server that carries its port
	v2 := c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	c.until("fra sends to its own replica", 10*time.Second, func() bool { return c.sends("fra", "fra") })
	c.opens("fra", "server", nil)
	c.waitState(c.deploy("v3").ID, domain.DeployActive, 15*time.Second)
	c.waitState(v2.ID, domain.DeployRemoved, 10*time.Second)
	c.until("the port stays on fra when the service moves on", 10*time.Second, func() bool {
		l := c.ports("fra")
		return len(l) == 1 && len(c.ports("server")) == 0
	})
	if got := c.portIs(openPort, deploy.PortListening).Address; got != "fra.example.com:16869" {
		t.Errorf("the address changed to %s", got)
	}
}

// TestViaServerAway (edge 7): the server that carries a port vanishes and comes
// back; and it is removed, which is said with what to do.
func TestViaServerAway(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.boot(nil)
	c.opens("fra", "server", nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.portIs(openPort, deploy.PortListening)

	c.lose("fra", time.Minute)
	c.engine().ResyncRoutes()
	contains(t, c.portIs(openPort, deploy.PortUnreachable).Message, "fra does not answer. To open the port elsewhere: kild ports via web 16869/tcp <server>")
	if n := len(c.ports("server")); n != 0 {
		t.Errorf("the port moved to the server by itself, under everybody who has the address: %d", n)
	}
	c.comeBack("fra")
	c.engine().ResyncRoutes()
	c.portIs(openPort, deploy.PortListening)

	c.change("fra", func(m *machine) { m.removed = true })
	c.routers.mu.Lock()
	c.routers.gone = true
	c.routers.mu.Unlock()
	c.engine().ResyncRoutes()
	contains(t, c.portIs(openPort, deploy.PortUnreachable).Message, "It is gone")
}

// TestCarriesNoMore (edge 8): a server that an admin lets carry no ports any more
// closes them at once and gets into no network for them, also one that serves websites,
// although the settings of the service still name it.
func TestCarriesNoMore(t *testing.T) {
	t.Parallel()
	for name, portsOnly := range map[string]bool{"ports only": true, "websites too": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := viaCluster(t, "fra")
			c.routers.portsOnly = portsOnly
			c.boot(nil)
			c.opens("fra", "server", nil)
			c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
			c.until("open on fra", 10*time.Second, func() bool { return len(c.ports("fra")) == 1 })
			web := len(c.table("fra").HttpRoutes)
			may := func(no bool) {
				c.routers.mu.Lock()
				c.routers.no = no
				c.routers.mu.Unlock()
				c.engine().ResyncRoutes()
			}
			may(true)
			c.until("closed on fra", 10*time.Second, func() bool { return len(c.ports("fra")) == 0 })
			contains(t, c.portIs(openPort, deploy.PortUnreachable).Message, "carries no ports")
			if n := len(c.table("fra").HttpRoutes); n != web || (n == 0) != portsOnly {
				t.Errorf("its websites: %d routes, %d before", n, web)
			}
			c.routers.mu.Lock()
			if got := c.routers.routed["nd_fra"]; portsOnly && len(got) != 0 {
				t.Errorf("fra may still send into %v", got)
			}
			c.routers.mu.Unlock()
			if n := len(c.ports("server")); n != 0 {
				t.Errorf("the port moved to the server by itself: %d", n)
			}
			may(false)
			c.until("open on fra again", 10*time.Second, func() bool { return len(c.ports("fra")) == 1 })
		})
	}
}

// TestViaWithoutServer (edge 9): the port goes on while the server that runs Kild
// is off, and is not closed for a moment when it is back.
func TestViaWithoutServer(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra", "nyc")
	c.boot(nil)
	c.opens("fra", "nyc", nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on fra", 10*time.Second, func() bool { return c.sends("fra", "nyc") })

	stop, closed := make(chan struct{}), make(chan bool, 1)
	go func() {
		bad := false
		for {
			select {
			case <-stop:
				closed <- bad
				return
			case <-time.After(2 * time.Millisecond):
				bad = bad || c.shut("fra", "nyc")
			}
		}
	}()
	c.kill()
	if c.shut("fra", "nyc") {
		t.Error("the port closed with the server")
	}
	c.boot(nil)
	c.openAt("fra") // the new process has heard from fra's router, so that one got a table from it
	must(t, c.engine().SyncRoutes(c.ctx))
	close(stop)
	if <-closed {
		t.Error("the port was closed for a moment")
	}
}

// TestRollbackVia (edge 21): back to settings from before `via`, the port opens on
// the server again, and the other one has nothing of it left. An older version alone
// leaves it where the settings say.
func TestRollbackVia(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.boot(nil)
	c.opens("", "server", nil)
	old := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on the server", 10*time.Second, func() bool { return len(c.ports("server")) == 1 })
	c.opens("fra", "server", nil)
	c.until("open on fra", 10*time.Second, func() bool { return len(c.ports("fra")) == 1 && len(c.ports("server")) == 0 })
	c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	var back *domain.Deployment
	must(t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
		back, err = c.engine().Rollback(c.ctx, tx, old, "Rollback")
		return err
	}))
	c.waitState(back.ID, domain.DeployActive, 15*time.Second)
	c.until("the older version serves on fra", 30*time.Second, func() bool { // once the newer one has drained, which a busy computer takes its time for
		p := c.ports("fra")
		return len(p) == 1 && len(p[0].Endpoints) == 1 && p[0].Endpoints[0].DeploymentId == back.ID && len(c.ports("server")) == 0
	})
	c.opens("", "server", nil)
	c.until("open on the server again", 10*time.Second, func() bool { return len(c.ports("server")) == 1 })
	if p := c.openAt(""); p.Via != "" || p.Address != "tcp.test:16869" {
		t.Errorf("the port says %+v", p)
	}
	c.routers.mu.Lock()
	if len(c.routers.routed["nd_fra"]) != 0 {
		t.Errorf("fra may still send into %v", c.routers.routed)
	}
	c.routers.mu.Unlock()
}

// TestClosedWins (edge 24): a closed port opens nowhere, whatever server it names.
func TestClosedWins(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.boot(nil)
	c.opens("fra", "server", map[string]any{"closed": true})
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.portIs(openPort, deploy.PortClosed)
	if len(c.ports("fra"))+len(c.ports("server")) != 0 || len(c.engine().CarriedPorts()) != 0 {
		t.Errorf("open: fra %v, server %v", c.ports("fra"), c.ports("server"))
	}
}

// TestViaProxyProtocol (edge 26): the header with the visitor's address is sent
// through another server too, and only where the settings ask for it.
func TestViaProxyProtocol(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.boot(nil)
	c.opens("fra", "server", nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on fra", 10*time.Second, func() bool { return len(c.ports("fra")) == 1 })
	if c.ports("fra")[0].ProxyProtocol {
		t.Error("the app gets a header nobody asked for")
	}
	c.opens("fra", "server", map[string]any{"proxyProtocol": true})
	c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	c.until("with the header", 10*time.Second, func() bool { l := c.ports("fra"); return len(l) == 1 && l[0].ProxyProtocol })
	c.until("the port says so", 10*time.Second, func() bool { return c.portIs(openPort, deploy.PortListening).ProxyProtocol }) // it is told after the router has it
}

// TestViaWakes (edge 14): a connection to the other server wakes a sleeping service,
// and comes with the visitor's address. Once it is awake that server sends the next
// ones straight to it, and one that still has the older table is let through as well.
func TestViaWakes(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra", "nyc")
	c.boot(nil)
	c.opens("fra", "server", nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on fra", 10*time.Second, func() bool { return c.sends("fra", "server") })
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
	passed := func() bool { // to the server, with whose it is
		l := c.ports("fra")
		return len(l) == 1 && len(l[0].Endpoints) == 1 && l[0].Endpoints[0].Address == "10.89.255.1:5100" && l[0].ProxyProtocol
	}
	c.until("fra passes connections to the server", 10*time.Second, passed)
	if p := c.portIs(openPort, deploy.PortListening); p.ViaName != "fra" || p.ProxyProtocol {
		t.Errorf("asleep, the port says %+v", p) // people get to it, and the app gets no header
	}
	knock := func(node string, port int) {
		t.Helper()
		here, there := net.Pipe()
		defer func() { _ = here.Close() }()
		go c.engine().Relay(c.of(node).id, there)
		_ = here.SetDeadline(time.Now().Add(30 * time.Second))
		_, err := here.Write(netx.ProxyHeader(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 40000}, &net.TCPAddr{IP: net.IPv4(198, 51, 100, 7), Port: port}))
		must(t, err)
		if node == "fra" && port == openPort {
			c.waitState(d.ID, domain.DeployActive, 15*time.Second)
			return // the fake backend has no network, so nobody answers
		}
		if n, err := here.Read(make([]byte, 1)); err == nil {
			t.Errorf("%s got %d bytes from port %d", node, n, port)
		}
	}
	knock("nyc", openPort) // it does not have the port
	knock("fra", openPort+1)
	if d, err := c.st.GetDeployment(c.ctx, d.ID); err != nil || d.State != domain.DeploySleeping {
		t.Fatalf("woken by a server without this port: %v %v", d.State, err)
	}
	knock("fra", openPort)
	c.until("fra sends straight to it again", 10*time.Second, func() bool { return c.sends("fra", "server") && !c.ports("fra")[0].ProxyProtocol })
	ts, err := c.st.ListDeploymentTransitions(c.ctx, d.ID)
	must(t, err)
	if n := len(slices.DeleteFunc(ts, func(x *domain.DeploymentTransition) bool {
		return x.From != domain.DeploySleeping || x.ActorID != "system"
	})); n != 1 {
		t.Errorf("it was woken %d times by traffic", n)
	}
}

// Without a door for other servers a sleeping service's port says what is missing and how to get it.
func TestViaWithoutADoor(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.routers.shut = true
	c.boot(nil)
	c.opens("fra", "server", nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.openAt("fra") // awake it needs none
	_, err := c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
	if p := c.portIs(openPort, deploy.PortAsleep); !strings.Contains(p.Message, "kild config set registry.mesh true") || !strings.Contains(p.Message, "registry.enabled") || !strings.Contains(p.Message, "through fra") {
		t.Errorf("the port says %q", p.Message)
	}
}

// Another server found out that nobody gets to an open port: the port says so and
// how to fix it, and what the app itself does stays known.
func TestPortNobodyReaches(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.routers.unreached["tcp 16869"] = "Nobody outside gets to TCP port 16869 of fra. Let it in at the firewall"
	c.boot(nil)
	c.opens("fra", "server", nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	p := c.portIs(openPort, deploy.PortUnreachable)
	if p.AppState != deploy.PortListening || !strings.HasPrefix(p.Message, "Nobody outside gets to TCP port 16869 of fra") || !strings.Contains(p.AppMessage, "the router of fra listens") {
		t.Errorf("the port says %+v", p)
	}
}

// A port that left the settings stays where it was open until the deployment that had it is gone.
func TestViaOfAPortThatLeaves(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.boot(nil)
	c.opens("fra", "server", nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	c.until("open on fra", 10*time.Second, func() bool { return len(c.ports("fra")) == 1 })
	c.service(nil, false) // its settings have no port any more
	c.revise(c.doc.Resources[c.resID])
	must(t, c.engine().SyncRoutes(c.ctx))
	if len(c.ports("fra")) != 1 || len(c.ports("server")) != 0 {
		t.Fatalf("it moved: fra %v, server %v", c.ports("fra"), c.ports("server"))
	}
	c.kill() // and a new process does not know where it was, but the deployment does
	c.boot(nil)
	c.portIs(openPort, deploy.PortListening)
	if len(c.ports("fra")) != 1 || len(c.ports("server")) != 0 {
		t.Fatalf("after a restart: fra %v, server %v", c.ports("fra"), c.ports("server"))
	}
	c.waitState(c.deploy("v2").ID, domain.DeployActive, 15*time.Second)
	c.until("closed with its deployment", 10*time.Second, func() bool { return len(c.ports("fra")) == 0 && len(c.ports("server")) == 0 })
}

// TestViaPausedKeepsUDP: a paused service still gets its datagrams itself, so its UDP port stays open on the other
// server, which goes on sending to it. That they wake it is the container component's (TestPauseLive) and the CI
// job's with two machines (scripts/two-nodes.sh --ports). A stopped service has nobody there.
func TestViaPausedKeepsUDP(t *testing.T) {
	t.Parallel()
	c := viaCluster(t, "fra")
	c.world.set("deploy.sleep.pause_check", 100)
	c.world.set("deploy.sleep.pause_quiet", 200)
	c.boot(nil)
	settings := func(pause bool) {
		cfg := c.only("server")
		maps.Copy(cfg, map[string]any{"sleepWhenIdle": true, "pauseWhenSleeping": pause,
			"domains": []map[string]any{{"kind": "udp", "host": "udp.test", "port": 25565, "publicPort": openPort, "via": c.of("fra").id}}})
		c.service(cfg, false)
		c.saved()
	}
	settings(true)
	d := c.up("v1")
	c.until("open on fra", 10*time.Second, func() bool { return c.sends("fra", "server") })
	d = c.freeze(d)
	c.engine().ResyncRoutes()
	time.Sleep(500 * time.Millisecond) // longer than a table takes
	if !c.sends("fra", "server") {
		t.Fatalf("paused, fra has %v", c.ports("fra"))
	}
	_, err := c.engine().WakeNow(c.ctx, c.env.ID, c.resID)
	must(t, err)
	settings(false)
	_, err = c.engine().SleepResource(c.ctx, c.env.ID, c.resID)
	must(t, err)
	c.waitState(d.ID, domain.DeploySleeping, 10*time.Second)
	c.until("nobody is there once it is stopped", 10*time.Second, func() bool { return !c.sends("fra", "server") })
}
