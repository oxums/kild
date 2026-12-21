// Package fj is b/fj (D216): deploy what a Forgejo (or Gitea) Actions
// workflow built, through the flow b/gl shares (plugins/builder/internal/
// cibuild). Forgejo's artifact endpoints came with pull request #12140
// (merged 2026-04-20, Forgejo 16); Gitea has runs and artifacts from 1.25.
// The two differ in shape (Forgejo: commit_sha, one status word and bare
// arrays; Gitea: GitHub's head_sha, status and conclusion, wrapped lists), so
// both are read. On connect the server's version is checked and an old one
// is refused, naming the minimum (owner question Q8).
package fj

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/cibuild"
	"github.com/lu2000luk/kild/plugins/internal/forge"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "b/fj"

// Scopes is the least a token needs, for messages and the setup card.
const Scopes = "a token with the read:repository scope (write:repository when cancelOnAbort is on)"

var schema = cibuild.Schema("Forgejo Actions artifacts", "Forgejo", `"apiURL": {"type": "string", "default": "", "title": "API URL",
      "description": "The forge's REST API. Empty: https://<host of the repository>/api/v1.", "x-ui": {"group": "Forgejo", "order": 1, "placeholder": "https://codeberg.org/api/v1"}},
    "token": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Token",
      "description": "Used only when the repository's g/gitea instance gives none. The least it needs: `+Scopes+`.", "x-ui": {"group": "Forgejo", "order": 2, "widget": "password"}},
    "minVersion": {"type": "string", "default": "16.0", "pattern": "^[0-9]+(\\.[0-9]+)*$", "title": "Oldest Forgejo",
      "description": "Forgejo releases before this lack the REST endpoints for Actions artifacts; the builder refuses them by name.", "x-ui": {"group": "Forgejo", "order": 7, "advanced": true}},
    "minGiteaVersion": {"type": "string", "default": "1.25", "pattern": "^[0-9]+(\\.[0-9]+)*$", "title": "Oldest Gitea",
      "description": "Gitea releases before this lack the REST endpoints for Actions runs.", "x-ui": {"group": "Forgejo", "order": 8, "advanced": true}}`)

func init() { sdk.Register(ID, New) }

// New is the Factory.
var New = cibuild.New(cibuild.Driver{
	ID: ID, DisplayName: "Forgejo Actions", Icon: "svgl:gitea", Schema: schema, Forge: "Forgejo", CI: "Forgejo Actions",
	Description: "Deploys what a Forgejo or Gitea Actions workflow built: waits for the run, takes its artifact and wraps the executable in an image. Failed runs skip the deployment.",
	DocsURL:     "docs/07-build-and-source.md#bgl-and-bfj-deploy-what-gitlab-ci-or-forgejo-actions-built",
	Name:        "workflow", NameHelp: "set workflow to the workflow file that builds and uploads the artifact, e.g. build.yml (Detect proposes one)",
	Connect: connectFJ,
})

type fj struct {
	api   *cibuild.API
	owner string
	name  string
	keep  int
}

func connectFJ(ctx context.Context, c *cibuild.Config, git *builderv1.GitSource, _ func(string)) (cibuild.Forge, error) {
	repo, err := forge.ParseRepo(git.GetUrl(), "", "Forgejo")
	if err != nil {
		return nil, err
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || strings.Contains(name, "/") {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is not an owner/name repository", git.GetUrl()))
	}
	apiURL := strings.TrimRight(c.APIURL, "/")
	if apiURL == "" {
		u, err := url.Parse(git.GetUrl())
		if err != nil || u.Host == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q has no host to reach the forge's API at: use the repository's https URL, or set apiURL", git.GetUrl()))
		}
		scheme := "https"
		if u.Scheme == "http" {
			scheme = "http"
		}
		apiURL = scheme + "://" + u.Host + "/api/v1"
	}
	web := strings.TrimSuffix(apiURL, "/api/v1")
	tok := git.GetPassword()
	if tok == "" {
		tok = c.Token
	}
	help := fmt.Sprintf("generate %s at %s/user/settings/applications and set it as the builder's token, or reconnect the repository's g/gitea instance", Scopes, web)
	api, err := cibuild.NewAPI("Forgejo", apiURL, help, func(h http.Header) {
		if tok != "" {
			h.Set("Authorization", "token "+tok)
		}
	}, c, nil)
	if err != nil {
		return nil, err
	}
	api.PageParam = "limit"
	f := &fj{api: api, owner: owner, name: name, keep: c.PipelinesConsidered}
	if err := f.checkVersion(ctx, c); err != nil {
		return nil, err
	}
	return f, nil
}

