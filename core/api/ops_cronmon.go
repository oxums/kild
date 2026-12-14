package api

// Cron monitoring (P2b, runops; docs/17 "Cron monitoring"): monitors of kind
// "cron" (core/monitors) checked by core/cronmon. This file wires cronmon to
// the deploy engine, and adds the heartbeat ping URL, a cron monitor's
// status and run history, and the monitors watching a cron service.
// Live: cronmon.ping on project.<id> (plus the monitors' own events).

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/cronmon"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
)

// runopsState is the runops agent's server state (cron monitoring, memory).
type runopsState struct {
	cron *cronmon.Service
	over overState // replicas over their soft memory limit (ops_memory.go)
}

// cronSource reads Kild cron services for cronmon.
type cronSource struct{ s *Server }

func (c cronSource) CronJob(ctx context.Context, serviceID string) (string, string, time.Duration, error) {
	envID, err := c.s.index.env(ctx, serviceID)
	if err != nil {
		return "", "", 0, errors.New("the watched service " + serviceID + " no longer exists; delete this monitor or point it at another cron service")
	}
	e, err := c.s.st.GetEnvironment(ctx, envID)
	if err != nil {
		return "", "", 0, err
	}
	expr, timeout, err := c.s.deploy.CronJob(ctx, e.ProjectID, envID, serviceID)
	if err != nil {
		return "", "", 0, err
	}
	return envID, expr, timeout, nil
}

func (c cronSource) CronRuns(ctx context.Context, projectID, envID, serviceID string) ([]cronmon.Run, error) {
	runs, err := c.s.deploy.CronHistory(ctx, projectID, envID, serviceID)
	if err != nil {
		return nil, err
	}
	out := make([]cronmon.Run, len(runs))
	for i, r := range runs {
		sched := r.ScheduledAt
		out[i] = cronmon.Run{ID: r.ID, Trigger: r.Trigger, ScheduledAt: &sched, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
			Status: r.Status, ExitCode: r.ExitCode, DurationMs: r.DurationMs, Message: r.Message, Output: strings.Join(r.Output, "\n")}
	}
	return out, nil
}

func (s *Server) initRunops() {
	s.runops = &runopsState{}
	if s.jobs != nil {
		s.jobs.Handle(deploy.JobLiveFiles, s.deploy.LiveFilesJob) // live reload of file mounts (deploy/sharedfiles.go)
	}
	if s.obs2 == nil || s.obs2.monitors == nil {
		return
	}
	s.runops.cron = &cronmon.Service{Records: s.st, Monitors: s.obs2.monitors, Source: cronSource{s}, Config: s.cfg, Logger: s.log.With("area", "cronmon"),
		Publish: func(ctx context.Context, evs ...domain.Event) error { return s.bus.Publish(ctx, evs...) }}
	s.obs2.monitors.Cron = s.runops.cron
}

func (s *Server) startRunops(ctx context.Context) {
	if s.runops == nil {
		return
	}
	if s.runops.cron != nil {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.runops.cron.Start(ctx) }()
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.deploy.PressureLoop(ctx) }()
}

// CronMonitorView is a cron monitor's job status and run history.
type CronMonitorView struct {
	Monitor *monitors.Monitor `json:"monitor"`
	Status  cronmon.Status    `json:"status"`
	Runs    []cronmon.Run     `json:"runs" doc:"Newest first, with what monitoring found wrong with each."`
	PingURL string            `json:"pingUrl,omitempty" doc:"heartbeat: the path to call (append /start, /fail, /log or /<exit status>); prefix it with this server's address."`
	Error   string            `json:"error,omitempty" doc:"Why the job could not be read (the monitor keeps its state)."`
}

func pingPath(m *monitors.Monitor) string {
	if m.Cron == nil || m.Cron.Source != "heartbeat" {
		return ""
	}
	return "/v1/ping/" + m.ID + "/" + m.Cron.PingToken
}

func (s *Server) cronView(ctx context.Context, m *monitors.Monitor) CronMonitorView {
	v := CronMonitorView{Monitor: m, Runs: []cronmon.Run{}, PingURL: pingPath(m)}
	st, runs, err := s.runops.cron.History(ctx, m)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.Status, v.Runs = st, runs
	return v
}

