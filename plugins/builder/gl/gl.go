// Package gl is b/gl (D216): deploy what a GitLab CI job built. It waits for
// the commit's pipeline, skips the deployment when the job failed, downloads
// the job's artifacts archive and wraps the executable in an image through
// the flow b/fj shares (plugins/builder/internal/cibuild). API: GitLab's
// pipelines, jobs and job artifacts (https://docs.gitlab.com/api/job_artifacts).
package gl

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/cibuild"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "b/gl"

// Scopes is the least a token needs, for messages and the setup card.
const Scopes = "a project access token with the read_api scope and at least the Reporter role (api and Developer when cancelOnAbort is on)"

var schema = cibuild.Schema("GitLab CI artifacts", "GitLab", `"apiURL": {"type": "string", "default": "", "title": "API URL",
      "description": "GitLab's REST API. Empty: https://<host of the repository>/api/v4. Set it when GitLab is served under a path.", "x-ui": {"group": "GitLab", "order": 1, "placeholder": "https://gitlab.example.com/api/v4"}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Token",
      "description": "Used only when the repository's g/gitlab instance gives none. The least it needs: `+Scopes+`.", "x-ui": {"group": "GitLab", "order": 2, "widget": "password"}}`)

func init() { sdk.Register(ID, New) }

// New is the Factory.
var New = cibuild.New(cibuild.Driver{
	ID: ID, DisplayName: "GitLab CI", Icon: "svgl:gitlab", Schema: schema, Forge: "GitLab", CI: "GitLab CI",
	Description: "Deploys what a GitLab CI job built: waits for the pipeline, takes the job's artifacts and wraps the executable in an image. Failed pipelines skip the deployment.",
	DocsURL:     "docs/07-build-and-source.md#bgl-and-bfj-deploy-what-gitlab-ci-or-forgejo-actions-built",
	Name:        "job", NameHelp: "set job to the CI job whose artifacts hold the app, e.g. build (Detect proposes one)",
	Connect: connectGL,
})

type gitlab struct {
	api     *cibuild.API
	project string // group/sub/name
	pid     string // the project path, escaped as one segment
	keep    int
}

func connectGL(_ context.Context, c *cibuild.Config, git *builderv1.GitSource, _ func(string)) (cibuild.Forge, error) {
	u, err := url.Parse(git.GetUrl())
	host, scheme := "", "https"
	if err == nil && u.Host != "" {
		host, scheme = u.Hostname(), u.Scheme
		if u.Port() != "" {
			host = u.Host
		}
	}
	apiURL := strings.TrimRight(c.APIURL, "/")
	project, perr := forge.ParseRepo(git.GetUrl(), "", "GitLab")
	if perr != nil {
		return nil, perr
	}
	if apiURL == "" {
		if host == "" {
			return nil, fmt.Errorf("%q has no host to reach GitLab's API at: use the repository's https URL, or set apiURL", git.GetUrl())
		}
		if scheme != "http" {
			scheme = "https"
		}
		apiURL = scheme + "://" + host + "/api/v4"
	}
	web := strings.TrimSuffix(apiURL, "/api/v4")
	tok := git.GetPassword()
	if tok == "" {
		tok = c.Token
	}
	help := fmt.Sprintf("make %s at %s/%s/-/settings/access_tokens and set it as the builder's token, or reconnect the repository's g/gitlab instance", Scopes, web, project)
	api, err := cibuild.NewAPI("GitLab", apiURL, help, func(h http.Header) {
		if tok != "" {
			h.Set("Authorization", "Bearer "+tok) // GitLab takes personal, project and OAuth tokens this way
		}
	}, c, nil)
	if err != nil {
		return nil, err
	}
	return &gitlab{api: api, project: project, pid: url.PathEscape(project), keep: c.PipelinesConsidered}, nil
}

func (g *gitlab) Repo() string { return path.Base(g.project) }

type pipeline struct {
	ID      int64     `json:"id"`
	IID     int64     `json:"iid"`
	Status  string    `json:"status"`
	Ref     string    `json:"ref"`
	SHA     string    `json:"sha"`
	WebURL  string    `json:"web_url"`
	Created time.Time `json:"created_at"`
}

