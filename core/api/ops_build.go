package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/backup"
	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/store"
	sourcev1 "github.com/oxums/kild/gen/kild/source/v1"
	"github.com/oxums/kild/gen/kild/source/v1/sourcev1connect"
	"github.com/oxums/kild/plugins/source/github"
)

var (
	setWebhookMaxBody = config.NewInt("build.webhook.max_body", 25<<20, config.UnitOf("bytes"), config.Range(1024, 1<<30),
		config.Desc("Webhook body limit", "Largest webhook delivery accepted (GitHub sends at most 25 MB)."))
	setUploadMaxBody = config.NewInt("build.upload.max_body", 512<<20, config.UnitOf("bytes"), config.Range(1024, 1<<40),
		config.Desc("Upload body limit", "Largest source upload the API accepts; g/upload has its own limit too."))
	setGitHubAppName = config.NewString("build.github.app_name", "Kild",
		config.Desc("GitHub App name", "Suggested name of the GitHub App the one-click setup creates (GitHub lets you change it; names are unique on GitHub)."))
	setGitHubState = config.NewDuration("build.github.state_ttl", time.Hour, config.UnitOf("ms"), config.Range(60_000, 86_400_000),
		config.Desc("GitHub App setup window", "How long the one-click GitHub App setup link stays valid (GitHub allows one hour)."))
	setGitHubReturn = config.NewString("build.github.return_path", "/settings?section=sources.github",
		config.Desc("GitHub App setup: return page", "Dashboard page opened after the GitHub App is created."))
	setPublicURL = config.NewString("build.public_url", "",
		config.Desc("Public address for forges", "The https address GitHub reaches this server at, e.g. https://kild.example.com (webhooks and the GitHub App setup use it). Empty: the address the browser used; a local address means webhooks cannot arrive and Kild polls instead."))
	setDetectTimeout = config.NewDuration("build.detect.timeout", 3*time.Minute, config.UnitOf("ms"), config.Range(5000, 3_600_000),
		config.Desc("Build plan detection timeout", "How long detecting a repository's build plan may take (it clones the repository)."))
)

// buildState is the core's build and source plumbing.
type buildState struct {
	trigger *build.Trigger
	mu      sync.Mutex
	states  map[string]githubState // one-click GitHub App setups in flight
}

type githubState struct {
	expires time.Time
	webURL  string
	apiURL  string
	userID  string
	origin  string // the address the admin started from: GitHub's redirect is sent back there when it lands elsewhere without a session
}

func (s *Server) sourceClient(id string) (sourcev1connect.SourceServiceClient, error) {
	if s.host == nil {
		return nil, errors.New("this server runs without a component host")
	}
	return build.SourceClient(s.host, id)
}

// sourceInstances lists the source provider instances.
func (s *Server) sourceInstances(context.Context) ([]string, error) {
	if s.host == nil {
		return nil, nil
	}
	var ids []string
	for _, i := range build.Instances(s.host, "source") {
		ids = append(ids, i.ID)
	}
	return ids, nil
}

