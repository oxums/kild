package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/oxums/kild/core/audit"
	"github.com/oxums/kild/core/auth"
	"github.com/oxums/kild/core/coding"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/notify"
	"github.com/oxums/kild/core/peerauth"
	"github.com/oxums/kild/core/quota"
	"github.com/oxums/kild/core/secrets"
	"github.com/oxums/kild/core/sso"
	"github.com/oxums/kild/core/store"
	"github.com/oxums/kild/core/teams"
)

// teamP2 holds the P2 teams area's services (OXU-640): members, invites,
// component grants, quotas, single sign-on and the audit log.
type teamP2 struct {
	teams *teams.Service
	sso   *sso.Service
	quota *quota.Checker
}

func (s *Server) initTeam() {
	s.team.quota = quota.New(s.cfg)
	s.team.quota.GPUs = coding.DevboxGPUs
	s.team.quota.Nodes = func(project string, r *domain.Resource) int { return s.deploy.ReplicasOf(project, "", r) }
	s.team.sso = sso.New(sso.Options{Store: s.st, Config: s.cfg, Auth: s.Auth, Authz: s.Authz, GitHubApp: s.ssoGitHubApp,
		Peers: s.peers, Issues: func() bool { return peerauth.SetIssue.Get(s.cfg, config.Instance) }, OnConnected: s.mainConnected, OnEnded: s.sessionsEnded, OnMain: s.mainChanged})
	if s.jobs != nil {
		s.jobs.Handle(sso.JobCutOff, s.team.sso.HeardCutOff)
	}
	s.initIssuer()
	s.team.teams = teams.New(teams.Options{Store: s.st, Config: s.cfg, Auth: s.Auth, Authz: s.Authz, SSOOnly: s.team.sso.SSOOnly, OnAccepted: s.inviteAccepted, OnGone: s.issuer.Gone})
	s.Auth.PasswordPolicy = s.team.sso.PasswordPolicy
	s.initPasswords()
}

func init() {
	notify.RegisterEvent(notify.EventType{Name: "invite.accepted", Group: "Team", Title: "Your invite was used",
		Description: "Someone joined through an invite you created. Only its creator is told, in their inbox.", Severity: notify.Info})
}

// inviteAccepted tells an invite's creator that it was used (a personal notice: their inbox only).
func (s *Server) inviteAccepted(ctx context.Context, inv *domain.Invite, u *domain.User) {
	if s.p2.notify == nil || inv.CreatedBy == "" || inv.CreatedBy == u.ID {
		return
	}
	who := u.Name
	if who == "" {
		who = u.Email
	}
	fields := map[string]string{"Account": u.Email}
	if inv.InstanceRole == domain.InstanceAdmin {
		fields["Instance role"] = "admin"
	}
	if inv.WorkspaceRole != "" {
		fields["Workspace role"] = string(inv.WorkspaceRole)
	}
	if inv.ProjectRole != "" {
		fields["Project role"] = string(inv.ProjectRole)
	}
	if inv.Note != "" {
		fields["Invite note"] = inv.Note
	}
	n := notify.Notification{Event: "invite.accepted", Severity: notify.Info, Title: who + " accepted your invite",
		Body: who + " joined through the invite you created on " + inv.CreatedAt.Format("2 Jan 2006") + ".", Link: "/team",
		UserIDs: []string{inv.CreatedBy}, Fields: fields, DedupKey: "invite.accepted:" + inv.ID}
	if err := s.p2.notify.Send(ctx, n); err != nil {
		s.log.Warn("invite notification not sent", "invite", inv.ID, "err", err)
	}
}

func (s *Server) startTeam(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		audit.Run(ctx, s.st, s.cfg, func(msg string, args ...any) { s.log.Info(msg, args...) })
	}()
}

// Teams is the people-management service (component grants, source sharing) for other areas.
func (s *Server) Teams() *teams.Service { return s.team.teams }

// SSO is the single sign-on service; envs reads linked GitHub identities
// and user tokens through it (GitHubUserToken).
func (s *Server) SSO() *sso.Service { return s.team.sso }

// Quota is the quota checker other areas call (replicas, bucket and DB size).
func (s *Server) Quota() *quota.Checker { return s.team.quota }

// auditClient tags the request context with what audit entries record.
func (s *Server) auditClient(r *http.Request, p *auth.Principal) context.Context {
	name, tokenID := "", ""
	if p != nil && p.User != nil {
		name = p.User.Email
		if p.Token != nil {
			tokenID = p.Token.ID
		}
	}
	ctx := audit.WithClient(r.Context(), s.clientIP(r), r.UserAgent(), name, tokenID)
	if p != nil && p.ThroughMain() {
		ctx = audit.ThroughMain(ctx)
	}
	return ctx
}

