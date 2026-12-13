//go:build !unix

package agent

import (
	"errors"
	"os"
)

func requireRoot() error {
	return errors.New("kild agent runs on Linux only (it drives containerd, cgroup v2 and nftables). " +
		"On this OS use `kild dev` with the fake components, or run the agent in WSL2 or a Linux VM")
}

func shareWithGroup(string, string, os.FileMode) {}

func chownRoot(string) error { return nil }