type job struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Stage  string `json:"stage"`
	Status string `json:"status"`
	WebURL string `json:"web_url"`
	File   *struct {
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
	} `json:"artifacts_file"`
	ExpireAt *time.Time `json:"artifacts_expire_at"`
}

type found struct {
	p pipeline
	j *job
}

// finished: no more change will come (GitLab's pipeline statuses).
func finished(s string) bool {
	switch s {
	case "success", "failed", "canceled", "skipped":
		return true
	}
	return false
}

func (g *gitlab) pipelines(ctx context.Context, q url.Values, n int) ([]pipeline, error) {
	q.Set("order_by", "id")
	q.Set("sort", "desc")
	q.Set("per_page", strconv.Itoa(n))
	var out []pipeline
	_, err := g.api.Get(ctx, "list the pipelines of "+g.project, "/projects/"+g.pid+"/pipelines?"+q.Encode(), &out)
	return out, err
}

// shortcut: one page of 100 jobs per pipeline; a pipeline with more needs pagination.
func (g *gitlab) jobs(ctx context.Context, p int64) ([]job, error) {
	var out []job
	_, err := g.api.Get(ctx, fmt.Sprintf("list the jobs of pipeline #%d", p), fmt.Sprintf("/projects/%s/pipelines/%d/jobs?per_page=100", g.pid, p), &out)
	return out, err
}

func named(js []job, name string) *job {
	for i := range js {
		if js[i].Name == name {
			return &js[i]
		}
	}
	return nil
}

// Poll picks, among the commit's newest pipelines, the newest whose job
// succeeded, else the newest whose job still runs, else the newest that has
// the job. Once one is picked only its jobs are read again.
func (g *gitlab) Poll(ctx context.Context, q cibuild.Query, cur *cibuild.Run) (*cibuild.Run, error) {
	if cur != nil {
		if f := cur.Data.(*found); f.j != nil {
			js, err := g.jobs(ctx, f.p.ID)
			if err != nil {
				return nil, err
			}
			if j := named(js, q.Name); j != nil {
				return g.run(found{p: f.p, j: j}, q), nil
			}
		}
	}
	v := url.Values{"sha": {q.SHA}}
	if q.SHA == "" { // no commit given: the branch's newest pipelines
		v = url.Values{"ref": {q.Branch}}
	}
	ps, err := g.pipelines(ctx, v, g.keep)
	if err != nil || len(ps) == 0 {
		return nil, err
	}
	var withJob []found
	var newest []job
	for i, p := range ps {
		js, err := g.jobs(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			newest = js
		}
		if j := named(js, q.Name); j != nil {
			withJob = append(withJob, found{p: p, j: j})
		}
	}
	for _, f := range withJob {
		if f.j.Status == "success" {
			return g.run(f, q), nil
		}
	}
	for _, f := range withJob {
		if g.run(f, q).State == cibuild.Waiting {
			return g.run(f, q), nil
		}
	}
	if len(withJob) > 0 {
		return g.run(withJob[0], q), nil
	}
	if len(newest) == 0 && !finished(ps[0].Status) {
		return g.run(found{p: ps[0]}, q), nil // created, its jobs not there yet
	}
	names := make([]string, len(newest))
	for i, j := range newest {
		names[i] = j.Name
	}
	return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("pipeline #%d for %s has no job %q (it has %s): set job to the one whose artifacts hold the app",
		ps[0].ID, cibuild.ShortSHA(q.SHA), q.Name, listOr(names)))
}

func listOr(s []string) string {
	if len(s) == 0 {
		return "no jobs"
	}
	return strings.Join(s, ", ")
}

