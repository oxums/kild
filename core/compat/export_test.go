package compat

import "context"

// What the tests drive by hand instead of waiting for Run.

func (s *Service) Reconcile(ctx context.Context, env string) error {
	s.reconcile(ctx, env)
	return s.reconcileEnv(ctx, env)
}

func (s *Service) ReconcileAll(ctx context.Context) {
	for _, env := range s.reconcilable(ctx) {
		s.reconcile(ctx, env)
	}
}

func (s *Service) Prune(ctx context.Context)    { s.prune(ctx) }
func (s *Service) TouchAll(ctx context.Context) { s.touchAll(ctx) }
func (s *Service) FlushLog()                    { s.flushLog() }

const RefusedMax, AggMax = refusedMax, aggMax
