package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/gates"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/teams"
	"github.com/lu2000luk/kild/plugins/source/github"
)

// Sources: the GitHub App every member deploys through. An admin creates the
// App in one click (GitHub's manifest flow, ops_build.go); anyone installs it
// on more accounts or grants it more repositories on GitHub; everyone picks
// from every repository it can see. Connecting a personal GitHub account is
// optional and is single sign-on's link flow (core/sso, the same App): its
// sealed token lists "your" repositories first, and its login attributes pushes.
//
// Docs used: https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest,
// https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-user-access-token-for-a-github-app,
// https://docs.github.com/en/apps/using-github-apps/installing-a-github-app-from-a-third-party,
// https://docs.github.com/en/rest/apps/installations.

const (
	githubSectionPath = "/settings?section=sources.github"
)

// sources.github.share values (the setting is core/teams/source.go's).
const (
	shareMembers = "members"
	shareAdmins  = "admins"
	shareGrants  = "grants"
)

var (
	setGitHubCache = config.NewDuration("sources.github.cache_ttl", 30*time.Second, config.UnitOf("ms"), config.Range(0, 3_600_000),
		config.Desc("Repository list cache", "How long the repository picker reuses the list it read from GitHub, GitLab, Gitea or git (Refresh skips it). 0: read it every time."))
	setGitHubTimeout = config.NewDuration("sources.github.timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000),
		config.Desc("GitHub request timeout", "How long reading the App, its installations or its repositories may take."))
)

type sourcesState struct {
	mu    sync.Mutex
	repos map[string]cachedRepos // instance id → its repositories
	other map[string]cachedList  // the same of the other sources (ops_sources_pick.go)
	yours map[string]cachedYours // user id + "/" + instance id → the repositories they can access
}

type cachedYours struct {
	at  time.Time
	ids map[int64]bool
}

type cachedRepos struct {
	at    time.Time
	repos *github.Repos
}

// GitHubSources is the Sources screen: the Apps, where they are installed, and you.
type GitHubSources struct {
	CanManage         bool           `json:"canManage" doc:"You may create and delete GitHub Apps (instance admins)."`
	CanUse            bool           `json:"canUse" doc:"You may list and deploy the Apps' repositories (sources.github.share)."`
	Share             string         `json:"share" enum:"members,admins,grants"`
	WebhooksReachable bool           `json:"webhooksReachable" doc:"False: forges cannot reach the webhook address (build.webhook_url, else build.public_url), so Kild polls for pushes instead of receiving webhooks."`
	PublicURL         string         `json:"publicUrl" doc:"The webhook address in effect: forges deliver to <publicUrl>/webhooks/<instance>."`
	CallbackURL       string         `json:"callbackUrl" doc:"The callback address in effect (build.callback_url, else build.public_url, else this request's address)."`
	ConnectURL        string         `json:"connectUrl" doc:"Open it to connect your GitHub account (single sign-on's link flow). Empty: no GitHub sign-in provider is set up yet (an admin adds one in Team → Single sign-on)."`
	Apps              []GitHubApp    `json:"apps"`
	Account           *GitHubAccount `json:"account" doc:"Your connected GitHub account; null when not connected."`
}

// GitHubApp is one g/github instance and what GitHub says about its App.
type GitHubApp struct {
	InstanceID    string                      `json:"instanceId"`
	Name          string                      `json:"name"`
	Running       bool                        `json:"running"`
	Problem       string                      `json:"problem,omitempty" doc:"Why the App could not be read, and the fix."`
	AppName       string                      `json:"appName"`
	Slug          string                      `json:"slug"`
	Owner         string                      `json:"owner"`
	HTMLURL       string                      `json:"htmlUrl"`
	SettingsURL   string                      `json:"settingsUrl"`
	InstallURL    string                      `json:"installUrl" doc:"Install the App on another account or organization, or grant it more repositories."`
	WebURL        string                      `json:"webUrl"`
	RepoCount     int                         `json:"repoCount"`
	Installations []github.InstallationStatus `json:"installations"`
	Access        *gates.SourceAccess         `json:"access" doc:"Whether approve-from-GitHub works (the App's checks: write permission), and the steps left; null when unknown. Cached for gates.github.access_recheck; refresh=true reads GitHub again."`
}

// GitHubAccount is your GitHub account, linked through single sign-on.
type GitHubAccount struct {
	Login       string    `json:"login"`
	ProviderID  string    `json:"providerId" doc:"The sign-in provider it is linked through; unlink with DELETE /v1/me/identities/{providerId}."`
	ConnectedAt time.Time `json:"connectedAt"`
	HasToken    bool      `json:"hasToken" doc:"Kild can read GitHub as you, so the picker lists your repositories first."`
}

