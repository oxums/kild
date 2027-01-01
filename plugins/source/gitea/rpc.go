package gitea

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

type gtRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
}

func (r gtRepo) proto() *sourcev1.Repository {
	return &sourcev1.Repository{Id: strconv.FormatInt(r.ID, 10), FullName: r.FullName, CloneUrl: r.CloneURL, DefaultBranch: r.DefaultBranch, Private: r.Private, WebUrl: r.HTMLURL}
}

func (st *state) repoPath(s string) (string, error) { return forge.ParseRepo(s, st.host, "Gitea") }

// rp is the API path of a repository: /repos/owner/name<suffix>.
func rp(full, suffix string) string { return "/repos/" + forge.EscapePath(full) + suffix }

func (st *state) repo(ctx context.Context, full string) (gtRepo, error) {
	var r gtRepo
	_, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: rp(full, ""), Out: &r, What: "read " + full})
	return r, err
}

func (s *source) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{
		Webhooks: true, Polling: true, CiState: true, CommitStatus: true, PrComments: true, PullRequests: true, ProposeChanges: true,
	}}), nil
}

func codeOf(err error) string {
	c := map[connect.Code]string{connect.CodeNotFound: "not_found", connect.CodeUnauthenticated: "unauthorized",
		connect.CodePermissionDenied: "forbidden", connect.CodeResourceExhausted: "rate_limited", connect.CodeInvalidArgument: "format"}[connect.CodeOf(err)]
	if c == "" {
		return "unreachable"
	}
	return c
}

func (s *source) Validate(ctx context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	st := s.st()
	d := &componentv1.Diagnostics{}
	res := connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d})
	full, err := st.repoPath(req.Msg.Repository)
	if err == nil {
		var r gtRepo
		if r, err = st.repo(ctx, full); err == nil {
			ref := strings.TrimSpace(req.Msg.Ref)
			if ref == "" {
				d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ref", Code: "missing", Message: fmt.Sprintf("No ref given: Kild follows the default branch (%s).", r.DefaultBranch)})
				return res, nil
			}
			if _, err := st.head(ctx, full, ref); connect.CodeOf(err) == connect.CodeNotFound {
				name := strings.TrimPrefix(strings.TrimPrefix(ref, "refs/heads/"), "refs/tags/")
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ref", Code: "not_found", Message: fmt.Sprintf(
					"%s does not exist in %s. Why: it has not been pushed yet, or it was renamed or deleted. Fix: push it (`git push origin %s`), or pick an existing one such as the default branch %s.",
					name, full, name, r.DefaultBranch)})
			} else if err != nil {
				d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ref", Code: "unreachable", Message: forge.ConnectMessage(err)})
			}
			return res, nil
		}
	}
	d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repository", Code: codeOf(err), Message: forge.ConnectMessage(err)})
	return res, nil
}

type gtCommit struct {
	ID      string `json:"id"`
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Author  struct {
		Name     string `json:"name"`
		Username string `json:"username"`
	} `json:"author"`
}

// head resolves a branch or a tag to its commit.
func (st *state) head(ctx context.Context, full, ref string) (gtCommit, error) {
	var out struct {
		Commit gtCommit `json:"commit"`
	}
	kind, name := "branches", forge.Branch(ref)
	if strings.HasPrefix(ref, "refs/tags/") {
		kind, name = "tags", strings.TrimPrefix(ref, "refs/tags/")
	}
	_, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: rp(full, "/"+kind+"/"+forge.EscapePath(name)), Out: &out, What: "read " + ref + " in " + full})
	if out.Commit.ID == "" {
		out.Commit.ID = out.Commit.SHA // tags carry sha
	}
	return out.Commit, err
}

