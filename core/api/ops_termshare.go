package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/terminal"
	"github.com/lu2000luk/kild/core/termshare"
	"github.com/lu2000luk/kild/core/tokens"
)

// Shared terminals (D402, docs/37-share-terminal.md): a guest gets a shell in
// a service or sandbox through a link. Making, revoking, ending and claiming
// need what opening a shell there needs; the guest's own routes need a token
// of core/termshare and nothing else.

func init() {
	for name, t := range map[string][2]string{
		"created": {"Terminal shared", "Somebody made a link that opens a terminal."},
		"used":    {"Guest in a terminal", "A guest opened a shared terminal."},
		"claimed": {"Guest terminal taken over", "Somebody took a guest's terminal over; the guest was disconnected."},
		"revoked": {"Terminal link revoked", "A link that opens a terminal was withdrawn."},
		"ended":   {"Guest left a terminal", "A guest's terminal session ended."},
	} {
		notify.RegisterEvent(notify.EventType{Name: "terminal_share." + name, Group: "Shared terminals", Title: t[0], Description: t[1], Severity: notify.Info})
	}
}

func (s *Server) initTermShare() {
	s.termShares = termshare.New(termshare.Options{Store: s.st, Config: s.cfg, Logger: s.log, Terminals: s.access.terms,
		Target: s.termTarget, Maker: s.asNow,
		Member: func(ctx context.Context, p *auth.Principal, workspaceID string) error {
			tokenID := ""
			if p.Token != nil {
				tokenID = p.Token.ID
			} else if err := s.Auth.Revalidate(ctx, p); err != nil {
				return s.shellErr(err)
			}
			p, err := s.asNow(ctx, p.User.ID, tokenID)
			if err == nil {
				_, err = s.Authz.Workspace(ctx, p, authz.Read, workspaceID)
			}
			return s.shellErr(err)
		},
		Changed: func(ctx context.Context, envID, id string) {
			s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), "terminal_share.updated", id, nil))
		},
		Happened: s.termShareHappened,
	})
}

// asNow is a person as they are now, not as they were when they made a link or used one: an admin may be
// none any more. tokenID is the API token they used ("": none); the CLI may have renewed it since.
func (s *Server) asNow(ctx context.Context, userID, tokenID string) (*auth.Principal, error) {
	u, err := s.st.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if u.DisabledAt != nil {
		return nil, auth.ErrDisabled
	}
	p := &auth.Principal{User: u}
	if tokenID != "" {
		if p.Token, err = s.p2.tokens.Current(ctx, userID, tokenID); errors.Is(err, store.ErrNotFound) {
			return nil, termshare.ErrTokenEnded
		}
	}
	return p, err
}

func (s *Server) startTermShare(ctx context.Context) { s.wg.Go(func() { s.termShares.Run(ctx) }) }

