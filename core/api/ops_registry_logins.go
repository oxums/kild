package api

// Logins for container registries (core/reglogin, D372): the list with who
// uses what, adding, checking and removing them, Connect GitHub, and moving
// the old settings over. Tokens go in and never come out. Everybody who may
// change a place's settings may change its logins; who may only read sees which
// registries have one, not who signs in. Live: registry.login.updated on
// config.<scope>[.<id>].

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/image"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/reglogin"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

func (s *Server) newRegistryLogins() *reglogin.Service {
	return reglogin.New(reglogin.Options{Store: s.st, Config: s.cfg, Registry: registry.Asker(s.cfg, s.log), Log: s.log.With("area", "registry-logins"), App: s.appRegistryLogin})
}

// appRegistryLogin is a login of one of Kild's GitHub Apps for an owner's
// images. A workspace that shares the App only with some of its members
// (sources.github.share) shares it with no project here: a pull has no member.
func (s *Server) appRegistryLogin(ctx context.Context, project, host, owner string) (registry.Login, time.Time, error) {
	var none registry.Login
	if ok, err := s.sharedWithAll(ctx, project); err != nil || !ok {
		return none, time.Time{}, err
	}
	var why error
	for _, in := range s.githubInstances(ctx) {
		c, err := s.host.Conn(in.ID)
		if err != nil {
			continue
		}
		res, err := sourcev1connect.NewSourceServiceClient(c.HTTPClient, c.BaseURL).
			IssueRegistryCredentials(ctx, connect.NewRequest(&sourcev1.IssueRegistryCredentialsRequest{Host: host, Owner: owner}))
		if err == nil {
			return registry.Login{Username: res.Msg.Username, Password: res.Msg.Password}, time.UnixMilli(res.Msg.ExpiresAtMs), nil
		}
		switch connect.CodeOf(err) {
		case connect.CodeUnimplemented, connect.CodeNotFound: // another GitHub, or not installed for this owner: most images are somebody else's
		case connect.CodeFailedPrecondition:
			why = &reglogin.NoApp{Why: sentenceOf(err)}
		default:
			return none, time.Time{}, err
		}
	}
	return none, time.Time{}, why
}

// sentenceOf is a component's error as a sentence.
func sentenceOf(err error) string {
	m := err.Error()
	var ce *connect.Error
	if errors.As(err, &ce) {
		m = ce.Message()
	}
	return strings.ToUpper(m[:1]) + m[1:]
}

// regLogins hands workloads and builds their logins (deploy.Logins).
type regLogins struct{ s *Server }

func (s *Server) regLogins() deploy.Logins { return regLogins{s} }

func (l regLogins) ForImage(ctx context.Context, project, environment, img string) *containerv1.ImageAuth {
	s := l.s
	if project == "" && environment != "" {
		project = s.projectOf(ctx, environment)
	}
	a, err := s.regs.For(ctx, project, img)
	if err != nil { // the image may be on the machine already; when it is not, the pull's error and the login's row say why
		s.log.Warn("a registry login cannot be used; the image is asked for without it", "image", img, "project", project, "err", err)
		return nil
	}
	if a == nil {
		return nil
	}
	return &containerv1.ImageAuth{Server: a.Host, Username: a.Username, Password: a.Password}
}

func (l regLogins) ForBuild(ctx context.Context, project string) ([]*builderv1.RegistryLogin, []string) {
	list, notes, err := l.s.regs.ForBuild(ctx, project)
	if err != nil {
		l.s.log.Warn("the registry logins of a build could not be read", "project", project, "err", err)
		notes = append(notes, "the registry logins could not be read, so base images are asked for without one")
	}
	var out []*builderv1.RegistryLogin
	for _, a := range list {
		out = append(out, &builderv1.RegistryLogin{Server: a.Host, Username: a.Username, Password: a.Password})
	}
	return out, notes
}

// RegistryLoginPlace is where a login can be kept.
type RegistryLoginPlace struct {
	Scope   string `json:"scope" enum:"instance,workspace,project"`
	ScopeID string `json:"scopeId,omitempty"`
	Name    string `json:"name"`
	Manage  bool   `json:"manage" doc:"You may add and change logins here."`
}