// checkVersion refuses a server older than the endpoints this builder uses.
// Forgejo answers "16.0.1+gitea-1.22.0"; Gitea "1.25.3".
func (f *fj) checkVersion(ctx context.Context, c *cibuild.Config) error {
	var v struct {
		Version string `json:"version"`
	}
	if _, err := f.api.Get(ctx, "read the server's version", "/version", &v); err != nil {
		return err
	}
	product, minV := "Forgejo", c.MinVersion
	if !strings.Contains(v.Version, "+gitea-") {
		product, minV = "Gitea", c.MinGiteaVersion
	}
	f.api.Name = product
	got, ok := parseVersion(v.Version)
	if !ok {
		return nil // a development build: let the calls themselves say what is missing
	}
	want, _ := parseVersion(minV)
	if slices.Compare(got, want) < 0 {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"%s %s is too old for b/fj: it lacks the REST endpoints for Actions runs and artifacts, which came with %s %s. Upgrade the server, or deploy another way (a Dockerfile, or push an image)",
			product, v.Version, product, minV))
	}
	return nil
}

// parseVersion reads the leading numbers of a version: "16.0.1+gitea-1.22.0" → [16 0 1].
func parseVersion(s string) ([]int, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexAny(s, "+-"); i >= 0 {
		s = s[:i]
	}
	var out []int
	for _, p := range strings.Split(s, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	for len(out) < 3 {
		out = append(out, 0)
	}
	return out, len(out) > 0
}

func (f *fj) Repo() string { return f.name }

func (f *fj) repoPath(p string) string {
	return "/repos/" + url.PathEscape(f.owner) + "/" + url.PathEscape(f.name) + p
}

// run is a run in either shape.
type run struct {
	ID         int64     `json:"id"`
	HTMLURL    string    `json:"html_url"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HeadSHA    string    `json:"head_sha"`
	CommitSHA  string    `json:"commit_sha"`
	RunNumber  int64     `json:"run_number"`
	Index      int64     `json:"index_in_repo"`
	WorkflowID string    `json:"workflow_id"`
	Path       string    `json:"path"`
	Branch     string    `json:"head_branch"`
	PrettyRef  string    `json:"prettyref"`
	Created    time.Time `json:"created"`
	CreatedAt  time.Time `json:"created_at"`
}

func (r *run) sha() string { return cmpOr(r.CommitSHA, r.HeadSHA) }

func (r *run) workflow() string {
	if r.WorkflowID != "" {
		return r.WorkflowID
	}
	p, _, _ := strings.Cut(r.Path, "@")
	return path.Base(p)
}

// word is the run's state: Gitea's conclusion once it completed, else the status.
func (r *run) word() string {
	if r.Conclusion != "" {
		return r.Conclusion
	}
	return r.Status
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// list decodes a bare array (Forgejo) or an object holding it under key (Gitea).
func list[T any](raw json.RawMessage, key string) ([]T, error) {
	var out []T
	if err := json.Unmarshal(raw, &out); err == nil {
		return out, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if len(obj[key]) == 0 {
		return nil, nil
	}
	err := json.Unmarshal(obj[key], &out)
	return out, err
}

func (f *fj) runs(ctx context.Context, q url.Values) ([]run, error) {
	var raw json.RawMessage
	if _, err := f.api.Get(ctx, "list the Actions runs of "+f.owner+"/"+f.name, f.repoPath("/actions/runs?"+q.Encode()), &raw); err != nil {
		return nil, err
	}
	rs, err := list[run](raw, "workflow_runs")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("the list of Actions runs is not readable (%v): is apiURL the forge's /api/v1?", err))
	}
	slices.SortStableFunc(rs, func(a, b run) int { return int(b.ID - a.ID) }) // newest first
	return rs, nil
}

func (f *fj) toRun(r run) *cibuild.Run {
	n := strconv.FormatInt(r.Index, 10)
	if r.RunNumber > 0 {
		n = strconv.FormatInt(r.RunNumber, 10)
	}
	out := &cibuild.Run{ID: strconv.FormatInt(r.ID, 10), Label: fmt.Sprintf("%s run #%s", r.workflow(), n), Status: r.word(), URL: r.HTMLURL,
		SHA: r.sha(), Created: r.Created, Data: r}
	if out.Created.IsZero() {
		out.Created = r.CreatedAt
	}
	switch r.word() {
	case "success":
		out.State = cibuild.Success
	case "failure":
		out.State, out.Why = cibuild.Done, "failed: there is nothing to deploy. Fix the workflow, then push again or re-run it"
	case "cancelled":
		out.State, out.Why = cibuild.Done, "was cancelled: there is nothing to deploy. Re-run it to deploy this commit"
	case "skipped":
		out.State, out.Why = cibuild.Done, "was skipped (its if: or paths left it out): there is nothing to deploy"
	case "completed":
		out.State, out.Why = cibuild.Done, "completed without success: there is nothing to deploy"
	}
	return out
}

// Poll reads the commit's runs of the workflow and picks the newest
// successful one, else the newest still running, else the newest.
func (f *fj) Poll(ctx context.Context, q cibuild.Query, cur *cibuild.Run) (*cibuild.Run, error) {
	if cur != nil {
		var r run
		if _, err := f.api.Get(ctx, "read "+cur.Label, f.repoPath("/actions/runs/"+cur.ID), &r); err != nil {
			return nil, err
		}
		return f.toRun(r), nil
	}
	v := url.Values{"workflow_id": {q.Name}, "limit": {"50"}}
	if q.SHA != "" {
		v.Set("head_sha", q.SHA)
	}
	rs, err := f.runs(ctx, v)
	if err != nil {
		return nil, err
	}
	var mine []*cibuild.Run
	for _, r := range rs {
		onBranch := q.Branch == "" || cmpOr(r.Branch, r.PrettyRef) == q.Branch
		if (r.sha() == q.SHA || q.SHA == "" && onBranch) && r.workflow() == q.Name && len(mine) < f.keep {
			mine = append(mine, f.toRun(r))
		}
	}
	for _, want := range []cibuild.State{cibuild.Success, cibuild.Waiting} {
		for _, r := range mine {
			if r.State == want {
				return r, nil
			}
		}
	}
	if len(mine) > 0 {
		return mine[0], nil
	}
	return nil, nil
}

type art struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size_in_bytes"`
	Expired  bool   `json:"expired"`
	Download string `json:"archive_download_url"`
	Digest   string `json:"digest"`
}

func (f *fj) Artifacts(ctx context.Context, r *cibuild.Run, _ cibuild.Query) ([]cibuild.Artifact, error) {
	var raw json.RawMessage
	if _, err := f.api.Get(ctx, "list the artifacts of "+r.Label, f.repoPath("/actions/runs/"+r.ID+"/artifacts"), &raw); err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return nil, fmt.Errorf("%w. This server may lack the REST endpoints for Actions artifacts (Forgejo 16, Gitea 1.25)", err)
		}
		return nil, err
	}
	as, err := list[art](raw, "artifacts")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("the artifact list of %s is not readable: %v", r.Label, err))
	}
	out := make([]cibuild.Artifact, len(as))
	for i, a := range as {
		u := a.Download
		if u == "" {
			u = f.api.API + f.repoPath("/actions/artifacts/"+strconv.FormatInt(a.ID, 10)+"/zip")
		}
		out[i] = cibuild.Artifact{Name: a.Name, Size: a.Size, Expired: a.Expired, URL: u, Digest: a.Digest}
	}
	return out, nil
}

