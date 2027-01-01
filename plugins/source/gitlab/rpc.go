package gitlab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
)

type glProject struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	HTTPURLToRepo     string `json:"http_url_to_repo"`
	DefaultBranch     string `json:"default_branch"`
	Visibility        string `json:"visibility"`
	WebURL            string `json:"web_url"`
}

func (p glProject) proto() *sourcev1.Repository {
	return &sourcev1.Repository{Id: strconv.FormatInt(p.ID, 10), FullName: p.PathWithNamespace, CloneUrl: p.HTTPURLToRepo,
		DefaultBranch: p.DefaultBranch, Private: p.Visibility != "public", WebUrl: p.WebURL}
}

func (st *state) repo(s string) (string, error) { return forge.ParseRepo(s, st.host, "GitLab") }

// pp is the API path of a project: /projects/<url-encoded path><suffix>.
func pp(path, suffix string) string { return "/projects/" + url.PathEscape(path) + suffix }

func (st *state) project(ctx context.Context, path string) (glProject, error) {
	var p glProject
	_, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: pp(path, ""), Out: &p, What: "read " + path})
	return p, err
}

func (s *source) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{
		Webhooks: true, Polling: true, CiState: true, CommitStatus: true, Deployments: true, PrComments: true, PullRequests: true, SignIn: false, ProposeChanges: true,
	}}), nil
}

func (s *source) Validate(ctx context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	st := s.st()
	d := &componentv1.Diagnostics{}
	res := connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d})
	fail := func(path, code string, err error) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: forge.ConnectMessage(err)})
	}
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		fail("/repository", "format", err)
		return res, nil
	}
	p, err := st.project(ctx, path)
	if err != nil {
		fail("/repository", codeOf(err), err)
		return res, nil
	}
	ref := strings.TrimSpace(req.Msg.Ref)
	if ref == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ref", Code: "missing", Message: fmt.Sprintf("No ref given: Kild follows the default branch (%s).", p.DefaultBranch)})
		return res, nil
	}
	if _, err := st.head(ctx, path, ref); connect.CodeOf(err) == connect.CodeNotFound {
		name := strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ref", Code: "not_found", Message: fmt.Sprintf(
			"%s does not exist in %s. Why: it has not been pushed yet, or it was renamed or deleted. Fix: push it (`git push origin %s`), or pick an existing one such as the default branch %s.",
			name, path, name, p.DefaultBranch)})
	} else if err != nil {
		fail("/ref", "unreachable", err)
	}
	return res, nil
}

func codeOf(err error) string {
	c := map[connect.Code]string{connect.CodeNotFound: "not_found", connect.CodeUnauthenticated: "unauthorized",
		connect.CodePermissionDenied: "forbidden", connect.CodeResourceExhausted: "rate_limited", connect.CodeInvalidArgument: "format"}[connect.CodeOf(err)]
	if c == "" {
		return "unreachable"
	}
	return c
}

type glCommit struct {
	ID         string `json:"id"`
	Message    string `json:"message"`
	AuthorName string `json:"author_name"`
}

// head resolves a branch ("main", "refs/heads/main") or tag ("refs/tags/v1") to its commit.
func (st *state) head(ctx context.Context, path, ref string) (glCommit, error) {
	var out struct {
		Commit glCommit `json:"commit"`
	}
	kind, name := "branches", forge.Branch(ref)
	if strings.HasPrefix(ref, "refs/tags/") {
		kind, name = "tags", strings.TrimPrefix(ref, "refs/tags/")
	}
	_, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: pp(path, "/repository/"+kind+"/"+url.PathEscape(name)), Out: &out, What: "read " + ref + " in " + path})
	return out.Commit, err
}

