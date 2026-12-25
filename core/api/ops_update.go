package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/update"
)

// Self-update (core/update): status, checks, and the one-click update and
// rollback. The server is unprivileged, so apply and rollback only write a
// request that root's <name>-update.service picks up; progress comes back
// through <data>/update/status.json, which GET /v1/admin/update reads.

func (s *Server) initUpdate() {
	s.updates = &update.Checker{Cfg: s.cfg, DataDir: s.dataDir, Version: strings.TrimPrefix(s.version, "v"), Sys: update.Host{},
		OnAvailable: func(ctx context.Context, r update.Release) {
			_ = s.bus.Publish(ctx, store.NewEvent(ctx, domain.TopicInstance, "update.available", r.Version, r))
			s.notifyUpdate(ctx, notify.Notification{Event: "update.available", Severity: notify.Info,
				Title: "Kild " + r.Version + " is available", Body: firstLines(r.Notes, 6),
				Fields: map[string]string{"Channel": r.Channel, "Running": s.updates.Version}, DedupKey: "update.available:" + r.Version})
		},
		// Once per version, like OnAvailable, so a release that failed and rolled back is not retried.
		AutoStart: func(ctx context.Context, r update.Release) {
			if update.AutoAllows(update.SetAuto.Get(s.cfg, config.Instance), s.updates.Version, r.Version) {
				if _, err := s.updates.Request(ctx, "update", r.Version, false, "auto-update"); err != nil {
					s.log.Warn("automatic update not started", "version", r.Version, "err", err)
				}
			}
		},
		OnFinished: func(ctx context.Context, sum update.Summary) {
			_ = s.bus.Publish(ctx, store.NewEvent(ctx, domain.TopicInstance, "update.finished", sum.ID, sum))
			n := notify.Notification{Event: "update.applied", Severity: notify.Info, DedupKey: "update.finished:" + sum.ID,
				Fields: map[string]string{"From": sum.From, "To": sum.To, "By": sum.RequestedBy}}
			switch {
			case sum.Phase == update.PhaseDone && sum.Action == "rollback":
				n.Title = "Kild rolled back to " + sum.To
			case sum.Phase == update.PhaseDone:
				n.Title = "Kild updated to " + sum.To
			default:
				n.Event, n.Severity, n.Title = "update.failed", notify.Critical, "Kild update to "+sum.To+" failed"
				if sum.Phase == update.PhaseRolledBack {
					n.Title += " and was rolled back to " + sum.From
				}
				if e := sum.Error; e != nil {
					n.Body = strings.TrimSpace(e.What + "\n" + e.Why + "\nFix: " + e.Fix)
				}
			}
			s.notifyUpdate(ctx, n)
		},
	}
}

// notifyUpdate sends an update notice to the instance admins through core/notify.
func (s *Server) notifyUpdate(ctx context.Context, n notify.Notification) {
	if s.Notify() == nil {
		return
	}
	n.Link = "/settings?section=update"
	if err := s.Notify().Send(ctx, n); err != nil {
		s.log.Warn("update notification not sent", "event", n.Event, "err", err)
	}
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(strings.TrimSpace(s), "\n", n+1)
	if len(lines) > n {
		lines = append(lines[:n], "…")
	}
	return strings.Join(lines, "\n")
}

func (s *Server) startUpdate(ctx context.Context) {
	if _, release := update.ParseVersion(s.updates.Version); !release {
		return // a development build: no background checks (Check now still works)
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.updates.Run(ctx) }()
}

// updateProblem maps an update error to a problem with its what/why/fix.
func updateProblem(err error) error {
	e := update.AsError(err)
	status := http.StatusBadGateway
	switch e.Code {
	case update.CodeBusy:
		status = http.StatusConflict
	case update.CodeNoDashboard:
		status = http.StatusServiceUnavailable
	case update.CodeUpToDate, update.CodeNoRelease, update.CodeBadRequest:
		status = http.StatusUnprocessableEntity
	case update.CodePermission, update.CodeIO, update.CodeDiskFull:
		status = http.StatusInternalServerError
	}
	detail := e.Why
	if e.Fix != "" {
		detail = strings.TrimSuffix(detail, ".") + ". Fix: " + e.Fix
	}
	return problem(status, string(e.Code), e.What, detail)
}

// offered: another Kild may install what its page showed, and nothing of its own choosing.
func offered(version string, latest *update.Release) bool {
	return latest != nil && strings.TrimPrefix(version, "v") == strings.TrimPrefix(latest.Version, "v")
}

