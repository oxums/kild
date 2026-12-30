package agent

import (
	"os"
	"testing"

	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

// The test binary doubles as the tailscale CLI: no test reaches a real tailscaled.
func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}