func (s *source) ListRepositories(ctx context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	st := s.st()
	q := url.Values{"membership": {"true"}, "simple": {"true"}, "order_by": {"last_activity_at"}, "archived": {"false"}}
	if s := strings.TrimSpace(req.Msg.Query); s != "" {
		q.Set("search", s)
	}
	limit := int(req.Msg.Limit)
	out := &sourcev1.ListRepositoriesResponse{}
	err := forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: "/projects?" + q.Encode(), What: "list projects"}, func(p *[]glProject) bool {
		for _, r := range *p {
			if limit > 0 && len(out.Repositories) >= limit {
				return false
			}
			out.Repositories = append(out.Repositories, r.proto())
		}
		return limit == 0 || len(out.Repositories) < limit
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (s *source) ListChangedFiles(ctx context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	st := s.st()
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	res := &sourcev1.ListChangedFilesResponse{}
	if req.Msg.Base == req.Msg.Head {
		return connect.NewResponse(res), nil
	}
	if req.Msg.Base == "" || req.Msg.Head == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("base and head are both required; for a new branch, diff on the clone instead"))
	}
	var cmp struct {
		Diffs []struct {
			OldPath string `json:"old_path"`
			NewPath string `json:"new_path"`
		} `json:"diffs"`
		CompareTimeout bool `json:"compare_timeout"`
	}
	q := url.Values{"from": {req.Msg.Base}, "to": {req.Msg.Head}, "straight": {"false"}}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: pp(path, "/repository/compare?"+q.Encode()), Out: &cmp,
		What: fmt.Sprintf("compare %s...%s in %s", req.Msg.Base, req.Msg.Head, path)}); err != nil {
		return nil, err
	}
	for _, d := range cmp.Diffs {
		res.Paths = append(res.Paths, d.NewPath)
		if d.OldPath != "" && d.OldPath != d.NewPath {
			res.Paths = append(res.Paths, d.OldPath)
		}
	}
	slices.Sort(res.Paths)
	res.Paths = slices.Compact(res.Paths)
	res.Truncated = cmp.CompareTimeout
	if limit := st.cfg.MaxChangedFiles; len(res.Paths) > limit {
		res.Paths, res.Truncated = res.Paths[:limit], true
	}
	return connect.NewResponse(res), nil
}

func (s *source) IssueCloneCredentials(ctx context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	st := s.st()
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	p, err := st.project(ctx, path)
	if err != nil {
		return nil, err
	}
	tok := st.cfg.CloneToken
	if tok == "" {
		if tok, err = st.secret(ctx); err != nil {
			return nil, err
		}
	}
	// GitLab accepts any username with a token as the password; oauth2 is what its docs use.
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: p.HTTPURLToRepo, Username: "oauth2", Password: tok,
		ExpiresAtMs: time.Now().Add(time.Duration(st.cfg.CloneTokenTTLSeconds) * time.Second).UnixMilli()}), nil
}

// ciState maps a GitLab pipeline or job status.
func ciState(status string, allowFailure bool) sourcev1.CIState {
	switch status {
	case "success":
		return sourcev1.CIState_CI_STATE_SUCCESS
	case "failed", "canceled", "canceling":
		if allowFailure {
			return sourcev1.CIState_CI_STATE_NONE
		}
		return sourcev1.CIState_CI_STATE_FAILURE
	case "skipped", "manual":
		return sourcev1.CIState_CI_STATE_NONE // never block
	}
	return sourcev1.CIState_CI_STATE_PENDING // created, pending, running, preparing, scheduled, waiting_for_resource
}

func (s *source) GetCIState(ctx context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	st := s.st()
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	if req.Msg.Commit == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("commit is required"))
	}
	var checks []*sourcev1.Check
	if req.Msg.ActionsOnly { // GitLab CI only: the commit's pipelines
		seen := map[string]bool{}
		err = forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: pp(path, "/pipelines?sha="+url.QueryEscape(req.Msg.Commit)), What: "list pipelines of " + path + "@" + req.Msg.Commit},
			func(p *[]struct {
				ID     int64  `json:"id"`
				Status string `json:"status"`
				Source string `json:"source"`
				Ref    string `json:"ref"`
				WebURL string `json:"web_url"`
			}) bool {
				for _, x := range *p { // newest first: a pipeline that was run again replaces the older one
					k := x.Source + " " + x.Ref
					if seen[k] {
						continue
					}
					seen[k] = true
					checks = append(checks, &sourcev1.Check{Name: "pipeline #" + strconv.FormatInt(x.ID, 10), State: ciState(x.Status, false), Url: x.WebURL})
				}
				return true
			})
	} else { // every commit status: CI jobs and external statuses
		err = forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: pp(path, "/repository/commits/"+url.PathEscape(req.Msg.Commit)+"/statuses?all=false"), What: "list statuses of " + path + "@" + req.Msg.Commit},
			func(p *[]struct {
				Name         string `json:"name"`
				Status       string `json:"status"`
				TargetURL    string `json:"target_url"`
				AllowFailure bool   `json:"allow_failure"`
			}) bool {
				for _, x := range *p {
					checks = append(checks, &sourcev1.Check{Name: x.Name, State: ciState(x.Status, x.AllowFailure), Url: x.TargetURL})
				}
				return true
			})
	}
	if connect.CodeOf(err) == connect.CodeNotFound { // an unknown commit has no CI
		err, checks = nil, nil
	}
	if err != nil {
		return nil, err
	}
	state, out := forge.Aggregate(checks, req.Msg.OnlyChecks, st.cfg.StatusContext)
	return connect.NewResponse(&sourcev1.GetCIStateResponse{State: state, Checks: out}), nil
}