func (s *Server) registerUpdate() {
	tags := []string{"Updates"}
	type statusOut struct{ Body update.Status }

	huma.Register(s.api, huma.Operation{OperationID: "get-update-status", Method: http.MethodGet, Path: "/v1/admin/update", Tags: tags,
		Summary: "Update status (admins)",
		Description: "The running version, the last release check (update.channel, update.check.*), the current or last update run with its step log, " +
			"the history, and whether this host can update from the dashboard (`dashboard.enabled`; when false, `dashboard.reason` says why and how to enable it). " +
			"Poll it while `run.phase` is `running`; the server restarts during an update, so expect a few failed requests."},
		func(ctx context.Context, _ *empty) (*statusOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			return &statusOut{s.updates.Status(ctx)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "check-for-update", Method: http.MethodPost, Path: "/v1/admin/update/check", Tags: tags,
		Summary:     "Check for a newer release now (admins)",
		Description: "Asks the release source (update.base_url, or GitHub) for the newest release on update.channel and returns the new status."},
		func(ctx context.Context, _ *empty) (*statusOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Update); err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.updates.Check(ctx); err != nil {
				return nil, updateProblem(err)
			}
			return &statusOut{s.updates.Status(ctx)}, nil
		})

	type changelogIn struct {
		Version string `query:"version" maxLength:"64" doc:"A release version; empty: the running one."`
	}
	type changelogOut struct{ Body update.Release }
	huma.Register(s.api, huma.Operation{OperationID: "get-update-changelog", Method: http.MethodGet, Path: "/v1/admin/update/changelog", Tags: tags,
		Summary:     "Release notes of a version (admins)",
		Description: "The changes in a release (Markdown) and its page, from the release source (update.base_url, or GitHub). Without `version`, the running one."},
		func(ctx context.Context, in *changelogIn) (*changelogOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			r, err := s.updates.Changelog(ctx, in.Version)
			if err != nil {
				return nil, updateProblem(err)
			}
			return &changelogOut{r}, nil
		})

	type applyIn struct {
		Body struct {
			Version string `json:"version,omitempty" maxLength:"64" doc:"Version to install; empty: the newest release the last check found."`
			Confirm bool   `json:"confirm" required:"false" doc:"Must be true: the server restarts (workloads keep running). Without it the answer is 428 with what would happen."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "start-update", Method: http.MethodPost, Path: "/v1/admin/update/apply", Tags: tags,
		DefaultStatus: http.StatusAccepted, Summary: "Install an update (admins)",
		Description: "Hands the update to root (the <name>-update.service unit, installed by install.sh): download, verify the checksum and signature, " +
			"copy the database, swap the binary, health-check the server and then the agent, and roll back automatically on failure. " +
			"Answers 202 at once; follow GET /v1/admin/update. 409 while another update runs, 503 when this host cannot update from the dashboard."},
		func(ctx context.Context, in *applyIn) (*statusOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Update)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required",
					"Installing an update restarts the server (the dashboard is down for a few seconds; workloads keep running). Repeat the request with \"confirm\": true.")
			}
			if v := in.Body.Version; v != "" && ofPeer(p) {
				if !offered(v, s.updates.Status(ctx).Latest) {
					return nil, problem(http.StatusConflict, "not_offered", "This is not the version that is offered",
						"Another Kild's Instances page installs only the newest release this instance found itself (GET /v1/admin/update). Check for updates first, or install another version on the server: sudo kild update --version "+v)
				}
			}
			st, err := s.updates.Request(ctx, "update", in.Body.Version, false, p.User.ID)
			if err != nil {
				return nil, updateProblem(err)
			}
			return &statusOut{st}, nil
		})

	type rollbackIn struct {
		Body struct {
			RestoreDatabase bool `json:"restoreDatabase,omitempty" doc:"Also put back the database copy taken before the last update. Changes made since are lost (the current database is copied aside first)."`
			Confirm         bool `json:"confirm" required:"false" doc:"Must be true. Without it the answer is 428 with what would happen."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rollback-update", Method: http.MethodPost, Path: "/v1/admin/update/rollback", Tags: tags,
		DefaultStatus: http.StatusAccepted, Summary: "Roll back to the version before the last update (admins)",
		Description: "Swaps the installed binary with the kept previous one, restarts and health-checks the server and the agent. A second rollback rolls forward again."},
		func(ctx context.Context, in *rollbackIn) (*statusOut, error) {
			p, err := s.instanceAdmin(ctx, authz.Manage)
			if err != nil {
				return nil, s.fail(err)
			}
			if !in.Body.Confirm {
				what := "Rolling back restarts the server."
				if in.Body.RestoreDatabase {
					what = "Restoring the pre-update database loses every change made since that update."
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", what+" Repeat the request with \"confirm\": true.")
			}
			st, err := s.updates.Request(ctx, "rollback", "", in.Body.RestoreDatabase, p.User.ID)
			if err != nil {
				return nil, updateProblem(err)
			}
			return &statusOut{st}, nil
		})
}