// termTarget is the place a shared terminal opens in, for somebody who may open a shell there.
// envID "" is found from the id.
func (s *Server) termTarget(ctx context.Context, p *auth.Principal, envID, id string) (*termshare.Target, error) {
	// missing tells a place that was removed from one that is hidden from p: both answer 404.
	missing := func(err error) error {
		if pr := (*Problem)(nil); envID == "" || !errors.As(s.fail(err), &pr) || pr.Status != http.StatusNotFound {
			return s.shellErr(err)
		}
		if _, err := s.st.GetEnvironment(ctx, envID); err == nil {
			if _, _, err := s.Authz.Env(ctx, p, authz.Edit, envID); err != nil {
				return s.shellErr(err)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return s.shellErr(err)
		}
		return &terminal.Problem{Status: 404, Code: termshare.Gone, Title: "It no longer exists", Detail: "The service or sandbox was removed. Pick one that runs."}
	}
	var until time.Time
	if p.Token != nil && p.Token.Source != tokens.SourceCLI { // the CLI renews its sign-in
		until = p.Token.ExpiresAt
	}
	if isSandboxID(id) {
		sb, e, pr, err := s.sandboxAccess(ctx, p, authz.Edit, id)
		if err != nil {
			return nil, missing(err)
		}
		if _, dev := sb.Metadata[coding.MetaDevbox]; dev {
			return nil, &terminal.Problem{Status: 409, Code: "devbox", Title: "A dev box cannot be shared",
				Detail: "It is somebody's own machine, with their sign-ins and keys in it. Make a sandbox from the same repository and share a terminal in that."}
		}
		chain := accessChain(e, pr)
		return &termshare.Target{WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, EnvironmentID: e.ID, ResourceID: id, Name: sb.Name, Chain: chain, Until: until,
			Workload: func(ctx context.Context, _ int) (*terminal.Workload, string, func(), error) {
				wl, _, err := s.sbx().Workload(ctx, id)
				if err != nil {
					return nil, "", nil, s.shellErr(err)
				}
				return wl, sandbox.SetShell.Get(s.cfg, chain), s.sbx().Attach(id), nil // its time stands still while a guest is in it
			}}, nil
	}
	e, pr, _, res, err := s.resource(ctx, p, authz.Edit, id)
	if err != nil {
		return nil, missing(err)
	}
	switch res.Kind {
	case domain.KindVM:
		return nil, &terminal.Problem{Status: 409, Code: "unsupported", Title: "A virtual machine's console cannot be shared",
			Detail: "It has one console that everybody who opens it sees and types in, so a guest would sit in your session. Give the guest a user of their own in the machine and let them connect with SSH."}
	case domain.KindService, domain.KindDatabase, domain.KindCron, domain.KindFunction:
	default:
		return nil, &terminal.Problem{Status: 400, Code: "invalid", Title: "No shell for a " + string(res.Kind), Detail: "Only services, databases and sandboxes have a terminal to share."}
	}
	return &termshare.Target{WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, EnvironmentID: e.ID, ResourceID: id, Name: res.Name, Chain: accessChain(e, pr), Until: until,
		Workload: func(ctx context.Context, replica int) (*terminal.Workload, string, func(), error) {
			wl, err := s.access.workloads.Find(ctx, e.ID, res, id, replica)
			return wl, "", func() {}, err
		}}, nil
}

// termShareHappened writes the audit entry and tells the project's channels, and the
// link's maker when somebody else did it.
func (s *Server) termShareHappened(ctx context.Context, what string, sh *termshare.TerminalShare, g *termshare.TerminalGuest) {
	ctx = context.WithoutCancel(ctx)
	n := notify.Notification{Event: "terminal_share." + what, Severity: notify.Info, Fields: map[string]string{}}
	meta := map[string]any{}
	var maker, env, res, name, project, actor string
	if p := principalFrom(ctx); p != nil {
		actor = p.User.ID
	}
	if g != nil {
		maker, env, res, name, project = g.MakerID, g.EnvironmentID, g.ResourceID, g.ResourceName, g.ProjectID
		meta["share"], meta["session"], meta["environmentId"], meta["guest"], meta["address"], meta["client"], meta["replica"], meta["audience"] =
			g.ShareID, g.ID, env, g.Name, g.Address, g.Client, g.Replica, g.Audience
		n.Fields["Guest"], n.Fields["Address"] = g.Name, g.Address
		if g.EndedAt != nil {
			meta["reason"], meta["by"], meta["seconds"] = g.Reason, g.EndedBy, int(g.EndedAt.Sub(g.StartedAt).Seconds())
			n.Fields["Lasted"] = g.EndedAt.Sub(g.StartedAt).Round(time.Second).String()
		}
	} else {
		maker, env, res, name, project = sh.CreatedBy, sh.EnvironmentID, sh.ResourceID, sh.ResourceName, sh.ProjectID
		meta["share"], meta["environmentId"], meta["audience"], meta["maxUses"], meta["uses"], meta["expiresAt"], meta["sessionSeconds"], meta["label"], meta["keepSessions"] =
			sh.ID, env, sh.Audience, sh.MaxUses, sh.Uses, sh.ExpiresAt, sh.SessionSeconds, sh.Label, sh.KeepSessions
	}
	s.auditAccess(ctx, "shell.share."+what, res, name, project, meta)
	who := map[string]string{termshare.Everyone: "everyone who has the link", termshare.Workspace: "members of the workspace"}
	switch what {
	case termshare.Created:
		n.Title = sh.CreatedByName + " shared a terminal in " + name
		n.Body = fmt.Sprintf("For %s: %d × %s, to be opened by %s.", who[sh.Audience], sh.MaxUses, termshare.Words(time.Duration(sh.SessionSeconds)*time.Second), sh.ExpiresAt.UTC().Format("2 Jan 15:04 UTC"))
	case termshare.Revoked:
		n.Title = sh.RevokedBy + " withdrew a terminal link for " + name
	case termshare.Used:
		n.Title = g.Name + " opened a shared terminal in " + name
		n.Body = "Invited by " + g.MakerName + ". The session ends by " + g.EndsAt.UTC().Format("2 Jan 15:04 UTC") + "."
	case termshare.Claimed:
		n.Title = g.EndedBy + " took over a guest's terminal in " + name
	case termshare.Ended:
		n.Title = "A guest's terminal in " + name + " ended"
		n.Body = termShareEnd(g)
	}
	n.ProjectID, n.EnvironmentID, n.ResourceID = project, env, res
	n.Link = "/p/" + project + "/e/" + env
	if !isSandboxID(res) {
		n.Link += "?sel=" + res + "&tab=shell"
	}
	// The maker hears of what others do with their link; an end nobody caused goes to the channels only.
	if maker != actor && (what != termshare.Ended || g.EndedBy != "") {
		n.UserIDs = []string{maker}
	}
	s.lifeNotify(ctx, n)
}

// termShareEnd says why a guest's session ended, to the team (termshare.Describe says it to the guest).
func termShareEnd(g *termshare.TerminalGuest) string {
	by := g.EndedBy
	if by == "" {
		by = "Somebody"
	}
	if why, ok := map[string]string{
		"exited": "The shell exited.", "closed": g.Name + " left.", "idle": "Nothing was typed for terminal.idle_timeout.", "detached": g.Name + " was disconnected for longer than terminal.reconnect_grace.",
		"time_up": "Its time was up.", "max_duration": "It reached terminal.max_duration.", "revoked": by + " withdrew the link.", "ended": by + " ended it.",
		"shell_off": "terminal.enabled was switched off.", "share_off": "terminal.share.enabled was switched off.", "everyone_off": "terminal.share.everyone was switched off.",
		"maker_lost_access": g.MakerName + ", who made the link, can no longer open a shell there.", termshare.TokenEnded: "The API token the link was made with was revoked or expired.", "guest_lost_access": g.Name + " signed out or left the workspace.",
		termshare.Gone: g.ResourceName + " was removed.", "redeployed": g.ResourceName + " was deployed again.", "stopped": "The container stopped or restarted.", "restarted": "Kild was restarted.",
	}[g.Reason]; ok {
		return why
	}
	return "The connection to the container broke."
}

// TerminalShareCreate makes a terminal link.
type TerminalShareCreate struct {
	Audience        string `json:"audience,omitempty" enum:"workspace,everyone" doc:"workspace: guests sign in and must be members. everyone: whoever has the link. Default: terminal.share.default_audience."`
	MaxUses         int    `json:"maxUses,omitempty" minimum:"0" doc:"Sessions it gives; 0: terminal.share.default_uses."`
	LifetimeSeconds int    `json:"lifetimeSeconds,omitempty" minimum:"0" doc:"How long it can be used; 0: terminal.share.default_lifetime."`
	SessionSeconds  int    `json:"sessionSeconds,omitempty" minimum:"0" doc:"How long each session lasts; 0: terminal.share.default_session_lifetime."`
	Replica         *int   `json:"replica,omitempty" minimum:"0" doc:"The replica guests get; absent: the first running one."`
	Label           string `json:"label,omitempty" maxLength:"200" doc:"Who it is for. Only your team sees it."`
}

// TerminalShareCreated is a new link; the only answer that holds its token.
type TerminalShareCreated struct {
	Share termshare.TerminalShareView `json:"share"`
	Token string                      `json:"token" doc:"Shown this once; Kild keeps a hash."`
	Path  string                      `json:"path" doc:"The link without this Kild's address."`
	URL   string                      `json:"url,omitempty" doc:"The link for browsers, and for kild join. Absent when server.public_url is not set: put the address you reach this Kild at before path."`
}

// TerminalShareList is an environment's shared terminals.
type TerminalShareList struct {
	Shares   []termshare.TerminalShareView `json:"shares" nullable:"false" doc:"Links that can still be used; with ended also the others."`
	Sessions []termshare.TerminalGuestView `json:"sessions" nullable:"false" doc:"Guests in a terminal now; with ended also those who were."`
	Limits   termshare.TerminalShareLimits `json:"limits"`
}

// TerminalShareRevoked says what a revocation did.
type TerminalShareRevoked struct {
	Ended int `json:"ended" doc:"Running sessions it ended."`
}

// TerminalClaimed is a guest's session that is now the caller's.
type TerminalClaimed struct {
	SessionID  string `json:"sessionId" doc:"Resume it like any shell: the session parameter of the shell or sandbox terminal socket."`
	ResourceID string `json:"resourceId"`
	Replica    int    `json:"replica"`
}

func (s *Server) registerTermShare() {
	tags := []string{"Shared terminals"}
	who := " Needs what opening a shell there needs: the editor role on the environment, and terminal.enabled."

	type createIn struct {
		ID   string `path:"id" doc:"Service, database or sandbox id."`
		Body TerminalShareCreate
	}
	huma.Register(s.api, huma.Operation{OperationID: "create-terminal-share", Method: http.MethodPost, Path: "/v1/resources/{id}/terminal-shares", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Share a terminal",
		Description: "Makes a link that gives a guest a shell in the service, in a browser or with `kild join`. A shell shows the service's variables and secrets to whoever is in it. " +
			"The token is in this answer only. Guests cannot use plain SSH. A link made with an API token ends when that is revoked or expires." + who},
		func(ctx context.Context, in *createIn) (*struct{ Body TerminalShareCreated }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			t, err := s.termTarget(ctx, p, "", in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			b, tokenID := in.Body, ""
			if p.Token != nil {
				tokenID = p.Token.ID
			}
			sh, token, err := s.termShares.Create(ctx, t, termshare.CreateInput{Audience: b.Audience, MaxUses: b.MaxUses, Lifetime: time.Duration(b.LifetimeSeconds) * time.Second,
				SessionLength: time.Duration(b.SessionSeconds) * time.Second, Replica: b.Replica, Label: b.Label, Maker: p.User, TokenID: tokenID, ThroughMain: p.ThroughMain()})
			if err != nil {
				return nil, s.fail(err)
			}
			c := *sh
			c.Hash = ""
			link := s.team.sso.BaseURL(nil)
			if link != "" {
				link += "/join#" + token
			}
			return &struct{ Body TerminalShareCreated }{TerminalShareCreated{Share: termshare.TerminalShareView{TerminalShare: &c, State: "pending"}, Token: token, Path: "/join#" + token, URL: link}}, nil
		})

	type listIn struct {
		ID       string `path:"id" doc:"Environment id."`
		Resource string `query:"resource" doc:"Only this service, database or sandbox."`
		Ended    bool   `query:"ended" doc:"Also what is over, for terminal.share.keep_ended."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-terminal-shares", Method: http.MethodGet, Path: "/v1/environments/{id}/terminal-shares", Tags: tags,
		Summary: "An environment's shared terminals",
		Description: "Links that wait to be used, guests who are in a terminal, and what the settings allow here. Newest first. " +
			"`terminal_share.updated` on the env.<id> topic of GET /v1/live says when to read it again." + who},
		func(ctx context.Context, in *listIn) (*struct{ Body TerminalShareList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			chain := accessChain(e, pr)
			shares, guests, err := s.termShares.List(ctx, in.ID, in.Resource, chain, in.Ended)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TerminalShareList }{TerminalShareList{Shares: shares, Sessions: guests, Limits: s.termShares.LimitsOf(chain)}}, nil
		})

	// may checks that the caller could open a shell where the share or session is.
	may := func(ctx context.Context, envID string) (*auth.Principal, error) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		_, _, err = s.Authz.Env(ctx, p, authz.Edit, envID)
		return p, err
	}
	name := func(u *domain.User) string {
		if u.Name != "" {
			return u.Name
		}
		return u.Email
	}

	type revokeIn struct {
		ID           string `path:"id"`
		Confirm      bool   `query:"confirm" doc:"Required: the link stops working at once."`
		KeepSessions bool   `query:"keepSessions" doc:"Let guests who are already in go on until their own end. Default: they are disconnected."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "revoke-terminal-share", Method: http.MethodDelete, Path: "/v1/terminal-shares/{id}", Tags: tags,
		Summary: "Revoke a terminal link", Description: "Nobody gets in with it any more, and guests who came through it are disconnected unless keepSessions is true." + who},
		func(ctx context.Context, in *revokeIn) (*struct{ Body TerminalShareRevoked }, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Revoking the link", "?confirm=true"))
			}
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			sh, err := s.termShares.Share(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := may(ctx, sh.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			_, n, err := s.termShares.Revoke(ctx, in.ID, name(p.User), in.KeepSessions)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TerminalShareRevoked }{TerminalShareRevoked{n}}, nil
		})

	type endIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Required: the guest's shell and everything running in it are stopped."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "end-terminal-guest", Method: http.MethodDelete, Path: "/v1/terminal-shares/sessions/{id}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Disconnect a guest", Description: "Stops their shell. The link they came through keeps the uses it has left." + who},
		func(ctx context.Context, in *endIn) (*empty, error) {
			if !in.Confirm {
				return nil, s.fail(confirmRequired("Disconnecting the guest", "?confirm=true"))
			}
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			g, err := s.termShares.Guest(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := may(ctx, g.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.termShares.End(ctx, in.ID, name(p.User)))
		})

	huma.Register(s.api, huma.Operation{OperationID: "claim-terminal-guest", Method: http.MethodPost, Path: "/v1/terminal-shares/sessions/{id}/claim", Tags: tags,
		Summary:     "Take over a guest's terminal",
		Description: "The shell goes on as an ordinary terminal session of yours, with what is on its screen and without the guest's time limit. The guest is disconnected for good and told who took over." + who},
		func(ctx context.Context, in *idPath) (*struct{ Body TerminalClaimed }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			g, err := s.termShares.Guest(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := may(ctx, g.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			ses, err := s.termShares.Claim(ctx, in.ID, p.User)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body TerminalClaimed }{TerminalClaimed{SessionID: ses.ID, ResourceID: ses.ResourceID, Replica: ses.Replica}}, nil
		})

	// ---- the guest's side ----

	visitor := func(ctx context.Context, client string) termshare.Visitor {
		r := requestFrom(ctx)
		return termshare.Visitor{Principal: principalFrom(ctx), Address: s.clientIP(r), UserAgent: r.UserAgent(), Client: client}
	}
	type lookIn struct {
		Body struct {
			Token string `json:"token" maxLength:"200" doc:"The token of the link (kild_tsh_…)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "look-terminal-invite", Method: http.MethodPost, Path: "/v1/terminal-guest/look", Tags: tags, Security: public,
		Summary: "What a terminal link opens",
		Description: "For the page a guest sees first. Costs no use of the link. A link for a workspace names its service and maker only to members. " +
			"An unknown token answers 404; a real one that is over answers 410 and says why. Failures are limited per address (terminal.share.rate.count)."},
		func(ctx context.Context, in *lookIn) (*struct{ Body termshare.TerminalInvite }, error) {
			out, err := s.termShares.Look(ctx, in.Body.Token, visitor(ctx, ""))
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body termshare.TerminalInvite }{*out}, nil
		})

	type joinIn struct {
		Body struct {
			Token   string `json:"token" maxLength:"200" doc:"The token of the link (kild_tsh_…)."`
			Attempt string `json:"attempt,omitempty" maxLength:"100" doc:"At least 16 random characters you made up. If the answer gets lost, ask again with the same ones: you get the same session, and no second use is spent."`
			Client  string `json:"client,omitempty" enum:"web,cli"`
			Cols    uint32 `json:"cols,omitempty" maximum:"1000"`
			Rows    uint32 `json:"rows,omitempty" maximum:"1000"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "join-terminal", Method: http.MethodPost, Path: "/v1/terminal-guest/join", Tags: tags, Security: public,
		Summary: "Open a shared terminal",
		Description: "Spends one use of the link, starts the shell and answers a session token, which opens the socket of this one session. If the shell does not start, the use is given back. " +
			"Failures are limited per address (terminal.share.rate.count)."},
		func(ctx context.Context, in *joinIn) (*struct{ Body termshare.TerminalJoined }, error) {
			client := in.Body.Client
			if client == "" {
				client = "web"
			}
			out, err := s.termShares.Join(ctx, termshare.JoinInput{Token: in.Body.Token, Attempt: in.Body.Attempt, Cols: in.Body.Cols, Rows: in.Body.Rows}, visitor(ctx, client))
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body termshare.TerminalJoined }{*out}, nil
		})

	s.mux.HandleFunc("GET /v1/terminal-guest/socket", func(w http.ResponseWriter, r *http.Request) {
		s.access.terms.ServeGuest(w, r, originHosts(s.origins), s.termShares.AuthWait(), func(token string) (*terminal.Session, string, error) {
			ses, owner, err := s.termShares.Attach(r.Context(), token, s.clientIP(r))
			return ses, owner, s.shellErr(err)
		})
	})
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "guest-terminal", Method: http.MethodGet, Path: "/v1/terminal-guest/socket", Tags: tags, Security: public,
		Summary: "A guest's terminal (WebSocket)",
		Description: "The protocol of GET /v1/resources/{id}/shell. The client's first message must be `{\"type\":\"auth\",\"token\":\"kild_tgs_…\",\"offset\":0,\"cols\":120,\"rows\":32}` within terminal.share.auth_timeout; " +
			"the token is never part of the address. `session` then says when the session ends (`endsMs`) and how long before the guest should be warned (`warnMs`). " +
			"`exit`, `detached` and `error` carry `title` and `detail` in words for the guest, and `by`, who ended it. " +
			"A dropped connection may come back with the same token within terminal.reconnect_grace.",
		Responses: map[string]*huma.Response{"101": {Description: "Switching protocols"}}})
}
