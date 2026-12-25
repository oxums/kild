package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/inspector"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// The webhook inspector (D210, D275 to D278): capture rules on a service
// (config.capture) record requests through a listener in the core the
// router reaches by a managed rule; the Webhooks tab lists them, shows each
// with its answer, replays it and copies it as curl; capture URLs on Kild's
// own address store and forward requests. Live: capture.recorded,
// capture.dropped and capture_url.changed on env.<id>.

var captureProp = x{"x-kild-impact": "none", "type": "array", "title": "Webhook capture", "maxItems": 100,
	"description": "Paths whose requests are recorded on the Webhooks tab (D210). The request still reaches the service untouched.",
	"items": x{"type": "object", "required": []string{"path"}, "properties": x{
		"path":      x{"type": "string", "minLength": 1, "maxLength": 512, "pattern": `^/[^?#\s]*$`},
		"keepCount": x{"type": "integer", "minimum": 0, "maximum": 1_000_000},
		"keepAge":   x{"type": "integer", "minimum": 0, "maximum": 365 * 24 * 3_600_000},
	}},
	"x-ui": x{"hidden": true, "docs": docs + "#webhook-inspector"}}

func init() { serviceSchema = withProps(serviceSchema, map[string]any{"capture": captureProp}) }

// checkCaptureConfig refuses capture rules the inspector cannot run (checkConfig).
func (s *Server) checkCaptureConfig(k domain.ResourceKind, cfg map[string]any) error {
	raw, ok := cfg["capture"]
	if !ok || raw == nil {
		return nil
	}
	if k != domain.KindService {
		return fmt.Errorf("%w: config.capture: only services record webhooks", store.ErrInvalid)
	}
	var rs []inspector.CaptureRule
	if err := remarshal(raw, &rs); err != nil {
		return fmt.Errorf("%w: config.capture: %v. Write it as [{\"path\": \"/webhooks/*\"}]", store.ErrInvalid, err)
	}
	if errs := inspector.ValidateRules(rs, inspector.SetMaxRules.Get(s.cfg, config.Instance)); len(errs) > 0 {
		return fmt.Errorf("%w: %s", store.ErrInvalid, strings.Join(errs, "; "))
	}
	return nil
}

// registerInspector wires the inspector (after registerAnalytics: its file is in the project data files).
func (s *Server) registerInspector() {
	s.insp = inspector.New(inspector.Options{DB: s.an.db, Store: s.st, Sealer: s.st.Sealer(), Config: s.cfg, Log: s.log.With("area", "inspector"),
		Live: func(envID, kind, id string, data any) {
			s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicEnv(envID), kind, id, data))
		},
		Alert: func(project, title, body string) {
			go func() {
				_ = lazyNotify{s}.Send(context.Background(), notify.Notification{Event: "inspector.problem", Severity: notify.Warning, ProjectID: project, Title: title, Body: body,
					DedupKey: "inspector:" + project + ":" + title})
			}()
		},
		ServiceAddr: s.inspectorAddr,
	})
	edge.Captures = s.captureRoute
	s.registerInspectorAPI()
}

func (s *Server) startInspector(ctx context.Context) {
	if s.insp == nil {
		return
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.insp.Run(ctx) }()
}

// captureHandler is the capture URL endpoint when path is under it.
func (s *Server) captureHandler(path string) http.Handler {
	if s.insp == nil || !strings.HasPrefix(path, inspector.PathPrefix) {
		return nil
	}
	return s.insp
}