// Download fetches the zip. Forgejo serves it; Gitea redirects to its blob
// storage, which gets no token. The announced size is not checked: it is
// the upload's size, not the zip's.
func (f *fj) Download(ctx context.Context, a *cibuild.Artifact, dst string, limit int64) (string, error) {
	return f.api.Download(ctx, "download the artifact "+a.Name, a.URL, dst, limit, 0, a.Digest)
}

type jobInfo struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}

// Log reads the log of the run's first job.
// shortcut: one job's log only; a workflow whose artifact comes from a later job shows the first job's log.
func (f *fj) Log(ctx context.Context, r *cibuild.Run, off, limit int64) ([]byte, error) {
	var raw json.RawMessage
	if _, err := f.api.Get(ctx, "list the jobs of "+r.Label, f.repoPath("/actions/runs/"+r.ID+"/jobs"), &raw); err != nil {
		return nil, err
	}
	js, err := list[jobInfo](raw, "jobs")
	if err != nil || len(js) == 0 {
		return nil, err
	}
	slices.SortFunc(js, func(a, b jobInfo) int { return int(a.ID - b.ID) })
	b, status, err := f.api.Bytes(ctx, "read the job log", f.repoPath(fmt.Sprintf("/actions/jobs/%d/logs?format=text", js[0].ID)), nil, off+limit)
	if err != nil || status != http.StatusOK {
		return nil, err
	}
	if int64(len(b)) <= off {
		return []byte{}, nil
	}
	return b[off:], nil
}

func (f *fj) Cancel(ctx context.Context, r *cibuild.Run) error {
	_, err := f.api.Call(ctx, forge.Call{Method: http.MethodPost, Path: f.repoPath("/actions/runs/" + r.ID + "/cancel"), What: "cancel " + r.Label})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return fmt.Errorf("%w. This server has no endpoint to cancel a run (Gitea added it after 1.26): cancel it on the forge", err)
	}
	return err
}

// Latest reads the newest successful run of each workflow on the branch
// that kept artifacts (at most 10 workflows).
func (f *fj) Latest(ctx context.Context, q cibuild.Query) (map[string]*cibuild.Run, error) {
	rs, err := f.runs(ctx, url.Values{"status": {"success"}, "limit": {"50"}})
	if err != nil {
		return nil, fmt.Errorf("%s/%s is not a repository Kild can read the Actions of: %w", f.owner, f.name, err)
	}
	out := map[string]*cibuild.Run{}
	seen := map[string]bool{}
	for _, r := range rs {
		br := cmpOr(r.Branch, r.PrettyRef)
		wf := r.workflow()
		if r.word() != "success" || (q.Branch != "" && br != "" && br != q.Branch) || seen[wf] || len(seen) >= 10 {
			continue
		}
		seen[wf] = true
		cr := f.toRun(r)
		if as, err := f.Artifacts(ctx, cr, q); err == nil && len(as) > 0 {
			out[wf] = cr
		}
	}
	return out, nil
}
