package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
)

// HTTP routes g/github serves on its component socket beside the source
// contract, for the core's Sources screen and repository picker
// (core/api/ops_sources.go). They are specific to GitHub Apps, so they are not
// part of kild.source.v1. Answers are JSON; errors are {"error": "..."} with
// the message that explains what happened, why and the fix.
//
// GitHub docs used (beyond the package's list):
//   - https://docs.github.com/en/rest/apps/apps#list-installations-for-the-authenticated-app
//   - https://docs.github.com/en/rest/apps/installations#list-repositories-accessible-to-the-app-installation
//   - https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-user-access-token-for-a-github-app
//   - https://docs.github.com/en/rest/apps/installations#list-app-installations-accessible-to-the-user-access-token
//   - https://docs.github.com/en/rest/apps/installations#list-repositories-accessible-to-the-user-access-token
//   - https://docs.github.com/en/rest/apps/webhooks (get and update the App's webhook configuration, App JWT)
//   - https://docs.github.com/en/rest/apps/apps#get-the-authenticated-app (external_url, events)

// Paths of the routes, relative to the component socket.
const (
	PathStatus       = "/github/status"
	PathRepositories = "/github/repositories"
	PathUserRepos    = "/github/user-repositories"
	PathHook         = "/github/hook"
)

// Hook is what GitHub's API tells of the App's addresses (GET and PATCH
// PathHook). Only the webhook URL can be changed through the API; the
// callback, setup and redirect URLs are edited on SettingsURL.
type Hook struct {
	URL         string   `json:"url"`         // where GitHub delivers webhooks; empty: none set
	HomepageURL string   `json:"homepageUrl"` // the App's homepage (external_url)
	Events      []string `json:"events"`      // subscribed events; none: the webhook was off when the App was created
	SettingsURL string   `json:"settingsUrl"` // the App's settings page on GitHub
}

// HookUpdate is PATCH PathHook's body: the new webhook URL.
type HookUpdate struct {
	URL string `json:"url"`
}

// AppStatus is the App and where it is installed (GET PathStatus).
type AppStatus struct {
	AppName       string               `json:"appName"`
	Slug          string               `json:"slug"`
	Owner         string               `json:"owner"`
	HTMLURL       string               `json:"htmlUrl"`
	SettingsURL   string               `json:"settingsUrl"`
	InstallURL    string               `json:"installUrl"`
	WebURL        string               `json:"webUrl"`
	ClientID      string               `json:"clientId"`
	OAuth         bool                 `json:"oauth"` // client id and secret are set: user sign-in works
	Installations []InstallationStatus `json:"installations"`
}

// InstallationStatus is one account or organization the App is installed on.
type InstallationStatus struct {
	ID                  int64  `json:"id"`
	Account             string `json:"account"`
	AccountType         string `json:"accountType"` // "User" or "Organization"
	AvatarURL           string `json:"avatarUrl"`
	HTMLURL             string `json:"htmlUrl"`             // the installation's settings page
	RepositorySelection string `json:"repositorySelection"` // "all" or "selected"
	RepoCount           int    `json:"repoCount"`
	Suspended           bool   `json:"suspended"`
	Problem             string `json:"problem,omitempty"`
}

// Repo is one repository the App can see (GET PathRepositories).
type Repo struct {
	InstallationID int64     `json:"installationId"`
	ID             int64     `json:"id"`
	FullName       string    `json:"fullName"`
	Name           string    `json:"name"`
	Owner          string    `json:"owner"`
	OwnerAvatarURL string    `json:"ownerAvatarUrl"`
	Description    string    `json:"description"`
	DefaultBranch  string    `json:"defaultBranch"`
	HTMLURL        string    `json:"htmlUrl"`
	Private        bool      `json:"private"`
	PushedAt       time.Time `json:"pushedAt"`
}

// Repos is GET PathRepositories's answer. Problems lists installations that
// could not be read; the rest are still listed.
type Repos struct {
	Repositories []Repo   `json:"repositories"`
	Problems     []string `json:"problems"`
}

// UserReposRequest is POST PathUserRepos's body: a person's user-to-server
// token (Kild's SSO keeps it, sealed; core/sso GitHubUserToken).
type UserReposRequest struct {
	Token string `json:"token"`
}

// UserRepos is which of the App's repositories that person can access.
type UserRepos struct {
	RepoIDs []int64 `json:"repoIds"`
}