// captureRoute is edge.Captures: a route's capture rules and their target,
// the recording listener with the route's own endpoints behind it as backups.
func (s *Server) captureRoute(ctx context.Context, rt *ingressv1.HttpRoute, m deploy.RouteMeta, res *domain.Resource) ([]router.Rule, *ingressv1.RuleTarget) {
	rules := inspector.RulesOf(res)
	if res == nil || res.Kind != domain.KindService || len(rules) == 0 || !inspector.Flag.OnFor(s.cfg, m.ProjectID) {
		s.insp.Drop(rt.Id)
		return nil, nil
	}
	var live, draining []string
	for _, e := range rt.Endpoints {
		switch e.State {
		case ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_ACTIVATOR:
			live = append(live, e.Address)
		case ingressv1.EndpointState_ENDPOINT_STATE_DRAINING:
			draining = append(draining, e.Address)
		}
	}
	if len(live) == 0 {
		live = draining
	}
	// The activator's bind address: routers reach the core's listeners there (deploy.sleep.activator_bind).
	bind, _ := s.cfg.Resolve("deploy.sleep.activator_bind", config.Instance).Value.(string)
	addr, err := s.insp.Route(rt.Id, bind, inspector.Target{Project: m.ProjectID, Env: m.EnvironmentID, Service: rt.ResourceId, Name: res.Name, Rules: rules, Endpoints: live})
	if err != nil {
		s.log.Warn("webhook capture left out: requests go straight to the service", "resource", rt.ResourceId, "err", err)
		return nil, nil
	}
	t := &ingressv1.RuleTarget{Endpoints: []*ingressv1.Endpoint{{Address: addr, State: ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, Weight: 1}}}
	for _, e := range rt.Endpoints { // behind it: the service itself, tried when the core cannot be reached
		t.Endpoints = append(t.Endpoints, &ingressv1.Endpoint{Address: e.Address, State: ingressv1.EndpointState_ENDPOINT_STATE_DRAINING, Weight: 1,
			DeploymentId: e.DeploymentId, Replica: e.Replica})
	}
	return inspector.RouterRules(rules), t
}

// inspectorAddr is a service's private address, for replays and forwards.
func (s *Server) inspectorAddr(ctx context.Context, envID, resID string) (string, error) {
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return "", err
	}
	r := doc.Resources[resID]
	if r == nil || r.Kind != domain.KindService {
		return "", fmt.Errorf("the service %s is no longer in this environment; pick another target", resID)
	}
	addr, err := s.deploy.Address(ctx, envID, resID, vars.HTTPPort(r, deploy.DefaultPort(s.cfg, "", envID)))
	if errors.Is(err, deploy.ErrNotServing) {
		return "", fmt.Errorf("%s is not running: deploy it, or resume it if it was paused", r.Name)
	}
	if err != nil {
		return "", fmt.Errorf("%s cannot be reached: %w", r.Name, err)
	}
	return addr, nil
}

// CaptureList is the Webhooks tab of a service in one answer.
type CaptureList struct {
	inspector.CapturePage
	Rules    []inspector.CaptureRule `json:"rules" doc:"The applied config.capture."`
	Enabled  bool                    `json:"enabled" doc:"flags.inspector for this project."`
	BodyMax  int                     `json:"bodyMax" doc:"inspector.body.max_bytes here."`
	CanEdit  bool                    `json:"canEdit" doc:"The caller may reveal masked values and delete recordings."`
	CanSend  bool                    `json:"canSend" doc:"The caller may replay (Deploy)."`
	MaxHops  int                     `json:"maxHops"`
	Redacted []string                `json:"redacted" doc:"The masked header names (inspector.redact.headers)."`
}

// CaptureURLView is a capture URL as shown.
type CaptureURLView struct {
	ID        string                           `json:"id"`
	Name      string                           `json:"name"`
	Address   string                           `json:"address" doc:"Where to point the sender; masked for callers without Edit."`
	Masked    bool                             `json:"masked"`
	Targets   []inspector.CaptureForwardTarget `json:"targets"`
	Status    int                              `json:"status" doc:"The status the capture URL answers with."`
	KeepCount int                              `json:"keepCount,omitempty"`
	KeepAge   int64                            `json:"keepAge,omitempty"`
	CreatedAt time.Time                        `json:"createdAt"`
	RotatedAt time.Time                        `json:"rotatedAt,omitzero"`
	Warning   string                           `json:"warning,omitempty"`
}

