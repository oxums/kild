package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/access"
	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/challenge"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/router/edge"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/tcphttp"
	"github.com/oxums/kild/core/telemetry"
	"github.com/oxums/kild/core/update"
	ingressv1 "github.com/oxums/kild/gen/kild/ingress/v1"
)

// TCP and UDP addresses (D324 to D330, D508, docs/31-tcp-over-http-plan.md): a
// service's public port as an HTTPS address that kild-tcp opens locally. The API
// around core/tcphttp. Making, changing and revoking one needs deploy rights;
// each is audited. Who may connect is the service's access policy. Live:
// tcphttp.updated on env.<id>.

// TCPAddressView is an address as the API shows it.
type TCPAddressView struct {
	*tcphttp.Address
	URL     string `json:"url" doc:"The address itself, what kild-tcp takes."`
	Command string `json:"command" doc:"kild-tcp <url>."`
	Service string `json:"service,omitempty" doc:"The service's name."`
	Serving bool   `json:"serving" doc:"The service still has this public port. false: connections are refused until it does."`
	SignIn  bool   `json:"signIn" doc:"The service's access policy asks clients to sign in. false: anyone with the address gets in."`
	Open    int    `json:"open" doc:"Connections open now."`
}

// TCPAddressDetail is one address with its open connections.
type TCPAddressDetail struct {
	TCPAddressView
	Clients []tcphttp.Conn `json:"clients" nullable:"false" doc:"Open connections, oldest first."`
}

// TCPAddressCreate makes an address.
type TCPAddressCreate struct {
	PublicPort int    `json:"publicPort" minimum:"1" maximum:"65535" doc:"One of the service's public TCP or UDP ports."`
	Protocol   string `json:"protocol,omitempty" enum:"tcp,udp" doc:"What that port speaks. Default: tcp, unless only a UDP port has the number."`
	Form       string `json:"form,omitempty" enum:"auto,host,path" doc:"Default: tcp_http.form."`
	Note       string `json:"note,omitempty" maxLength:"200" doc:"Who or what it is for."`
}

// TCPClientDownload is a kild-tcp build.
type TCPClientDownload struct {
	OS   string `json:"os" enum:"windows,darwin,linux"`
	Arch string `json:"arch" enum:"amd64,arm64"`
	URL  string `json:"url"`
}

// TCPClient is where to get kild-tcp.
type TCPClient struct {
	Version string              `json:"version,omitempty" doc:"Empty for a development build of Kild, which has no release of its own."`
	Page    string              `json:"page,omitempty" doc:"The releases page, when releases are on GitHub."`
	Items   []TCPClientDownload `json:"items" nullable:"false"`
}

func (s *Server) initTCPAddresses() {
	acc := s.svcAcc.svc
	svc := tcphttp.New(s.st, s.cfg, s.log, tcphttp.Deps{
		Access: acc.TCPCheck,
		Member: s.tcpMember,
		Keys:   s.gate.ch.Keys,
		Rules:  s.edge.UpgradeGate,
		Pages:  s.gate.ch.ServeVisit,
		Core:   func() (string, string) { return s.gate.ch.Addr(), s.gate.ch.Token() },
		Reserved: func() string {
			return "/" + strings.Trim(edge.SetReservedPath.Get(s.cfg, config.Instance), "/")
		},
		Chain:   s.edge.Chain,
		Used:    s.tcpUsed,
		State:   s.tcpState,
		Held:    s.mayReturn, // D379
		Refused: s.deploy.PortRefused,
		Resync:  s.deploy.ResyncRoutes,
		Changed: func(envID, id string) {
			s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicEnv(envID), "tcphttp.updated", id, nil))
		},
	})
	s.svcAcc.tcp = svc
	edge.TCPRoutes = svc.Routes
	deploy.RoutesSyncing = svc.Synced
	challenge.TCPAddress = svc.ServeRouter
	acc.TCPHost = func(ctx context.Context, envID, rid, host, base string) bool {
		if base == "" {
			return svc.Hosts(ctx, envID, rid, host)
		}
		id, ok := strings.CutPrefix(base, tcphttp.PathPrefix)
		if !ok || !s.ownHost(host) {
			return false
		}
		a, err := svc.Get(ctx, id)
		return err == nil && a.ResourceID == rid
	}
}