func (s *source) ListRepositories(ctx context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	st := s.st()
	q, limit := strings.ToLower(strings.TrimSpace(req.Msg.Query)), int(req.Msg.Limit)
	out := &sourcev1.ListRepositoriesResponse{}
	err := forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: "/user/repos", What: "list repositories"}, func(p *[]gtRepo) bool {
		for _, r := range *p {
			if q != "" && !strings.Contains(strings.ToLower(r.FullName), q) {
				continue
			}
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

type gtFile struct {
	Filename string `json:"filename"`
}

func (s *source) ListChangedFiles(ctx context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	st := s.st()
	full, err := st.repoPath(req.Msg.Repository)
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
	// Forgejo lists files at the top; Gitea lists them per commit. Older servers list neither: then everything counts as changed.
	var cmp struct {
		Files   []gtFile `json:"files"`
		Commits []struct {
			Files []gtFile `json:"files"`
		} `json:"commits"`
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodGet, Path: rp(full, "/compare/"+url.PathEscape(req.Msg.Base+"..."+req.Msg.Head)), Out: &cmp,
		What: fmt.Sprintf("compare %s...%s in %s", req.Msg.Base, req.Msg.Head, full)}); err != nil {
		return nil, err
	}
	listed := cmp.Files != nil
	for _, f := range cmp.Files {
		res.Paths = append(res.Paths, f.Filename)
	}
	for _, c := range cmp.Commits {
		listed = listed || c.Files != nil
		for _, f := range c.Files {
			res.Paths = append(res.Paths, f.Filename)
		}
	}
	slices.Sort(res.Paths)
	res.Paths = slices.Compact(res.Paths)
	res.Truncated = !listed
	if limit := st.cfg.MaxChangedFiles; len(res.Paths) > limit {
		res.Paths, res.Truncated = res.Paths[:limit], true
	}
	return connect.NewResponse(res), nil
}

func (s *source) IssueCloneCredentials(ctx context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	st := s.st()
	full, err := st.repoPath(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	r, err := st.repo(ctx, full)
	if err != nil {
		return nil, err
	}
	tok := st.cfg.CloneToken
	if tok == "" {
		if tok, err = st.secret(ctx); err != nil {
			return nil, err
		}
	}
	u, _ := st.user(ctx)
	name := u.Login
	if name == "" {
		name = "kild"
	}
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: r.CloneURL, Username: name, Password: tok,
		ExpiresAtMs: time.Now().Add(time.Duration(st.cfg.CloneTokenTTLSeconds) * time.Second).UnixMilli()}), nil
}

func ciState(state string) sourcev1.CIState {
	switch state {
	case "success":
		return sourcev1.CIState_CI_STATE_SUCCESS
	case "failure", "error":
		return sourcev1.CIState_CI_STATE_FAILURE
	case "warning", "skipped":
		return sourcev1.CIState_CI_STATE_NONE
	}
	return sourcev1.CIState_CI_STATE_PENDING
}

func (s *source) GetCIState(ctx context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	st := s.st()
	full, err := st.repoPath(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	if req.Msg.Commit == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("commit is required"))
	}
	var checks []*sourcev1.Check
	err = forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: rp(full, "/commits/"+url.PathEscape(req.Msg.Commit)+"/statuses"), What: "list statuses of " + full + "@" + req.Msg.Commit},
		func(p *[]struct {
			Context   string `json:"context"`
			Status    string `json:"status"`
			State     string `json:"state"`
			TargetURL string `json:"target_url"`
		}) bool {
			for _, x := range *p {
				state := x.Status
				if state == "" {
					state = x.State
				}
				// Gitea and Forgejo Actions name their statuses "<workflow> / <job> (<event>)".
				if req.Msg.ActionsOnly && !strings.Contains(x.Context, " / ") {
					continue
				}
				checks = append(checks, &sourcev1.Check{Name: x.Context, State: ciState(state), Url: x.TargetURL})
			}
			return true
		})
	if connect.CodeOf(err) == connect.CodeNotFound {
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
	full, err := st.repoPath(r.Repository)
	if err != nil {
		return nil, err
	}
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	var id string
	switch r.Kind {
	case sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS, sourcev1.ReportKind_REPORT_KIND_DEPLOYMENT:
		state := map[string]string{"pending": "pending", "queued": "pending", "in_progress": "pending", "success": "success", "failure": "failure", "error": "error", "inactive": "warning"}[r.State]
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
		body := map[string]string{"state": state, "context": name, "description": forge.Truncate(r.Description, 140)}
		if r.Url != "" {
			body["target_url"] = r.Url
		}
		if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: rp(full, "/statuses/"+url.PathEscape(r.Commit)), Body: body, What: "post the commit status " + name + " on " + full}); err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(strings.ToLower(full) + "|" + r.Commit + "|" + name))
		id = "status_" + hex.EncodeToString(sum[:12])
	case sourcev1.ReportKind_REPORT_KIND_PR_COMMENT:
		if r.PrNumber == 0 {
			return nil, bad("pr_number is required for a PR comment")
		}
		defer lock("comment|" + full + "|" + strconv.Itoa(int(r.PrNumber)))()
		cid, err := st.comment(ctx, full, r)
		if err != nil {
			return nil, err
		}
		id = strconv.FormatInt(cid, 10)
	case sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK:
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("gitea has no check runs with buttons: approve deploys in Kild"))
	default:
		return nil, bad("kind is required (commit status or PR comment)")
	}
	st.log.Info("reported to Gitea", "repository", full, "kind", r.Kind.String(), "state", r.State, "id", id)
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: id}), nil
}