// GitHubRepo is one repository in the picker.
type GitHubRepo struct {
	InstanceID     string    `json:"instanceId"`
	InstallationID int64     `json:"installationId"`
	ID             string    `json:"id"`
	FullName       string    `json:"fullName"`
	Owner          string    `json:"owner"`
	Name           string    `json:"name"`
	OwnerAvatarURL string    `json:"ownerAvatarUrl"`
	Private        bool      `json:"private"`
	DefaultBranch  string    `json:"defaultBranch"`
	WebURL         string    `json:"webUrl"`
	Description    string    `json:"description"`
	PushedAt       time.Time `json:"pushedAt"`
	Yours          bool      `json:"yours" doc:"Your connected GitHub account can access it (listed first)."`
}

func (s *Server) registerSources() {
	ss := &sourcesState{repos: map[string]cachedRepos{}, other: map[string]cachedList{}, yours: map[string]cachedYours{}}
	s.registerSourcePicker(ss)
	s.src = ss // repoGate (ops_envs_sources.go) reads the same repository cache
	tags := []string{"Sources"}

	type statusIn struct {
		Refresh bool `query:"refresh" doc:"Skip the repository cache too."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-github-sources", Method: http.MethodGet, Path: "/v1/sources/github", Tags: tags,
		Summary: "GitHub Apps and your GitHub account",
		Description: "Every g/github instance with its App, the accounts and organizations it is installed on and their repository counts, " +
			"whether webhooks can arrive, what you may do (sources.github.share) and your connected GitHub account."},
		func(ctx context.Context, in *statusIn) (*struct{ Body *GitHubSources }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.Refresh {
				ss.forget()
			}
			share, _ := s.cfg.Resolve("sources.github.share", config.Instance).Value.(string)
			out := &GitHubSources{Share: share, Apps: []GitHubApp{}}
			out.PublicURL = s.forgeWebhookBase(ctx)
			out.CallbackURL = s.forgeCallbackBase(ctx)
			out.WebhooksReachable = isPublicURL(out.PublicURL)
			out.CanManage = s.isAdmin(ctx, p)
			for _, snap := range s.githubInstances(ctx) {
				app, _ := s.sourcesGithubApp(ctx, snap)
				if app.Running && s.gates != nil {
					app.Access, _ = s.gates.Access(ctx, snap.ID, in.Refresh)
				}
				out.Apps = append(out.Apps, app)
				if !out.CanUse && s.mayUseGitHub(ctx, p, snap.ID, "") == nil {
					out.CanUse = true
				}
			}
			out.Account, out.ConnectURL = s.githubLink(ctx, p.User.ID)
			return &struct{ Body *GitHubSources }{out}, nil
		})

	type reposIn struct {
		Q         string `query:"q" doc:"Only repositories whose owner/name or description contains this (case ignored)."`
		ProjectID string `query:"projectId" doc:"The project you are adding to: sources.github.share=grants checks its component grants."`
		Refresh   bool   `query:"refresh" doc:"Read GitHub now instead of the cache (sources.github.cache_ttl)."`
	}
	type reposOut struct {
		Body struct {
			Items    []GitHubRepo `json:"items" doc:"Yours first (with a connected account), then most recently pushed."`
			Problems []string     `json:"problems" doc:"Installations or Apps that could not be read; the rest are listed."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-github-repositories", Method: http.MethodGet, Path: "/v1/sources/github/repositories", Tags: tags,
		Summary: "Repositories you can deploy from GitHub",
		Description: "Every repository of every installation of every GitHub App you may use (sources.github.share). " +
			"To add repositories, install the App on another account or grant it more repositories on GitHub (installUrl of GET /v1/sources/github)."},
		func(ctx context.Context, in *reposIn) (*reposOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if in.ProjectID != "" {
				proj, err := s.st.GetProject(ctx, in.ProjectID)
				if err != nil {
					return nil, s.fail(err)
				}
				if err := s.Authz.Check(ctx, p, authz.Read, authz.Resource{Kind: authz.KindProject, ID: proj.ID, WorkspaceID: proj.WorkspaceID}); err != nil {
					return nil, s.fail(err)
				}
			}
			insts := s.githubInstances(ctx)
			if len(insts) == 0 {
				return nil, problem(http.StatusNotFound, "no_github_app", "GitHub is not connected",
					"No GitHub App is set up on this instance, so there is nothing to list. An admin creates one in one click in Settings → GitHub → Create GitHub App. Public repositories still deploy by pasting their URL.")
			}
			out := &reposOut{}
			out.Body.Items, out.Body.Problems = []GitHubRepo{}, []string{}
			var denied error
			used := 0
			for _, snap := range insts {
				if err := s.mayUseGitHub(ctx, p, snap.ID, in.ProjectID); err != nil {
					denied = err
					continue
				}
				used++
				if snap.State != component.StateServing {
					out.Body.Problems = append(out.Body.Problems, notRunning(snap))
					continue
				}
				list, err := s.githubRepos(ctx, ss, snap.ID, in.Refresh)
				if err != nil {
					out.Body.Problems = append(out.Body.Problems, fmt.Sprintf("%s: %v", snap.Name, err))
					continue
				}
				out.Body.Problems = append(out.Body.Problems, list.Problems...)
				out.Body.Items = append(out.Body.Items, repoViews(snap.ID, list.Repositories, s.yourRepos(ctx, ss, p.User.ID, snap.ID, in.Refresh))...)
			}
			if used == 0 && denied != nil {
				return nil, s.fail(denied)
			}
			out.Body.Items = filterRepos(out.Body.Items, in.Q)
			sortRepos(out.Body.Items)
			if len(out.Body.Items) == 0 && len(out.Body.Problems) > 0 && in.Q == "" {
				return nil, problem(http.StatusBadGateway, "github_unavailable", "Could not read GitHub", strings.Join(out.Body.Problems, " "))
			}
			return out, nil
		})

	type accessIn struct {
		Refresh bool `query:"refresh" doc:"Ask the forges now instead of the cache (Check again)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-source-access", Method: http.MethodGet, Path: "/v1/sources/access", Tags: tags,
		Summary: "Whether approve-from-GitHub can work",
		Description: "For every source provider that does approval checks (GitHub: a check run with Approve and Reject buttons), whether its App has the permission they need " +
			"(GitHub: checks: write) and every installation accepted it, with the links that fix it. Read from a cache (gates.github.access_recheck); refresh=true asks GitHub now. " +
			"Live: source.access on the instance topic whenever it changes (also right after an installation accepts new permissions)."},
		func(ctx context.Context, in *accessIn) (*struct{ Body []*gates.SourceAccess }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []*gates.SourceAccess }{s.gates.AllAccess(ctx, in.Refresh)}, nil
		})
}

func (ss *sourcesState) forget() {
	ss.mu.Lock()
	clear(ss.repos)
	clear(ss.other)
	ss.mu.Unlock()
}

func (s *Server) isAdmin(ctx context.Context, p *auth.Principal) bool {
	return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindComponent}) == nil
}

// mayUseGitHub decides sources.github.share (defined by the teams agent in
// core/teams/source.go). With a project, teams.MayUseSource decides (one
// call: workspace overrides, grants). Without one (the Sources screen, a
// project-less listing) the instance value applies, and grants count when
// they name you or a workspace or project you belong to.
func (s *Server) mayUseGitHub(ctx context.Context, p *auth.Principal, instanceID, projectID string) error {
	if projectID != "" {
		proj, err := s.st.GetProject(ctx, projectID)
		if err != nil {
			return err
		}
		return s.Teams().MayUseSource(ctx, p, instanceID, proj)
	}
	mode, _ := s.cfg.Resolve("sources.github.share", config.Instance).Value.(string)
	if mode == "" || mode == shareMembers || s.isAdmin(ctx, p) {
		return nil
	}
	deny := problem(http.StatusForbidden, "source_not_shared", "Repositories not shared with you",
		fmt.Sprintf("This instance's GitHub repositories are limited to %s (sources.github.share is %q). Ask an admin to grant you access, "+
			"or to set sources.github.share to members in Settings → GitHub. Public repositories still deploy by pasting their URL.", map[string]string{
			shareAdmins: "admins", shareGrants: "the workspaces, projects and people the g/github instance is granted to"}[mode], mode))
	if mode != shareGrants {
		return deny
	}
	grants, err := s.st.ListComponentGrants(ctx, instanceID)
	if err != nil {
		return err
	}
	if teams.Allowed(grants, "", "", p.User.ID) {
		return nil
	}
	ms, err := s.st.ListMemberships(ctx, store.MembershipFilter{UserID: p.User.ID})
	if err != nil {
		return err
	}
	for _, m := range ms {
		ws, prj := "", ""
		if m.Scope == domain.MemberOfWorkspace {
			ws = m.ScopeID
		} else {
			prj = m.ScopeID
		}
		if teams.Allowed(grants, ws, prj, "") {
			return nil
		}
	}
	return deny
}

// githubInstances is every g/github instance with an App configured, running or not.
func (s *Server) githubInstances(ctx context.Context) []component.Snapshot {
	if s.host == nil {
		return nil
	}
	var out []component.Snapshot
	for _, snap := range s.host.List() {
		if snap.Component == github.ID && !s.githubBlank(ctx, snap.ID) {
			out = append(out, snap)
		}
	}
	slices.SortFunc(out, func(a, b component.Snapshot) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// githubBlank: a g/github instance without an App id (or client id) and a private key,
// such as one added from the component catalog. It isn't an App yet, so the UI offers
// Create GitHub App, which fills it in (githubSetupCallback).
func (s *Server) githubBlank(ctx context.Context, id string) bool {
	rc, err := s.host.Config(ctx, id)
	if err != nil {
		return false // unreadable: keep it listed, so its problem shows
	}
	var c struct {
		AppID    string `json:"appId"`
		ClientID string `json:"clientId"`
	}
	_ = json.Unmarshal(rc.Config, &c)
	return (c.AppID == "" && c.ClientID == "") || !slices.Contains(rc.SecretsSet, "/privateKey")
}

func notRunning(snap component.Snapshot) string {
	why := string(snap.State)
	if snap.Reason != "" {
		why += ": " + snap.Reason
	}
	return fmt.Sprintf("The GitHub component %s is not running (%s). Start it, or fix its settings, in Settings → Components → %s.", snap.Name, why, snap.Name)
}

func (s *Server) sourcesGithubApp(ctx context.Context, snap component.Snapshot) (GitHubApp, bool) {
	app := GitHubApp{InstanceID: snap.ID, Name: snap.Name, Running: snap.State == component.StateServing, Installations: []github.InstallationStatus{}}
	if !app.Running {
		app.Problem = notRunning(snap)
		return app, false
	}
	st, err := s.githubStatus(ctx, snap.ID)
	if err != nil {
		app.Problem = err.Error()
		return app, false
	}
	app.AppName, app.Slug, app.Owner, app.HTMLURL, app.SettingsURL, app.InstallURL, app.WebURL = st.AppName, st.Slug, st.Owner, st.HTMLURL, st.SettingsURL, st.InstallURL, st.WebURL
	app.Installations = st.Installations
	for _, in := range st.Installations {
		app.RepoCount += in.RepoCount
	}
	return app, st.OAuth
}

func (s *Server) githubStatus(ctx context.Context, inst string) (*github.AppStatus, error) {
	var st github.AppStatus
	return &st, s.githubCall(ctx, inst, http.MethodGet, github.PathStatus, nil, &st)
}

func (s *Server) githubRepos(ctx context.Context, ss *sourcesState, inst string, refresh bool) (*github.Repos, error) {
	ttl := setGitHubCache.Get(s.cfg, config.Instance)
	ss.mu.Lock()
	c, ok := ss.repos[inst]
	ss.mu.Unlock()
	if ok && !refresh && time.Since(c.at) < ttl {
		return c.repos, nil
	}
	var list github.Repos
	if err := s.githubCall(ctx, inst, http.MethodGet, github.PathRepositories, nil, &list); err != nil {
		return nil, err
	}
	ss.mu.Lock()
	ss.repos[inst] = cachedRepos{at: time.Now(), repos: &list}
	ss.mu.Unlock()
	return &list, nil
}

// githubCall sends a request to a g/github instance's own routes (plugins/source/github/http.go).
func (s *Server) githubCall(ctx context.Context, inst, method, path string, body, out any) error {
	conn, err := s.host.Conn(inst)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, setGitHubTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, conn.BaseURL+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := conn.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("GitHub did not answer within sources.github.timeout (%s); retry, or raise it", setGitHubTimeout.Get(s.cfg, config.Instance))
		}
		return err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusNotFound && !bytes.Contains(data, []byte(`"error"`)) {
		return errors.New("this g/github component is older than this server and has no App status routes; update Kild")
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		return errors.New(firstNonEmpty(e.Error, fmt.Sprintf("the GitHub component answered %d", res.StatusCode)))
	}
	return json.Unmarshal(data, out)
}

// githubLink is your linked GitHub identity and the address that links one.
func (s *Server) githubLink(ctx context.Context, userID string) (*GitHubAccount, string) {
	svc := s.SSO()
	if svc == nil {
		return nil, ""
	}
	pvs, _ := svc.GitHubProviders(ctx) // sign-in on or off: linking works either way (core/sso/github_link.go)
	github := map[string]bool{}
	connect := ""
	for _, pv := range pvs {
		github[pv.ID] = true
		if connect == "" {
			connect = "/v1/sso/" + url.PathEscape(pv.ID) + "/start?" + url.Values{"link": {"true"}, "redirect": {githubSectionPath}}.Encode()
		}
	}
	ids, _ := svc.Identities(ctx, userID)
	for _, id := range ids {
		if github[id.ProviderID] {
			return &GitHubAccount{Login: id.Login, ProviderID: id.ProviderID, ConnectedAt: id.CreatedAt, HasToken: id.HasToken}, connect
		}
	}
	return nil, connect
}

// ensureGitHubLink gives a new GitHub App its GitHub provider, sign-in off, so
// anyone can connect their account at once. A failure is logged: the App works,
// and an admin can add the provider in Team → Single sign-on.
func (s *Server) ensureGitHubLink(ctx context.Context, p *auth.Principal, instanceID string) {
	if svc := s.SSO(); svc != nil && p != nil {
		if _, err := svc.EnsureGitHubProvider(ctx, p, instanceID); err != nil {
			s.log.Warn("creating the GitHub App's account-linking provider failed; add it in Team → Single sign-on", "instance", instanceID, "err", err)
		}
	}
}

// yourRepos is which of an App's repositories the user's linked GitHub account
// can access (nil without one), cached like the repository list.
func (s *Server) yourRepos(ctx context.Context, ss *sourcesState, userID, instanceID string, refresh bool) map[int64]bool {
	key := userID + "/" + instanceID
	ttl := setGitHubCache.Get(s.cfg, config.Instance)
	ss.mu.Lock()
	c, ok := ss.yours[key]
	ss.mu.Unlock()
	if ok && !refresh && time.Since(c.at) < ttl {
		return c.ids
	}
	svc := s.SSO()
	if svc == nil {
		return nil
	}
	token, _, err := svc.GitHubUserToken(ctx, userID, instanceID)
	if err != nil {
		return nil // not linked, or the token is gone: the list still works, unsorted
	}
	var out github.UserRepos
	if err := s.githubCall(ctx, instanceID, http.MethodPost, github.PathUserRepos, github.UserReposRequest{Token: token}, &out); err != nil {
		s.log.Warn("listing a user's GitHub repositories failed", "user", userID, "instance", instanceID, "err", err)
		return nil
	}
	ids := make(map[int64]bool, len(out.RepoIDs))
	for _, id := range out.RepoIDs {
		ids[id] = true
	}
	ss.mu.Lock()
	ss.yours[key] = cachedYours{at: time.Now(), ids: ids}
	ss.mu.Unlock()
	return ids
}

func repoViews(inst string, repos []github.Repo, yours map[int64]bool) []GitHubRepo {
	out := make([]GitHubRepo, 0, len(repos))
	for _, r := range repos {
		out = append(out, GitHubRepo{InstanceID: inst, InstallationID: r.InstallationID, ID: fmt.Sprint(r.ID), FullName: r.FullName, Owner: r.Owner, Name: r.Name,
			OwnerAvatarURL: r.OwnerAvatarURL, Private: r.Private, DefaultBranch: r.DefaultBranch, WebURL: r.HTMLURL, Description: r.Description,
			PushedAt: r.PushedAt, Yours: yours[r.ID]})
	}
	return out
}

func filterRepos(items []GitHubRepo, q string) []GitHubRepo {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return items
	}
	return slices.DeleteFunc(items, func(r GitHubRepo) bool {
		return !strings.Contains(strings.ToLower(r.FullName), q) && !strings.Contains(strings.ToLower(r.Description), q)
	})
}

// sortRepos: yours first, then most recently pushed, then by name.
func sortRepos(items []GitHubRepo) {
	slices.SortStableFunc(items, func(a, b GitHubRepo) int {
		if a.Yours != b.Yours {
			if a.Yours {
				return -1
			}
			return 1
		}
		if c := b.PushedAt.Compare(a.PushedAt); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.FullName), strings.ToLower(b.FullName))
	})
}

// githubAuthor attributes a push: "Ada (@octo)" when a Kild user linked that
// GitHub login (single sign-on), else the login as GitHub sent it.
func (s *Server) githubAuthor(ctx context.Context, login string) string {
	st, ok := s.st.(interface {
		FindSSOIdentityByLogin(ctx context.Context, login string) (*domain.SSOIdentity, error)
	})
	if login == "" || !ok {
		return login
	}
	id, err := st.FindSSOIdentityByLogin(ctx, login)
	if err != nil {
		return login
	}
	if u, err := s.st.GetUser(ctx, id.UserID); err == nil && u.Name != "" {
		return u.Name + " (@" + id.Login + ")"
	}
	return login
}