// ownHost reports whether host is one Kild itself answers on: a sign-in on
// its way to a TCP address under /tcp/ goes nowhere else.
func (s *Server) ownHost(host string) bool {
	if u, err := url.Parse(s.publicURL()); err == nil && u.Host != "" && strings.EqualFold(u.Host, host) {
		return true
	}
	for _, h := range s.deploy.SelfHosts() {
		if strings.EqualFold(h.Host, host) {
			return true
		}
	}
	return false
}

func (s *Server) startTCPAddresses(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.svcAcc.tcp.Run(ctx)
	}()
}

// tcpMember reports whether an account may still open an environment's
// services: enabled, and a member unless it came through single sign-on
// (whose policy lets in the provider's people, members or not).
func (s *Server) tcpMember(ctx context.Context, envID, userID, method string) (bool, error) {
	u, err := s.st.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if u.DisabledAt != nil {
		return false, nil
	}
	if method == access.MethodSSO {
		return true, nil
	}
	_, _, err = s.Authz.Env(ctx, &auth.Principal{User: u}, authz.Read, envID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, authz.ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}

// tcpState is how the service behind a public port is, for kild-tcp: the
// same truth its card shows. A failed deployment counts only when nothing else serves.
func (s *Server) tcpState(ctx context.Context, m deploy.RouteMeta, proto string, port int) string {
	one := func(f store.DeploymentFilter) *domain.Deployment {
		f.EnvironmentID, f.ResourceID = m.EnvironmentID, m.ResourceID
		list, err := s.st.ListDeployments(ctx, f, store.Page{Limit: 1})
		if err != nil || len(list.Items) == 0 {
			return nil
		}
		return list.Items[0]
	}
	d := one(store.DeploymentFilter{States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}})
	if d == nil {
		if d = one(store.DeploymentFilter{Latest: true}); d == nil {
			return tcphttp.StateStopped
		}
	}
	switch d.State {
	case domain.DeployActive:
	case domain.DeploySleeping:
		if s.deploy.Waking(d.ID) {
			return tcphttp.StateWaking
		}
		return tcphttp.StateAsleep
	case domain.DeployPaused:
		return tcphttp.StatePaused
	case domain.DeployFailed:
		return tcphttp.StateFailed
	case domain.DeployCrashed:
		return tcphttp.StateCrashed
	case domain.DeployQueued, domain.DeployWaiting, domain.DeployBuilding, domain.DeployDeploying:
		return tcphttp.StateDeploying
	default:
		return tcphttp.StateStopped
	}
	if s.deploy.Restarting(m.ResourceID) {
		return tcphttp.StateStarting
	}
	if proto == tcphttp.ProtoTCP { // nobody can ask a UDP port whether somebody listens
		switch s.deploy.PortState(m.ResourceID, d.ID, port, tcphttp.PortOf(deploy.ReadSnapshot(d).Resource, proto, port)) {
		case deploy.PortStarting:
			return tcphttp.StateStarting
		case deploy.PortRefusing:
			return tcphttp.StateNotListening
		}
	}
	for _, p := range s.deploy.RoutePorts(m.ResourceID) {
		if p.Kind == proto && p.Port == port && p.NoReplica() {
			return tcphttp.StateNoReplica
		}
	}
	return tcphttp.StateRunning
}

