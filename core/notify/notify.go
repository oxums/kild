// Package notify sends notifications to people: email (SMTP), Slack, Discord,
// generic webhooks and the dashboard's in-app inbox, routed by per-user and
// per-project channels. Other areas send through Service.Send.
//
// Routing (inspired by Grafana's contact points + notification policies and
// GitHub's per-user notification settings): a project notification reaches
// the project's own channels (team rules), the personal channels of everyone
// who may read the project, and their in-app inboxes. An instance-wide one
// (ProjectID "") reaches the users in UserIDs, or every instance admin.
package notify

import (
	"context"
	"log/slog"
	"time"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
)

// Options wire a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Jobs   *jobs.Runner // nil: external channels are not delivered (in-app still is)
	Authz  *authz.Authorizer
	Logger *slog.Logger
	// Redact returns a function masking the project's secrets (secret
	// variable values and common token patterns) in text; projectID may be
	// "". nil: nothing is masked.
	Redact func(ctx context.Context, projectID string) (func(string) string, error)
}

// Service routes and delivers notifications.
type Service struct {
	st     store.Store
	cfg    *config.Resolver
	jobs   *jobs.Runner
	authz  *authz.Authorizer
	log    *slog.Logger
	redact func(ctx context.Context, projectID string) (func(string) string, error)
	chat   ChatPoster
}

// ChatPoster posts a notification through a chat channel's bot (core/chatops, D259).
type ChatPoster func(ctx context.Context, c *NotificationChannel, n Notification) error

// SetChat installs the poster of chat channels. Call before Start.
func (s *Service) SetChat(f ChatPoster) { s.chat = f }

const jobDeliver = "notify.deliver"

func New(o Options) *Service {
	if o.Config == nil {
		o.Config = config.NewResolver(nil, nil)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	s := &Service{st: o.Store, cfg: o.Config, jobs: o.Jobs, authz: o.Authz, log: o.Logger.With("area", "notify"), redact: o.Redact}
	if s.jobs != nil {
		s.jobs.Handle(jobDeliver, s.deliverJob)
	}
	return s
}

// Start prunes expired inbox entries and duplicate markers until ctx ends.
func (s *Service) Start(ctx context.Context) {
	for {
		s.prune(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(setPruneEvery.Get(s.cfg, config.Instance)):
		}
	}
}

func (s *Service) prune(ctx context.Context) {
	if _, err := s.st.PruneRecords(ctx, kindInbox, time.Now().Add(-setInboxRetention.Get(s.cfg, config.Instance))); err != nil && ctx.Err() == nil {
		s.log.Warn("inbox cleanup failed", "err", err)
	}
	if _, err := s.st.PruneRecords(ctx, kindDedup, time.Now().Add(-setDedupWindow.Get(s.cfg, config.Instance))); err != nil && ctx.Err() == nil {
		s.log.Warn("dedup cleanup failed", "err", err)
	}
}

var _ Sender = (*Service)(nil)
