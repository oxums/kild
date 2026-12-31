package api

// Static sites (D208, core/static): the kind's settings schema, the site
// view (live deployment, kept deployments, parsed rules), its files, the
// resumable upload (offer the file list, send what is missing, commit), the
// rollback to a kept deployment, and the build detection for the Add picker.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/router/edge"
	"github.com/lu2000luk/kild/core/static"
	"github.com/lu2000luk/kild/core/static/rules"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

const staticDocs = "../site/src/content/docs/guides/static-sites.mdx" // relative to ui.docs.base_url (docs/)

// staticSchema is the static kind's settings form.
var staticSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"Source":     x{"icon": "code-xml", "description": "Where the files come from and when it deploys.", "docs": staticDocs + "#source", "order": 1},
		"Build":      x{"icon": "hammer", "description": "How the site is built, and which folder is served.", "docs": staticDocs + "#build", "order": 2},
		"Serving":    x{"icon": "globe", "description": "How addresses map to files.", "docs": staticDocs + "#serving", "order": 3},
		"Proxy":      x{"icon": "arrow-right-left", "description": "Paths the router sends to a service instead.", "docs": staticDocs + "#proxy", "order": 4},
		"Networking": x{"icon": "network", "description": "The addresses the site answers on.", "docs": staticDocs + "#domains", "order": 5},
		"Analytics":  x{"icon": "chart-line", "description": "Visitors and pages, counted at the router.", "order": 6},

		"Time travel": timeTravelGroup,
	}},
	"properties": map[string]any{
		"repo":          x{"x-kild-impact": "deploy", "type": "string", "title": "Repository", "description": "Empty: the site is deployed by uploading a folder (kild up --static ./dist, or drop it on the Deployments tab).", "x-ui": x{"widget": "connection", "icon": "svgl:github", "placeholder": "github.com/owner/repo", "group": "Source", "order": 1}},
		"branch":        x{"x-kild-impact": "deploy", "type": "string", "title": "Branch", "description": "Pushes to this branch deploy the site. Empty: the default branch.", "x-ui": x{"widget": "connection", "icon": "git-branch", "placeholder": "Default branch", "group": "Source", "order": 2, "showIf": x{"repo": true}}},
		"rootDirectory": x{"x-kild-impact": "deploy", "type": "string", "title": "Root directory", "description": "The folder the build runs in (monorepos).", "x-ui": x{"placeholder": "/apps/web", "group": "Source", "order": 3, "showIf": x{"repo": true}}},
		"autoDeploy":    x{"x-kild-impact": "none", "type": "boolean", "title": "Deploy on push", "default": true, "x-ui": x{"group": "Source", "order": 4, "showIf": x{"repo": true}}},
		"watchPaths":    x{"x-kild-impact": "none", "type": "array", "items": x{"type": "string"}, "title": "Watch paths", "description": "Gitignore-style patterns: a push deploys only when it changes a matching file.", "x-ui": x{"widget": "stringlist", "placeholder": "Add pattern, e.g. /docs/**", "group": "Source", "order": 5, "showIf": x{"repo": true}}},
		"buildCommand":  x{"x-kild-impact": "deploy", "type": "string", "title": "Build command", "description": "Run after installing dependencies. Empty: no build, the output folder is served as it is in the repository.", "x-ui": x{"widget": "code", "placeholder": "npm run build", "group": "Build", "order": 1, "showIf": x{"repo": true}}},
		"outputDirectory": x{"x-kild-impact": "deploy", "type": "string", "title": "Output directory", "description": "The folder the build writes, relative to the root directory (. for the root).", "default": static.DefaultOutput,
			"x-ui": x{"placeholder": "dist", "group": "Build", "order": 2, "showIf": x{"repo": true}}},
		"installCommand":   x{"x-kild-impact": "deploy", "type": "string", "title": "Install command", "description": "Empty: Kild picks npm, pnpm, yarn or bun from the lock file.", "x-ui": x{"widget": "code", "placeholder": "pnpm install --frozen-lockfile", "group": "Build", "order": 3, "advanced": true, "showIf": x{"repo": true}}},
		"buildImage":       x{"x-kild-impact": "deploy", "type": "string", "title": "Build image", "description": "The image the build runs in. Empty: static.build.image (Node).", "x-ui": x{"placeholder": "node:22-bookworm-slim", "group": "Build", "order": 4, "advanced": true, "showIf": x{"repo": true}}},
		"spa":              x{"x-kild-impact": "restart", "type": "boolean", "title": "Single-page app", "description": "Page addresses that are not files get index.html (the app's router takes over). Missing files with an extension stay 404.", "default": false, "x-ui": x{"group": "Serving", "order": 1}},
		"cleanUrls":        x{"x-kild-impact": "restart", "type": "boolean", "title": "Clean URLs", "description": "/about serves about.html; /about.html and /about/ redirect to /about.", "default": true, "x-ui": x{"group": "Serving", "order": 2}},
		"notFound":         x{"x-kild-impact": "restart", "type": "string", "title": "Not-found page", "description": "A file of the site shown with status 404. Empty: Kild's page.", "default": static.DefaultNotFound, "x-ui": x{"placeholder": "404.html", "group": "Serving", "order": 3}},
		"publicSourceMaps": x{"x-kild-impact": "restart", "type": "boolean", "title": "Public source maps", "description": "Off: the .map files of scripts and styles answer 404, because they hold your source code. Kild itself uses them for errors in browsers either way.", "default": false, "x-ui": x{"group": "Serving", "order": 4, "advanced": true}},
		"proxy": x{"x-kild-impact": "none", "type": "array", "maxItems": 50, "title": "Proxy rules", "items": x{"type": "object", "required": []string{"path", "service"}, "properties": x{
			"path":    x{"type": "string", "description": "A path, or a prefix ending in /*."},
			"service": x{"type": "string", "description": "A service or function of the environment."},
		}}, "x-ui": x{"widget": "staticProxy", "group": "Proxy", "order": 1, "help": "The router sends these paths to the service directly, so forms and APIs work on the site's own address."}},
		"domains": x{"x-kild-impact": "restart", "type": "array", "title": "Public domains", "items": x{"type": "object", "properties": x{
			"kind": x{"type": "string", "enum": []string{"generated", "custom", "tunnel"}}, "host": x{"type": "string"}, "exposure": x{"type": "string"}, "via": x{"type": "string"},
		}}, "x-ui": x{"widget": "domains", "group": "Networking", "order": 1}},
		"analytics":  analyticsProp,
		"timeTravel": timeTravelProperty,
	},
})

