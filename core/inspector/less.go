package inspector

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	lost "github.com/lu2000luk/kild/core/keep"
	"github.com/lu2000luk/kild/core/projdb"
)

// kept is a source and how many recordings of it stay.
type kept struct {
	project, env, resource, name, source string
	was, now                             int
}

// Less says which recordings go once the settings are as in now; with del it
// deletes them. Rules and capture URLs with a number of their own keep that.
// Nothing else deletes what a lower number leaves over: a rule can get one from
// a project file, where nobody is asked, so those go when they reach their age.
func (s *Service) Less(ctx context.Context, now *config.Resolver, was *config.Resolver, del bool) ([]lost.Loss, error) {
	var in []kept
	add := func(k kept) {
		c := s.chain(k.project, k.env)
		if k.was, k.now = SetKeepCount.Get(was, c), SetKeepCount.Get(now, c); k.now < k.was {
			in = append(in, k)
		}
	}
	s.lmu.Lock()
	var ts []*Target
	for _, l := range s.lis {
		ts = append(ts, l.t.Load())
	}
	s.lmu.Unlock()
	seen := map[string]bool{}
	for _, t := range ts {
		if t == nil {
			continue
		}
		for _, r := range t.Rules {
			if src := RuleSource(t.Service, r.Path); r.KeepCount == 0 && !seen[t.Env+src] {
				seen[t.Env+src] = true
				add(kept{project: t.Project, env: t.Env, resource: t.Service, source: src})
			}
		}
	}
	s.umu.RLock()
	urls := make([]*CaptureURL, 0, len(s.urls))
	for _, e := range s.urls {
		urls = append(urls, e.u)
	}
	s.umu.RUnlock()
	for _, u := range urls {
		if u.KeepCount == 0 {
			add(kept{project: u.Project, env: u.Env, name: u.Name, source: URLSource(u.ID)})
		}
	}
	return s.over(ctx, in, del)
}

// LessURL is Less for a capture URL that gets another number of its own.
func (s *Service) LessURL(ctx context.Context, u *CaptureURL, count int, del bool) ([]lost.Loss, error) {
	c := s.chain(u.Project, u.Env)
	a, _ := keep(s.o.Config, c, u.KeepCount, 0, time.Time{})
	b, _ := keep(s.o.Config, c, count, 0, time.Time{})
	if b >= a {
		return nil, nil
	}
	return s.over(ctx, []kept{{project: u.Project, env: u.Env, name: u.Name, source: URLSource(u.ID), was: a, now: b}}, del)
}

func (s *Service) over(ctx context.Context, in []kept, del bool) ([]lost.Loss, error) {
	var out []lost.Loss
	for _, k := range in {
		if !s.o.DB.Exists(k.project, File) {
			continue
		}
		where := ` FROM requests WHERE source = ? AND id < (SELECT id FROM requests WHERE source = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`
		args := []any{k.source, k.source, k.now - 1}
		if del {
			if err := s.o.DB.Write(ctx, k.project, File, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `DELETE`+where, args...)
				return err
			}); err != nil {
				return nil, err
			}
			continue
		}
		l := lost.Loss{Env: k.env, Resource: k.resource, Name: strings.TrimSpace("capture URL " + k.name), One: "stored request", Many: "stored requests"}
		var oldest int64
		if err := s.o.DB.Read(ctx, k.project, File, func(db projdb.Querier) error {
			return db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(LENGTH(sealed)), 0), COALESCE(MIN(at), 0)`+where, args...).Scan(&l.Count, &l.Bytes, &oldest)
		}); err != nil {
			return nil, err
		}
		if l.Count > 0 {
			l.Oldest = time.UnixMilli(oldest)
			out = append(out, l)
		}
	}
	return out, nil
}
