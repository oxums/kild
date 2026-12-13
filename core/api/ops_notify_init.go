package api

import (
	"context"

	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/tokens"
	"github.com/lu2000luk/kild/core/webhooks"
)

// apiP2 holds the P2 api area's services (OXU-643): token types and
// federation, signed webhooks, notifications. IaC needs no service.
type apiP2 struct {
	tokens *tokens.Service
	hooks  *webhooks.Service
	notify *notify.Service
}

func (s *Server) initAPIP2() {
	s.p2.tokens = tokens.New(tokens.Options{Store: s.st, Config: s.cfg, Auth: s.Auth, Authz: s.Authz, Logger: s.log})
	s.p2.hooks = webhooks.New(webhooks.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Logger: s.log, Version: s.version})
	s.p2.notify = notify.New(notify.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Authz: s.Authz, Logger: s.log, Redact: s.notifyRedactor})
	s.p2.tokens.SetNotifier(s.p2.notify) // token.expiring warnings
	s.p2.hooks.SetNotify(s.p2.notify)    // webhook.paused notices
}

func (s *Server) startAPIP2(ctx context.Context) {
	for _, start := range []func(context.Context){s.p2.tokens.Start, s.p2.hooks.Start, s.p2.notify.Start} {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); start(ctx) }()
	}
}

// Notify is the notification service other areas send through: obs's
// alerts, envs's preview events, ops's update notices (core/notify).
func (s *Server) Notify() *notify.Service { return s.p2.notify }
