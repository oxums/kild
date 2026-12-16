package deploy_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// TestEmulatedArchitecture (D91): a service on the other architecture is
// built for that platform, runs with it in its spec and is marked emulated;
// the host's own architecture passes no platform and is not.
func TestEmulatedArchitecture(t *testing.T) {
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	w := newWorld(t)
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"architecture":"` + other + `"}}`)
	w.boot(nil)
	d := w.waitState(w.deploy("emulated").ID, domain.DeployActive, 15*time.Second)

	if req := w.spy.lastBuild(t); len(req.Platforms) != 1 || req.Platforms[0] != "linux/"+other {
		t.Fatalf("build platforms %v, want linux/%s", req.Platforms, other)
	}
	if snap := deploy.ReadSnapshot(d); snap.Architecture != other || !snap.Emulated {
		t.Fatalf("snapshot architecture %q emulated=%v", snap.Architecture, snap.Emulated)
	}
	ws := w.workloads(d.ID)
	if len(ws) == 0 || ws[0].Spec.Architecture.String() != "ARCHITECTURE_"+strings.ToUpper(other) {
		t.Fatalf("workloads %v", ws)
	}

	// Back to the host's: native, no platform flag.
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"architecture":"default"}}`)
	d = w.waitState(w.deploy("native").ID, domain.DeployActive, 15*time.Second)
	if req := w.spy.lastBuild(t); len(req.Platforms) != 0 {
		t.Fatalf("native build platforms %v", req.Platforms)
	}
	if snap := deploy.ReadSnapshot(d); snap.Architecture != runtime.GOARCH || snap.Emulated {
		t.Fatalf("native snapshot architecture %q emulated=%v", snap.Architecture, snap.Emulated)
	}
	if ws := w.workloads(d.ID); len(ws) == 0 || ws[0].Spec.Architecture != containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
		t.Fatalf("native workloads %v", ws)
	}
}
