package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
	"github.com/lu2000luk/kild/plugins/network/fake"
)

// The server's registry gets one login of ours, for that host alone, and other people's files are left alone.
func TestRegistryLogin(t *testing.T) {
	dir := t.TempDir()
	theirs := filepath.Join(dir, "docker.io", "hosts.toml")
	ok(t, os.MkdirAll(filepath.Dir(theirs), 0o755))
	ok(t, os.WriteFile(theirs, []byte("server = \"https://mirror.example.com\"\n"), 0o644))
	read := func(host string) string {
		b, _ := os.ReadFile(filepath.Join(dir, host, "hosts.toml"))
		return string(b)
	}
	n := &nodeService{r: &remote{certs: func(context.Context) []string { return []string{dir} }}}
	set := func(host, user, password string) error {
		_, err := n.SetRegistry(t.Context(), connect.NewRequest(&nodev1.SetRegistryRequest{Host: host, Username: user, Password: password}))
		return err
	}
	ok(t, set("10.89.255.1:5100", "nd_1", "one"))
	if got := read("10.89.255.1_5100_"); !strings.Contains(got, `[host."http://10.89.255.1:5100"]`) || !strings.Contains(got, `"Basic bmRfMTpvbmU="`) || strings.Contains(got, "push") {
		t.Fatalf("hosts.toml:\n%s", got)
	}
	ok(t, set("10.89.255.1:5101", "nd_1", "two")) // another port, another login
	if read("10.89.255.1_5100_") != "" || !strings.Contains(read("10.89.255.1_5101_"), "bmRfMTp0d28=") {
		t.Error("the old login stays, or the new one is missing")
	}
	for _, bad := range [][3]string{{"registry.example.com:443", "a", "b"}, {"10.0.0.1:1", "a", "b\"\nserver = \"x"}, {"10.0.0.1:1", "a:b", "c"}, {"../../etc:1", "a", "b"}} {
		if set(bad[0], bad[1], bad[2]) == nil {
			t.Errorf("took %q", bad)
		}
	}
	ok(t, set("", "", ""))
	if read("10.89.255.1_5101_") != "" || read("docker.io") == "" {
		t.Error("taken back: ours stays, or theirs went")
	}
}

// A machine that leaves takes itself out of the network between the server's nodes; one that never was a node touches nothing.
func TestLeaveTakesBackTheNetwork(t *testing.T) {
	h := component.New(component.Options{Logger: slog.New(slog.DiscardHandler), StateDir: t.TempDir()})
	h.Register(component.Definition{ID: "net/fake", Mode: component.ModeInProc, Factory: fake.New})
	ok(t, h.Start(t.Context()))
	defer func() { _ = h.Close(context.Background()) }()
	snap, err := h.Create(t.Context(), component.CreateRequest{Component: "net/fake", Name: "network"})
	ok(t, err)
	conn, err := h.Conn(snap.ID)
	ok(t, err)
	c := networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL)
	state := func(r *networkv1.SetMeshRequest) (st *networkv1.MeshStatus) {
		t.Helper()
		eventually(t, "the component answers", func() bool {
			res, err := c.SetMesh(t.Context(), connect.NewRequest(r))
			if err == nil {
				st = res.Msg.Status
			}
			return err == nil
		})
		return st
	}
	state(&networkv1.SetMeshRequest{Generation: 7, Enabled: true, Address: "10.89.255.2/24", ListenPort: 51871, Mtu: 1420})
	if !(&Agent{host: h, log: slog.New(slog.DiscardHandler)}).leaveServer(t.Context()) {
		t.Error("the component answered, and it is to be tried again")
	}
	if st := state(&networkv1.SetMeshRequest{}); st.Generation != 8 || st.ListenPort != 0 {
		t.Errorf("after leaving: %v", st)
	}

	v := newServer(t)
	b, _, stop := v.join()
	if b.left.Load() != 0 {
		t.Error("joining took something back")
	}
	ok(t, Forget(b.cfg))
	eventually(t, "it took back what the server set up", func() bool { return b.left.Load() == 1 })

	// It left while the agent was stopped: done with the next start, and once.
	stop()
	ok(t, Forget(b.cfg))
	stop = b.run(t)
	eventually(t, "it took it back after the start", func() bool { return b.left.Load() == 2 })
	stop()
	b.run(t)()
	if b.left.Load() != 2 {
		t.Error("taken back once more")
	}
}