// admitDeployment is the deploy engine's admission check: component grants,
// then quotas.
func (s *Server) admitDeployment(ctx context.Context, tx store.Tx, req deploy.Request, bindings map[string]string) error {
	pr := req.Project
	if pr == nil {
		var err error
		if pr, err = tx.GetProject(ctx, req.Env.ProjectID); err != nil {
			return err
		}
	}
	if err := teams.AdmitBindings(ctx, tx, pr, store.Actor(ctx), bindings); err != nil {
		return err
	}
	if why := deploy.GPUsOff(s.cfg, pr.ID); why != "" && deploy.GPUOf(req.Doc.Resources[req.Resource]).Count > 0 { // D381
		return gpusOff(why)
	}
	q := s.team.quota
	if q == nil {
		q = quota.New(s.cfg)
	}
	return q.AdmitDocument(ctx, tx, pr, req.Env.ID, req.Doc, req.Resource)
}

// ssoGitHubApp opens a g/github instance's App credentials for GitHub sign-in.
func (s *Server) ssoGitHubApp(ctx context.Context, instanceID string) (*sso.GitHubApp, error) {
	ci, err := s.st.GetComponentInstance(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("g/github instance %s: %w", instanceID, err)
	}
	raw, err := secrets.OpenJSON(ctx, s.st.Sealer(), s.st, componentAD(ci.ID), ci.Config)
	if err != nil {
		return nil, fmt.Errorf("the GitHub App's secrets cannot be decrypted: %w", err)
	}
	var c struct {
		ClientID     string `json:"clientId"`
		ClientSecret string `json:"clientSecret"`
		WebURL       string `json:"webUrl"`
		APIURL       string `json:"apiUrl"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("g/github instance %s: config: %w", instanceID, err)
	}
	return &sso.GitHubApp{ClientID: c.ClientID, ClientSecret: c.ClientSecret, WebURL: c.WebURL, APIURL: c.APIURL}, nil
}

// auditSignIn records a password sign-in attempt (ops_auth.go). A failed
// write is logged, not returned: the sign-in itself already happened or failed.
func (s *Server) auditSignIn(ctx context.Context, email string, p *auth.Principal, err error) {
	e := audit.Entry{Action: "auth.signed_in", TargetKind: "user", TargetName: strings.ToLower(strings.TrimSpace(email)), Meta: map[string]any{"method": "password"}}
	if err == nil {
		e.ActorID, e.TargetID = p.User.ID, p.User.ID
	} else {
		var rl *auth.RateLimitError
		var pr interface {
			Problem() (int, string, string, string)
		}
		reason := "error"
		switch {
		case errors.Is(err, auth.ErrInvalidCredentials):
			reason = "invalid_credentials"
		case errors.Is(err, auth.ErrDisabled):
			reason = "disabled"
		case errors.As(err, &rl):
			reason = "rate_limited"
		case errors.As(err, &pr):
			_, reason, _, _ = pr.Problem()
		}
		e.Action, e.ActorID, e.Meta = "auth.sign_in_failed", "system", map[string]any{"method": "password", "reason": reason}
	}
	s.auditQuiet(ctx, e)
}

// auditQuiet records e, logging a failure instead of returning it.
func (s *Server) auditQuiet(ctx context.Context, e audit.Entry) {
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", e.Action, "err", err)
	}
}

// withDBSizes fills database_bytes from the data area's last measurements
// (ops_dbsize.go, every db.size.interval); specs carry no database size.
func (s *Server) withDBSizes(rep *quota.Report) {
	s.data.mu.Lock()
	defer s.data.mu.Unlock()
	if s.data.sizes == nil { // no database measured yet
		rep.Unmeasured = append(rep.Unmeasured, quota.DatabaseBytes)
		return
	}
	var ws float64
	byProject := map[string]float64{}
	for _, v := range s.data.sizes {
		if v.Workspace == rep.WorkspaceID {
			ws += float64(v.Bytes)
			byProject[v.Project] += float64(v.Bytes)
		}
	}
	if rep.Usage == nil {
		rep.Usage = quota.Usage{}
	}
	rep.Usage[quota.DatabaseBytes] = ws
	if rep.Projects == nil {
		rep.Projects = map[string]quota.ProjectUse{}
	}
	for pid, b := range byProject {
		pu := rep.Projects[pid]
		if pu.Usage == nil {
			pu.Usage = quota.Usage{}
		}
		pu.Usage[quota.DatabaseBytes] = b
		rep.Projects[pid] = pu
	}
}