func (s *Server) registerRunops() {
	if s.runops == nil || s.runops.cron == nil {
		return
	}
	s.registerMemory()
	tags := []string{"Cron monitoring"}
	type oneIn struct {
		ID        string `path:"id" doc:"Project id."`
		MonitorID string `path:"monitorId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-cron-monitor", Method: http.MethodGet, Path: "/v1/projects/{id}/monitors/{monitorId}/cron", Tags: tags,
		Summary: "A cron monitor's job status and run history",
		Description: "The watched job's status now (new, up, running, late or down with the problem) and its recent runs, each marked late, failed, overrun, unusual or missed. " +
			"Create cron monitors with create-monitor, kind cron."},
		func(ctx context.Context, in *oneIn) (*struct{ Body CronMonitorView }, error) {
			_, m, err := s.monitorIn(ctx, authz.Read, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			if m.Kind != "cron" || m.Cron == nil {
				return nil, s.fail(problem(422, "not_cron", "Not a cron monitor", "monitor "+m.Name+" is a "+m.Kind+" monitor; only cron monitors have runs"))
			}
			return &struct{ Body CronMonitorView }{s.cronView(ctx, m)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-cron-ping-url", Method: http.MethodPost, Path: "/v1/projects/{id}/monitors/{monitorId}/cron/rotate", Tags: tags,
		Summary: "Give a heartbeat monitor a new ping URL", Description: "The old URL stops working at once: update every job that calls it. Use this when the URL leaked."},
		func(ctx context.Context, in *oneIn) (*struct{ Body CronMonitorView }, error) {
			_, m, err := s.monitorIn(ctx, authz.Edit, in.ID, in.MonitorID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.obs2.monitors.RotatePingToken(ctx, m); err != nil {
				return nil, s.fail(err)
			}
			s.auditObs(ctx, "monitor.ping_url_rotated", "monitor", m.ID, m.Name, in.ID, nil)
			return &struct{ Body CronMonitorView }{s.cronView(ctx, m)}, nil
		})

	type listOut struct {
		Body struct {
			Items []CronMonitorView `json:"items"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-cron-monitors", Method: http.MethodGet, Path: "/v1/resources/{id}/cron/monitors", Tags: tags,
		Summary: "Cron monitors watching a cron service", Description: "Each with the job's status and runs as the monitor sees them. Empty: the service is not monitored yet."},
		func(ctx context.Context, in *resourceIn) (*listOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			_, pr, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			ms, err := s.obs2.monitors.List(ctx, pr.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &listOut{}
			out.Body.Items = []CronMonitorView{}
			for _, m := range ms {
				if m.Kind == "cron" && m.Cron != nil && m.Cron.Source == "service" && m.ServiceID == in.ID {
					out.Body.Items = append(out.Body.Items, s.cronView(ctx, m))
				}
			}
			return out, nil
		})

	// Heartbeat pings: no login, the token in the path is the credential (Healthchecks.io's ping API).
	ptags := []string{"Cron monitoring: pings"}
	type pingOut struct {
		Body struct {
			OK   bool   `json:"ok"`
			Kind string `json:"kind"`
		}
	}
	answer := func(ctx context.Context, monitorID, token, sig, rid string, body []byte, source string) (*pingOut, error) {
		p, err := s.runops.cron.Ping(ctx, monitorID, token, sig, rid, string(body), source)
		switch {
		case errors.Is(err, cronmon.ErrBadToken):
			return nil, problem(http.StatusNotFound, "not_found", "Unknown ping URL", "No heartbeat monitor has this ping URL. Copy it again from the monitor (Monitors → the cron monitor → Ping URL); it changes when someone rotates it.")
		case errors.Is(err, cronmon.ErrRateLimited):
			return nil, problem(http.StatusTooManyRequests, "rate_limited", "Too many pings", "This monitor got more pings this minute than cronmon.ping.max_per_minute allows; this one was not stored. Ping once per run (start and end), or raise the setting.")
		case err != nil && strings.Contains(err.Error(), "is not a ping signal"):
			return nil, problem(http.StatusBadRequest, "bad_signal", "Not a ping signal", err.Error())
		case err != nil:
			return nil, s.fail(err)
		}
		out := &pingOut{}
		out.Body.OK, out.Body.Kind = true, p.Kind
		return out, nil
	}
	desc := "Report a run of a job to its heartbeat cron monitor. No login: the token in the URL is the credential. " +
		"Call /start when the job begins and the plain URL (or /0) when it ends fine, /fail or /<exit status> when it fails; the time between them is the run's duration. " +
		"A POST body (up to cronmon.ping.max_body) is kept as the run's output. Example: curl -fsS -m 10 --retry 5 https://kild.example.com/v1/ping/<monitor>/<token>"
	huma.Register(s.api, huma.Operation{OperationID: "ping-cron-monitor", Method: http.MethodPost, Path: "/v1/ping/{monitorId}/{token}", Tags: ptags, Summary: "Ping: the run succeeded", Description: desc},
		func(ctx context.Context, in *cronPingIn) (*pingOut, error) {
			return answer(ctx, in.MonitorID, in.Token, "", in.RunID, in.body, in.source)
		})
	huma.Register(s.api, huma.Operation{OperationID: "ping-cron-monitor-signal", Method: http.MethodPost, Path: "/v1/ping/{monitorId}/{token}/{signal}", Tags: ptags, Summary: "Ping: start, fail, log or an exit status", Description: desc},
		func(ctx context.Context, in *cronPingSigIn) (*pingOut, error) {
			return answer(ctx, in.MonitorID, in.Token, in.Signal, in.RunID, in.body, in.source)
		})
	huma.Register(s.api, huma.Operation{OperationID: "ping-cron-monitor-get", Method: http.MethodGet, Path: "/v1/ping/{monitorId}/{token}", Tags: ptags, Summary: "Ping (GET): the run succeeded", Description: desc},
		func(ctx context.Context, in *cronPingIn) (*pingOut, error) {
			return answer(ctx, in.MonitorID, in.Token, "", in.RunID, nil, in.source)
		})
	huma.Register(s.api, huma.Operation{OperationID: "ping-cron-monitor-signal-get", Method: http.MethodGet, Path: "/v1/ping/{monitorId}/{token}/{signal}", Tags: ptags, Summary: "Ping (GET): start, fail, log or an exit status", Description: desc},
		func(ctx context.Context, in *cronPingSigIn) (*pingOut, error) {
			return answer(ctx, in.MonitorID, in.Token, in.Signal, in.RunID, nil, in.source)
		})
}

