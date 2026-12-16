package doctor

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

// The test binary doubles as the tailscale CLI: no test reaches a real tailscaled.
func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}

func tsChecks(t *testing.T, f *tailscaletest.Fake) map[string]Check {
	p := fakeProbe(nil)
	if f != nil {
		p.LookPath = func(string) (string, error) { return f.CLI, nil }
	}
	got := map[string]Check{}
	for _, c := range p.tailscaleChecks(context.Background(), tailscale.Client{CLI: "tailscale"}) {
		got[c.ID] = c
	}
	return got
}

func TestTailscaleChecks(t *testing.T) {
	if c := tsChecks(t, nil)["network.tailscale"]; c.Status != Skip || !strings.Contains(c.Command, "--with tailscale") {
		t.Errorf("not installed: %+v", c)
	}

	st := tailscaletest.Running()
	st.Operator = tailscale.User()
	f := tailscaletest.New(t, st)
	got := tsChecks(t, f)
	if c := got["network.tailscale"]; c.Status != OK || c.Value != "kild-host.tail1234.ts.net" {
		t.Errorf("running: %+v", c)
	}
	for _, id := range []string{"network.tailscale.https", "network.tailscale.funnel"} {
		if got[id].Status != OK {
			t.Errorf("%s: %+v", id, got[id])
		}
	}
	if c, ok := got["network.tailscale.operator"]; ok && c.Status != OK {
		t.Errorf("operator: %+v", c)
	}

	f.Edit(t, func(s *tailscaletest.State) {
		s.Operator = "someone-else"
		s.Status.Self.CapMap, s.Status.CertDomains = nil, nil
	})
	got = tsChecks(t, f)
	if c, ok := got["network.tailscale.operator"]; ok && (c.Status != Warn || !strings.HasPrefix(c.Command, "sudo tailscale set --operator=")) {
		t.Errorf("not the operator: %+v", c)
	}
	if c := got["network.tailscale.https"]; c.Status != Warn || !strings.Contains(c.Fix, "admin console") {
		t.Errorf("https off: %+v", c)
	}
	if c := got["network.tailscale.funnel"]; c.Status != Skip {
		t.Errorf("funnel off is optional: %+v", c)
	}

	f.Edit(t, func(s *tailscaletest.State) { s.Status.BackendState = "NeedsLogin" })
	if c := tsChecks(t, f)["network.tailscale"]; c.Status != Warn || !strings.HasPrefix(c.Command, "sudo tailscale up --operator=") {
		t.Errorf("logged out: %+v", c)
	}
	f.Edit(t, func(s *tailscaletest.State) { s.Down = true })
	if c := tsChecks(t, f)["network.tailscale"]; c.Status != Warn || c.Value != "tailscaled is not running" {
		t.Errorf("down: %+v", c)
	}
}
