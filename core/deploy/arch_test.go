package deploy_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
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

	// Builds for other processors are turned off: it fails before anything is built.
	must(t, w.cfg.Set(config.Ref{Scope: config.ScopeProject, ID: w.proj.ID}, "build.nodes.emulate", false, ""))
	w.setSpec(`{"source":{"repo":"github.com/acme/web","branch":"main"},"config":{"architecture":"` + other + `"}}`)
	d = w.waitState(w.deploy("off").ID, domain.DeployFailed, 15*time.Second)
	if want := "Nothing was built: the image is for " + other + " and this server is " + runtime.GOARCH + ", and building for another processor is turned off (build.nodes.emulate)."; !strings.HasPrefix(d.Message, want) || !strings.Contains(d.Message, "kild config set build.nodes.emulate true --scope project --id "+w.proj.ID+".") || len(w.spy.lastBuild(t).Platforms) != 0 {
		t.Fatalf("message %q", d.Message)
	}
}