// tcpUsed writes a connection that ended to the service's HTTP log, with
// gate=tcp: request metrics and analytics leave those out, since one line
// stands for hours, not a request.
func (s *Server) tcpUsed(a *tcphttp.Address, deployment string, c tcphttp.Conn, took time.Duration, code int, userAgent string) {
	if s.obs == nil || deployment == "" {
		return
	}
	lb, ok := s.deploymentLabels(context.Background(), deployment)
	if !ok {
		return
	}
	host, path := a.Host, ""
	if host == "" {
		path = tcphttp.PathPrefix + a.ID
	}
	status := uint32(http.StatusSwitchingProtocols)
	switch code {
	case int(tcphttp.CloseTarget):
		status = http.StatusBadGateway
	case int(tcphttp.CloseAccess):
		status = http.StatusForbidden
	case int(tcphttp.CloseDisabled):
		status = http.StatusGone
	}
	s.collectedLine(lb, telemetry.AccessLine(&ingressv1.AccessLogEntry{TimeMs: time.Now().UnixMilli(), RouteId: tcphttp.RoutePrefix + a.ID, Method: strings.ToUpper(a.Protocol), Host: host, Path: path,
		Status: status, BytesIn: uint64(max(0, c.BytesIn)), BytesOut: uint64(max(0, c.BytesOut)), DurationMs: uint32(min(took.Milliseconds(), 1<<32-1)), //nolint:gosec // bounded
		RemoteAddr: c.IP, UserAgent: userAgent, Gate: telemetry.GateTCP}, ""))
}

// serveTCPAddress is the path form, /tcp/<id> on Kild's own address.
func (s *Server) serveTCPAddress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	v := tcphttp.Visit{ID: id, Base: tcphttp.PathPrefix + id, ClientIP: auth.RemoteIP(r), HTTPS: askedHTTPS(r)}
	v.Path = strings.TrimPrefix(r.URL.Path, v.Base)
	if setTrustForwarded.Get(s.cfg, config.Instance) {
		// The nearest proxy's word, not the first entry, which a client can write.
		v.ClientIP = tcphttp.LastForwarded(r)
	}
	if u, err := url.Parse(s.publicURL()); err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, r.Host) {
		v.HTTPS = true // a proxy ends TLS and does not say so
	}
	s.svcAcc.tcp.Serve(w, r, v)
}

func (s *Server) tcpView(ctx context.Context, a *tcphttp.Address, base string, res *domain.Resource) TCPAddressView {
	v := TCPAddressView{Address: a, URL: a.URL(base), Open: len(s.svcAcc.tcp.Open(a.ID)), Serving: tcphttp.PortOf(res, a.Protocol, a.PublicPort) != 0}
	v.Command = "kild-tcp " + v.URL
	if res != nil {
		v.Service = res.Name
	}
	raw, ok := s.svcAcc.svc.TCPCheck(ctx, deploy.RouteMeta{ProjectID: a.ProjectID, EnvironmentID: a.EnvironmentID, ResourceID: a.ResourceID}, res)
	v.SignIn = raw != nil || !ok
	return v
}

