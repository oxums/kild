package bridge

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

func TestServicesResolveForwardAndSurviveRestart(t *testing.T) {
	mem, dir, ctx := newMem(), t.TempDir(), context.Background()
	n := stateNet(t, mem, dir)
	ns := ensureEnv(t, n, "env-a")
	ensureEnv(t, n, "env-b")
	gw := ns.nw.GatewayIpv4
	req := &networkv1.SetServicesRequest{NetworkId: "env-a", Services: []*networkv1.NodeService{
		{Aliases: []string{"kv-sessions", "kv-cache"}, Port: 6379, TargetPort: 7691}, {Aliases: []string{"queue"}, Port: 80, TargetPort: 7692}}}
	res, err := n.SetServices(ctx, connect.NewRequest(req))
	if err != nil || res.Msg.GatewayIpv4 != gw {
		t.Fatalf("SetServices: %v, %v", res, err)
	}
	if v4, v6, ok := n.lookup("env-a", "kv-cache"); !ok || len(v4) != 1 || v4[0].String() != gw || v6 != nil {
		t.Errorf("kv-cache in env-a: %v %v %v", v4, v6, ok)
	}
	if _, _, ok := n.lookup("env-b", "kv-cache"); ok {
		t.Error("env-b resolves env-a's service")
	}
	br := n.bridgeName(ns.index)
	want := []string{
		`eg_pre iifname "` + br + `" ip daddr ` + gw + ` tcp dport 6379 dnat ip to ` + gw + `:7691`,
		`host_in iifname "` + br + `" ip daddr ` + gw + ` tcp dport 7691 accept`,
		`eg_pre iifname "` + br + `" ip daddr ` + gw + ` tcp dport 80 dnat ip to ` + gw + `:7692`,
	}
	check := func(when string) {
		t.Helper()
		for _, w := range want {
			i := strings.Index(mem.script, w)
			if i < 0 {
				t.Errorf("%s: no rule %q", when, w)
			}
			if strings.HasPrefix(w, "host_in") && i > strings.Index(mem.script, "host_in reject") {
				t.Errorf("%s: %q comes after the reject", when, w)
			}
		}
	}
	check("set")
	n.close()
	mem.script = ""
	n2 := stateNet(t, mem, dir)
	check("restart")

	if _, err := n2.SetServices(ctx, connect.NewRequest(&networkv1.SetServicesRequest{NetworkId: "env-a"})); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mem.script, "7691") {
		t.Error("rules left after removing the services")
	}
	if _, _, ok := n2.lookup("env-a", "queue"); ok {
		t.Error("name still answered after removing the services")
	}
}
