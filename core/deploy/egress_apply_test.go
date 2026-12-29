package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// attached is what a machine says it has on its private network, asked at the machine itself.
func (c *cluster) attached(name string) []*networkv1.Attachment {
	c.t.Helper()
	conn, err := c.of(name).host.Conn("bridge")
	must(c.t, err)
	res, err := networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL).ListAttachments(c.ctx, connect.NewRequest(&networkv1.ListAttachmentsRequest{}))
	must(c.t, err)
	return res.Msg.Attachments
}

// ranges is what a machine lets each of its attached services reach, asked at the machine itself: address
// ranges, "open", "nothing", or "via" a tunnel.
func (c *cluster) ranges(name string) string {
	c.t.Helper()
	var out []string
	for _, a := range c.attached(name) {
		switch p := a.GetEgress(); {
		case p.GetPath() != nil:
			out = append(out, "via "+p.GetPath().GetId())
		case !p.GetAllowlist():
			out = append(out, "open")
		case len(p.GetAllowCidrs()) == 0:
			out = append(out, "nothing")
		default:
			out = append(out, strings.Join(p.GetAllowCidrs(), "+"))
		}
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
			return nil, deploy.NoWayOut{Never: true, Err: errors.New(only)}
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

	// A way out that nodes cannot use: nothing may leave from their own addresses, and they are named. The server goes on.
	c.mmu.Lock()
	only = "the proxy is on the server"
	c.mmu.Unlock()
	change("203.0.113.0/24")
	c.until("the server has it", 10*time.Second, func() bool { return c.ranges("server") == "203.0.113.0/24" })
	c.until("the nodes are named, and nothing is on its way", 5*time.Second, func() bool {
		p, on := c.eng.EgressPending(prj)
		return !on && len(p) == 2 && strings.Contains(p[0].Why, "proxy is on the server") && strings.Contains(p[0].Why, "Kild blocks")
	})
	if c.ranges("fra") != "nothing" || c.ranges("nyc") != "nothing" {
		t.Fatalf("a node still lets out what may only leave another way: %s, %s", c.ranges("fra"), c.ranges("nyc"))
	}
	c.mmu.Lock()
	only = ""
	c.mmu.Unlock()

	change("")
	c.until("an open policy", 10*time.Second, all("open"))
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if asked > 60 {
		t.Errorf("the policy was worked out %d times", asked)
	}
}

// While a project's new way out does not work, its running services reach nothing outside, instead of going on from
// the machine's own address. One that has a tunnel keeps it. And every project reads its own reason, also when they
// share a machine. Not parallel, as above.
func TestEgressWayOutFails(t *testing.T) {
	c := newCluster(t)
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "egress.apply.interval", 3_600_000, ""))
	must(t, c.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "deploy.supervise.interval", 100, ""))
	c.service(map[string]any{"replicas": 1}, false)
	old := deploy.EgressPolicy
	t.Cleanup(func() { c.kill(); deploy.EgressPolicy = old })
	const tunnel = "a tunnel"
	ways := map[string]string{} // by project; anything else is why there is none
	deploy.EgressPolicy = func(_ context.Context, project, _ string, _ *domain.Resource) (*networkv1.EgressPolicy, error) {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		switch way := ways[project]; way {
		case "":
			return nil, nil
		case tunnel:
			return &networkv1.EgressPolicy{Path: &networkv1.EgressPath{Id: "gw", Wireguard: &networkv1.WireGuardPath{PrivateKey: "k", PeerPublicKey: "k", Endpoint: "gw.example.com:51820", Address: "10.73.0.2/32"}}}, nil
		default:
			return nil, deploy.NoWayOut{Err: errors.New(way)}
		}
	}
	other := &domain.Project{WorkspaceID: c.proj.WorkspaceID, Name: "blog"}
	must(t, c.st.CreateProject(c.ctx, other))
	doc, res := domain.NewDocument(), domain.NewID("res")
	doc.Resources[res] = &domain.Resource{Kind: domain.KindService, Name: "blog", Hostname: "blog", Icon: domain.Icon{Kind: domain.IconLucide, Value: "server"},
		Spec: json.RawMessage(`{"source":{"image":"web:1"},"config":{"healthcheckPath":"/health"}}`)}
	env := &domain.Environment{ProjectID: other.ID, Name: "production"}
	must(t, c.st.CreateEnvironment(c.ctx, env, doc))
	set := func(shop, blog string) {
		c.mmu.Lock()
		ways[c.proj.ID], ways[other.ID] = shop, blog
		c.mmu.Unlock()
		c.eng.EgressChanged()
	}
	why := func(project string) string {
		p, _ := c.eng.EgressPending(project)
		if len(p) != 1 {
			return ""
		}
		return p[0].Why
	}
	c.boot(nil)
	c.waitState(c.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	var d *domain.Deployment
	must(t, c.st.Tx(c.ctx, func(tx store.Tx) (err error) {
		d, err = c.engine().Create(c.ctx, tx, deploy.Request{Project: other, Env: env, Doc: doc, Revision: 1, Resource: res, Title: "v1"})
		return err
	}))
	c.waitState(d.ID, domain.DeployActive, 15*time.Second)
	c.until("both leave from the machine", 5*time.Second, func() bool { return c.ranges("server") == "open open" })

	set("the shop's gateway is down", "the blog's gateway is down")
	c.until("both reach nothing", 10*time.Second, func() bool { return c.ranges("server") == "nothing nothing" })
	c.until("each project reads its own reason", 5*time.Second, func() bool {
		a, b := why(c.proj.ID), why(other.ID)
		return strings.HasPrefix(a, "The shop's gateway is down.") && !strings.Contains(a, "blog") && strings.HasPrefix(b, "The blog's gateway is down.") && !strings.Contains(b, "shop")
	})

	set(tunnel, "")
	c.until("the way out works", 10*time.Second, func() bool { return c.ranges("server") == "open via gw" })
	c.until("nobody waits", 5*time.Second, func() bool { return why(c.proj.ID) == "" && why(other.ID) == "" })

	set("the shop's gateway is down again", "")
	c.until("it is said", 10*time.Second, func() bool { return strings.Contains(why(c.proj.ID), "down again") })
	if got := c.ranges("server"); got != "open via gw" {
		t.Fatalf("it has a tunnel and lost it: %s", got)
	}
}
