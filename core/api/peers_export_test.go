package api

import "github.com/lu2000luk/kild/core/peers"

// Peers is the service behind the Instances page.
func (s *Server) Peers() *peers.Service { return s.peers }
