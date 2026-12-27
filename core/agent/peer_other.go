//go:build !linux

package agent

import "net"

// peerUser is Linux only, as the agent is.
func peerUser(net.Conn) (uid int, ok bool) { return 0, false }
