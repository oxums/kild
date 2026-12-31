package api

import (
	"context"
	"net"
)

// DNSPass looks at all DNS records now, as Kild does by itself from time to time.
func (s *Server) DNSPass(ctx context.Context) error { return s.dns.ReconcileAll(ctx, true) }

// HostTaken is what share links and TCP addresses ask before they take a name.
func (s *Server) HostTaken(ctx context.Context, host string) (bool, error) {
	return s.hostTaken(ctx, host)
}

// Relay is what the port for nodes does with a connection that begins with a PROXY protocol header.
func (s *Server) Relay(c net.Conn) { s.routers.relay(c) }

// AskPorts replaces how this server asks at other machines' public ports.
func (s *Server) AskPorts(f askPort) {
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	s.probes.ask = f
}