func (s *source) mountHTTP(mux *http.ServeMux) {
	mux.HandleFunc("GET "+PathStatus, func(w http.ResponseWriter, r *http.Request) {
		out, err := s.status(r.Context())
		reply(w, out, err)
	})
	mux.HandleFunc("GET "+PathRepositories, func(w http.ResponseWriter, r *http.Request) {
		out, err := s.repos(r.Context())
		reply(w, out, err)
	})
	mux.HandleFunc("POST "+PathUserRepos, func(w http.ResponseWriter, r *http.Request) {
		var in UserReposRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			reply(w, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad request body: %w", err)))
			return
		}
		out, err := s.userRepos(r.Context(), in.Token)
		reply(w, out, err)
	})
	mux.HandleFunc("GET "+PathHook, func(w http.ResponseWriter, r *http.Request) {
		out, err := s.hook(r.Context())
		reply(w, out, err)
	})
	mux.HandleFunc("PATCH "+PathHook, func(w http.ResponseWriter, r *http.Request) {
		var in HookUpdate
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			reply(w, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad request body: %w", err)))
			return
		}
		out, err := s.setHook(r.Context(), in.URL)
		reply(w, out, err)
	})
}

func (s *source) hook(ctx context.Context) (*Hook, error) {
	st := s.st()
	var app struct {
		Slug        string    `json:"slug"`
		ExternalURL string    `json:"external_url"`
		Events      []string  `json:"events"`
		Owner       ghAccount `json:"owner"`
	}
	if _, err := st.appDo(ctx, call{method: http.MethodGet, path: "/app", out: &app, what: "read the GitHub App"}); err != nil {
		return nil, err
	}
	var cfg struct {
		URL string `json:"url"`
	}
	_, err := st.appDo(ctx, call{method: http.MethodGet, path: "/app/hook/config", out: &cfg, what: "read the GitHub App's webhook"})
	if err != nil && connect.CodeOf(err) != connect.CodeNotFound { // shortcut: GitHub doesn't document an App without a webhook; 404 is read as none
		return nil, err
	}
	return &Hook{URL: cfg.URL, HomepageURL: app.ExternalURL, Events: append([]string{}, app.Events...), SettingsURL: appPage(st.cfg.WebURL, app.Owner, app.Slug)}, nil
}

