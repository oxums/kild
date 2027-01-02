package tailscale_test

import (
	"os"
	"testing"

	"github.com/oxums/kild/core/tailscale/tailscaletest"
)

func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}