func (g *gitlab) run(f found, q cibuild.Query) *cibuild.Run {
	r := &cibuild.Run{ID: strconv.FormatInt(f.p.ID, 10), Label: fmt.Sprintf("pipeline #%d", f.p.ID), Status: f.p.Status, URL: f.p.WebURL,
		SHA: f.p.SHA, Created: f.p.Created, Data: &f}
	if f.j == nil {
		return r
	}
	r.Label = fmt.Sprintf("job %s of pipeline #%d", f.j.Name, f.p.ID)
	r.Status, r.JobURL = f.j.Status, f.j.WebURL
	switch f.j.Status {
	case "success":
		r.State = cibuild.Success
	case "failed":
		r.State, r.Why = cibuild.Done, "failed: there is nothing to deploy. Fix the job, then push again or retry it"
	case "canceled":
		r.State, r.Why = cibuild.Done, "was cancelled on GitLab: there is nothing to deploy. Retry the job to deploy this commit"
	case "skipped":
		r.State, r.Why = cibuild.Done, "was skipped (its rules, needs or an earlier failure left it out): there is nothing to deploy"
	case "manual":
		r.State, r.Why = cibuild.Done, "is a manual job nobody started: start it at "+f.j.WebURL+", then redeploy"
	}
	return r
}

func (g *gitlab) Artifacts(_ context.Context, r *cibuild.Run, _ cibuild.Query) ([]cibuild.Artifact, error) {
	j := r.Data.(*found).j
	if j == nil {
		return nil, nil
	}
	if j.File == nil || j.File.Filename == "" {
		if j.ExpireAt != nil && j.ExpireAt.Before(time.Now()) {
			return nil, fmt.Errorf("%w: the artifacts of job %s expired on %s", cibuild.ErrExpired, j.Name, j.ExpireAt.UTC().Format(time.DateOnly))
		}
		return nil, nil
	}
	return []cibuild.Artifact{{Name: j.File.Filename + " of job " + j.Name, Size: j.File.Size,
		URL: fmt.Sprintf("%s/projects/%s/jobs/%d/artifacts", g.api.API, g.pid, j.ID)}}, nil
}

func (g *gitlab) Download(ctx context.Context, a *cibuild.Artifact, dst string, limit int64) (string, error) {
	return g.api.Download(ctx, "download "+a.Name, a.URL, dst, limit, a.Size, a.Digest)
}

// Log reads the job's log from offset. GitLab documents no Range on the
// trace endpoint, so a full answer is cut here.
func (g *gitlab) Log(ctx context.Context, r *cibuild.Run, off, limit int64) ([]byte, error) {
	j := r.Data.(*found).j
	if j == nil {
		return nil, nil
	}
	h := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", off, off+limit-1)}}
	b, status, err := g.api.Bytes(ctx, "read the log of job "+j.Name, fmt.Sprintf("/projects/%s/jobs/%d/trace", g.pid, j.ID), h, off+limit)
	switch {
	case status == http.StatusRequestedRangeNotSatisfiable:
		return []byte{}, nil
	case err != nil:
		return nil, err
	case status == http.StatusOK:
		if int64(len(b)) <= off {
			return []byte{}, nil
		}
		return b[off:], nil
	}
	return b, nil
}

func (g *gitlab) Cancel(ctx context.Context, r *cibuild.Run) error {
	_, err := g.api.Call(ctx, forge.Call{Method: http.MethodPost, Path: fmt.Sprintf("/projects/%s/pipelines/%s/cancel", g.pid, r.ID), What: "cancel " + r.Label})
	return err
}

// Latest reads the newest successful pipeline of the branch (or commit).
func (g *gitlab) Latest(ctx context.Context, q cibuild.Query) (map[string]*cibuild.Run, error) {
	v := url.Values{"status": {"success"}}
	if q.Branch != "" {
		v.Set("ref", q.Branch)
	} else if q.SHA != "" {
		v.Set("sha", q.SHA)
	}
	ps, err := g.pipelines(ctx, v, 1)
	if err != nil {
		return nil, fmt.Errorf("%s is not a GitLab project Kild can read: %w", g.project, err)
	}
	out := map[string]*cibuild.Run{}
	if len(ps) == 0 {
		return out, nil
	}
	js, err := g.jobs(ctx, ps[0].ID)
	if err != nil {
		return nil, err
	}
	for i := range js {
		if js[i].Status == "success" && js[i].File != nil && js[i].File.Filename != "" {
			out[js[i].Name] = g.run(found{p: ps[0], j: &js[i]}, q)
		}
	}
	return out, nil
}