var locks sync.Map

func lock(key string) func() {
	m, _ := locks.LoadOrStore(key, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *source) ReportStatus(ctx context.Context, req *connect.Request[sourcev1.ReportStatusRequest]) (*connect.Response[sourcev1.ReportStatusResponse], error) {
	st := s.st()
	r := req.Msg
	path, err := st.repo(r.Repository)
	if err != nil {
		return nil, err
	}
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	var id string
	switch r.Kind {
	case sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS:
		state := map[string]string{"pending": "pending", "queued": "pending", "in_progress": "running", "success": "success", "failure": "failed", "error": "failed"}[r.State]
		if state == "" {
			return nil, bad("state %q is not one of pending, success, failure, error", r.State)
		}
		if r.Commit == "" {
			return nil, bad("commit is required for a commit status")
		}
		name := st.cfg.StatusContext
		if r.Environment != "" {
			name += "/" + r.Environment
		}
		body := map[string]string{"state": state, "name": name, "description": forge.Truncate(r.Description, 140)}
		if r.Url != "" {
			body["target_url"] = r.Url
		}
		_, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: pp(path, "/statuses/"+url.PathEscape(r.Commit)), Body: body, What: "post the commit status " + name + " on " + path})
		// GitLab refuses posting a state the status already has ("Cannot transition status via :enqueue from :pending"): the same report, already done.
		if err != nil && !strings.Contains(err.Error(), "Cannot transition status") {
			return nil, err
		}
		sum := sha256.Sum256([]byte(strings.ToLower(path) + "|" + r.Commit + "|" + name))
		id = "status_" + hex.EncodeToString(sum[:12])
	case sourcev1.ReportKind_REPORT_KIND_DEPLOYMENT:
		if r.Environment == "" || r.Commit == "" {
			return nil, bad("environment and commit are required for a deployment report")
		}
		state := map[string]string{"pending": "running", "queued": "running", "in_progress": "running", "success": "success", "failure": "failed", "error": "failed", "inactive": "canceled"}[r.State]
		if state == "" {
			return nil, bad("state %q is not one of pending, queued, in_progress, success, failure, error, inactive", r.State)
		}
		defer lock("deploy|" + path + "|" + r.Commit + "|" + r.Environment)()
		dep, err := st.deployment(ctx, path, r, state)
		if err != nil {
			return nil, err
		}
		id = strconv.FormatInt(dep, 10)
	case sourcev1.ReportKind_REPORT_KIND_PR_COMMENT:
		if r.PrNumber == 0 {
			return nil, bad("pr_number is required for a merge request note")
		}
		defer lock("note|" + path + "|" + strconv.Itoa(int(r.PrNumber)))()
		nid, err := st.note(ctx, path, r)
		if err != nil {
			return nil, err
		}
		id = strconv.FormatInt(nid, 10)
	case sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK:
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("GitLab has no check runs with buttons: approve deploys in Kild"))
	default:
		return nil, bad("kind is required (commit status, deployment or merge request note)")
	}
	st.log.Info("reported to GitLab", "project", path, "kind", r.Kind.String(), "state", r.State, "id", id)
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: id}), nil
}

