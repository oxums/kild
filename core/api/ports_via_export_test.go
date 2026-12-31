package api

import "context"

// DNSPass looks at all DNS records now, as Kild does by itself from time to time.
func (s *Server) DNSPass(ctx context.Context) error { return s.dns.ReconcileAll(ctx, true) }

// AskPorts replaces how this server asks at other machines' public ports.
func (s *Server) AskPorts(f askPort) {
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	s.probes.ask = f
}