// RegistryLoginUse is a service whose image a login is used for.
type RegistryLoginUse struct {
	ProjectID       string `json:"projectId"`
	ProjectName     string `json:"projectName"`
	EnvironmentID   string `json:"environmentId"`
	EnvironmentName string `json:"environmentName"`
	ResourceID      string `json:"resourceId"`
	Name            string `json:"name"`
	Image           string `json:"image"`
}

// RegistryLoginView is a login with its place and its users.
type RegistryLoginView struct {
	reglogin.Login
	Place string             `json:"place" doc:"The name of the place it is kept in."`
	Uses  []RegistryLoginUse `json:"uses" nullable:"false" doc:"Services and databases of yours whose image it is used for (with uses=true). Builds, sandboxes and functions use it too and are not listed."`
}

// RegistryLoginFor says what a pull of an image would do.
type RegistryLoginFor struct {
	Image   string `json:"image"`
	Host    string `json:"host" doc:"Its registry."`
	Path    string `json:"path" doc:"Its repository on that registry."`
	Own     bool   `json:"own,omitempty" doc:"Kild's own registry: it needs no login."`
	LoginID string `json:"loginId,omitempty" doc:"The login it gets. None: it is asked for as nobody (or with the old settings of the container backend)."`
	Problem string `json:"problem,omitempty" doc:"Why that login cannot be used, when it is known."`
}

// RegistryLoginsView is GET /v1/registry-logins.
type RegistryLoginsView struct {
	Items   []RegistryLoginView  `json:"items" nullable:"false" doc:"Nearest place first."`
	Places  []RegistryLoginPlace `json:"places" nullable:"false" doc:"Nearest first."`
	Presets []reglogin.Preset    `json:"presets" nullable:"false" doc:"Registries Kild knows, with what each needs. The last is any other."`
	GitHub  bool                 `json:"github" doc:"Connect GitHub is set up (registry.github.client_id)."`
	AppNote string               `json:"appNote,omitempty" doc:"What is known of using Kild's GitHub App for ghcr.io."`
	For     *RegistryLoginFor    `json:"for,omitempty" doc:"With image."`
}

// OldRegistryLogins is a login setting from before there was a list.
type OldRegistryLogins struct {
	ID      string   `json:"id" doc:"The component instance, or registry.mirror.logins."`
	Title   string   `json:"title"`
	Hosts   []string `json:"hosts" nullable:"false"`
	Problem string   `json:"problem,omitempty" doc:"Why it cannot be moved."`
}

type registryLoginIn struct {
	Scope     string `json:"scope,omitempty" enum:"instance,workspace,project" doc:"Where to keep it. Default: instance."`
	ScopeID   string `json:"scopeId,omitempty" maxLength:"64" doc:"The workspace's or project's id."`
	Host      string `json:"host,omitempty" maxLength:"512" example:"ghcr.io" doc:"The registry. An image or an address is understood too. Not needed with a Docker config."`
	Path      string `json:"path,omitempty" maxLength:"255" doc:"Only for images under this path."`
	Username  string `json:"username,omitempty" maxLength:"512"`
	Token     string `json:"token" maxLength:"262144" doc:"The token, or a whole Docker config.json: then every login in it is added."`
	Image     string `json:"image,omitempty" maxLength:"512" doc:"An image the login is for: the check looks whether it can be read."`
	SkipCheck bool   `json:"skipCheck,omitempty" doc:"Keep it although the registry was not asked."`
}

func (in *registryLoginIn) entry() reglogin.Entry {
	at := reglogin.Place{Scope: in.Scope, ID: in.ScopeID}
	if at.Scope == "" || at.Scope == "instance" {
		at = reglogin.Instance
	}
	return reglogin.Entry{Place: at, Host: in.Host, Path: in.Path, Username: in.Username, Token: in.Token, Image: in.Image, SkipCheck: in.SkipCheck}
}

