//go:build !usercli

package main

import (
	"github.com/oxums/kild/core/agent"
	"github.com/oxums/kild/plugins/container/kvm"
)

// The agent drives the machine's Incus (D368): whoever reaches its socket is root.
func init() { agent.HostSide = append(agent.HostSide, kvm.ID) }
