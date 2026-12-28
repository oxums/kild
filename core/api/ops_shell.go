package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/sshgw"
	"github.com/lu2000luk/kild/core/terminal"
)

// accessP2 is the web terminal, the file browser and the SSH gateway's
// shared state (P2 "access": ops_shell.go, ops_fs.go, ops_shell_bulk.go).
type accessP2 struct {
	terms     *terminal.Manager
	workloads *terminal.Workloads
	files     *filebrowser.Browser

	mu  sync.Mutex
	gw  *sshgw.Gateway // nil until StartSSH
	ssh *sshBackend
}

func (s *Server) initAccess() {
	s.access.workloads = &terminal.Workloads{Store: s.st, Engine: s.deploy}
	s.access.files = &filebrowser.Browser{Store: s.st, Engine: s.deploy, Workloads: s.access.workloads}
	s.access.terms = terminal.NewManager(terminal.Options{Config: s.cfg, Logger: s.log, Audit: func(ses *terminal.Session, event, detail string) {
		s.auditAccess(ses.AuditCtx, "shell."+event, ses.ResourceID, ses.ResourceName, ses.ProjectID, map[string]any{
			"session": ses.ID, "replica": ses.Replica, "shell": ses.Shell, "source": ses.Source, "detail": detail, "environmentId": ses.EnvID})
	}})
}

func (s *Server) stopAccess() {
	if gw := s.sshGateway(); gw != nil {
		gw.Close()
	}
	if s.access.terms != nil {
		s.access.terms.Close()
	}
	if s.displays != nil {
		s.displays.Close()
	}
}

// Terminals, Workloads and Files are for the SSH gateway (cmd/kild wires core/sshgw).
func (s *Server) Terminals() *terminal.Manager   { return s.access.terms }
func (s *Server) Workloads() *terminal.Workloads { return s.access.workloads }
func (s *Server) Files() *filebrowser.Browser    { return s.access.files }

// auditAccess records an access action (shell, files, ssh) in the audit log.
// A failure is logged, not returned: the action already happened.
func (s *Server) auditAccess(ctx context.Context, action, resID, resName, projectID string, meta any) {
	e := audit.Entry{Action: action, TargetKind: "resource", TargetID: resID, TargetName: resName, ProjectID: projectID, Meta: meta}
	if pr, err := s.st.GetProject(context.WithoutCancel(ctx), projectID); err == nil {
		e.WorkspaceID = pr.WorkspaceID
	}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", action, "resource", resID, "err", err)
	}
}

// envChain is the config chain of an environment.
func accessChain(e *domain.Environment, pr *domain.Project) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: pr.WorkspaceID},
		{Scope: config.ScopeProject, ID: pr.ID}, {Scope: config.ScopeEnvironment, ID: e.ID}}
}

// ShellSessionView is an open terminal session.
type ShellSessionView struct {
	ID            string `json:"id"`
	ResourceID    string `json:"resourceId"`
	ResourceName  string `json:"resourceName"`
	EnvironmentID string `json:"environmentId"`
	Replica       int    `json:"replica"`
	Shell         string `json:"shell"`
	Source        string `json:"source" doc:"web or cli."`
	StartedMs     int64  `json:"startedMs"`
}

// ReplicasView lists a service's running replicas.
type ReplicasView struct {
	Replicas     []terminal.Replica `json:"replicas"`
	DeploymentID string             `json:"deploymentId"`
	Shell        bool               `json:"shell" doc:"Interactive shells work on this backend and are allowed here (terminal.enabled)."`
	Files        bool               `json:"files" doc:"The backend offers file access and the file browser is allowed here (files.enabled)."`
	PortForward  bool               `json:"portForward" doc:"The backend can forward ports (SSH -L)."`
	ShellReason  string             `json:"shellReason,omitempty" doc:"Why shells are unavailable."`
	FilesReason  string             `json:"filesReason,omitempty" doc:"Why the file browser is unavailable."`
}

