package deploy_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// ranges is what a machine lets its attached services reach, asked at the machine itself.
func (c *cluster) ranges(name string) string {
	c.t.Helper()
	conn, err := c.of(name).host.Conn("bridge")
	must(c.t, err)
	res, err := networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL).ListAttachments(c.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	must(c.t, err)
	var out []string
	for _, a := range res.Msg.Attachments {
		out = append(out, strings.Join(a.GetEgress().GetAllowCidrs(), "+"))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// A changed policy reaches services that run, on the server and on joined
// nodes, without a restart; a node that is away is named, and gets it when it is
// back. Not parallel: deploy.EgressPolicy is one for the process.
func TestEgressChangeReachesRunningServices(t *testing.T) {
	c := newCluster(t, "fra", "nyc")
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "egress.apply.interval", 3_600_000, "")) // only what is told, not what is found later
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.supervise.interval", 100, ""))
	c.service(map[string]any{"replicas": 3}, false)
	allow := "203.0.113.0/24"
	old := deploy.EgressPolicy
	t.Cleanup(func() { c.kill(); deploy.EgressPolicy = old })
	asked, only := 0, ""
	deploy.EgressPolicy = func(ctx context.Context, _, _ string, _ *domain.Resource) (*networkv1.EgressPolicy, error) {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		asked++
		if only != "" && deploy.NodeOf(ctx) != "" {
			return nil, deploy.NoWayThere{Err: errors.New(only)}
		}
		if allow == "" {
			return nil, nil
		}
		return &networkv1.EgressPolicy{Allowlist: true, AllowCidrs: []string{allow}}, nil
	}
	change := func(to string) {
		c.mmu.Lock()
		allow = to
		c.mmu.Unlock()
		c.eng.EgressChanged()
	}
	c.boot(nil)
	d := c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if on := c.on(d.ID); on != "server fra nyc" {
		t.Fatalf("replicas on %s", on)
	}
	prj := deploy.ReadSnapshot(d).ProjectID
	all := func(want string) func() bool {
		return func() bool { return c.ranges("server") == want && c.ranges("fra") == want && c.ranges("nyc") == want }
	}
	c.until("they start with the policy", 5*time.Second, all("203.0.113.0/24"))
	before := append(append(c.runs("server"), c.runs("fra")...), c.runs("nyc")...)

	change("198.51.100.0/24")
	c.until("the change reaches every machine", 10*time.Second, all("198.51.100.0/24"))
	c.until("nothing waits", 5*time.Second, func() bool { p, on := c.eng.EgressPending(prj); return len(p) == 0 && !on })
	if after := append(append(c.runs("server"), c.runs("fra")...), c.runs("nyc")...); !slices.Equal(before, after) {
		t.Fatalf("something was restarted: %v, then %v", before, after)
	}

	c.lose("fra", 0)
	c.until("the engine knows", 5*time.Second, func() bool { return slices.Equal(c.live(), []string{"nyc", "server"}) })
	c.eng.EgressChanged()
	time.Sleep(500 * time.Millisecond)
	if p, _ := c.eng.EgressPending(prj); len(p) != 0 {
		t.Fatalf("a node that is away and has the current policy is named: %+v", p)
	}
	change("192.0.2.0/24")
	c.until("the others have it", 10*time.Second, func() bool { return c.ranges("server") == "192.0.2.0/24" && c.ranges("nyc") == "192.0.2.0/24" })
	c.until("the node that is away is named", 5*time.Second, func() bool {
		p, _ := c.eng.EgressPending(prj)
		return len(p) == 1 && p[0].Node == "nd_fra" && slices.Equal(p[0].Services, []string{c.resID}) && strings.Contains(p[0].Why, "not connected")
	})
	if got := c.ranges("fra"); got != "198.51.100.0/24" {
		t.Fatalf("the test means nothing: %s", got)
	}
	c.comeBack("fra")
	c.until("it gets it when it is back", 10*time.Second, all("192.0.2.0/24"))
	c.until("and is not named any more", 5*time.Second, func() bool { p, _ := c.eng.EgressPending(prj); return len(p) == 0 })

	// A way out that nodes cannot use: they keep what they have and are named, the server goes on.
	c.mmu.Lock()
	only = "the proxy is on the server"
	c.mmu.Unlock()
	change("203.0.113.0/24")
	c.until("the server has it", 10*time.Second, func() bool { return c.ranges("server") == "203.0.113.0/24" })
	c.until("the nodes are named, and nothing is on its way", 5*time.Second, func() bool {
		p, on := c.eng.EgressPending(prj)
		return !on && len(p) == 2 && strings.Contains(p[0].Why, "proxy is on the server")
	})
	if c.ranges("fra") != "192.0.2.0/24" || c.ranges("nyc") != "192.0.2.0/24" {
		t.Fatalf("a node got a policy it cannot have: %s, %s", c.ranges("fra"), c.ranges("nyc"))
	}
	c.mmu.Lock()
	only = ""
	c.mmu.Unlock()

	change("")
	c.until("an open policy", 10*time.Second, all(""))
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if asked > 60 {
		t.Errorf("the policy was worked out %d times", asked)
	}
}