// setHook points the App's webhook at u. GitHub keeps the secret, and an
// inactive webhook stays inactive: the API has no field for that.
func (s *source) setHook(ctx context.Context, u string) (*Hook, error) {
	if !isHTTPURL(u) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the webhook URL %q is not an absolute http(s) URL; send one like https://kild.example.com/webhooks/github", u))
	}
	st := s.st()
	// content_type: GitHub's default is form; Kild reads JSON (webhook.go).
	if _, err := st.appDo(ctx, call{method: http.MethodPatch, path: "/app/hook/config", body: map[string]string{"url": u, "content_type": "json"},
		what: "change the GitHub App's webhook URL"}); err != nil {
		return nil, err
	}
	return s.hook(ctx)
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		status := map[connect.Code]int{connect.CodeInvalidArgument: 400, connect.CodeUnauthenticated: 401, connect.CodePermissionDenied: 403,
			connect.CodeNotFound: 404, connect.CodeFailedPrecondition: 409, connect.CodeResourceExhausted: 429, connect.CodeUnavailable: 502,
			connect.CodeDeadlineExceeded: 504}[connect.CodeOf(err)]
		if status == 0 {
			status = 500
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": connectMessage(err)})
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

type ghAccount struct {
	Login     string `json:"login"`
	Type      string `json:"type"`
	AvatarURL string `json:"avatar_url"`
}

type ghInstallationFull struct {
	ID                  int64             `json:"id"`
	Account             ghAccount         `json:"account"`
	HTMLURL             string            `json:"html_url"`
	RepositorySelection string            `json:"repository_selection"`
	SuspendedAt         *time.Time        `json:"suspended_at"`
	Permissions         map[string]string `json:"permissions"`
}

// appPage is the App's settings page: under the owner's account, or the organization's.
func appPage(webURL string, owner ghAccount, slug string) string {
	if owner.Type == "Organization" {
		return webURL + "/organizations/" + url.PathEscape(owner.Login) + "/settings/apps/" + url.PathEscape(slug)
	}
	return webURL + "/settings/apps/" + url.PathEscape(slug)
}

func (s *source) status(ctx context.Context) (*AppStatus, error) {
	st := s.st()
	var app struct {
		Name    string    `json:"name"`
		Slug    string    `json:"slug"`
		HTMLURL string    `json:"html_url"`
		Owner   ghAccount `json:"owner"`
	}
	if _, err := st.appDo(ctx, call{method: http.MethodGet, path: "/app", out: &app, what: "read the GitHub App"}); err != nil {
		return nil, err
	}
	c := st.cfg
	if c.AppSlug == "" {
		c.AppSlug = app.Slug // install links work before appSlug is saved
	}
	settings := appPage(c.WebURL, app.Owner, app.Slug)
	out := &AppStatus{AppName: app.Name, Slug: app.Slug, Owner: app.Owner.Login, HTMLURL: firstSet(app.HTMLURL, c.WebURL+"/apps/"+app.Slug),
		SettingsURL: settings, InstallURL: installURL(c), WebURL: c.WebURL, ClientID: c.ClientID, OAuth: c.ClientID != "" && c.ClientSecret != "",
		Installations: []InstallationStatus{}}
	var insts []ghInstallationFull
	if err := paginate(st, call{method: http.MethodGet, path: "/app/installations", what: "list the App's installations"},
		func(r call) (*resp, error) { return st.appDo(ctx, r) },
		func(p *[]ghInstallationFull) bool { insts = append(insts, *p...); return true }); err != nil {
		return nil, err
	}
	for _, in := range insts {
		is := InstallationStatus{ID: in.ID, Account: in.Account.Login, AccountType: in.Account.Type, AvatarURL: in.Account.AvatarURL,
			HTMLURL: in.HTMLURL, RepositorySelection: in.RepositorySelection, Suspended: in.SuspendedAt != nil}
		if !is.Suspended {
			// per_page=1: total_count is all that is needed.
			var page struct {
				TotalCount int `json:"total_count"`
			}
			tok, err := st.token(ctx, in.ID)
			if err == nil {
				_, err = st.send(ctx, tok, call{method: http.MethodGet, path: "/installation/repositories?per_page=1", out: &page,
					what: "count repositories of " + in.Account.Login, perm: "metadata: read"})
			}
			if err != nil {
				is.Problem = connectMessage(err)
			}
			is.RepoCount = page.TotalCount
		}
		out.Installations = append(out.Installations, is)
	}
	return out, nil
}

type ghRepoFull struct {
	ID            int64     `json:"id"`
	Name          string    `json:"name"`
	FullName      string    `json:"full_name"`
	Owner         ghAccount `json:"owner"`
	Description   string    `json:"description"`
	DefaultBranch string    `json:"default_branch"`
	HTMLURL       string    `json:"html_url"`
	Private       bool      `json:"private"`
	PushedAt      time.Time `json:"pushed_at"`
}

// repos lists every repository of every installation that is not suspended.
func (s *source) repos(ctx context.Context) (*Repos, error) {
	st := s.st()
	insts, err := st.installations(ctx)
	if err != nil {
		return nil, err
	}
	out := &Repos{Repositories: []Repo{}, Problems: []string{}}
	for _, in := range insts {
		if in.SuspendedAt != nil {
			out.Problems = append(out.Problems, fmt.Sprintf("The installation on %s is suspended, so its repositories are hidden. An owner of %s unsuspends it in its GitHub Apps settings.", in.Account.Login, in.Account.Login))
			continue
		}
		tok, err := st.token(ctx, in.ID)
		if err == nil {
			err = paginate(st, call{method: http.MethodGet, path: "/installation/repositories", what: "list repositories of " + in.Account.Login, perm: "metadata: read"},
				func(r call) (*resp, error) { return st.send(ctx, tok, r) },
				func(p *struct {
					Repositories []ghRepoFull `json:"repositories"`
				}) bool {
					st.mu.Lock()
					for _, r := range p.Repositories {
						st.inst[strings.ToLower(r.FullName)] = in.ID
					}
					st.mu.Unlock()
					for _, r := range p.Repositories {
						out.Repositories = append(out.Repositories, Repo{InstallationID: in.ID, ID: r.ID, FullName: r.FullName, Name: r.Name, Owner: r.Owner.Login,
							OwnerAvatarURL: r.Owner.AvatarURL, Description: r.Description, DefaultBranch: r.DefaultBranch, HTMLURL: r.HTMLURL, Private: r.Private, PushedAt: r.PushedAt})
					}
					return true
				})
		}
		if err != nil {
			out.Problems = append(out.Problems, connectMessage(err))
		}
	}
	return out, nil
}

// userRepos lists which of the App's repositories a user token can access.
func (s *source) userRepos(ctx context.Context, token string) (*UserRepos, error) {
	st := s.st()
	if strings.TrimSpace(token) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no user token: connect your GitHub account first"))
	}
	user := &UserRepos{RepoIDs: []int64{}}
	var insts []ghInstallationFull
	if err := paginate(st, call{method: http.MethodGet, path: "/user/installations", what: "list the installations you can access"},
		func(r call) (*resp, error) { return st.send(ctx, token, r) },
		func(p *struct {
			Installations []ghInstallationFull `json:"installations"`
		}) bool {
			insts = append(insts, p.Installations...)
			return true
		}); err != nil {
		return nil, err
	}
	for _, in := range insts {
		if err := paginate(st, call{method: http.MethodGet, path: "/user/installations/" + itoa(in.ID) + "/repositories", what: "list your repositories on " + in.Account.Login},
			func(r call) (*resp, error) { return st.send(ctx, token, r) },
			func(p *struct {
				Repositories []ghRepoFull `json:"repositories"`
			}) bool {
				for _, r := range p.Repositories {
					user.RepoIDs = append(user.RepoIDs, r.ID)
				}
				return true
			}); err != nil {
			st.log.Warn("listing a user's repositories failed", "account", in.Account.Login, "err", err)
		}
	}
	return user, nil
}

func firstSet(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
