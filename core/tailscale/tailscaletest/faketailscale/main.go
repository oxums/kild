// Command faketailscale is tailscaletest's fake CLI as a program of its own,
// for tests that run a separate kild (test/parity). Its state is the file
// next to it named <program>.json (tailscaletest.State).
package main

import (
	"os"
	"strings"

	"github.com/lu2000luk/kild/core/tailscale/tailscaletest"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	os.Exit(tailscaletest.Run(strings.TrimSuffix(exe, ".exe")+".json", os.Args[1:]))
}