// loginPlace checks that the caller may do act where a login is kept.
func (s *Server) loginPlace(ctx context.Context, act authz.Action, at reglogin.Place) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	if at.Scope != "instance" && at.ID == "" {
		return problem(http.StatusUnprocessableEntity, "invalid", "Which "+at.Scope+"?", "scopeId is empty. Send the id of the "+at.Scope+" the login is for, or scope instance.")
	}
	if at.Scope == "workspace" {
		_, err = s.Authz.Workspace(ctx, p, act, at.ID)
		return err
	}
	r, err := s.Authz.Scope(ctx, config.Ref{Scope: config.Scope(at.Scope), ID: at.ID})
	if err != nil {
		return err
	}
	return s.Authz.Check(ctx, p, act, r)
}

func (s *Server) auditLogin(ctx context.Context, action string, l *reglogin.Login) {
	e := audit.Entry{Action: "registry.login." + action, TargetKind: "registry_login", TargetID: l.ID, TargetName: l.Host, Meta: map[string]any{"scope": l.Scope, "scopeId": l.ScopeID, "path": l.Path, "kind": l.Kind}}
	switch l.Scope {
	case "workspace":
		e.WorkspaceID = l.ScopeID
	case "project":
		e.ProjectID = l.ScopeID
	}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, e); err != nil {
		s.log.Warn("audit", "action", e.Action, "err", err)
	}
}

// registryLogins is the list for a project, a workspace or the instance.
func (s *Server) registryLogins(ctx context.Context, p *auth.Principal, projectID, workspaceID, img string, uses bool) (*RegistryLoginsView, error) {
	out := &RegistryLoginsView{Places: []RegistryLoginPlace{}, Items: []RegistryLoginView{}, Presets: reglogin.Presets(),
		GitHub: strings.TrimSpace(reglogin.SetGitHubClient.Get(s.cfg, config.Instance)) != ""}
	add := func(scope config.Scope, id, name string, r authz.Resource) error {
		manage, err := s.Authz.Can(ctx, p, authz.Manage, r)
		out.Places = append(out.Places, RegistryLoginPlace{Scope: string(scope), ScopeID: id, Name: name, Manage: manage})
		return err
	}
	if projectID != "" {
		pr, err := s.Authz.Project(ctx, p, authz.Read, projectID)
		if err != nil {
			return nil, err
		}
		if err := add(config.ScopeProject, pr.ID, pr.Name, authz.ProjectResource(pr)); err != nil {
			return nil, err
		}
		workspaceID = pr.WorkspaceID
	}
	if workspaceID != "" {
		w, err := s.st.GetWorkspace(ctx, workspaceID)
		if err != nil {
			return nil, err
		}
		r := authz.Resource{Kind: authz.KindWorkspace, ID: w.ID, WorkspaceID: w.ID}
		if projectID == "" {
			if err := s.Authz.Check(ctx, p, authz.Read, r); err != nil {
				return nil, err
			}
		}
		if err := add(config.ScopeWorkspace, w.ID, w.Name, r); err != nil {
			return nil, err
		}
	}
	if err := add(config.ScopeInstance, "", "This Kild", authz.Resource{Kind: authz.KindInstance}); err != nil {
		return nil, err
	}
	pick, err := s.regs.Picker(ctx)
	if err != nil {
		return nil, err
	}
	places := make([]reglogin.Place, len(out.Places))
	for i, pl := range out.Places {
		places[i] = reglogin.Place{Scope: pl.Scope, ID: pl.ScopeID}
	}
	var by map[string][]RegistryLoginUse
	if uses {
		if by, err = s.registryLoginUses(ctx, p, pick); err != nil {
			return nil, err
		}
	}
	for _, l := range pick.At(places) {
		pl := out.Places[slices.Index(places, reglogin.Place{Scope: l.Scope, ID: l.ScopeID})]
		if !pl.Manage {
			l.Username, l.Hint = "", ""
		}
		u := by[l.ID]
		if u == nil {
			u = []RegistryLoginUse{}
		}
		out.Items = append(out.Items, RegistryLoginView{Login: l, Place: pl.Name, Uses: u})
	}
	if out.Places[len(out.Places)-1].Manage { // it may name the owner of another project's image
		out.AppNote = s.regs.AppNote()
	}
	if img = strings.TrimSpace(img); img != "" {
		f := &RegistryLoginFor{Image: img}
		f.Host, f.Path, _ = reglogin.Split(img)
		f.Own = f.Host == image.LoginHost(registry.RefHost(s.cfg))
		if l := pick.Login(places, img); l != nil && !f.Own {
			f.LoginID = l.ID
			switch {
			case l.Ended != "":
				f.Problem = "The sign-in with GitHub ended: " + l.Ended + ". Connect GitHub again."
			case l.Check != nil && !l.Check.OK && l.Check.Code != reglogin.CodeUnreachable && l.Check.Code != reglogin.CodeLimited:
				f.Problem = l.Check.Title + ". " + l.Check.Message
			}
		}
		out.For = f
	}
	return out, nil
}

