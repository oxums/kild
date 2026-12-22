package api

import "github.com/lu2000luk/kild/core/pgupgrade"

// UpgradeHost is what core/pgupgrade works through.
func (s *Server) UpgradeHost() pgupgrade.Host { return upgradeHost{s} }
