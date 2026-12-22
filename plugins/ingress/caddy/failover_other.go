//go:build !linux

package caddy

import (
	"net"
	"time"
)

// setUserTimeout has no counterpart here; keepalive alone finds a dead machine.
func setUserTimeout(*net.TCPConn, time.Duration) error { return nil }