func (s *Server) registerShell() {
	s.registerSSH()
	tags := []string{"Shell"}
	s.mux.HandleFunc("GET /v1/resources/{id}/shell", s.serveShell)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "resource-shell", Method: http.MethodGet, Path: "/v1/resources/{id}/shell", Tags: tags,
		Summary: "Open a terminal in a service (WebSocket)",
		Description: "Upgrades to a WebSocket running a shell in one replica of the service (needs edit on the environment and terminal.enabled). " +
			"Binary frames are terminal bytes both ways: the client's keystrokes, the shell's output. Text frames are JSON control messages. " +
			"Client: `{\"type\":\"resize\",\"cols\":120,\"rows\":32}`, `{\"type\":\"ping\"}`, `{\"type\":\"close\"}` (ends the session). " +
			"Server: `{\"type\":\"session\",\"id\",\"replica\",\"shell\",\"offset\",\"resumed\",\"truncated\"}` first, then output; " +
			"`{\"type\":\"exit\",\"code\",\"reason\"}` when the shell ends (reason: exited, idle, detached, max_duration, closed); " +
			"`{\"type\":\"detached\",\"reason\"}` when another client took the session over; `{\"type\":\"error\",\"errorCode\",\"title\",\"detail\"}` when it cannot start; `{\"type\":\"pong\"}`. " +
			"A dropped connection does not end the session: reconnect with `session` and `offset` (the output bytes you already have) within terminal.reconnect_grace " +
			"and the missed output is replayed (up to terminal.replay_bytes; `truncated` says when older output was dropped). " +
			"Browsers authenticate with the session cookie; other clients send `Authorization: Bearer`.",
		Parameters: []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "replica", In: "query", Description: "Replica index (default: the first running one).", Schema: &huma.Schema{Type: "integer"}},
			{Name: "cols", In: "query", Description: "Initial columns.", Schema: &huma.Schema{Type: "integer"}},
			{Name: "rows", In: "query", Description: "Initial rows.", Schema: &huma.Schema{Type: "integer"}},
			{Name: "session", In: "query", Description: "Resume this session instead of starting one.", Schema: &huma.Schema{Type: "string"}},
			{Name: "offset", In: "query", Description: "With session: output bytes already received.", Schema: &huma.Schema{Type: "integer"}},
			{Name: "source", In: "query", Description: "web (default) or cli, for the audit log.", Schema: &huma.Schema{Type: "string"}},
		},
		Responses: map[string]*huma.Response{"101": {Description: "Switching protocols"}}})

	huma.Register(s.api, huma.Operation{OperationID: "list-resource-replicas", Method: http.MethodGet, Path: "/v1/resources/{id}/replicas", Tags: tags,
		Summary: "A service's running replicas", Description: "For the Shell and Files replica pickers, with what each tool can do here."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body ReplicasView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			wl, err := s.access.workloads.Find(ctx, e.ID, r, in.ID, -1)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := accessChain(e, pr)
			out := ReplicasView{Replicas: wl.Replicas, DeploymentID: wl.DeploymentID, PortForward: wl.Caps.GetPortForward()}
			switch {
			case !wl.Caps.GetExecTty():
				out.ShellReason = "The container backend " + wl.BackendID + " has no interactive terminals."
			case !terminal.SetEnabled.Get(s.cfg, chain):
				out.ShellReason = "Shell access is off in this environment (terminal.enabled)."
			default:
				out.Shell = true
			}
			switch {
			case !wl.Caps.GetFiles():
				out.FilesReason = "The container backend " + wl.BackendID + " does not offer file access."
			case !filebrowser.SetEnabled.Get(s.cfg, chain):
				out.FilesReason = "The file browser is off in this environment (files.enabled)."
			default:
				out.Files = true
			}
			return &struct{ Body ReplicasView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-shell-sessions", Method: http.MethodGet, Path: "/v1/me/shell-sessions", Tags: tags,
		Summary: "Your open terminal sessions", Description: "Sessions keep running while a client is attached, and for terminal.reconnect_grace after the last one left."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ShellSessionView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := []ShellSessionView{}
			for _, ses := range s.access.terms.List(p.User.ID) {
				out = append(out, ShellSessionView{ID: ses.ID, ResourceID: ses.ResourceID, ResourceName: ses.ResourceName, EnvironmentID: ses.EnvID,
					Replica: ses.Replica, Shell: ses.Shell, Source: ses.Source, StartedMs: ses.Started.UnixMilli()})
			}
			return &struct{ Body []ShellSessionView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "end-shell-session", Method: http.MethodDelete, Path: "/v1/me/shell-sessions/{id}", Tags: tags,
		Summary: "End one of your terminal sessions", Description: "Kills its shell. Unsaved work in it is lost.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			ses, err := s.access.terms.Get(in.ID, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			ses.End("closed")
			return nil, nil
		})
}

// serveShell is the terminal WebSocket.
func (s *Server) serveShell(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	params := terminal.ParseSocket(r)
	source := "web"
	if r.URL.Query().Get("source") == "cli" {
		source = "cli"
	}
	ctx := r.Context()
	p := principalFrom(ctx)
	resume := func(sid string) (*terminal.Session, error) {
		if p == nil {
			return nil, &terminal.Problem{Status: 401, Code: "unauthenticated", Title: "Not signed in", Detail: "Sign in again, then reopen the terminal."}
		}
		ses, err := s.access.terms.Get(sid, p.User.ID)
		if err != nil {
			return nil, err
		}
		if ses.ResourceID != id {
			return nil, &terminal.Problem{Status: 400, Code: "invalid", Title: "Wrong service", Detail: "That session belongs to another service."}
		}
		// Re-check access: a role taken away ends reconnects too.
		if _, _, _, _, err := s.resource(ctx, p, authz.Edit, id); err != nil {
			return nil, s.shellErr(err)
		}
		return ses, nil
	}
	open := func(ctx context.Context) (*terminal.Session, error) {
		if p == nil {
			return nil, &terminal.Problem{Status: 401, Code: "unauthenticated", Title: "Not signed in", Detail: "Sign in again, then reopen the terminal."}
		}
		e, pr, _, res, err := s.resource(ctx, p, authz.Edit, id)
		if err != nil {
			return nil, s.shellErr(err)
		}
		if res.Kind == domain.KindVolume || res.Kind == domain.KindBucket || res.Kind == domain.KindQueue || res.Kind == domain.KindKV {
			return nil, &terminal.Problem{Status: 400, Code: "invalid", Title: "No shell for a " + string(res.Kind), Detail: "Only services, databases and virtual machines have something to open a shell in. Browse a volume's files instead."}
		}
		wl, err := s.access.workloads.Find(ctx, e.ID, res, id, params.Replica)
		if err != nil {
			return nil, err
		}
		return s.access.terms.Start(ctx, terminal.StartParams{Owner: p.User.ID, OwnerName: p.User.Name, EnvID: e.ID, ProjectID: pr.ID, ResourceID: id,
			ResName: res.Name, Workload: wl, Chain: accessChain(e, pr), Cols: params.Cols, Rows: params.Rows, Source: source, AuditCtx: context.WithoutCancel(ctx)})
	}
	if p != nil {
		params.Owner = p.User.ID
	}
	s.access.terms.Serve(w, r, originHosts(s.origins), params, resume, open)
}

// shellErr turns an API error into a terminal problem (the socket cannot carry HTTP statuses).
func (s *Server) shellErr(err error) error {
	var pr *Problem
	if !errors.As(s.fail(err), &pr) {
		return err
	}
	detail := pr.Detail
	if pr.Status == http.StatusForbidden {
		detail = strings.TrimSpace(detail + " Opening a shell needs the editor role (or higher) on this environment.")
	}
	return &terminal.Problem{Status: pr.Status, Code: pr.Code, Title: pr.Title, Detail: detail}
}
