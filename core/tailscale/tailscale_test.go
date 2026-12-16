package tailscale_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/tailscale"
	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}

// Each failure people hit comes back as a problem with its fix.
func TestProblems(t *testing.T) {
	ctx := context.Background()
	missing := tailscale.Client{CLI: filepath.Join(t.TempDir(), "no-tailscale")}
	if _, err := missing.Status(ctx); tailscale.Code(err) != "missing" || !strings.Contains(err.Error(), "--with tailscale") {
		t.Errorf("missing CLI: %v", err)
	}

	f := tailscaletest.New(t, tailscaletest.Running())
	c := tailscale.Client{CLI: f.CLI, Socket: "/run/ts.sock"}
	st, err := c.Status(ctx)
	if err != nil || st.Up() != nil || st.HTTPS() != nil || st.Funnel() != nil {
		t.Fatalf("running: %v %v", st, err)
	}
	if st.FQDN() != "kild-host.tail1234.ts.net" || st.Suffix() != "tail1234.ts.net" {
		t.Errorf("names: %q %q", st.FQDN(), st.Suffix())
	}
	if op, err := c.Operator(ctx); op != "kild" || err != nil {
		t.Errorf("operator %q %v", op, err)
	}

	f.Edit(t, func(s *tailscaletest.State) { s.Deny = true })
	if _, err := c.Run(ctx, "serve", "--bg", "--https=443", "http://127.0.0.1:80"); tailscale.Code(err) != "denied" || !strings.Contains(err.Error(), "--operator=") {
		t.Errorf("not the operator: %v", err)
	}
	f.Edit(t, func(s *tailscaletest.State) { s.Down = true })
	if _, err := c.Status(ctx); tailscale.Code(err) != "stopped" {
		t.Errorf("tailscaled down: %v", err)
	}
	if calls := f.Get(t).Calls; len(calls) == 0 || strings.Contains(calls[0], "--socket") {
		t.Errorf("calls: %q", calls)
	}

	for state, code := range map[string]string{"NeedsLogin": "login", "Stopped": "stopped", "NeedsMachineAuth": "approval", "Starting": "starting"} {
		if err := (&tailscale.Status{BackendState: state}).Up(); tailscale.Code(err) != code {
			t.Errorf("%s: %v", state, err)
		}
	}
	bare := &tailscale.Status{BackendState: "Running", Self: &tailscale.Peer{}}
	if tailscale.Code(bare.HTTPS()) != "https" || tailscale.Code(bare.Funnel()) != "funnel" {
		t.Error("missing capabilities not reported")
	}
}

func TestDropKeys(t *testing.T) {
	out, notes, err := tailscale.DropKeys([]byte(`{"authKey":"tskey","funnel":true,"tags":[]}`), "authKey", "tags", "controlUrl")
	if err != nil || string(out) != `{"funnel":true}` || len(notes) != 1 || !strings.Contains(notes[0], "authKey, tags") {
		t.Fatalf("%s %v %v", out, notes, err)
	}
	if _, notes, _ := tailscale.DropKeys([]byte(`{"funnel":true}`), "authKey"); notes != nil {
		t.Errorf("nothing dropped, yet notes: %v", notes)
	}
}