// ---- views ----

// StaticDeployView is one deployment of a static site.
type StaticDeployView struct {
	DeploymentID string    `json:"deploymentId"`
	State        string    `json:"state"`
	Title        string    `json:"title"`
	Message      string    `json:"message,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	By           string    `json:"by,omitempty" doc:"Who started it."`
	Live         bool      `json:"live" doc:"Its files are what the site serves now."`
	Kept         bool      `json:"kept" doc:"Its files are kept (static.deployments.keep), so it can be rolled back to."`
	CanRollback  bool      `json:"canRollback" doc:"Kept, not live, and went live once."`
	Files        int       `json:"files"`
	Bytes        int64     `json:"bytes"`
	Origin       string    `json:"origin,omitempty" enum:"upload,build," doc:"Where its files came from."`
	Commit       string    `json:"commit,omitempty"`
	Branch       string    `json:"branch,omitempty"`
	PreviewURL   string    `json:"previewUrl,omitempty" doc:"Its own address, which always serves this deployment's files (also before or after it is live), with the site's access rules and X-Robots-Tag: noindex. Empty: no preview (see previewsOff, static.previews.max_age, or its files are no longer kept)."`
}

// StaticRulesView is the live deployment's parsed rules files.
type StaticRulesView struct {
	Redirects []rules.Redirect   `json:"redirects"`
	Headers   []rules.HeaderRule `json:"headers"`
	Warnings  []rules.Warning    `json:"warnings" doc:"Bad lines (with their numbers), redirect loops, files left out."`
}

// StaticSiteView is a static site.
type StaticSiteView struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	EnvironmentID string             `json:"environmentId"`
	URL           string             `json:"url,omitempty" doc:"Its first domain."`
	Repo          string             `json:"repo,omitempty"`
	Live          *StaticDeployView  `json:"live,omitempty"`
	Deployments   []StaticDeployView `json:"deployments" doc:"Newest first: the kept ones, and any newer still on its way or failed."`
	Rules         StaticRulesView    `json:"rules"`
	Serve         static.ServeStatus `json:"serve" doc:"kild static-serve, which answers every site."`
	Limits        static.Limits      `json:"limits"`
	Keep          int                `json:"keep" doc:"static.deployments.keep"`
	Settings      static.Config      `json:"settings"`
	PreviewsOff   string             `json:"previewsOff,omitempty" doc:"Why deployments have no preview address, and how to turn them on. Empty: previews are on."`
}

// StaticFileView is one file of a deployment.
type StaticFileView struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Type      string `json:"type"`
	Hash      string `json:"hash"`
	Gzip      bool   `json:"gzip,omitempty" doc:"Served gzip-compressed to browsers that accept it."`
	Brotli    bool   `json:"brotli,omitempty" doc:"The site ships a .br copy."`
	Immutable bool   `json:"immutable,omitempty" doc:"A hashed name: cached by browsers for static.cache.assets."`
}

// StaticFilesView is a deployment's files.
type StaticFilesView struct {
	DeploymentID string           `json:"deploymentId"`
	Files        []StaticFileView `json:"files" doc:"Sorted by path. The rules files (_redirects, _headers) are read, never served, and are left out."`
	Bytes        int64            `json:"bytes"`
}

// StaticUploadView is an upload in progress.
type StaticUploadView struct {
	Deploy       string    `json:"deploy" doc:"The upload's id: send each missing file to PUT /v1/static/blobs/{hash}?deploy={deploy}, then commit."`
	Missing      []string  `json:"missing" doc:"Hashes to send, once each. Empty: commit now."`
	MissingBytes int64     `json:"missingBytes"`
	Files        int       `json:"files"`
	Bytes        int64     `json:"bytes"`
	ExpiresAt    time.Time `json:"expiresAt" doc:"Resume (GET it, send what is missing) before then."`
}

// StaticCommitView is a committed upload.
type StaticCommitView struct {
	Deployment DeploymentView  `json:"deployment"`
	PreviewURL string          `json:"previewUrl,omitempty" doc:"The deployment's preview address: it answers already, while the deployment waits or builds."`
	Warnings   []rules.Warning `json:"warnings,omitempty" doc:"Files left out (dot files, case clashes)."`
}

// ---- operations ----

func (s *Server) registerStatic() {
	s.static = static.New(s.st, s.cfg, s.dataDir, s.version, s.log)
	s.static.Needs = s.travelNeeds // D379
	s.staticRead = static.NewServer(s.static.Blobs, 32, s.log)
	s.static.ImageFilesTo = func(ctx context.Context, ref, dir, arch string, lim registry.FileLimits, sink registry.Sink) ([]registry.ImageRef, string, []string, error) {
		if s.cache.reg == nil {
			return nil, "", nil, static.ErrNoRegistry
		}
		return s.cache.reg.ImageFilesTo(ctx, ref, dir, arch, lim, sink)
	}
	edge.ManagedRules = static.ProxyRules       // a site's proxies are router rules (no extra hop)
	edge.PreviewRoutes = s.static.PreviewRoutes // each deployment's own address (D308)
	tags := []string{"Static sites"}

	type idIn struct {
		ID string `path:"id" doc:"The static site's resource id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-static-site", Method: http.MethodGet, Path: "/v1/static/{id}", Tags: tags,
		Summary: "A static site: live deployment, kept deployments, parsed rules"},
		func(ctx context.Context, in *idIn) (*struct{ Body *StaticSiteView }, error) {
			e, _, _, r, err := s.staticSite(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.staticView(ctx, e, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *StaticSiteView }{v}, nil
		})

	type filesIn struct {
		ID         string `path:"id"`
		Deployment string `query:"deployment" doc:"A kept deployment; empty: the live one."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-static-files", Method: http.MethodGet, Path: "/v1/static/{id}/files", Tags: tags,
		Summary: "A deployment's files"},
		func(ctx context.Context, in *filesIn) (*struct{ Body *StaticFilesView }, error) {
			e, _, _, _, err := s.staticSite(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			mh, dep := "", in.Deployment
			if dep == "" {
				p, err := s.static.Blobs.Live(e.ID, in.ID)
				if err != nil {
					return nil, problem(http.StatusNotFound, "not_live", "Nothing is live", "This site has no live deployment yet. Deploy it first: kild up --static ./dist, or connect a repository.")
				}
				mh, dep = p.Manifest, p.Deployment
			} else if k, ok := s.static.KeptOf(e.ID, in.ID)[dep]; ok {
				mh = k.Manifest
			} else {
				return nil, problem(http.StatusNotFound, "not_kept", "Files not kept", "Kild keeps the files of the newest "+fmt.Sprint(static.SetKeep.Get(s.cfg, envChain(e)))+" deployments (static.deployments.keep); this one's were cleaned up.")
			}
			m, err := s.staticRead.Manifest(mh)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &StaticFilesView{DeploymentID: dep, Files: make([]StaticFileView, 0, len(m.Files))}
			for _, p := range static.SortedPaths(m.Files) {
				f := m.Files[p]
				out.Files = append(out.Files, StaticFileView{Path: p, Size: f.Size, Type: f.Type, Hash: f.Hash, Gzip: f.Gzip != "", Brotli: f.Br != "", Immutable: static.Hashed(p, m.Site.ImmutableDirs)})
				out.Bytes += f.Size
			}
			return &struct{ Body *StaticFilesView }{out}, nil
		})

	type startIn struct {
		ID   string `path:"id"`
		Body struct {
			Files   []static.Entry `json:"files" minItems:"1" doc:"Every file of the site: path, SHA-256 and size."`
			Message string         `json:"message,omitempty" doc:"The deployment's title (default: Upload by <you>)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "start-static-upload", Method: http.MethodPost, Path: "/v1/static/{id}/deploys", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Start an upload: offer the file list, get what to send",
		Description: "Checks every path (clean, relative, no .., NUL, backslash or case clash) and the limits (static.files.max, static.file.max_bytes, static.site.max_bytes) before anything is sent. " +
			"Answers the hashes the server does not have for this site: send each with PUT /v1/static/blobs/{hash}?deploy={deploy} (any order, in parallel, again after a failure), then POST .../commit. " +
			"An interrupted upload resumes with GET /v1/static/{id}/deploys/{deploy}."},
		func(ctx context.Context, in *startIn) (*struct{ Body *StaticUploadView }, error) {
			e, _, _, _, err := s.staticSite(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := static.CheckEntries(in.Body.Files, static.LimitsOf(s.cfg, envChain(e))); err != nil {
				var le *static.LimitError
				if errors.As(err, &le) {
					return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Over a limit", upperFirst(le.What)+".")
				}
				return nil, problem(http.StatusBadRequest, "bad_files", "Bad file list", upperFirst(err.Error())+".")
			}
			now := time.Now().UTC()
			u := &static.Upload{ID: static.NewUploadID(), Environment: e.ID, Resource: in.ID, Entries: in.Body.Files, Message: in.Body.Message, By: p.User.Name,
				CreatedAt: now, ExpiresAt: now.Add(static.SetUploadTTL.Get(s.cfg, config.Instance))}
			if err := s.static.Blobs.SaveUpload(u); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *StaticUploadView }{s.uploadView(u)}, nil
		})

	type uploadIn struct {
		ID     string `path:"id"`
		Deploy string `path:"deploy" doc:"The upload's id (upl_…)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-static-upload", Method: http.MethodGet, Path: "/v1/static/{id}/deploys/{deploy}", Tags: tags,
		Summary: "Resume an upload: what is still missing"},
		func(ctx context.Context, in *uploadIn) (*struct{ Body *StaticUploadView }, error) {
			u, err := s.staticUpload(ctx, in.ID, in.Deploy)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *StaticUploadView }{s.uploadView(u)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "commit-static-upload", Method: http.MethodPost, Path: "/v1/static/{id}/deploys/{deploy}/commit", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary:     "Commit an upload: deploy it",
		Description: "Checks that every file was sent (409 with the missing paths otherwise: send them and commit again), makes the file set and starts a deployment, which goes live with one atomic switch. The live site is untouched until then."},
		func(ctx context.Context, in *uploadIn) (*struct{ Body *StaticCommitView }, error) {
			u, err := s.staticUpload(ctx, in.ID, in.Deploy)
			if err != nil {
				return nil, s.fail(err)
			}
			e, proj, head, r, err := s.staticSite(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			st, warns, err := s.static.Commit(u, e.ProjectID)
			var mis *static.MissingError
			var le *static.LimitError
			switch {
			case errors.As(err, &mis):
				return nil, problem(http.StatusConflict, "missing_files", "Files not sent", upperFirst(mis.Error())+".")
			case errors.As(err, &le):
				return nil, problem(http.StatusRequestEntityTooLarge, "too_large", "Over a limit", upperFirst(le.What)+".")
			case err != nil:
				return nil, s.fail(err)
			}
			nr, err := static.WithState(r, st)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := *head.Document
			doc.Resources = maps.Clone(head.Document.Resources)
			doc.Resources[in.ID] = nr
			p, _ := me(ctx)
			title := firstNonEmpty(u.Message, "Upload by "+u.By)
			var d *domain.Deployment
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				d, err = s.deploy.Create(ctx, tx, deploy.Request{Project: proj, Env: e, Doc: &doc, Revision: head.Number, Resource: in.ID, Title: title, Author: u.By, Branch: "upload"})
				if err != nil {
					return err
				}
				return audit.Record(ctx, tx, audit.Entry{Action: "static.deployed", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name, WorkspaceID: proj.WorkspaceID, ProjectID: proj.ID,
					Meta: map[string]any{"deployment": d.ID, "files": st.Files, "bytes": st.Bytes, "upload": u.ID, "by": principalName(p)}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			s.static.Blobs.DeleteUpload(u.ID)
			out := &StaticCommitView{Deployment: deploymentView(d), Warnings: warns}
			if err := s.static.Stage(d, nr, e.ProjectID); err != nil { // its preview answers while it waits; deploy stages it again otherwise
				s.log.Warn("static site: stage a deployment's preview", "deployment", d.ID, "err", err)
			} else {
				out.PreviewURL = s.static.PreviewConfigFor(e.ProjectID).URL(static.Kept{Deployment: d.ID}, static.SiteLabel(generatedDomain(nr), nr.Name), time.Now())
				s.deploy.ResyncRoutes() // the preview's route
			}
			return &struct{ Body *StaticCommitView }{out}, nil
		})

	type rollbackIn struct {
		ID   string `path:"id"`
		Body struct {
			Deployment string `json:"deployment" minLength:"1" doc:"A kept deployment of the site (canRollback in GET /v1/static/{id})."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rollback-static-site", Method: http.MethodPost, Path: "/v1/static/{id}/rollback", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary:     "Roll a site back to a kept deployment",
		Description: "Serves that deployment's files and settings again: no build, no upload; the switch is one atomic pointer swap. Only kept deployments (static.deployments.keep) can be picked."},
		func(ctx context.Context, in *rollbackIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, proj, _, r, err := s.staticSite(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			target, err := s.deployment(ctx, p, authz.Deploy, in.Body.Deployment)
			if err != nil {
				return nil, s.fail(err)
			}
			if target.ResourceID != in.ID || target.EnvironmentID != e.ID {
				return nil, problem(http.StatusBadRequest, "other_site", "Not this site's deployment", "Pick a deployment from this site's Deployments tab (GET /v1/static/"+in.ID+").")
			}
			if _, ok := s.static.KeptOf(e.ID, in.ID)[target.ID]; !ok {
				return nil, problem(http.StatusConflict, "not_kept", "Files not kept", fmt.Sprintf("Kild keeps the files of the newest %d deployments (static.deployments.keep); this one's were cleaned up, so it cannot be rolled back to. Pick a newer one, or raise static.deployments.keep for the future.", static.SetKeep.Get(s.cfg, envChain(e))))
			}
			var d *domain.Deployment
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				err := s.checkRollback(ctx, tx, target)
				if err != nil {
					return err
				}
				if d, err = s.deploy.Rollback(ctx, tx, target, "Rollback to "+deploymentView(target).Title); err != nil {
					return err
				}
				return audit.Record(ctx, tx, audit.Entry{Action: "static.rolled_back", TargetKind: "resource", TargetID: in.ID, TargetName: r.Name, WorkspaceID: proj.WorkspaceID, ProjectID: proj.ID,
					Meta: map[string]any{"to": target.ID, "deployment": d.ID}})
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})

	type detectIn struct {
		Body struct {
			ProjectID     string `json:"projectId" minLength:"1" doc:"The project the site goes in (you need edit rights on it)."`
			Repo          string `json:"repo" minLength:"1" doc:"github.com/owner/name or a clone URL."`
			Branch        string `json:"branch,omitempty"`
			RootDirectory string `json:"rootDirectory,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "detect-static-build", Method: http.MethodPost, Path: "/v1/static/detect", Tags: tags,
		Summary:     "Propose a repository's static build",
		Description: "Clones the repository as build detection does (POST /v1/build/detect) and maps its framework to a build command and an output folder (Vite and Astro: dist, Next.js export: out…), with notes on what to check."},
		func(ctx context.Context, in *detectIn) (*struct{ Body static.Detected }, error) {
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
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Components not running", "This server runs without a component host, so it cannot read repositories.")
			}
			ctx, cancel := context.WithTimeout(ctx, setDetectTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			res, err := build.Detect(ctx, s.host, build.DetectInput{Repo: in.Body.Repo, Branch: in.Body.Branch, RootDirectory: in.Body.RootDirectory, Builder: "buildpacks"})
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "detect_failed", "Could not read the repository", err.Error()+". Check the repository name and that Kild can reach it (Settings > Components > g/github for private ones); you can also fill in the build yourself.")
			}
			var d static.Detected
			if res.Plan != nil {
				d = static.Propose(res.Plan.Framework, res.Plan.BuildCommand, res.Plan.InstallCommand)
			} else {
				d = static.Propose("", "", "")
			}
			d.Notes = append(d.Notes, res.Notes...)
			return &struct{ Body static.Detected }{d}, nil
		})

	s.mux.HandleFunc("PUT /v1/static/blobs/{hash}", s.serveStaticBlob)
}

func principalName(p *auth.Principal) string {
	if p == nil || p.User == nil {
		return ""
	}
	return p.User.Name
}

// staticSite reads a static site the caller may act on.
func (s *Server) staticSite(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *domain.Revision, *domain.Resource, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	e, proj, head, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if r.Kind != domain.KindStatic {
		return nil, nil, nil, nil, fmt.Errorf("%w: %s is a %s, not a static site", store.ErrInvalid, r.Name, r.Kind)
	}
	if !static.Flag.OnFor(s.cfg, e.ProjectID) {
		return nil, nil, nil, nil, problem(http.StatusForbidden, "feature_off", "Static sites are off", "Turn them on: kild config set flags.static true (instance or project).")
	}
	return e, proj, head, r, nil
}

// staticUpload reads an upload of site id the caller may deploy.
func (s *Server) staticUpload(ctx context.Context, id, upload string) (*static.Upload, error) {
	e, _, _, _, err := s.staticSite(ctx, authz.Deploy, id)
	if err != nil {
		return nil, err
	}
	u, err := s.static.Blobs.GetUpload(upload, time.Now())
	if err != nil || u.Resource != id || u.Environment != e.ID {
		return nil, problem(http.StatusNotFound, "no_upload", "Upload not found", "This upload is unknown, belongs to another site, or expired (static.upload.ttl). Start it again: kild up --static sends only what the server lacks.")
	}
	return u, nil
}

func (s *Server) uploadView(u *static.Upload) *StaticUploadView {
	miss, n := s.static.Blobs.Missing(u, s.static.Blobs.Known(u.Resource))
	v := &StaticUploadView{Deploy: u.ID, Missing: miss, MissingBytes: n, Files: len(u.Entries), ExpiresAt: u.ExpiresAt}
	if v.Missing == nil {
		v.Missing = []string{}
	}
	for _, e := range u.Entries {
		v.Bytes += e.Size
	}
	return v
}

// serveStaticBlob is PUT /v1/static/blobs/{hash}?deploy=<upload>: one file
// of an upload, checked against its hash and size. Sending it again, or two
// at once, is safe.
func (s *Server) serveStaticBlob(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in with kild login, or pass an API token.")
		return
	}
	hash, upload := r.PathValue("hash"), r.URL.Query().Get("deploy")
	if !static.ValidHash(hash) {
		writeProblem(w, http.StatusBadRequest, "bad_hash", "Not a SHA-256", "The path names the file's SHA-256 in lower-case hex (64 characters).")
		return
	}
	u, err := s.static.Blobs.GetUpload(upload, time.Now())
	if err != nil {
		writeProblem(w, http.StatusNotFound, "no_upload", "Upload not found", "Name a started upload with ?deploy= (POST /v1/static/{id}/deploys). It may have expired (static.upload.ttl): start it again.")
		return
	}
	if _, _, _, _, err := s.staticSite(r.Context(), authz.Deploy, u.Resource); err != nil {
		var pr *Problem
		if errors.As(s.fail(err), &pr) {
			writeProblem(w, pr.Status, pr.Code, pr.Title, pr.Detail)
		} else {
			writeProblem(w, http.StatusForbidden, "forbidden", "Not allowed", err.Error())
		}
		return
	}
	size, ok := u.Wants(hash)
	if !ok {
		writeProblem(w, http.StatusBadRequest, "not_in_upload", "Not in this upload", "Send only files the upload listed (its missing hashes).")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != size {
		writeProblem(w, http.StatusBadRequest, "bad_size", "Wrong size", fmt.Sprintf("The upload listed this file as %d bytes; the request sends %d.", size, r.ContentLength))
		return
	}
	_, n, err := s.static.Blobs.Put(http.MaxBytesReader(w, r.Body, size+1), hash, size)
	switch {
	case errors.Is(err, static.ErrMismatch):
		writeProblem(w, http.StatusUnprocessableEntity, "hash_mismatch", "Content does not match its hash", err.Error()+". Hash the same bytes you send (a file changed while uploading?), then send it again.")
		return
	case errors.Is(err, static.ErrTooLarge):
		writeProblem(w, http.StatusRequestEntityTooLarge, "bad_size", "Larger than listed", fmt.Sprintf("The upload listed this file as %d bytes.", size))
		return
	case err != nil:
		writeProblem(w, http.StatusInternalServerError, "store_failed", "Could not store the file", err.Error()+". Check free disk space under the data directory, then send it again.")
		return
	}
	if n != size {
		writeProblem(w, http.StatusBadRequest, "bad_size", "Wrong size", fmt.Sprintf("The upload listed this file as %d bytes; %d arrived.", size, n))
		return
	}
	s.static.Blobs.Received(u.ID, hash)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"hash": hash, "size": n}) // the client went away: it resumes
}

// staticView builds the site view: the history (disk), the deployments (one query), the live manifest (cached).
func (s *Server) staticView(ctx context.Context, e *domain.Environment, id string, r *domain.Resource) (*StaticSiteView, error) {
	ch := envChain(e)
	v := &StaticSiteView{ID: id, Name: r.Name, EnvironmentID: e.ID, Repo: static.SourceOf(r).Repo, Serve: s.static.Sup.Status(),
		Limits: static.LimitsOf(s.cfg, ch), Keep: static.SetKeep.Get(s.cfg, ch), Settings: static.ConfigOf(r),
		Deployments: []StaticDeployView{}, Rules: StaticRulesView{Redirects: []rules.Redirect{}, Headers: []rules.HeaderRule{}, Warnings: []rules.Warning{}}}
	if !static.Flag.On(s.cfg, config.Instance) {
		v.Serve = static.ServeStatus{Addr: v.Serve.Addr, Reason: "Static sites are off for this server (flags.static)."}
	}
	domains, _ := specOf(r).Config["domains"].([]any)
	for _, dm := range domains {
		if m, ok := dm.(map[string]any); ok {
			if h, _ := m["host"].(string); h != "" {
				v.URL = "https://" + h
				break
			}
		}
	}
	kept := s.static.KeptOf(e.ID, id)
	pc := s.static.PreviewConfigFor(e.ProjectID)
	v.PreviewsOff = pc.Off
	previews := map[string]static.Kept{}
	if list, err := s.static.Blobs.Previews(e.ID, id); err == nil {
		for _, k := range list {
			previews[k.Deployment] = k
		}
	}
	site, now := static.SiteLabel(generatedDomain(r), r.Name), time.Now()
	live, lerr := s.static.Blobs.Live(e.ID, id)
	if lerr != nil && !errors.Is(lerr, fs.ErrNotExist) {
		s.log.Warn("static site: live pointer", "site", id, "err", lerr)
	}
	list, err := s.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: e.ID, ResourceID: id}, store.Page{Limit: max(v.Keep*2, 50)})
	if err != nil {
		return nil, err
	}
	seenLive := false
	for _, d := range list.Items {
		snap := deploy.ReadSnapshot(d)
		_, isKept := kept[d.ID]
		inFlight := !d.State.Terminal() && d.State != domain.DeployActive && d.State != domain.DeployDraining
		if !isKept && !inFlight && (seenLive || d.State != domain.DeployFailed) {
			continue // cleaned up (edge case 17: only kept deployments are offered)
		}
		dv := StaticDeployView{DeploymentID: d.ID, State: string(d.State), Title: snap.Title, Message: d.Message, CreatedAt: d.CreatedAt, By: snap.TriggeredByName,
			Kept: isKept, Live: lerr == nil && live.Deployment == d.ID, Commit: snap.CommitSha, Branch: snap.Git.Branch}
		if st := static.StateOf(snap.Resource); st != nil {
			dv.Files, dv.Bytes, dv.Origin = st.Files, st.Bytes, st.Origin.Kind
		}
		dv.CanRollback = isKept && !dv.Live
		if k, ok := previews[d.ID]; ok {
			dv.PreviewURL = pc.URL(k, site, now)
		}
		if dv.Live {
			seenLive = true
			cp := dv
			v.Live = &cp
		}
		v.Deployments = append(v.Deployments, dv)
	}
	if lerr == nil {
		if m, err := s.staticRead.Manifest(live.Manifest); err == nil {
			v.Rules.Redirects = append(v.Rules.Redirects, m.Redirects...)
			v.Rules.Headers = append(v.Rules.Headers, m.Headers...)
			v.Rules.Warnings = append(v.Rules.Warnings, m.Warnings...)
		}
	}
	slices.SortStableFunc(v.Deployments, func(a, b StaticDeployView) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return v, nil
}

// generatedDomain is a resource's first generated domain (the routes' DNS target), "" none.
func generatedDomain(r *domain.Resource) string {
	domains, _ := specOf(r).Config["domains"].([]any)
	for _, dm := range domains {
		if m, ok := dm.(map[string]any); ok && m["kind"] == "generated" {
			if h, _ := m["host"].(string); h != "" {
				return h
			}
		}
	}
	return ""
}

// checkStaticConfig validates a static site's settings when staged.
func (s *Server) checkStaticConfig(k domain.ResourceKind, cfg map[string]any) error {
	if k != domain.KindStatic {
		return nil
	}
	var c static.Config
	if err := remarshal(cfg, &c); err != nil {
		return fmt.Errorf("%w: config: %v", store.ErrInvalid, err)
	}
	return c.Check(nil)
}

// startStatic supervises kild static-serve and sweeps unused files.
func (s *Server) startStatic(ctx context.Context) {
	if s.static == nil || s.dataDir == "" {
		return
	}
	s.wg.Go(func() { s.static.Run(ctx) })
	s.wg.Go(func() { s.storeStaticCounts(ctx) })
}

// storeStaticCounts writes every static site's request totals to the
// telemetry store each telemetry.metrics.store_interval, as counters
// (static_requests_total, static_request_errors_total for 5xx, and the same
// two for deployment previews: static_preview_requests_total,
// static_preview_request_errors_total, D310), like
// functions' invocation counts: the resource metrics answer turns them into
// requests per step. The totals only grow while the core runs (core/static
// Collector folds kild static-serve's restarts in); a core restart starts
// them again, which readers treat as a reset. Deleted sites are left out.
func (s *Server) storeStaticCounts(ctx context.Context) {
	for {
		every := setStoreEvery.Get(s.cfg, config.Instance)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if s.obs == nil || s.obs.pipe == nil || !static.Flag.On(s.cfg, config.Instance) {
			continue
		}
		now := time.Now().UnixMilli()
		for k, sr := range s.static.Rates(ctx, every/2) {
			envID, resID, _ := strings.Cut(k, "/")
			if e, err := s.index.env(ctx, resID); err != nil || e != envID {
				continue // the site was deleted (or moved): no counter for it
			}
			labels := map[string]string{telemetry.KeyService: resID, telemetry.KeyEnvironment: envID, telemetry.KeyProject: s.projectOf(ctx, envID)}
			s.obs.pipe.Metrics(&telemetryv1.MetricPoint{Name: "static_requests_total", Labels: labels, TimeMs: now, Value: float64(sr.Totals[static.ClassAll])},
				&telemetryv1.MetricPoint{Name: "static_request_errors_total", Labels: labels, TimeMs: now, Value: float64(sr.Totals[static.Class5xx])},
				&telemetryv1.MetricPoint{Name: "static_preview_requests_total", Labels: labels, TimeMs: now, Value: float64(sr.Totals[static.Preview+static.ClassAll])},
				&telemetryv1.MetricPoint{Name: "static_preview_request_errors_total", Labels: labels, TimeMs: now, Value: float64(sr.Totals[static.Preview+static.Class5xx])})
		}
	}
}

// staticAwaitsUpload: a new static site with no repository and no files has
// nothing to deploy until its first upload, which deploys it (no failed
// deployment first).
func staticAwaitsUpload(r *domain.Resource) bool {
	return r.Kind == domain.KindStatic && static.SourceOf(r).Repo == "" && static.FilesOf(r) == ""
}
