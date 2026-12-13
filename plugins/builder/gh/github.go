package gh

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// repo is a GitHub repository and how to reach its API.
type repo struct {
	Host, Owner, Name string
	API               string // base URL, no trailing slash
}

// parseRepo reads https://host/owner/repo(.git) or git@host:owner/repo(.git).
// apiURL overrides the derived API base (api.github.com, or /api/v3 on GHES).
func parseRepo(raw, apiURL string) (*repo, error) {
	scheme, host, p := "https", "", ""
	if strings.HasPrefix(raw, "git@") {
		h, rest, ok := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if !ok {
			return nil, fmt.Errorf("%q is not a repository URL", raw)
		}
		host, p = h, rest
	} else {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil, fmt.Errorf("%q is not an https repository URL such as https://github.com/owner/repo", raw)
		}
		scheme, host, p = u.Scheme, u.Host, u.Path
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(strings.Trim(p, "/"), ".git"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("%q does not name one repository (want https://%s/owner/repo)", raw, host)
	}
	r := &repo{Host: host, Owner: parts[0], Name: parts[1], API: strings.TrimRight(apiURL, "/")}
	if r.API == "" {
		if strings.EqualFold(host, "github.com") || strings.EqualFold(host, "www.github.com") {
			r.API = "https://api.github.com"
		} else {
			r.API = scheme + "://" + host + "/api/v3"
		}
	}
	return r, nil
}

func (r *repo) String() string { return r.Owner + "/" + r.Name }

// client calls the GitHub REST API for one repository.
type client struct {
	repo    *repo
	token   string
	http    *http.Client // API calls; never follows redirects
	plain   *http.Client // redirect targets (artifact storage): no token
	timeout time.Duration
}

// apiError is a GitHub error answer with its status.
type apiError struct {
	Status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == code
}

func (c *client) req(ctx context.Context, method, u string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "kild-b-gh")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

// fail turns a non-2xx answer into what happened, why and what to do.
func (c *client) fail(what string, res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &e)
	msg := e.Message
	if msg == "" {
		msg = strings.TrimSpace(string(b))
	}
	why := ""
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		why = "GitHub refused the token: reconnect the repository's GitHub source (g/github) or set a valid token in the builder's settings"
	case res.Header.Get("X-RateLimit-Remaining") == "0":
		reset, _ := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64)
		why = fmt.Sprintf("GitHub's API rate limit is used up until %s: connect the repository through the GitHub App (g/github) or set a token, which have higher limits", time.Unix(reset, 0).UTC().Format(time.Kitchen+" MST"))
	case res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusNotFound:
		why = fmt.Sprintf("the repository %s or this item does not exist, or the GitHub App (or token) lacks the actions: read and contents: read permissions on it", c.repo)
	}
	err := fmt.Sprintf("%s: GitHub answered %s", what, res.Status)
	if msg != "" {
		err += " (" + msg + ")"
	}
	if why != "" {
		err += ". " + why
	}
	return &apiError{Status: res.StatusCode, msg: err}
}

// get decodes one API answer into v.
func (c *client) get(ctx context.Context, what, p string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := c.req(ctx, http.MethodGet, c.repo.API+p)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w. Check this host's internet access and the apiURL setting (%s)", what, err, c.repo.API)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return c.fail(what, res)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(v); err != nil {
		return fmt.Errorf("%s: GitHub's answer is not readable: %w", what, err)
	}
	return nil
}

func (c *client) repoPath(p string) string {
	return "/repos/" + url.PathEscape(c.repo.Owner) + "/" + url.PathEscape(c.repo.Name) + p
}

type workflow struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	State   string `json:"state"`
	HTMLURL string `json:"html_url"`
}

func (w *workflow) file() string { return path.Base(w.Path) }

func (c *client) workflows(ctx context.Context) ([]workflow, error) {
	var out struct {
		Workflows []workflow `json:"workflows"`
	}
	err := c.get(ctx, "list the workflows of "+c.repo.String(), c.repoPath("/actions/workflows?per_page=100"), &out)
	return out.Workflows, err
}