func (st *state) comment(ctx context.Context, full string, r *sourcev1.ReportStatusRequest) (int64, error) {
	type comment struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	me, _ := st.user(ctx)
	n := strconv.Itoa(int(r.PrNumber))
	var mine int64
	if err := forge.Paginate(ctx, st.api, forge.Call{Method: http.MethodGet, Path: rp(full, "/issues/"+n+"/comments"), What: "list comments of " + full + "#" + n},
		func(p *[]comment) bool {
			for _, c := range *p {
				if strings.HasPrefix(c.Body, forge.CommentMarker) && (me.Login == "" || c.User.Login == me.Login) {
					mine = c.ID
					return false
				}
			}
			return true
		}); err != nil {
		return 0, err
	}
	body := map[string]string{"body": forge.CommentMarker + "\n" + r.Body}
	var out comment
	if mine != 0 {
		_, err := st.api.Do(ctx, forge.Call{Method: http.MethodPatch, Path: rp(full, "/issues/comments/"+strconv.FormatInt(mine, 10)), Body: body, Out: &out, What: "edit Kild's comment on " + full + "#" + n})
		if connect.CodeOf(err) != connect.CodeNotFound {
			return mine, err
		}
	}
	if _, err := st.api.Do(ctx, forge.Call{Method: http.MethodPost, Path: rp(full, "/issues/"+n+"/comments"), Body: body, Out: &out, What: "comment on " + full + "#" + n}); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (s *source) Poll(ctx context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	st := s.st()
	full, err := st.repoPath(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	cur, first := forge.ReadCursor(req.Msg.Cursor, st.log)
	refs := req.Msg.Refs
	if len(refs) == 0 {
		r, err := st.repo(ctx, full)
		if err != nil {
			return nil, err
		}
		cur.DefaultBranch = r.DefaultBranch
		refs = []string{"refs/heads/" + r.DefaultBranch}
	}
	res := &sourcev1.PollResponse{}
	for _, ref := range refs {
		fr := forge.FullRef(ref)
		old, known := cur.Refs[fr]
		c, err := st.head(ctx, full, fr)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			if known && old.SHA != "" && !first {
				if _, err := st.repo(ctx, full); err != nil {
					return nil, err
				}
				res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_REF_DELETED, Repository: full, Ref: fr, Before: old.SHA})
			}
			cur.Refs[fr] = forge.Ref{}
			continue
		case err != nil:
			return nil, err
		}
		cur.Refs[fr] = forge.Ref{SHA: c.ID}
		if first || !known || old.SHA == c.ID {
			continue
		}
		author := c.Author.Username
		if author == "" {
			author = c.Author.Name
		}
		res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: full, Ref: fr, Commit: c.ID, Before: old.SHA,
			Created: old.SHA == "", Message: c.Message, Author: author})
	}
	res.Cursor, _ = json.Marshal(cur)
	return connect.NewResponse(res), nil
}
