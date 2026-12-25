package pitr

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/store"
)

// WindowKey is the setting that says how far back an archive goes.
var WindowKey = setWindow.Key

// Less says what archives lose once the settings are as in now.
func (m *Manager) Less(ctx context.Context, now *config.Resolver) ([]keep.Loss, error) {
	cs, err := m.configs(ctx)
	if err != nil {
		return nil, err
	}
	var out []keep.Loss
	for _, c := range cs {
		if c.WindowMs > 0 {
			continue // its own
		}
		l, err := m.less(ctx, c, setWindow.Get(now, m.chain(ctx, c.ProjectID, c.EnvironmentID)))
		if err != nil {
			return nil, err
		}
		if l.Count > 0 {
			out = append(out, l)
		}
	}
	return out, nil
}

// LessWindow says what one archive loses with another window; 0 is pitr.window.
func (m *Manager) LessWindow(ctx context.Context, envID, resID string, windowMs int64) (keep.Loss, error) {
	c, err := getConfig(ctx, m.st, envID, resID)
	if err != nil {
		return keep.Loss{}, ignoreNotFound(err) // it has none yet
	}
	to := *c
	to.WindowMs = windowMs
	return m.less(ctx, c, m.window(ctx, &to))
}

func (m *Manager) less(ctx context.Context, c *Config, window time.Duration) (keep.Loss, error) {
	out := keep.Loss{Env: c.EnvironmentID, Resource: c.ResourceID, One: "base backup and its log", Many: "base backups and their log"}
	old := m.window(ctx, c)
	if window >= old {
		return out, nil
	}
	if _, err := m.bk.Live(ctx, c.EnvironmentID, c.ResourceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			err = nil // deleted: its backups stay until someone deletes them (cutoff)
		}
		return out, err
	}
	chains, err := listChains(ctx, m.st, c.EnvironmentID, c.ResourceID)
	if err != nil {
		return out, err
	}
	bases, err := listBases(ctx, m.st, c.EnvironmentID, c.ResourceID)
	if err != nil {
		return out, err
	}
	ids := make([]string, len(bases))
	for i, b := range bases {
		ids[i] = b.ID
	}
	used, err := backup.OpenRestores(ctx, m.st, ids, readBy)
	if err != nil {
		return out, err
	}
	at := m.now()
	for _, ch := range chains {
		anyway := retain(ch, bases, used, at.Add(-old)).drop
		for _, b := range retain(ch, bases, used, at.Add(-window)).drop {
			if slices.ContainsFunc(anyway, func(x baseInfo) bool { return x.ID == b.ID }) {
				continue
			}
			if out.Count++; out.Oldest.IsZero() || b.EndTime.Before(out.Oldest) {
				out.Oldest = b.EndTime
			}
			out.Bytes += b.Backup.StoredBytes
		}
	}
	return out, nil
}