// CaptureURLInput creates or changes a capture URL.
type CaptureURLInput struct {
	Name          string                           `json:"name,omitempty" maxLength:"100"`
	Targets       []inspector.CaptureForwardTarget `json:"targets,omitempty" maxItems:"10" doc:"Where each request is forwarded, with retries (inspector.forward.attempts). Empty: only recorded."`
	Status        int                              `json:"status,omitempty" minimum:"0" maximum:"599" doc:"The answer's status; 0: 200."`
	KeepCount     int                              `json:"keepCount,omitempty" minimum:"0" maximum:"1000000"`
	KeepAge       int64                            `json:"keepAge,omitempty" minimum:"0" doc:"Milliseconds; 0: inspector.keep.age."`
	ConfirmDelete bool                             `json:"confirmDelete,omitempty" doc:"Required when a lower keepCount deletes stored requests: the answer says how many (428)."`
}

// CaptureReplayInput is where a replay goes and what it does with signatures.
type CaptureReplayInput struct {
	Target      string `json:"target" enum:"service,environment,url" doc:"service: the recording's own service (or service); environment: the service of the same name in environment; url: any address, through the outbound guard."`
	Service     string `json:"service,omitempty" doc:"target service: another service of the same environment (its id)."`
	Environment string `json:"environment,omitempty" doc:"target environment: the environment to send to (needs Deploy there)."`
	URL         string `json:"url,omitempty" doc:"target url: the base address; the recording's path and query are added."`
	Signatures  string `json:"signatures,omitempty" enum:"strip,keep,resign," doc:"strip (default): signature and credential headers are left out; keep: sent as recorded (needs Edit, the reveal permission); resign: signed again with secret."`
	Scheme      string `json:"scheme,omitempty" enum:"stripe,github,slack,standard," doc:"resign: the provider's scheme."`
	Secret      string `json:"secret,omitempty" doc:"resign: the endpoint's signing secret; used for this replay only, never stored or logged."`
}

// CaptureCleared says how many recordings a clear deleted.
type CaptureCleared struct {
	Deleted int64 `json:"deleted"`
}

// CaptureCurl is a recording as a curl command.
type CaptureCurl struct {
	Command string `json:"command"`
}

// inspectorEnv authorises the caller on an environment and checks the flag.
func (s *Server) inspectorEnv(ctx context.Context, p *auth.Principal, act authz.Action, envID string) (*domain.Environment, *domain.Project, error) {
	e, pr, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, err
	}
	if !inspector.Flag.OnFor(s.cfg, pr.ID) {
		return nil, nil, problem(http.StatusForbidden, "feature_off", "The webhook inspector is off", "Turn it on: kild config set flags.inspector true (instance or project).")
	}
	return e, pr, nil
}

func (s *Server) can(ctx context.Context, p *auth.Principal, act authz.Action, envID string) bool {
	_, _, err := s.Authz.Env(ctx, p, act, envID)
	return err == nil
}

func (s *Server) failInspector(err error) error {
	var blocked *outbound.BlockedError
	switch {
	case errors.Is(err, inspector.ErrNotFound):
		return problem(http.StatusNotFound, "capture_not_found", "Recording not found", "It was deleted or aged out (inspector.keep.count, inspector.keep.age). Refresh the list.")
	case errors.Is(err, inspector.ErrURLNotFound):
		return problem(http.StatusNotFound, "capture_url_not_found", "Capture URL not found", "It was deleted. Refresh the list.")
	case errors.Is(err, inspector.ErrRateLimited):
		return huma.ErrorWithHeaders(problem(http.StatusTooManyRequests, "rate_limited", "Too many replays", err.Error()), http.Header{"Retry-After": {"60"}})
	case errors.Is(err, inspector.ErrTruncated), errors.Is(err, inspector.ErrLoop):
		return problem(http.StatusConflict, "not_replayable", "This recording cannot be replayed", err.Error())
	case errors.As(err, &blocked):
		return problem(http.StatusBadRequest, "blocked_address", "That address is not allowed", blocked.Error())
	}
	return s.fail(err)
}