// Ping inputs keep their fields flat: Huma reads no path parameters from an embedded struct.
type cronPingIn struct {
	MonitorID string `path:"monitorId"`
	Token     string `path:"token" doc:"The monitor's ping token."`
	RunID     string `query:"rid" doc:"Optional run id (up to 64 characters) to pair start and end pings of runs that overlap."`
	source    string
	body      []byte // POST only; read in Resolve because Huma makes a RawBody field required
}

type cronPingSigIn struct {
	MonitorID string `path:"monitorId"`
	Token     string `path:"token" doc:"The monitor's ping token."`
	Signal    string `path:"signal" doc:"start, fail, log, success, or an exit status 0-255 (0 is success)."`
	RunID     string `query:"rid" doc:"Optional run id (up to 64 characters) to pair start and end pings of runs that overlap."`
	source    string
	body      []byte
}

func (p *cronPingIn) Resolve(ctx huma.Context) []error {
	p.source, p.body = ctx.RemoteAddr(), nil
	return readPingBody(ctx, &p.body)
}

func (p *cronPingSigIn) Resolve(ctx huma.Context) []error {
	p.source, p.body = ctx.RemoteAddr(), nil
	return readPingBody(ctx, &p.body)
}

// readPingBody reads an optional POST body (bounded by api.request.max_body;
// Ping keeps the last cronmon.ping.max_body).
func readPingBody(ctx huma.Context, into *[]byte) []error {
	if r := ctx.BodyReader(); r != nil && ctx.Method() == http.MethodPost {
		b, err := io.ReadAll(r)
		if err != nil {
			return []error{&huma.ErrorDetail{Location: "body", Message: "could not read the ping body (" + err.Error() + "); send at most api.request.max_body bytes"}}
		}
		*into = b
	}
	return nil
}

// deployDiff is what a deploy of b after a redeploys or reloads: the changed
// resources plus every service mounting a changed shared file (P2b).
func deployDiff(a, b *domain.Document) domain.DocumentDiff { return deploy.DeployDiff(a, b) }