func (s *Server) registerTCPAddresses() {
	s.initTCPAddresses()
	s.mux.HandleFunc(tcphttp.PathPrefix+"{id}", s.serveTCPAddress)
	s.mux.HandleFunc(tcphttp.PathPrefix+"{id}/{rest...}", s.serveTCPAddress)
	tags := []string{"TCP over HTTPS"} // the docs page's address comes from it
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "open-tcp-address", Method: http.MethodGet, Path: "/tcp/{id}", Tags: tags,
		Summary: "Open a TCP or UDP address (WebSocket)",
		Description: "The address itself, here on Kild's own host; one with a name of its own answers the same at that name's root. The info document's protocol is the subprotocol to upgrade with. kild-tcp.v1 opens one TCP " +
			"connection to the service's port, with binary messages both ways: a type byte (0 data, 1 end of this direction), then the bytes. kild-udp.v1 carries the datagrams of one client socket: a 0 byte, then one whole datagram " +
			"(up to 65527 bytes, also none) a message; what the line can't take in time is dropped, and when the service moves the connection closes with 1012. Close codes: 1000 done, 1012 connect again (Kild restarts), " +
			"4001 access denied, 4002 the service does not answer (the info document's state says why), 4003 the address was switched off or revoked, 4004 idle. When the service has an access policy, send Authorization: Bearer with " +
			"a session (OAuth device grant, RFC 8628, at the info document's device and token paths) or a machine token. Requests with an Origin header are refused. Refusals before the upgrade are " +
			"problems: 401 sign_in_required, 403 access_denied or browser, 404 not_found, 410 address_disabled, 426 upgrade_required, 429 too_many_connections or, for UDP, address_full (end a quiet connection and try again), 503 target_down. " +
			"Without an upgrade, Accept: application/json answers the info document.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Description: "The address's id.", Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"101": {Description: "Switching to the WebSocket protocol."},
			"200": {Description: "The info document.", Content: map[string]*huma.MediaType{"application/json": {Schema: huma.SchemaFromType(s.api.OpenAPI().Components.Schemas, reflect.TypeFor[tcphttp.Info]())}}}},
	})

	type createIn struct {
		ID   string `path:"id" doc:"Service or database id."`
		Body TCPAddressCreate
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-tcp-address", Method: http.MethodPost, Path: "/v1/resources/{id}/tcp-addresses", Tags: tags,
		Summary: "Make an HTTPS address for a TCP or UDP port",
		Description: "For networks where only HTTPS gets out: kild-tcp opens the address as a port on the user's machine. It works at once, without a deploy. " +
			"Who may connect is the service's access policy (staged on the service); without one, anyone with the address gets in. A port can have several addresses (one per person, each revocable). " +
			"Needs deploy rights; audited."},
		func(ctx context.Context, in *createIn) (*struct{ Body TCPAddressView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, r, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			router, err := s.deploy.RouterFor(ctx, e.ProjectID, e.ID, head.Document, r)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := s.envChain(ctx, e)
			a, err := s.svcAcc.tcp.Create(ctx, tcphttp.CreateInput{ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: in.ID, Name: r.Name, Resource: r, Protocol: in.Body.Protocol, PublicPort: in.Body.PublicPort,
				Form: in.Body.Form, Note: strings.TrimSpace(in.Body.Note), Actor: p.User.ID, Router: router, Base: config.UIDomainsBase.Get(s.cfg, chain), Chain: chain, Taken: s.hostTaken})
			if err != nil {
				return nil, s.fail(err)
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "tcp_address.create", TargetKind: "service", TargetID: in.ID, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				After: map[string]any{"address": a.ID, "protocol": a.Protocol, "publicPort": a.PublicPort, "form": a.Form, "host": a.Host, "note": a.Note}})
			return &struct{ Body TCPAddressView }{s.tcpView(ctx, a, s.dashboardBase(requestFrom(ctx)), r)}, nil
		})

	type listIn struct {
		ID       string `path:"id" doc:"Environment id."`
		Resource string `query:"resource" doc:"Only this service's addresses."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-tcp-addresses", Method: http.MethodGet, Path: "/v1/environments/{id}/tcp-addresses", Tags: tags,
		Summary: "An environment's TCP and UDP addresses", Description: "Newest first."},
		func(ctx context.Context, in *listIn) (*struct {
			Body []TCPAddressView `nullable:"false"`
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.svcAcc.tcp.List(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			head, err := s.st.GetRevision(ctx, in.ID, 0)
			if err != nil {
				return nil, s.fail(err)
			}
			out, base := []TCPAddressView{}, s.dashboardBase(requestFrom(ctx))
			for _, a := range list {
				if in.Resource == "" || a.ResourceID == in.Resource {
					out = append(out, s.tcpView(ctx, a, base, head.Document.Resources[a.ResourceID]))
				}
			}
			return &struct {
				Body []TCPAddressView `nullable:"false"`
			}{out}, nil
		})

	// at loads an address with rights act on its environment.
	at := func(ctx context.Context, act authz.Action, id string) (*tcphttp.Address, *domain.Project, *domain.Resource, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		a, err := s.svcAcc.tcp.Get(ctx, id)
		if err != nil {
			return nil, nil, nil, err
		}
		_, pr, err := s.Authz.Env(ctx, p, act, a.EnvironmentID)
		if errors.Is(err, store.ErrNotFound) { // the same answer as for an address that is not there
			err = store.ErrNotFound
		}
		if err != nil {
			return nil, nil, nil, err
		}
		head, err := s.st.GetRevision(ctx, a.EnvironmentID, 0)
		if err != nil {
			return nil, nil, nil, err
		}
		return a, pr, head.Document.Resources[a.ResourceID], nil
	}
	type getIn struct {
		ID string `path:"id"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-tcp-address", Method: http.MethodGet, Path: "/v1/tcp-addresses/{id}", Tags: tags,
		Summary: "A TCP or UDP address and its open connections"},
		func(ctx context.Context, in *getIn) (*struct{ Body TCPAddressDetail }, error) {
			a, _, r, err := at(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TCPAddressDetail }{TCPAddressDetail{s.tcpView(ctx, a, s.dashboardBase(requestFrom(ctx)), r), s.svcAcc.tcp.Open(a.ID)}}, nil
		})

	type tcpChangeIn struct { // schema names are global: ops_envs.go has a changeIn
		ID   string `path:"id"`
		Body struct {
			Disabled *bool   `json:"disabled,omitempty" doc:"true: refuse everyone and close open connections; false: let them in again."`
			Note     *string `json:"note,omitempty" maxLength:"200"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-tcp-address", Method: http.MethodPatch, Path: "/v1/tcp-addresses/{id}", Tags: tags,
		Summary: "Switch a TCP or UDP address on or off, or change its note", Description: "Works at once. Needs deploy rights; audited."},
		func(ctx context.Context, in *tcpChangeIn) (*struct{ Body TCPAddressView }, error) {
			a, pr, r, err := at(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			before, after, err := s.svcAcc.tcp.Update(ctx, a.ID, tcphttp.Change{Disabled: in.Body.Disabled, Note: in.Body.Note})
			if err != nil {
				return nil, s.fail(err)
			}
			v := s.tcpView(ctx, after, s.dashboardBase(requestFrom(ctx)), r)
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "tcp_address.update", TargetKind: "service", TargetID: a.ResourceID, TargetName: v.Service, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Before: map[string]any{"address": a.ID, "disabled": before.Disabled, "note": before.Note}, After: map[string]any{"address": a.ID, "disabled": after.Disabled, "note": after.Note}})
			return &struct{ Body TCPAddressView }{v}, nil
		})

	type revokeIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Required: the address stops working for everyone and open connections close."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-tcp-address", Method: http.MethodDelete, Path: "/v1/tcp-addresses/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Revoke a TCP or UDP address", Description: "Its connections close at once. Needs deploy rights and confirm=true; audited."},
		func(ctx context.Context, in *revokeIn) (*empty, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Revoking the address", "?confirm=true"))
			}
			a, pr, r, err := at(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.svcAcc.tcp.Revoke(ctx, a.ID); err != nil {
				return nil, s.fail(err)
			}
			name := ""
			if r != nil {
				name = r.Name
			}
			_ = audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: "tcp_address.revoke", TargetKind: "service", TargetID: a.ResourceID, TargetName: name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
				Before: map[string]any{"address": a.ID, "protocol": a.Protocol, "publicPort": a.PublicPort, "host": a.Host, "connections": a.Connections}})
			return nil, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-tcp-client", Method: http.MethodGet, Path: "/v1/tcp-client", Tags: tags,
		Summary: "Where to download kild-tcp", Description: "The build that came with this version of Kild, for each system."},
		func(ctx context.Context, _ *empty) (*struct{ Body TCPClient }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TCPClient }{tcpClient(update.NewSource(), s.version)}, nil
		})
}

// tcpClient lists the release's kild-tcp archives (.github/workflows/release.yml builds these).
func tcpClient(src *update.Source, version string) TCPClient {
	out := TCPClient{Items: []TCPClientDownload{}}
	if src.Base == "" {
		out.Page = "https://github.com/" + src.Repo + "/releases"
	}
	v, ok := update.ParseVersion(version)
	if !ok {
		return out
	}
	version = v.Raw // without the "+commit" of a build, which no published file has in its name
	out.Version = version
	for _, os := range []string{"windows", "darwin", "linux"} {
		ext := ".tar.gz"
		if os == "windows" {
			ext = ".zip"
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if os == "darwin" && arch == "amd64" {
				continue // no builds for Intel Macs (D389)
			}
			out.Items = append(out.Items, TCPClientDownload{OS: os, Arch: arch, URL: src.Dir(version) + "/kild-tcp_" + version + "_" + os + "_" + arch + ext})
		}
	}
	return out
}