func (s *Server) registerInspectorAPI() {
	tags := []string{"Webhook inspector"}

	type captureListIn struct {
		ID     string `path:"id" doc:"Service (resource) id."`
		Before string `query:"before" doc:"The last id of the previous page."`
		Limit  int    `query:"limit" minimum:"0" maximum:"200" doc:"0: 50."`
		Method string `query:"method"`
		Status string `query:"status" enum:"2xx,3xx,4xx,5xx,failed," doc:"failed: Kild could not reach the service, the client left, or a loop was stopped."`
		Q      string `query:"q" doc:"Part of the path."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-service-captures", Method: http.MethodGet, Path: "/v1/services/{id}/captures", Tags: tags,
		Summary: "A service's recorded requests, newest first", Description: "Keyset pages: pass next as before. Recording is set with config.capture on the service."},
		func(ctx context.Context, in *captureListIn) (*struct{ Body CaptureList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if r.Kind != domain.KindService {
				return nil, problem(http.StatusBadRequest, "not_service", "Not a service", r.Name+" is a "+string(r.Kind)+"; only services record webhooks. Capture URLs (the environment's Webhooks page) work for anything.")
			}
			page, err := s.insp.List(ctx, pr.ID, e.ID, inspector.ListQuery{Service: in.ID, Before: in.Before, Limit: in.Limit, Method: in.Method, Status: in.Status, Search: in.Q})
			if err != nil {
				return nil, s.failInspector(err)
			}
			ch := inspector.Chain(pr.ID, e.ID)
			red := inspector.RedactionFor(s.cfg, ch)
			out := CaptureList{CapturePage: page, Rules: inspector.RulesOf(r), Enabled: inspector.Flag.OnFor(s.cfg, pr.ID), BodyMax: inspector.SetBodyMax.Get(s.cfg, ch),
				CanEdit: s.can(ctx, p, authz.Edit, e.ID), CanSend: s.can(ctx, p, authz.Deploy, e.ID), MaxHops: inspector.SetMaxHops.Get(s.cfg, config.Instance), Redacted: []string{}}
			for h := range red.Headers {
				out.Redacted = append(out.Redacted, h)
			}
			if out.Rules == nil {
				out.Rules = []inspector.CaptureRule{}
			}
			return &struct{ Body CaptureList }{out}, nil
		})

	type captureOneIn struct {
		ID      string `path:"id" doc:"Environment id."`
		Capture string `path:"capture" doc:"Recording id."`
		Reveal  bool   `query:"reveal" doc:"Show masked headers and query values (needs Edit on the environment). Audited."`
		Raw     bool   `query:"raw" doc:"Also send the request body as stored (base64), for a replay from your machine."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-capture", Method: http.MethodGet, Path: "/v1/environments/{id}/captures/{capture}", Tags: tags,
		Summary: "One recorded request with its answer", Description: "Bodies are decoded (gzip, deflate, zstd) and split (multipart) for display; binary ones are base64."},
		func(ctx context.Context, in *captureOneIn) (*struct{ Body inspector.CaptureDetail }, error) {
			d, err := s.captureDetail(ctx, in.ID, in.Capture, in.Reveal, in.Raw)
			if err != nil {
				return nil, err
			}
			return &struct{ Body inspector.CaptureDetail }{*d}, nil
		})

	type captureCurlIn struct {
		ID      string `path:"id"`
		Capture string `path:"capture"`
		Reveal  bool   `query:"reveal" doc:"Put masked values in the command (needs Edit). Audited."`
		Base    string `query:"base" doc:"The address to call; empty: https:// and the host the request came on."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-capture-curl", Method: http.MethodGet, Path: "/v1/environments/{id}/captures/{capture}/curl", Tags: tags,
		Summary: "A recorded request as a curl command", Description: "Masked values stay masked unless reveal is set by a caller who may see them."},
		func(ctx context.Context, in *captureCurlIn) (*struct{ Body CaptureCurl }, error) {
			d, err := s.captureDetail(ctx, in.ID, in.Capture, in.Reveal, false)
			if err != nil {
				return nil, err
			}
			base := in.Base
			if base == "" {
				base = "https://" + d.Host
			}
			return &struct{ Body CaptureCurl }{CaptureCurl{Command: inspector.Curl(*d, base)}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-capture", Method: http.MethodDelete, Path: "/v1/environments/{id}/captures/{capture}", Tags: tags,
		Summary: "Delete one recorded request", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *captureOneIn) (*struct{}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.insp.Delete(ctx, pr.ID, e.ID, in.Capture); err != nil {
				return nil, s.failInspector(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.capture_deleted", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"capture": in.Capture}})
			return nil, nil
		})

	type captureClearIn struct {
		ID string `path:"id" doc:"Service (resource) id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "clear-service-captures", Method: http.MethodPost, Path: "/v1/services/{id}/captures/clear", Tags: tags,
		Summary: "Delete every recorded request of a service"},
		func(ctx context.Context, in *captureClearIn) (*struct{ Body CaptureCleared }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.insp.Clear(ctx, pr.ID, e.ID, in.ID, "")
			if err != nil {
				return nil, s.failInspector(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.captures_cleared", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]int64{"deleted": n}})
			return &struct{ Body CaptureCleared }{CaptureCleared{Deleted: n}}, nil
		})

	type captureReplayIn struct {
		ID      string `path:"id" doc:"Environment id."`
		Capture string `path:"capture" doc:"Recording id."`
		Body    CaptureReplayInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "replay-capture", Method: http.MethodPost, Path: "/v1/environments/{id}/captures/{capture}/replay", Tags: tags,
		Summary: "Send a recorded request again",
		Description: "Needs Deploy where it goes. Send an Idempotency-Key so pressing twice delivers once. The replay is recorded next to the original (replayOf). " +
			"Signature and credential headers are left out unless signatures is keep (needs Edit) or resign. Rate-limited per user (inspector.replay.per_minute) and audited."},
		func(ctx context.Context, in *captureReplayIn) (*struct{ Body inspector.CaptureDetail }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			if b.Signatures == inspector.SigKeep && !s.can(ctx, p, authz.Edit, e.ID) {
				return nil, problem(http.StatusForbidden, "forbidden", "Keeping signatures needs Edit", "The original signature and credential headers are secrets only people who can edit this environment may send. Strip them (the default) or sign again with the secret.")
			}
			rec, err := s.insp.Get(ctx, pr.ID, e.ID, in.Capture)
			if err != nil {
				return nil, s.failInspector(err)
			}
			var t inspector.ReplayTarget
			switch b.Target {
			case "service", "":
				t.Env, t.Service = e.ID, rec.Service
				if b.Service != "" {
					t.Service = b.Service
				}
				if t.Service == "" {
					return nil, problem(http.StatusBadRequest, "no_service", "Pick a target", "This recording came on a capture URL, not a service: choose a service (service) or an address (url).")
				}
				t.Label = s.serviceName(ctx, e.ID, t.Service)
			case "environment":
				other, _, err := s.Authz.Env(ctx, p, authz.Deploy, b.Environment)
				if err != nil {
					return nil, s.fail(err)
				}
				name := s.serviceName(ctx, e.ID, rec.Service)
				id, err := s.serviceByName(ctx, other.ID, name)
				if err != nil {
					return nil, s.fail(err)
				}
				t.Env, t.Service, t.Label = other.ID, id, other.Name+" / "+name
			case "url":
				u, err := outbound.CheckURL(b.URL, true)
				if err != nil {
					return nil, problem(http.StatusBadRequest, "bad_url", "Not an address Kild can send to", err.Error())
				}
				t.URL, t.Label = strings.TrimRight(u.String(), "/"), u.Host
			}
			rep, err := s.insp.Replay(ctx, rec, t, inspector.ReplayOptions{Signatures: b.Signatures, Scheme: b.Scheme, Secret: b.Secret, User: p.User.ID})
			if err != nil {
				return nil, s.failInspector(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.replayed", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Meta: map[string]any{"capture": rec.ID, "replay": rep.ID, "target": t.Label, "signatures": orDefault(b.Signatures, inspector.SigStrip), "status": rep.Status}})
			ch := inspector.Chain(pr.ID, e.ID)
			return &struct{ Body inspector.CaptureDetail }{rep.View(inspector.RedactionFor(s.cfg, ch), false, false, time.Now())}, nil
		})

	s.registerCaptureURLAPI(tags)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (s *Server) serviceName(ctx context.Context, envID, id string) string {
	if doc, _, err := s.index.state(ctx, envID); err == nil && doc.Resources[id] != nil {
		return doc.Resources[id].Name
	}
	return id
}

// serviceByName finds a service of an environment by name (a replay to another environment).
func (s *Server) serviceByName(ctx context.Context, envID, name string) (string, error) {
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return "", err
	}
	for id, r := range doc.Resources {
		if r.Kind == domain.KindService && r.Name == name {
			return id, nil
		}
	}
	return "", problem(http.StatusNotFound, "no_service", "No such service there", "That environment has no service named "+name+"; deploy it there first, or replay to an address.")
}

// captureDetail reads a recording the caller may see, revealed only with Edit (audited).
func (s *Server) captureDetail(ctx context.Context, envID, id string, reveal, raw bool) (*inspector.CaptureDetail, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	e, pr, err := s.inspectorEnv(ctx, p, authz.Read, envID)
	if err != nil {
		return nil, s.fail(err)
	}
	if reveal && !s.can(ctx, p, authz.Edit, e.ID) {
		return nil, problem(http.StatusForbidden, "forbidden", "Revealing needs Edit", "Masked headers and query values (inspector.redact.*) are shown only to people who can edit this environment. Ask one of them, or read the recording masked.")
	}
	rec, err := s.insp.Get(ctx, pr.ID, e.ID, id)
	if err != nil {
		return nil, s.failInspector(err)
	}
	if reveal {
		_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.revealed", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
			WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"capture": id}})
	}
	d := rec.View(inspector.RedactionFor(s.cfg, inspector.Chain(pr.ID, e.ID)), reveal, raw, time.Now())
	if strings.HasPrefix(rec.Source, "url:") {
		if d.Forwards, err = s.insp.Forwards(ctx, pr.ID, id); err != nil {
			return nil, s.failInspector(err)
		}
	}
	return &d, nil
}

