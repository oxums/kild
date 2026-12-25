package pgha

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	lost "github.com/lu2000luk/kild/core/keep"
)

// RetainedKey is the setting that says how much log a primary keeps for a replica.
var RetainedKey = setRetained.Key

// keepsSQL says how much log each slot still needs.
const keepsSQL = "SELECT slot_name || ' ' || pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)::bigint FROM pg_replication_slots WHERE restart_lsn IS NOT NULL;"

// retainedMB is how much log a group's primary keeps for a replica; 0: no limit.
func retainedMB(g *Group, t Tuning) int64 {
	if t.Retained > 0 {
		return int64(max(t.Retained>>20, 64))
	}
	n, _ := strconv.ParseInt(strings.TrimSuffix(g.Params["max_slot_wal_keep_size"], "MB"), 10, 64)
	return n
}

// Less says which replicas lose the log they still need once the settings are
// as in now. Postgres drops it at its next checkpoint after that.
func (m *Manager) Less(ctx context.Context, now *config.Resolver) ([]lost.Loss, error) {
	gs, err := m.all(ctx)
	if err != nil {
		return nil, err
	}
	var out []lost.Loss
	for _, g := range gs {
		c := m.chainOf(ctx, g)
		old, limit := retainedMB(g, tuning(m.Config, c)), retainedMB(g, tuning(now, c))
		if !g.Ready || limit <= 0 || old > 0 && limit >= old {
			continue
		}
		rows, err := "", error(nil)
		if g.Primary == "" {
			err = fmt.Errorf("it has no primary right now")
		} else {
			rows, err = m.World.SQL(ctx, g.EnvironmentID, g.Primary, keepsSQL)
		}
		if err != nil {
			out = append(out, lost.Loss{Note: fmt.Sprintf("Kild can't ask %s how much log its replicas still need (%s). One that is further behind than %s copies the whole database again.",
				g.Name, strings.TrimSuffix(err.Error(), "."), backup.HumanBytes(limit<<20))})
			continue
		}
		for line := range strings.Lines(rows) {
			slot, size, _ := strings.Cut(strings.TrimSpace(line), " ")
			n, err := strconv.ParseInt(size, 10, 64)
			if err != nil || n <= limit<<20 || old > 0 && n > old<<20 {
				continue // it fits, or it is lost already
			}
			who, then := "the replication slot "+slot, "What reads it has to be set up again."
			for _, p := range g.Members {
				if strings.ReplaceAll(p.Name, "-", "_") == slot {
					who, then = "the replica "+p.Name, "It then copies the whole database again."
				}
			}
			out = append(out, lost.Loss{Note: fmt.Sprintf("The primary of %s drops %s of log that %s does not have yet. %s", g.Name, backup.HumanBytes(n), who, then)})
		}
	}
	return out, nil
}
