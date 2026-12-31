package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dr"
	"github.com/lu2000luk/kild/core/inspector"
	"github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/pgha"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/static"
	"github.com/lu2000luk/kild/core/timetravel"
	"github.com/lu2000luk/kild/core/update"
)

// settingDeletes says what giving key another value at ref deletes: a lower
// "how much to keep" is asked about before it is saved. value nil takes the
// override there away.
func (s *Server) settingDeletes(ctx context.Context, ref config.Ref, key string, value any) ([]keep.Loss, error) {
	now, err := s.cfg.With(ref, key, value)
	if err != nil {
		return nil, err
	}
	one := func(l keep.Loss, err error) ([]keep.Loss, error) {
		if l.Count == 0 {
			return nil, err
		}
		return []keep.Loss{l}, err
	}
	switch {
	case key == static.SetKeep.Key && s.static != nil:
		return s.static.Less(ctx, now)
	case key == inspector.SetKeepCount.Key && s.insp != nil:
		return s.insp.Less(ctx, now, s.cfg, false)
	case backup.Retains(key) && s.backups != nil:
		return s.backups.Less(ctx, now)
	case key == pitr.WindowKey && s.pitr != nil:
		return s.pitr.Less(ctx, now)
	case timetravel.Retains(key) && s.timetravel != nil:
		return s.timetravel.Less(ctx, now)
	case key == pgha.RetainedKey && s.pgha != nil:
		return s.pgha.Less(ctx, now)
	case key == dr.SetExportKeep.Key && s.iex != nil:
		return one(s.iex.Less(ctx, dr.SetExportKeep.Get(now, config.Instance)))
	case key == update.SetKeepBackups.Key:
		if n := update.SetKeepBackups.Get(now, config.Instance); n < update.SetKeepBackups.Get(s.cfg, config.Instance) {
			return one(update.Less(s.dataDir, n))
		}
	}
	return nil, nil
}

// askDeletes is the refusal (428) that says what a change deletes, nil when it
// deletes nothing. how is what confirms it. When Kild can't look, it asks too.
func (s *Server) askDeletes(ctx context.Context, ls []keep.Loss, err error, how string) error {
	said := keep.Say(ls, s.placeOf(ctx))
	if err != nil {
		s.log.Warn("what a change of how much is kept deletes is not known", "err", err)
		said = "Kild could not look at what this deletes (" + strings.TrimSuffix(err.Error(), ".") + "). It may delete what is over the new number."
	}
	if said == "" {
		return nil
	}
	return problem(http.StatusPreconditionRequired, "confirmation_required", "This deletes what is kept today",
		said+" That can't be undone. Repeat the request with "+how+" to confirm.")
}

// placeOf names where something is lost: db in shop / production.
func (s *Server) placeOf(ctx context.Context) func(keep.Loss) string {
	return func(l keep.Loss) string {
		name := l.Name
		if l.Env == "" {
			return name
		}
		e, err := s.st.GetEnvironment(ctx, l.Env)
		if err != nil {
			return firstNonEmpty(name, l.Resource)
		}
		if name == "" {
			name = l.Resource
			if rev, err := s.st.GetRevision(ctx, l.Env, 0); err == nil && rev.Document != nil && rev.Document.Resources[l.Resource] != nil {
				name = rev.Document.Resources[l.Resource].Name
			}
		}
		if p, err := s.st.GetProject(ctx, e.ProjectID); err == nil {
			return fmt.Sprintf("%s in %s / %s", name, p.Name, e.Name)
		}
		return name + " in " + e.Name
	}
}

// deletesFor are the losses with something in them.
func deletesFor(ls ...keep.Loss) []keep.Loss {
	return slices.DeleteFunc(ls, func(l keep.Loss) bool { return l.Count == 0 && l.Note == "" })
}

// askCuts is the refusal (428) that says which nodes giving cluster.listen another value cuts
// off, nil for none. value and how are those of settingDeletes and askDeletes.
func (s *Server) askCuts(ctx context.Context, ref config.Ref, key string, value any, how string) error {
	if key != link.SetListen.Key || s.nodes == nil {
		return nil
	}
	now, err := s.cfg.With(ref, key, value)
	if err != nil {
		return err
	}
	why, err := s.nodes.Cuts(ctx, link.SetListen.Get(now, config.Instance))
	if err != nil || why == "" {
		return err
	}
	return problem(http.StatusPreconditionRequired, "confirmation_required", "This cuts nodes off", why+" Repeat the request with "+how+" to confirm.")
}
