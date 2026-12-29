package api

import (
	"context"
	"database/sql"
	"reflect"
	"slices"
	"time"

	"github.com/lu2000luk/kild/core/analytics"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/timetravel"
	"github.com/lu2000luk/kild/core/workflows"
)

// TravelHost is what going back in time has the server do.
func (s *Server) TravelHost() timetravel.Host { return travelHost{s} }

// Deleted tells analytics, errors and workflows that a service was deleted, and waits for them.
func (s *Server) Deleted(ctx context.Context, env, service string) error {
	e := domain.Event{Kind: "resource.deleted", Topic: "env." + env, SubjectID: service}
	s.analyticsDelete(ctx, e)
	s.issuesDelete(ctx, e)
	return s.workflowEvent(ctx, e)
}

// Requests are how many the analytics have of a service. add: so many more.
func (s *Server) Requests(ctx context.Context, project, env, service string, add int) (n int, err error) {
	err = s.an.db.Write(ctx, project, analytics.File, func(tx *sql.Tx) error {
		if add > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO hours (service, hour, env, requests) VALUES (?, ?, ?, ?)`, service, time.Now().Truncate(time.Hour).Unix(), env, add); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, `SELECT coalesce(sum(requests), 0) FROM hours WHERE service = ?`, service).Scan(&n)
	})
	return n, err
}

// KV has the key-value stores.
func (s *Server) KV() *kvs.Service { return s.qr.kv }

// Stays asks each place that deletes what a gone service, or key-value store kv,
// left behind whether it stays. The others hear of it (Deleted).
func (s *Server) Stays(ctx context.Context, env, service, kv string) map[string]bool {
	hook := func(of any, options, name string) any { // also one its package has for itself
		v := reflect.ValueOf(of).Elem().FieldByName(options).FieldByName(name)
		return reflect.NewAt(v.Type(), v.Addr().UnsafePointer()).Elem().Interface()
	}
	held := func(of any, options string) bool {
		f := hook(of, options, "Held").(func(context.Context, string, string) bool)
		return f != nil && f(ctx, env, service)
	}
	_, _, gone := hook(s.issues().svc, "o", "Place").(func(context.Context, string) (string, string, error))(ctx, service)
	keys, _ := hook(s.qr.kv, "o", "Held").(func(context.Context, string) (bool, error))(ctx, kv)
	var needs []*domain.Deployment
	if s.static.Needs != nil {
		needs, _ = s.static.Needs(ctx)
	}
	return map[string]bool{"errors": gone == nil, "key for errors": s.issueKeyOf(service) != nil, "keys": keys, "addresses": held(s.svcAcc.tcp, "d"), "archive": held(s.pitr, "o"),
		"files": slices.ContainsFunc(needs, func(d *domain.Deployment) bool { return d.ResourceID == service })}
}

// TellWorkflows is what the engine of workflows does when people have to know something.
func (s *Server) TellWorkflows(n workflows.Notice) { s.workflowNotice(context.Background(), n) }