// registryLoginUses is which login every service and database gets that p can
// see, in three queries for all of them.
func (s *Server) registryLoginUses(ctx context.Context, p *auth.Principal, pick *reglogin.Picker) (map[string][]RegistryLoginUse, error) {
	out := map[string][]RegistryLoginUse{}
	f := store.ProjectFilter{UserID: p.User.ID}
	if s.isAdmin(ctx, p) {
		f.UserID = ""
	}
	projects, ids := map[string]*domain.Project{}, []string{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListProjects(ctx, f, page)
		if err != nil {
			return nil, err
		}
		for _, pr := range list.Items {
			if p.Token != nil { // a token of one project sees that one; a person sees what the query found
				if ok, err := s.Authz.Can(ctx, p, authz.Read, authz.ProjectResource(pr)); err != nil {
					return nil, err
				} else if !ok {
					continue
				}
			}
			projects[pr.ID], ids = pr, append(ids, pr.ID)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	if len(ids) == 0 {
		return out, nil
	}
	envs, err := s.st.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	envIDs := make([]string, len(envs))
	for i, e := range envs {
		envIDs[i] = e.ID
	}
	heads, err := s.st.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	for _, e := range envs {
		rev, pr := heads[e.ID], projects[e.ProjectID]
		if rev == nil || rev.Document == nil {
			continue
		}
		places := []reglogin.Place{{Scope: "project", ID: pr.ID}, {Scope: "workspace", ID: pr.WorkspaceID}, reglogin.Instance}
		for id, r := range rev.Document.Resources {
			img := ""
			if r.Kind == domain.KindService || r.Kind == domain.KindDatabase {
				img = imageOfSpec(r)
			}
			if img == "" {
				continue
			}
			if l := pick.Login(places, img); l != nil {
				out[l.ID] = append(out[l.ID], RegistryLoginUse{ProjectID: pr.ID, ProjectName: pr.Name, EnvironmentID: e.ID, EnvironmentName: e.Name, ResourceID: id, Name: r.Name, Image: img})
			}
		}
	}
	for _, u := range out {
		slices.SortFunc(u, func(a, b RegistryLoginUse) int {
			return strings.Compare(a.ProjectName+"\x00"+a.EnvironmentName+"\x00"+a.Name+a.ResourceID, b.ProjectName+"\x00"+b.EnvironmentName+"\x00"+b.Name+b.ResourceID)
		})
	}
	return out, nil
}

// ---- the settings from before ----

const oldMirrorLogins = "registry.mirror.logins"

// registryAuthOf reads a container backend's registryAuth setting, here or at its agent.
func (s *Server) registryAuthOf(ctx context.Context, v ComponentView) (string, error) {
	if deploy.OnAgent(v.ID) {
		ac, ok := s.agentOf(v.Node).(interface {
			RegistryAuth(ctx context.Context, name string) (string, error)
		})
		if !ok {
			return "", errors.New("the kild agent does not answer. Look at it with: sudo systemctl status kild-agent")
		}
		raw, err := ac.RegistryAuth(ctx, v.Name)
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return "", errors.New("the kild agent there is older than this Kild and cannot hand the setting over. Update it, then try again")
		}
		return raw, err
	}
	_, raw, err := s.host.SecretConfig(v.ID)
	var c struct {
		RegistryAuth string `json:"registryAuth"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &c)
	}
	return c.RegistryAuth, err
}

type oldLogins struct {
	OldRegistryLogins
	raw  string // the logins to move
	keep string // the setting without them: c/kubernetes' login for Kild's own registry, which stays
	view ComponentView
}

// splitOwn takes the logins for own, the address Kild's own registry has for a
// cluster, out of a Docker config: they are the setting's to keep.
func splitOwn(raw, own string) (rest, kept string, err error) {
	var c map[string]json.RawMessage
	var auths, mine map[string]json.RawMessage
	if own == "" || json.Unmarshal([]byte(raw), &c) != nil || json.Unmarshal(c["auths"], &auths) != nil {
		return raw, "", nil // ParseDockerConfig says what is wrong with it
	}
	for key, v := range auths {
		if h, _, err := reglogin.Host(key); err == nil && h == image.LoginHost(own) {
			if mine == nil {
				mine = map[string]json.RawMessage{}
			}
			mine[key] = v
			delete(auths, key)
		}
	}
	if mine == nil {
		return raw, "", nil
	}
	b, err := json.Marshal(map[string]any{"auths": mine})
	if err != nil || len(auths) == 0 {
		return "", string(b), err
	}
	r, err := json.Marshal(map[string]any{"auths": auths})
	return string(r), string(b), err
}

// oldRegistryLogins finds every login setting from before there was a list.
func (s *Server) oldRegistryLogins(ctx context.Context) ([]oldLogins, error) {
	recs, err := s.st.ListComponentInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	var views []ComponentView
	byID := map[string]*domain.ComponentInstance{}
	for _, r := range recs {
		byID[r.ID] = r
	}
	for _, snap := range s.host.List() {
		if strings.HasPrefix(snap.Component, deploy.KindContainer+"/") {
			views = append(views, s.componentView(ctx, snap, byID[snap.ID]))
		}
	}
	views = append(views, s.agentViews(ctx, recs)...)
	views = append(views, s.nodeViews(ctx)...)
	var out []oldLogins
	add := func(o oldLogins, err error) {
		o.Hosts = []string{}
		var list []image.DockerLogin
		if err == nil {
			list, err = image.ParseDockerConfig(o.raw)
		}
		if err != nil {
			o.Problem = sentenceOf(err)
		}
		for _, l := range list {
			if h := strings.TrimSuffix(l.Host+"/"+l.Path, "/"); !slices.Contains(o.Hosts, h) {
				o.Hosts = append(o.Hosts, h)
			}
		}
		out = append(out, o)
	}
	for _, v := range views {
		if !slices.Contains(v.SecretsSet, "/registryAuth") {
			continue
		}
		title := v.Name
		if v.NodeName != "" {
			title += " on " + v.NodeName
		}
		raw, err := s.registryAuthOf(ctx, v)
		keep := ""
		if err == nil {
			var c struct{ RegistryAddress string }
			_ = json.Unmarshal(v.Config, &c) // only c/kubernetes has one
			raw, keep, err = splitOwn(raw, c.RegistryAddress)
		}
		if err == nil && strings.TrimSpace(raw) == "" {
			continue
		}
		add(oldLogins{OldRegistryLogins{ID: v.ID, Title: title}, raw, keep, v}, err)
	}
	if raw := registry.MirrorLogins(s.cfg); strings.TrimSpace(raw) != "" {
		add(oldLogins{OldRegistryLogins: OldRegistryLogins{ID: oldMirrorLogins, Title: "Pull-through cache"}, raw: raw}, nil)
	}
	return out, nil
}

// clearOldLogins empties a setting whose logins are in the list now.
func (s *Server) clearOldLogins(ctx context.Context, o oldLogins) error {
	if o.ID == oldMirrorLogins {
		if err := s.cfg.Reset(config.Ref{Scope: config.ScopeInstance}, oldMirrorLogins); err != nil {
			return err
		}
		if registry.MirrorLogins(s.cfg) != "" {
			return errors.New("registry.mirror.logins is set in Kild's config file or its environment. Take it out there and restart Kild")
		}
		return nil
	}
	var c map[string]json.RawMessage
	if err := json.Unmarshal(o.view.Config, &c); err != nil {
		return err
	}
	c["registryAuth"] = json.RawMessage("null") // clears a secret (schema.MergeSecrets)
	if o.keep != "" {
		b, err := json.Marshal(o.keep)
		if err != nil {
			return err
		}
		c["registryAuth"] = b
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if deploy.OnAgent(o.ID) {
		_, err = s.configureAgent(ctx, o.ID, raw)
		return err
	}
	_, err = s.host.Update(ctx, o.ID, component.UpdateRequest{Config: raw})
	return err
}

// ---- operations ----

func (s *Server) registerRegistryLogins() {
	tags := []string{"Registry logins"}
	type loginsIn struct {
		ProjectID   string `query:"projectId" doc:"The logins that count for this project: its own, its workspace's and the instance's."`
		WorkspaceID string `query:"workspaceId" doc:"The logins that count for this workspace."`
		Image       string `query:"image" maxLength:"512" doc:"Also say which login this image gets."`
		Uses        bool   `query:"uses" doc:"Also list which services use each login."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-registry-logins", Method: http.MethodGet, Path: "/v1/registry-logins", Tags: tags,
		Summary: "Registry logins", Description: "The logins for container registries that count in a place, nearest first. The nearest one that fits an image is used: the project's, then the workspace's, then the instance's, and among those of one place the one with the longest path. " +
			"Tokens are never returned. Live: registry.login.updated on config.<scope>.<id>."},
		func(ctx context.Context, in *loginsIn) (*struct{ Body RegistryLoginsView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.registryLogins(ctx, p, in.ProjectID, in.WorkspaceID, in.Image, in.Uses)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body RegistryLoginsView }{*v}, nil
		})

	type addOut struct {
		Body struct {
			Login    *reglogin.Login    `json:"login,omitempty"`
			Imported *reglogin.Imported `json:"imported,omitempty" doc:"With a Docker config as the token."`
		}
	}
	type addRegistryLoginIn struct{ Body registryLoginIn }
	huma.Register(s.api, huma.Operation{OperationID: "add-registry-login", Method: http.MethodPost, Path: "/v1/registry-logins", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Add a registry login", Description: "Asks the registry first and keeps the login when it is taken. Refused: 422 registry_check_failed, with what is wrong and how to fix it (skipCheck keeps it all the same). " +
			"A whole Docker config.json as the token adds every login in it."},
		func(ctx context.Context, in *addRegistryLoginIn) (*addOut, error) {
			e, out := in.Body.entry(), &addOut{}
			if err := s.loginPlace(ctx, authz.Manage, e.Place); err != nil {
				return nil, s.fail(err)
			}
			if reglogin.IsDockerConfig(e.Token) {
				got, err := s.regs.Import(ctx, e.Place, e.Token, e.SkipCheck)
				for i := range got.Added {
					s.auditLogin(ctx, "added", &got.Added[i])
				}
				out.Body.Imported = &got
				return out, s.fail(err)
			}
			l, err := s.regs.Add(ctx, e)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditLogin(ctx, "added", l)
			out.Body.Login = l
			return out, nil
		})

	type checkOut struct{ Body reglogin.Result }
	huma.Register(s.api, huma.Operation{OperationID: "check-registry-login", Method: http.MethodPost, Path: "/v1/registry-logins/check", Tags: tags,
		Summary: "Check a login without keeping it", Description: "Asks the registry whether it takes the login, and with image whether it can read that one. The answer tells a wrong token from one without the right permission and from an image that does not exist."},
		func(ctx context.Context, in *addRegistryLoginIn) (*checkOut, error) {
			e := in.Body.entry()
			if err := s.loginPlace(ctx, authz.Manage, e.Place); err != nil {
				return nil, s.fail(err)
			}
			r, err := s.regs.Check(ctx, e)
			return &checkOut{r}, s.fail(err)
		})

	// saved loads a login the caller may change.
	saved := func(ctx context.Context, id string) (*reglogin.Login, error) {
		l, err := s.regs.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := s.loginPlace(ctx, authz.Manage, reglogin.Place{Scope: l.Scope, ID: l.ScopeID}); err != nil {
			return nil, err
		}
		return l, nil
	}
	type checkSavedIn struct {
		ID    string `path:"id"`
		Image string `query:"image" maxLength:"512" doc:"Also look whether it can read this image."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "check-saved-registry-login", Method: http.MethodPost, Path: "/v1/registry-logins/{id}/check", Tags: tags,
		Summary: "Check a login again", Description: "Asks its registry and keeps in the list whether it takes the login. What it says about the image is only in the answer."},
		func(ctx context.Context, in *checkSavedIn) (*checkOut, error) {
			if _, err := saved(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			r, err := s.regs.CheckSaved(ctx, in.ID, in.Image)
			return &checkOut{r}, s.fail(err)
		})

	type editRegistryLoginIn struct {
		ID   string `path:"id"`
		Body struct {
			Username  *string `json:"username,omitempty" maxLength:"512"`
			Token     *string `json:"token,omitempty" maxLength:"262144" doc:"Left out: the token stays."`
			Path      *string `json:"path,omitempty" maxLength:"255"`
			Image     string  `json:"image,omitempty" maxLength:"512"`
			SkipCheck bool    `json:"skipCheck,omitempty"`
		}
	}
	type loginOut struct{ Body reglogin.Login }
	huma.Register(s.api, huma.Operation{OperationID: "edit-registry-login", Method: http.MethodPatch, Path: "/v1/registry-logins/{id}", Tags: tags,
		Summary: "Change a registry login", Description: "Replaces the token, the user name or the path, after asking the registry. What uses the login gets the new one with its next pull; pulls that run go on with the old one."},
		func(ctx context.Context, in *editRegistryLoginIn) (*loginOut, error) {
			if _, err := saved(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			l, err := s.regs.Edit(ctx, in.ID, reglogin.Change{Username: b.Username, Token: b.Token, Path: b.Path, Image: b.Image, SkipCheck: b.SkipCheck})
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditLogin(ctx, "changed", l)
			return &loginOut{*l}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "remove-registry-login", Method: http.MethodDelete, Path: "/v1/registry-logins/{id}", Tags: tags,
		Summary: "Remove a registry login", Description: "Services that run go on. One that has to pull its private image again, after sleeping, moving or on a new deployment, cannot until there is another login: GET /v1/registry-logins?uses=true says which use it."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			if _, err := saved(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.regs.Remove(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditLogin(ctx, "removed", l)
			return nil, nil
		})

	type connectGitHubIn struct {
		Body struct {
			Scope   string `json:"scope,omitempty" enum:"instance,workspace,project" doc:"Where to keep the login. Default: instance."`
			ScopeID string `json:"scopeId,omitempty" maxLength:"64"`
			ID      string `json:"id,omitempty" maxLength:"64" doc:"A connected account to sign in again: it stays where it is."`
			Path    string `json:"path,omitempty" maxLength:"255" doc:"Only for images under this path."`
			Image   string `json:"image,omitempty" maxLength:"512" doc:"An image it is for."`
		}
	}
	type flowOut struct{ Body reglogin.Flow }
	huma.Register(s.api, huma.Operation{OperationID: "connect-registry-github", Method: http.MethodPost, Path: "/v1/registry-logins/github", Tags: tags,
		Summary: "Connect GitHub for ghcr.io", Description: "Starts GitHub's device sign-in with the one scope read:packages. Show userCode, open verificationUrl, and ask GET /v1/registry-logins/github/{id} every intervalMs until it is connected or failed. Needs registry.github.client_id."},
		func(ctx context.Context, in *connectGitHubIn) (*flowOut, error) {
			b := in.Body
			c := reglogin.Connect{Place: (&registryLoginIn{Scope: b.Scope, ScopeID: b.ScopeID}).entry().Place, ID: b.ID, Path: b.Path, Image: b.Image}
			if b.ID != "" {
				if _, err := saved(ctx, b.ID); err != nil {
					return nil, s.fail(err)
				}
			} else if err := s.loginPlace(ctx, authz.Manage, c.Place); err != nil {
				return nil, s.fail(err)
			}
			f, err := s.regs.ConnectGitHub(ctx, store.Actor(ctx), c)
			if err != nil {
				return nil, s.fail(err)
			}
			return &flowOut{*f}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-registry-github", Method: http.MethodGet, Path: "/v1/registry-logins/github/{id}", Tags: tags,
		Summary: "How connecting GitHub is going", Description: "Connected only after GitHub's registry itself took the sign-in."},
		func(ctx context.Context, in *idPath) (*flowOut, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			f, fresh, err := s.regs.GitHubFlow(ctx, store.Actor(ctx), in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if fresh && f.Login != nil {
				s.auditLogin(ctx, "connected", f.Login)
			}
			return &flowOut{*f}, nil
		})

	type oldOut struct {
		Body struct {
			Items []OldRegistryLogins `json:"items" nullable:"false"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-old-registry-logins", Method: http.MethodGet, Path: "/v1/registry-logins/old", Tags: tags,
		Summary: "Logins in the old settings", Description: "Registry logins still kept as JSON in the registryAuth setting of a container backend or in registry.mirror.logins. They go on working, after the logins of the list."},
		func(ctx context.Context, _ *empty) (*oldOut, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.oldRegistryLogins(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &oldOut{}
			out.Body.Items = []OldRegistryLogins{}
			for _, o := range list {
				out.Body.Items = append(out.Body.Items, o.OldRegistryLogins)
			}
			return out, nil
		})
	type movedOut struct {
		Body struct {
			Added []reglogin.Login    `json:"added" nullable:"false"`
			Kept  []string            `json:"kept" nullable:"false" doc:"Registries that had the same login in the list already."`
			Left  []OldRegistryLogins `json:"left" nullable:"false" doc:"Settings that stayed as they are, each with the reason."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "move-old-registry-logins", Method: http.MethodPost, Path: "/v1/registry-logins/old/move", Tags: tags,
		Summary: "Move the old logins into the list", Description: "Copies every login of the old settings into the instance's list, then empties each setting whose logins all arrived. Safe to run again."},
		func(ctx context.Context, _ *empty) (*movedOut, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.loginPlace(ctx, authz.Manage, reglogin.Instance); err != nil {
				return nil, s.fail(err)
			}
			list, err := s.oldRegistryLogins(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &movedOut{}
			out.Body.Added, out.Body.Kept, out.Body.Left = []reglogin.Login{}, []string{}, []OldRegistryLogins{}
			moved := map[string]bool{}
			for _, o := range list {
				if o.Problem == "" {
					got, err := s.regs.Import(ctx, reglogin.Instance, o.raw, true)
					switch {
					case err != nil:
						o.Problem = sentenceOf(err)
					case len(got.Skipped) > 0:
						o.Problem = "Not every login could be moved, so the setting stays: " + strings.Join(got.Skipped, "; ")
					case len(got.Other) > 0:
						o.Problem = "The list has another login for " + strings.Join(got.Other, " and ") + ", so this setting stays and comes after it. If it is still needed, limit one of the two to a path; if not, empty it in the component's settings."
					}
					for _, l := range got.Added {
						moved[strings.TrimSuffix(l.Host+"/"+l.Path, "/")] = true
						s.auditLogin(ctx, "added", &l)
						out.Body.Added = append(out.Body.Added, l)
					}
					for _, h := range got.Kept {
						if !moved[h] && !slices.Contains(out.Body.Kept, h) { // two backends often have the same file
							out.Body.Kept = append(out.Body.Kept, h)
						}
					}
				}
				if o.Problem == "" {
					if err := s.clearOldLogins(ctx, o); err != nil {
						o.Problem = fmt.Sprintf("Its logins are in the list now, but the setting could not be emptied: %s", sentenceOf(err))
					}
				}
				if o.Problem != "" {
					out.Body.Left = append(out.Body.Left, o.OldRegistryLogins)
				}
			}
			return out, nil
		})
}