func (s *Server) captureURLView(ctx context.Context, u *inspector.CaptureURL, token string, show bool) CaptureURLView {
	v := CaptureURLView{ID: u.ID, Name: u.Name, Targets: u.Targets, Status: u.Status, KeepCount: u.KeepCount, KeepAge: u.KeepAge, CreatedAt: u.CreatedAt, RotatedAt: u.RotatedAt}
	if v.Status == 0 {
		v.Status = http.StatusOK
	}
	if v.Targets == nil {
		v.Targets = []inspector.CaptureForwardTarget{}
	}
	base := strings.TrimRight(s.publicURL(), "/")
	if base == "" {
		v.Warning = "server.public_url is not set, so this address has no host: senders outside cannot reach it. Set it (kild config set server.public_url https://kild.example.com)."
	}
	if !show {
		v.Address, v.Masked = base+inspector.PathPrefix+"••••••••", true
		return v
	}
	if token == "" {
		var err error
		if token, err = s.insp.OpenToken(ctx, u); err != nil {
			v.Address, v.Masked, v.Warning = base+inspector.PathPrefix+"••••••••", true, "The address could not be opened ("+err.Error()+"); rotate it to get a new one."
			return v
		}
	}
	v.Address = base + inspector.PathPrefix + token
	return v
}

