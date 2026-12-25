//go:build !usercli

package main

import (
	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/plugins/container/kvm"
)

// The agent drives the machine's Incus (D368): whoever reaches its socket is root.
func init() { agent.HostSide = append(agent.HostSide, kvm.ID) }
