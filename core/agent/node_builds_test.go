package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
)

// The server hears with every heartbeat whether images can be built here, and
// hears it at once when somebody runs the checks. The answer is no where these
// tests run (no root, or no Linux), and a changed answer shows who asked.
func TestWhetherItBuilds(t *testing.T) {
	v := newServer(t)
	b, id, _ := v.join()
	ok(t, v.s.SetRole(v.ctx, id.NodeID, nodes.RoleBoth))
	said := func() string {
		if c := v.node(id.NodeID).Builds; c != nil {
			return c.Detail
		}
		return ""
	}
	eventually(t, "it looks by itself", func() bool {
		s := said() // first the server's own word: it has not said yet
		return s != "" && !strings.Contains(s, "is looking") && !strings.Contains(s, "has not said")
	})
	is, x := said(), b.r.builds
	x.mu.Lock()
	x.code = "something-else"
	x.mu.Unlock()
	eventually(t, "every heartbeat says it", func() bool { return said() != is })
	if n, err := v.s.Check(v.ctx, id.NodeID); err != nil || n.Builds.Detail != is {
		t.Errorf("run checks did not have it look: %v, %+v", err, n.Builds)
	}

	dir := buildsIn(b.cfg)
	cache := filepath.Join(dir, "0", "work")
	ok(t, os.MkdirAll(cache, 0o700))
	time.Sleep(5 * get(v.cfg, link.SetHeartbeat))
	if _, err := os.Stat(cache); err != nil {
		t.Errorf("a machine that builds lost its cache: %v", err)
	}
	ok(t, v.s.SetRole(v.ctx, id.NodeID, nodes.RoleServices))
	eventually(t, "one for services only keeps none", func() bool { _, err := os.Stat(cache); return os.IsNotExist(err) })
	ok(t, os.MkdirAll(cache, 0o700))
	ok(t, Forget(b.cfg))
	eventually(t, "a machine that leaves keeps nothing of its builds", func() bool { _, err := os.Stat(dir); return os.IsNotExist(err) })
}

// No heartbeat waits for the look, except one that asks for it, and that one no
// longer than the server does.
func TestHeartbeatsDoNotWait(t *testing.T) {
	b := newNodeBuilds(newBox(t).cfg, &Agent{log: slog.New(slog.DiscardHandler)}, nil)
	if got := b.state(t.Context(), false).Problem; got != buildhost.Checking {
		t.Errorf("the first heartbeat waited: %q", got)
	}
	if got := b.state(t.Context(), true).Problem; got == buildhost.Checking {
		t.Error("the server asked and got no answer")
	}
	b.mu.Lock()
	b.code, b.trying = "as before", make(chan struct{}) // a look that hangs
	b.mu.Unlock()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got := b.state(gone, true).Problem; got != "as before" {
		t.Errorf("after the server gave up: %q", got)
	}
}
