package tailscale_test

import (
	"os"
	"testing"

	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

func TestMain(m *testing.M) {
	tailscaletest.Main()
	os.Exit(m.Run())
}