func (s *Server) registerCaptureURLAPI(tags []string) {
	type urlsIn struct {
		ID string `path:"id" doc:"Environment id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-capture-urls", Method: http.MethodGet, Path: "/v1/environments/{id}/capture-urls", Tags: tags,
		Summary: "An environment's capture URLs", Description: "Addresses are masked for callers without Edit."},
		func(ctx context.Context, in *urlsIn) (*struct{ Body []CaptureURLView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, _, err := s.inspectorEnv(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			us, err := s.insp.ListURLs(ctx, e.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			show := s.can(ctx, p, authz.Edit, e.ID)
			out := make([]CaptureURLView, 0, len(us))
			for i := range us {
				out = append(out, s.captureURLView(ctx, &us[i], "", show))
			}
			return &struct{ Body []CaptureURLView }{out}, nil
		})

	type urlCreateIn struct {
		ID   string `path:"id" doc:"Environment id."`
		Body CaptureURLInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-capture-url", Method: http.MethodPost, Path: "/v1/environments/{id}/capture-urls", Tags: tags,
		Summary: "Create a capture URL", DefaultStatus: http.StatusCreated,
		Description: "An unguessable address on Kild's own URL that records every request and forwards it to targets with retries. At most inspector.capture_urls.max per environment."},
		func(ctx context.Context, in *urlCreateIn) (*struct{ Body CaptureURLView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.checkForwardServices(ctx, e.ID, in.Body.Targets); err != nil {
				return nil, err
			}
			u := &inspector.CaptureURL{Env: e.ID, Project: pr.ID, Name: in.Body.Name, Targets: in.Body.Targets, Status: in.Body.Status,
				KeepCount: in.Body.KeepCount, KeepAge: in.Body.KeepAge, CreatedBy: p.User.ID}
			token, err := s.insp.SaveURL(ctx, u, false)
			if err != nil {
				return nil, s.failURL(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.capture_url_created", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"url": u.ID, "name": u.Name, "targets": len(u.Targets)}})
			return &struct{ Body CaptureURLView }{s.captureURLView(ctx, u, token, true)}, nil
		})

	type urlOneIn struct {
		ID  string `path:"id" doc:"Environment id."`
		URL string `path:"url" doc:"Capture URL id."`
	}
	type urlPatchIn struct {
		ID   string `path:"id" doc:"Environment id."`
		URL  string `path:"url" doc:"Capture URL id."`
		Body CaptureURLInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-capture-url", Method: http.MethodPut, Path: "/v1/environments/{id}/capture-urls/{url}", Tags: tags,
		Summary: "Change a capture URL's name, targets, answer and retention", Description: "The address stays the same; rotate changes it."},
		func(ctx context.Context, in *urlPatchIn) (*struct{ Body CaptureURLView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.insp.GetURL(ctx, e.ID, in.URL)
			if err != nil {
				return nil, s.failInspector(err)
			}
			if err := s.checkForwardServices(ctx, e.ID, in.Body.Targets); err != nil {
				return nil, err
			}
			was := *u
			if !in.Body.ConfirmDelete {
				ls, err := s.insp.LessURL(ctx, &was, in.Body.KeepCount, false)
				if err := s.askDeletes(ctx, ls, err, `"confirmDelete": true`); err != nil {
					return nil, err
				}
			}
			u.Name, u.Targets, u.Status, u.KeepCount, u.KeepAge = in.Body.Name, in.Body.Targets, in.Body.Status, in.Body.KeepCount, in.Body.KeepAge
			if _, err := s.insp.SaveURL(ctx, u, false); err != nil {
				return nil, s.failURL(err)
			}
			if _, err := s.insp.LessURL(ctx, &was, u.KeepCount, true); err != nil {
				s.log.Warn("stored requests over the new number stay until they reach their age", "url", u.ID, "err", err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.capture_url_changed", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]any{"url": u.ID, "targets": len(u.Targets)}})
			return &struct{ Body CaptureURLView }{s.captureURLView(ctx, u, "", true)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "rotate-capture-url", Method: http.MethodPost, Path: "/v1/environments/{id}/capture-urls/{url}/rotate", Tags: tags,
		Summary: "Give a capture URL a new address", Description: "The old address answers 404 at once. Point the sender at the new one."},
		func(ctx context.Context, in *urlOneIn) (*struct{ Body CaptureURLView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			u, err := s.insp.GetURL(ctx, e.ID, in.URL)
			if err != nil {
				return nil, s.failInspector(err)
			}
			token, err := s.insp.SaveURL(ctx, u, true)
			if err != nil {
				return nil, s.failURL(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.capture_url_rotated", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"url": u.ID}})
			return &struct{ Body CaptureURLView }{s.captureURLView(ctx, u, token, true)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "delete-capture-url", Method: http.MethodDelete, Path: "/v1/environments/{id}/capture-urls/{url}", Tags: tags,
		Summary: "Delete a capture URL and its recordings", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *urlOneIn) (*struct{}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.insp.DeleteURL(ctx, e.ID, in.URL); err != nil {
				return nil, s.failInspector(err)
			}
			_ = audit.Record(ctx, s.st, audit.Entry{Action: "inspector.capture_url_deleted", TargetKind: "environment", TargetID: e.ID, TargetName: e.Name,
				WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: map[string]string{"url": in.URL}})
			return nil, nil
		})

	type urlCapturesIn struct {
		ID     string `path:"id" doc:"Environment id."`
		URL    string `path:"url" doc:"Capture URL id."`
		Before string `query:"before"`
		Limit  int    `query:"limit" minimum:"0" maximum:"200"`
		Method string `query:"method"`
		Status string `query:"status" enum:"2xx,3xx,4xx,5xx,failed,"`
		Q      string `query:"q"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-capture-url-captures", Method: http.MethodGet, Path: "/v1/environments/{id}/capture-urls/{url}/captures", Tags: tags,
		Summary: "A capture URL's recorded requests, newest first"},
		func(ctx context.Context, in *urlCapturesIn) (*struct{ Body inspector.CapturePage }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, err
			}
			e, pr, err := s.inspectorEnv(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.insp.GetURL(ctx, e.ID, in.URL); err != nil {
				return nil, s.failInspector(err)
			}
			page, err := s.insp.List(ctx, pr.ID, e.ID, inspector.ListQuery{Source: inspector.URLSource(in.URL), Before: in.Before, Limit: in.Limit, Method: in.Method, Status: in.Status, Search: in.Q})
			if err != nil {
				return nil, s.failInspector(err)
			}
			return &struct{ Body inspector.CapturePage }{page}, nil
		})
}

// checkForwardServices refuses forward targets naming a service the environment does not have.
func (s *Server) checkForwardServices(ctx context.Context, envID string, ts []inspector.CaptureForwardTarget) error {
	doc, _, err := s.index.state(ctx, envID)
	if err != nil {
		return s.fail(err)
	}
	for i, t := range ts {
		if t.Service == "" {
			continue
		}
		if r := doc.Resources[t.Service]; r == nil || r.Kind != domain.KindService {
			return problem(http.StatusBadRequest, "bad_target", "Unknown service", fmt.Sprintf("targets.%d.service: %s is not a service of this environment; pick one from the list.", i, t.Service))
		}
	}
	return nil
}

func (s *Server) failURL(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return problem(http.StatusConflict, "too_many_capture_urls", "Too many capture URLs", err.Error())
	}
	return s.failInspector(err)
}