// findWorkflow matches by file name, path or display name (case-insensitive).
func (c *client) findWorkflow(ctx context.Context, name string) (*workflow, []workflow, error) {
	all, err := c.workflows(ctx)
	if err != nil {
		return nil, nil, err
	}
	for i, w := range all {
		if w.file() == name || w.Path == name || strings.EqualFold(w.Name, name) {
			return &all[i], all, nil
		}
	}
	return nil, all, nil
}

type run struct {
	ID         int64     `json:"id"`
	RunNumber  int64     `json:"run_number"`
	RunAttempt int64     `json:"run_attempt"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	HTMLURL    string    `json:"html_url"`
	HeadSHA    string    `json:"head_sha"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	CreatedAt  time.Time `json:"created_at"`
}

// runs lists a workflow's runs, newest first.
func (c *client) runs(ctx context.Context, wf int64, q url.Values) ([]run, error) {
	q.Set("per_page", "20")
	var out struct {
		Runs []run `json:"workflow_runs"`
	}
	err := c.get(ctx, "list the workflow's runs", c.repoPath("/actions/workflows/"+strconv.FormatInt(wf, 10)+"/runs?"+q.Encode()), &out)
	return out.Runs, err
}

func (c *client) run(ctx context.Context, id int64) (*run, error) {
	var r run
	err := c.get(ctx, "read the workflow run", c.repoPath("/actions/runs/"+strconv.FormatInt(id, 10)), &r)
	return &r, err
}

type artifactInfo struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size_in_bytes"`
	Expired  bool   `json:"expired"`
	Download string `json:"archive_download_url"`
}

func (c *client) artifacts(ctx context.Context, runID int64) ([]artifactInfo, error) {
	var out struct {
		Artifacts []artifactInfo `json:"artifacts"`
	}
	err := c.get(ctx, "list the run's artifacts", c.repoPath("/actions/runs/"+strconv.FormatInt(runID, 10)+"/artifacts?per_page=100"), &out)
	return out.Artifacts, err
}

// file reads a repository file at ref through the contents API.
func (c *client) file(ctx context.Context, p, ref string) ([]byte, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	q := ""
	if ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	if err := c.get(ctx, "read "+p, c.repoPath("/contents/"+strings.TrimLeft(p, "/")+q), &out); err != nil {
		return nil, err
	}
	if out.Encoding != "base64" {
		return []byte(out.Content), nil
	}
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
}

// download saves an artifact zip to dst. The API answers with a redirect to
// short-lived storage; the token goes to GitHub only, never to that host.
func (c *client) download(ctx context.Context, a *artifactInfo, dst string, limit int64, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	u := a.Download
	if u == "" {
		u = c.repo.API + c.repoPath("/actions/artifacts/"+strconv.FormatInt(a.ID, 10)+"/zip")
	}
	req, err := c.req(ctx, http.MethodGet, u)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("download the artifact %s: %w", a.Name, err)
	}
	defer func() { _ = res.Body.Close() }()
	body := res.Body
	switch {
	case res.StatusCode >= 300 && res.StatusCode < 400:
		loc, err := res.Request.URL.Parse(res.Header.Get("Location"))
		if err != nil || (loc.Scheme != "https" && loc.Scheme != res.Request.URL.Scheme) {
			return fmt.Errorf("download the artifact %s: GitHub redirected to an unusable location", a.Name)
		}
		r2, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
		if err != nil {
			return err
		}
		r2.Header.Set("User-Agent", "kild-b-gh")
		res2, err := c.plain.Do(r2)
		if err != nil {
			return fmt.Errorf("download the artifact %s from %s: %w. Check this host's internet access", a.Name, loc.Host, err)
		}
		defer func() { _ = res2.Body.Close() }()
		if res2.StatusCode != http.StatusOK {
			return fmt.Errorf("download the artifact %s from %s: %s. The link may have expired; retry the deployment", a.Name, loc.Host, res2.Status)
		}
		body = res2.Body
	case res.StatusCode == http.StatusGone:
		return fmt.Errorf("the artifact %s has expired on GitHub (artifacts are kept 90 days by default): re-run the workflow to upload it again", a.Name)
	case res.StatusCode != http.StatusOK:
		return c.fail("download the artifact "+a.Name, res)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("download the artifact %s: %w", a.Name, err)
	}
	if n > limit {
		return fmt.Errorf("the artifact %s is larger than %d MB: raise maxArtifactMB or upload a smaller artifact", a.Name, limit>>20)
	}
	return nil
}
