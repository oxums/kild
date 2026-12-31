package api

import (
	"context"
	"net/netip"
)

// CodingLookup answers where a host leads, for coding sandboxes that ask for one.
func (s *Server) CodingLookup(fn func(ctx context.Context, host string) ([]netip.Addr, error)) {
	s.aiState().coding.Lookup = fn
}

// CodingOwnName reports a name of this Kild itself.
func (s *Server) CodingOwnName(host string) bool { return s.kildsName(host) }