// deployment updates the deployment for (sha, environment) or creates one.
func (st *state) deployment(ctx context.Context, path string, r *sourcev1.ReportStatusRequest, state string) (int64, error) {
	var found []struct {
		ID  int64  `json:"id"`
		SHA string `json:"sha"`
	}
	q := url.Values{"environment": {r.Environment}, "order_by": {"id"}, "sort": {"desc"}, "per_page": {"20"}}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: pp(path, "/deployments?"+q.Encode()), Out: &found, What: "list deployments of " + path}); err != nil {
		return 0, err
	}
	for _, d := range found {
		if d.SHA == r.Commit {
			_, err := st.api.Do(ctx, forge.Call{Method: http.MethodPut, Path: pp(path, "/deployments/"+strconv.FormatInt(d.ID, 10)), Body: map[string]string{"status": state},
				What: "update a deployment on " + path})
			if err != nil && strings.Contains(err.Error(), "Cannot transition") {
				err = nil
			}
			return d.ID, err
		}
	}
	ref := r.Environment
	var p glProject
	if p, _ = st.project(ctx, path); p.DefaultBranch != "" {
		ref = p.DefaultBranch
	}
	var dep struct {
		ID int64 `json:"id"`
	}
	body := map[string]any{"environment": r.Environment, "sha": r.Commit, "ref": ref, "tag": false, "status": state}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: pp(path, "/deployments"), Body: body, Out: &dep, What: "create a deployment on " + path}); err != nil {
		return 0, err
	}
	return dep.ID, nil
}

// note edits Kild's single note on a merge request in place, or creates it.
func (st *state) note(ctx context.Context, path string, r *sourcev1.ReportStatusRequest) (int64, error) {
	type note struct {
		ID     int64  `json:"id"`
		Body   string `json:"body"`
		Author struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	me, _ := st.user(ctx)
	n := strconv.Itoa(int(r.PrNumber))
	var mine int64
	if err := forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: pp(path, "/merge_requests/"+n+"/notes?sort=asc"), What: "list notes of " + path + "!" + n},
		func(p *[]note) bool {
			for _, c := range *p {
				if strings.HasPrefix(c.Body, forge.CommentMarker) && (me.Username == "" || c.Author.Username == me.Username) {
					mine = c.ID
					return false
				}
			}
			return true
		}); err != nil {
		return 0, err
	}
	body := map[string]string{"body": forge.CommentMarker + "\n" + r.Body}
	var out note
	if mine != 0 {
		_, err := st.api.Do(ctx, forge.Call{Method: http.MethodPut, Path: pp(path, "/merge_requests/"+n+"/notes/"+strconv.FormatInt(mine, 10)), Body: body, Out: &out, What: "edit Kild's note on " + path + "!" + n})
		if connect.CodeOf(err) != connect.CodeNotFound {
			return mine, err
		}
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: pp(path, "/merge_requests/"+n+"/notes"), Body: body, Out: &out, What: "comment on " + path + "!" + n}); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (s *source) Poll(ctx context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	st := s.st()
	path, err := st.repo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	cur, first := forge.ReadCursor(req.Msg.Cursor, st.log)
	refs := req.Msg.Refs
	if len(refs) == 0 {
		p, err := st.project(ctx, path)
		if err != nil {
			return nil, err
		}
		cur.DefaultBranch = p.DefaultBranch
		refs = []string{"refs/heads/" + p.DefaultBranch}
	}
	res := &sourcev1.PollResponse{}
	for _, ref := range refs {
		full := forge.FullRef(ref)
		old, known := cur.Refs[full]
		c, err := st.head(ctx, path, full)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			if known && old.SHA != "" && !first {
				if _, err := st.project(ctx, path); err != nil { // the ref, not the whole project, must be gone
					return nil, err
				}
				res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_REF_DELETED, Repository: path, Ref: full, Before: old.SHA})
			}
			cur.Refs[full] = forge.Ref{}
			continue
		case err != nil:
			return nil, err
		}
		cur.Refs[full] = forge.Ref{SHA: c.ID}
		if first || !known || old.SHA == c.ID {
			continue
		}
		res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: path, Ref: full, Commit: c.ID, Before: old.SHA,
			Created: old.SHA == "", Message: c.Message, Author: c.AuthorName})
	}
	res.Cursor, _ = json.Marshal(cur)
	return connect.NewResponse(res), nil
}
