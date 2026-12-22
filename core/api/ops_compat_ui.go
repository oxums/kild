package api

import (
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Settings of the Connection string section (web/src/compat). The server's
// compat settings live with core/compat. After changing this file run
// `bun run gen:settings` in web/.

var _ = config.NewDuration("ui.compat.reveal_duration", 30*time.Second, config.ClientVisible(), config.In(config.ScopeUser),
	config.Desc("Revealed key hides after", "How long a revealed connection string stays on screen before it is masked again. 0 keeps it until you hide it."),
	config.Range(0, 600_000), config.StepOf(1000), config.UnitOf("ms"))