func (s *Server) registerBuild() {
	b := &buildState{states: map[string]githubState{}}
	s.builds = b
	b.trigger = build.NewTrigger(build.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Logger: s.log.With("area", "build"),
		Source: s.sourceClient, Sources: s.sourceInstances, Deploy: s.deployPush})
	tags := []string{"Builds"}

	type detectIn struct {
		Body struct {
			ProjectID string `json:"projectId" doc:"The project the service is in (you need edit rights on it)." minLength:"1"`
			build.DetectInput
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "detect-build-plan", Method: http.MethodPost, Path: "/v1/build/detect", Tags: tags,
		Summary: "Detect a repository's build plan",
		Description: "Clones the repository (with the source provider's credentials when one knows it) and asks the builders, in order, which fits: " +
			"a Dockerfile builds with b/dockerfile, anything else with b/railpack (the service's builder setting can force one). " +
			"Returns the detected language, framework, commands, start command, ports and warnings, shown before the first build."},
		func(ctx context.Context, in *detectIn) (*struct{ Body *build.DetectResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			proj, err := s.st.GetProject(ctx, in.Body.ProjectID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.Authz.Check(ctx, p, authz.Edit, authz.Resource{Kind: authz.KindProject, ID: proj.ID, WorkspaceID: proj.WorkspaceID}); err != nil {
				return nil, s.fail(err)
			}
			if s.host == nil {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Components not running", "This server runs without a component host.")
			}
			ctx, cancel := context.WithTimeout(ctx, setDetectTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			res, err := build.Detect(ctx, s.host, in.Body.DetectInput)
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "detect_failed", "Could not detect a build plan", err.Error())
			}
			return &struct{ Body *build.DetectResult }{res}, nil
		})

	type manifestIn struct {
		Org         string `query:"org" doc:"Create the app under this organization; empty: your personal account."`
		Public      bool   `query:"public" doc:"Let every GitHub account install the App. Without it only the account or organization that owns the App can, which is GitHub's rule for private Apps."`
		WebURL      string `query:"webUrl" doc:"GitHub Enterprise Server address; empty: https://github.com."`
		CallbackURL string `query:"callbackUrl" doc:"The address GitHub sends people back to (redirect, setup and sign-in callback URLs); empty: build.callback_url, else build.public_url, else this request's address. Absolute https (http only for a local address)."`
		WebhookURL  string `query:"webhookUrl" doc:"The address GitHub delivers webhooks to; empty: build.webhook_url, else build.public_url, else this request's address. A local address gives the App no webhook (Kild polls)."`
	}
	type manifestOut struct {
		Body struct {
			PostURL  string     `json:"postUrl" doc:"POST a form with one field, manifest, to this URL (GitHub then asks the user to confirm)."`
			Manifest string     `json:"manifest" doc:"The GitHub App manifest (JSON)."`
			State    string     `json:"state"`
			Public   bool       `json:"webhooksReachable" doc:"False: the webhook address is a local address, so GitHub cannot deliver webhooks and Kild polls instead."`
			URLs     GitHubURLs `json:"urls" doc:"The URLs the manifest gives GitHub (as GET /v1/sources/github/urls)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "github-app-manifest", Method: http.MethodGet, Path: "/v1/sources/github/manifest", Tags: tags,
		Summary: "Start the one-click GitHub App setup (admins)",
		Description: "Returns GitHub's app manifest flow form (docs.github.com: Registering a GitHub App from a manifest). " +
			"After the user confirms on GitHub, GitHub redirects to /v1/sources/github/callback under the callback address, which creates the g/github instance. " +
			"callbackUrl and webhookUrl choose the addresses for this App only; to keep them, set build.callback_url and build.webhook_url."},
		func(ctx context.Context, in *manifestIn) (*manifestOut, error) {
			if err := s.admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			p, _ := me(ctx)
			urls, err := s.githubURLs(ctx, in.CallbackURL, in.WebhookURL, "")
			if err != nil {
				return nil, s.fail(err)
			}
			web := strings.TrimRight(firstNonEmpty(in.WebURL, "https://github.com"), "/")
			api := "https://api.github.com"
			if web != "https://github.com" {
				api = web + "/api/v3"
			}
			opts := github.ManifestOptions{Name: setGitHubAppName.Get(s.cfg, config.Instance), HomepageURL: urls.HomepageURL,
				RedirectURL: urls.RedirectURL, SetupURL: urls.SetupURL, WebhookURL: urls.WebhookURL,
				CallbackURLs: urls.CallbackURLs, Public: in.Public} // GitHub sign-in and "Connect GitHub" (core/sso)
			m, err := github.Manifest(opts)
			if err != nil {
				return nil, s.fail(err)
			}
			state := randHex(16)
			b.mu.Lock()
			for k, v := range b.states {
				if time.Now().After(v.expires) {
					delete(b.states, k)
				}
			}
			b.states[state] = githubState{expires: time.Now().Add(setGitHubState.Get(s.cfg, config.Instance)), webURL: web, apiURL: api, userID: p.User.ID,
				origin: requestBase(ctx)}
			b.mu.Unlock()
			out := &manifestOut{}
			out.Body.PostURL, out.Body.Manifest, out.Body.State, out.Body.Public = github.NewAppURL(web, in.Org, state), string(m), state, urls.WebhooksReachable
			out.Body.URLs = urls
			return out, nil
		})

	s.mux.HandleFunc("GET /v1/sources/github/callback", s.githubCallback)
	s.mux.HandleFunc("POST /webhooks/{source}", s.serveWebhook)
	s.mux.HandleFunc("POST /v1/resources/{id}/upload", s.serveUpload)
	oapi := s.api.OpenAPI()
	oapi.AddOperation(&huma.Operation{OperationID: "github-app-callback", Method: http.MethodGet, Path: "/v1/sources/github/callback", Tags: tags,
		Summary: "GitHub App setup: GitHub's redirect", Description: "Exchanges GitHub's one-time code for the app's credentials, creates (or updates) the g/github component instance and redirects to build.github.return_path.",
		Parameters: []*huma.Param{{Name: "code", In: "query", Required: true, Schema: &huma.Schema{Type: "string"}}, {Name: "state", In: "query", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"302": {Description: "To the dashboard"}, "400": {Description: "Expired or unknown setup"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "source-webhook", Method: http.MethodPost, Path: "/webhooks/{source}", Tags: tags,
		Summary: "Forge webhook receiver",
		Description: "source is a source provider instance id, or its component name without the prefix (github) when there is one instance of it. " +
			"The provider verifies the signature (constant time); events are deduplicated on the delivery id and handled in a job, so the answer is immediate. " +
			"This is the only path that needs to be public (docs/07, Webhooks without a public URL).",
		Parameters: []*huma.Param{{Name: "source", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"202": {Description: "Accepted"}, "401": {Description: "Bad signature"}, "404": {Description: "No such source"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "upload-source", Method: http.MethodPost, Path: "/v1/resources/{id}/upload", Tags: tags,
		Summary: "Deploy a source archive (kild up)",
		Description: "The body is a .tar.gz of the source tree (Content-Type application/gzip). The g/upload component stores it as repository " +
			"<resource id, underscores as dashes>, and a deployment of the resource starts from it. Needs deploy rights on the resource.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "X-Kild-Message", In: "header", Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{"201": {Description: "The deployment (as GET /v1/deployments/{id})"}, "413": {Description: "Too large"},
			"503": {Description: "No g/upload component runs"}}})
}

func (s *Server) startBuild(ctx context.Context) {
	if s.builds == nil || s.jobs == nil {
		return
	}
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.builds.trigger.Poll(ctx) }()
}

// deployPush creates a deployment of a target from the environment's head revision.
func (s *Server) deployPush(ctx context.Context, t build.Target, ev *sourcev1.SourceEvent, reason string) error {
	env, err := s.st.GetEnvironment(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	proj, err := s.st.GetProject(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	rev, err := s.st.GetRevision(ctx, env.ID, 0)
	if err != nil {
		return err
	}
	if rev.Document == nil || rev.Document.Resources[t.ResourceID] == nil {
		return nil // removed since the event arrived
	}
	if err := s.travelling(ctx, s.st, env.ID, t.ResourceID); err != nil { // D379
		if p := (*Problem)(nil); errors.As(err, &p) {
			return fmt.Errorf("%w: %s. %s Deploy commit %.12s yourself after that", build.ErrRefused, p.Title, p.Detail, ev.Commit)
		}
		return err
	}
	title := strings.TrimSpace(strings.SplitN(ev.Message, "\n", 2)[0])
	if title == "" {
		title = reason
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		_, err := s.deploy.Create(ctx, tx, deploy.Request{Project: proj, Env: env, Doc: rev.Document, Revision: rev.Number, Resource: t.ResourceID,
			Title: title, CommitSha: ev.Commit, CommitMessage: ev.Message, Author: s.githubAuthor(ctx, ev.Author), Branch: build.BranchOf(ev.Ref),
			PRNumber: s.previewPR(ctx, env.ID), Trigger: deploy.TriggerPush}) // KILD_GIT_PR_NUMBER in PR environments (ops_previews.go)
		return err
	})
}

func (s *Server) publicBase(ctx context.Context) string {
	return s.dashboardBase(requestFrom(ctx))
}

func isPublicURL(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h != "" && h != "localhost" && !strings.HasSuffix(h, ".localhost") && !strings.HasPrefix(h, "127.") && !strings.HasPrefix(h, "10.") &&
		!strings.HasPrefix(h, "192.168.") && h != "::1"
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) githubCallback(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, detail string) {
		writeProblem(w, status, "github_setup_failed", "GitHub App setup failed", detail)
	}
	state, code := r.URL.Query().Get("state"), r.URL.Query().Get("code")
	s.builds.mu.Lock()
	st, ok := s.builds.states[state]
	if to := sessionOrigin(r, st.origin); ok && to != "" {
		s.builds.mu.Unlock()
		http.Redirect(w, r, to+r.URL.RequestURI(), http.StatusFound) // the state stays for the session that started it
		return
	}
	delete(s.builds.states, state)
	s.builds.mu.Unlock()
	if !ok || time.Now().After(st.expires) {
		fail(http.StatusBadRequest, "This setup link is unknown or expired (it works once, within build.github.state_ttl). Start again from Settings → GitHub → Create GitHub App.")
		return
	}
	if p := principalFrom(r.Context()); p == nil || p.User.ID != st.userID {
		fail(http.StatusForbidden, "Finish the setup in the browser session that started it, signed in as the same admin.")
		return
	}
	if code == "" {
		fail(http.StatusBadRequest, "GitHub sent no code: the app was not created. Start again.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	creds, err := github.ConvertManifest(ctx, &http.Client{Timeout: 30 * time.Second}, st.apiURL, code)
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	name := "GitHub (" + creds.Slug + ")"
	snap, err := s.storeGitHubApp(ctx, name, creds.Config())
	if err != nil {
		fail(http.StatusInternalServerError, fmt.Sprintf("GitHub created the app %s, but Kild could not store it: %v. Create a g/github instance by hand with app id %d and the app's private key (regenerate one at %s).", creds.Slug, err, creds.ID, creds.HTMLURL))
		return
	}
	s.log.Info("GitHub App created", "slug", creds.Slug, "instance", snap.ID)
	s.ensureGitHubLink(ctx, principalFrom(r.Context()), snap.ID)
	// Install the app on repositories next; GitHub returns to setup_url afterwards.
	http.Redirect(w, r, strings.TrimRight(st.webURL, "/")+"/apps/"+url.PathEscape(creds.Slug)+"/installations/new", http.StatusFound)
}

// storeGitHubApp fills in the first blank g/github instance (githubBlank), so the one
// added from the catalog or setup becomes the App; with none, it creates one.
func (s *Server) storeGitHubApp(ctx context.Context, name string, cfg json.RawMessage) (component.Snapshot, error) {
	for _, snap := range s.host.List() {
		if snap.Component == github.ID && s.githubBlank(ctx, snap.ID) {
			return s.host.Update(ctx, snap.ID, component.UpdateRequest{Name: &name, Config: cfg})
		}
	}
	return s.host.Create(ctx, component.CreateRequest{Component: github.ID, Name: name, Config: cfg})
}

// resolveSource finds a source instance by id, or by component name ("github" → the only g/github instance).
func (s *Server) resolveSource(id string) (string, error) {
	if s.host == nil {
		return "", errors.New("no component host")
	}
	var named []string
	for _, i := range build.Instances(s.host, "source") {
		if i.ID == id {
			return i.ID, nil
		}
		if strings.TrimPrefix(i.Component, "g/") == id {
			named = append(named, i.ID)
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
		return "", fmt.Errorf("no running source provider %q", id)
	}
	return "", fmt.Errorf("%d %s instances run; use the instance id in the webhook URL (/webhooks/<id>)", len(named), id)
}

func (s *Server) serveWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := s.resolveSource(r.PathValue("source"))
	if err != nil {
		writeProblem(w, http.StatusNotFound, "not_found", "No such source", err.Error())
		return
	}
	limit := int64(setWebhookMaxBody.Get(s.cfg, config.Instance))
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Delivery too large", fmt.Sprintf("Webhook bodies are limited to %d bytes (build.webhook.max_body).", limit))
		return
	}
	headers := map[string]string{}
	for k, v := range r.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ",")
	}
	src, err := s.sourceClient(id)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Source provider not running", err.Error())
		return
	}
	res, err := src.ParseWebhook(r.Context(), connect.NewRequest(&sourcev1.ParseWebhookRequest{Headers: headers, Body: body}))
	if err != nil {
		status := http.StatusBadRequest
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			status = http.StatusUnauthorized
		}
		s.log.Warn("webhook refused", "source", id, "err", err)
		writeProblem(w, status, "webhook_refused", "Webhook refused", err.Error())
		return
	}
	if len(res.Msg.Events) > 0 {
		if err := s.builds.trigger.Accept(r.Context(), id, res.Msg.Events); err != nil {
			s.log.Error("webhook: queue events", "source", id, "err", err)
			writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Could not queue the delivery", "Kild could not store the event; the forge may redeliver it, and polling catches up.")
			return
		}
	}
	w.WriteHeader(http.StatusAccepted)
}

// uploadName is a resource's repository name in g/upload (its names allow no underscore).
func uploadName(resourceID string) string {
	return strings.ReplaceAll(strings.ToLower(resourceID), "_", "-")
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in with kild login, or pass an API token.")
		return
	}
	resID := r.PathValue("id")
	env, proj, head, _, err := s.resource(r.Context(), p, authz.Deploy, resID)
	if err != nil {
		var pr *Problem
		if errors.As(s.fail(err), &pr) {
			writeProblem(w, pr.Status, pr.Code, pr.Title, pr.Detail)
		} else {
			writeProblem(w, http.StatusInternalServerError, "internal", "Upload failed", err.Error())
		}
		return
	}
	if db := head.Document.Resources[resID]; db.InHA() { // D360: its image is the group's
		writeProblem(w, http.StatusConflict, "part_of_group", db.Name+" runs in a high-availability group", "Its members run the group's image, not your code, so nothing was uploaded. Name the service your code belongs to: kild up <service>.")
		return
	}
	var inst string
	if s.host != nil {
		for _, i := range build.Instances(s.host, "source") {
			if i.Component == "g/upload" {
				inst = i.ID
				break
			}
		}
	}
	if inst == "" {
		writeProblem(w, http.StatusServiceUnavailable, "no_upload_provider", "Uploads are off", "No g/upload source component is running. Add one in Settings → Components, then run kild up again.")
		return
	}
	limit := int64(setUploadMaxBody.Get(s.cfg, config.Instance))
	if r.ContentLength > limit {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Upload too large", fmt.Sprintf("Uploads are limited to %d bytes (build.upload.max_body). Add large build outputs and dependencies to .kildignore or .gitignore.", limit))
		return
	}
	conn, err := s.host.Conn(inst)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Upload provider not running", err.Error())
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPut, conn.BaseURL+"/upload/"+uploadName(resID), io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, "internal", "Upload failed", err.Error())
		return
	}
	req.ContentLength = r.ContentLength
	req.Header.Set("Content-Type", "application/gzip")
	res, err := conn.HTTPClient.Do(req)
	if err != nil {
		writeProblem(w, http.StatusBadGateway, "upload_failed", "Upload failed", "The g/upload component did not take the archive: "+err.Error())
		return
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusCreated {
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(out)
		return
	}
	ev := &sourcev1.SourceEvent{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(out, ev); err != nil {
		writeProblem(w, http.StatusBadGateway, "upload_failed", "Upload failed", "The g/upload component answered something Kild cannot read: "+err.Error())
		return
	}
	msg := firstNonEmpty(r.Header.Get("X-Kild-Message"), "kild up by "+p.User.Name)
	var d *domain.Deployment
	err = s.st.Tx(r.Context(), func(tx store.Tx) error {
		var err error
		d, err = s.deploy.Create(r.Context(), tx, deploy.Request{Project: proj, Env: env, Doc: head.Document, Revision: head.Number, Resource: resID,
			Title: msg, CommitSha: ev.Commit, CommitMessage: msg, Author: p.User.Name, Branch: "upload",
			Repo: firstNonEmpty(ev.Repository, uploadName(resID))})
		return err
	})
	if p := (*backup.Problem)(nil); errors.As(err, &p) { // it says itself why not now (D379)
		status, code, title, detail := p.Problem()
		writeProblem(w, status, code, title, detail+". The archive is stored; run kild up again after that.")
		return
	}
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, "deploy_failed", "Uploaded, but the deployment did not start", err.Error()+". The archive is stored; run kild up again to retry.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(deploymentView(d))
}

// ownBodyLimit: these paths apply their own, larger limits (build.webhook.max_body, build.upload.max_body).
func ownBodyLimit(p string) bool {
	return strings.HasPrefix(p, "/webhooks/") || strings.HasPrefix(p, HookPath) || // workflows.webhook.max_body
		(strings.HasPrefix(p, "/v1/resources/") && strings.HasSuffix(p, "/upload")) ||
		strings.HasSuffix(p, "/objects/content") || // bucket uploads stream (ops_buckets.go)
		strings.HasPrefix(p, "/v1/deployments/") && strings.HasSuffix(p, "/sourcemaps") || // issues.sourcemaps.max_file_bytes (ops_issues_sdk.go)
		strings.HasPrefix(p, "/v1/component-packages/") || // packages stream to disk, capped by component.packages.max_bytes (ops_packages.go)
		strings.HasPrefix(p, "/v1/data/") || // the data API: dataapi.body.max_bytes (core/dataapi)
		strings.HasPrefix(p, "/v1/capture/") // capture URLs: inspector.capture_urls.body.max_bytes (core/inspector)
}
