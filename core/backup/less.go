package backup

import (
	"context"
	"errors"
	"slices"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/store"
)

// Retains reports whether a setting has a say in what retention deletes.
func Retains(key string) bool { return slices.Contains(retentionKeys, key) }

// Less says which backups go once the settings are as in now. Resources with a
// policy of their own keep what that says.
func (s *Service) Less(ctx context.Context, now *config.Resolver) ([]keep.Loss, error) {
	seen := map[Archived]bool{}
	var out []keep.Loss
	for after := ""; ; {
		page, err := s.st.ListBackups(ctx, store.BackupFilter{States: []store.BackupState{store.BackupSucceeded}}, store.Page{After: after, Limit: 500})
		if err != nil {
			return nil, err
		}
		for _, b := range notBase(page.Items) {
			k := Archived{b.EnvironmentID, b.ResourceID}
			if seen[k] {
				continue
			}
			seen[k] = true
			l, err := s.less(ctx, k, func(c config.Chain, stored *store.BackupPolicy) (store.BackupRetention, string) {
				return retentionOf(now, c, stored)
			})
			if err != nil {
				return nil, err
			}
			if l.Count > 0 {
				out = append(out, l)
			}
		}
		if page.Next == "" {
			return out, nil
		}
		after = page.Next
	}
}

// LessPolicy says which backups of a resource go once its policy is p; nil:
// once it has none of its own.
func (s *Service) LessPolicy(ctx context.Context, envID, resID string, p *store.BackupPolicy) (keep.Loss, error) {
	return s.less(ctx, Archived{envID, resID}, func(c config.Chain, _ *store.BackupPolicy) (store.BackupRetention, string) {
		return retentionOf(s.cfg, c, p)
	})
}

func (s *Service) less(ctx context.Context, k Archived, then func(c config.Chain, stored *store.BackupPolicy) (store.BackupRetention, string)) (keep.Loss, error) {
	out := keep.Loss{Env: k.EnvironmentID, Resource: k.ResourceID, One: "backup", Many: "backups"}
	env, err := s.st.GetEnvironment(ctx, k.EnvironmentID)
	if err != nil {
		return out, ignoreNotFound(err) // deleted: its backups stay until deleted by hand
	}
	stored, err := s.st.GetBackupPolicy(ctx, k.EnvironmentID, k.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		stored = nil
	} else if err != nil {
		return out, err
	}
	if stored == nil {
		head, err := s.st.GetRevision(ctx, k.EnvironmentID, 0)
		if err != nil {
			return out, err
		}
		var r *domain.Resource
		if head.Document != nil {
			r = head.Document.Resources[k.ResourceID]
		}
		if r == nil {
			return out, nil // the same: retention leaves them alone
		}
	}
	c, err := s.Chain(ctx, env.ProjectID, k.EnvironmentID)
	if err != nil {
		return out, err
	}
	a, atz := retentionOf(s.cfg, c, stored)
	b, btz := then(c, stored)
	if a == b && atz == btz {
		return out, nil
	}
	all, err := s.dumps(ctx, k.EnvironmentID, k.ResourceID, nil)
	if err != nil {
		return out, err
	}
	_, anyway, err := s.sortOut(ctx, all, Retention(a), atz)
	if err != nil {
		return out, err
	}
	_, gone, err := s.sortOut(ctx, all, Retention(b), btz)
	if err != nil {
		return out, err
	}
	for _, x := range all {
		if !slices.Contains(gone, x.ID) || slices.Contains(anyway, x.ID) {
			continue
		}
		at := x.CreatedAt
		if x.FinishedAt != nil {
			at = *x.FinishedAt
		}
		if out.Count++; out.Oldest.IsZero() || at.Before(out.Oldest) {
			out.Oldest = at
		}
		out.Bytes += x.StoredBytes
	}
	return out, nil
}
