package api

import "github.com/lu2000luk/kild/core/pgha"

// HAHost is what core/pgha works through.
func (s *Server) HAHost() pgha.Host { return haHost{s} }

// SetHAWorld has groups work with other containers.
func (s *Server) SetHAWorld(w pgha.World) { s.pgha.World = w }
