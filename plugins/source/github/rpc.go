package github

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

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/plugins/internal/forge"
)

// githubFileCap is how many files GitHub's compare API lists at most.
const githubFileCap = 300

// commentMarker finds Kild's own PR comment again. Changing it orphans existing comments.
const commentMarker = "<!-- kild:pr-comment -->"

type ghRepository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	HTMLURL       string `json:"html_url"`
}

func (r ghRepository) proto() *sourcev1.Repository {
	return &sourcev1.Repository{Id: itoa(r.ID), FullName: r.FullName, CloneUrl: r.CloneURL, DefaultBranch: r.DefaultBranch, Private: r.Private, WebUrl: r.HTMLURL}
}

func (s *source) GetCapabilities(ctx context.Context, req *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	res := &sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{
		Webhooks: true, Polling: true, CiState: true, CommitStatus: true, Deployments: true, PrComments: true, PullRequests: true, ApprovalChecks: true, ProposeChanges: true,
	}}
	if req.Msg.IncludeAccess {
		res.ApprovalChecksAccess = s.approvalAccess(ctx, s.st())
	}
	return connect.NewResponse(res), nil
}

// refPath turns "main", "refs/heads/main" or "refs/tags/v1" into "heads/main" / "tags/v1".
func refPath(ref string) string {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "refs/")
	if strings.HasPrefix(ref, "heads/") || strings.HasPrefix(ref, "tags/") || strings.HasPrefix(ref, "pull/") {
		return ref
	}
	return "heads/" + ref
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

func (s *source) Validate(ctx context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	st := s.st()
	d := &componentv1.Diagnostics{}
	res := connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d})
	fail := func(path, code string, err error) {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: path, Code: code, Message: connectMessage(err)})
	}
	rr, err := parseRepo(req.Msg.Repository)
	if h, own := forge.HostOf(strings.TrimSpace(req.Msg.Repository)), forge.HostOf(st.cfg.WebURL); err == nil && h != "" && own != "" && !strings.EqualFold(h, own) {
		err = connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%q is on %s, not on this GitHub (%s)", req.Msg.Repository, h, own))
	}
	if err != nil {
		fail("/repository", "format", err)
		return res, nil
	}
	var repo ghRepository
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path(""), out: &repo, what: "read " + rr.full(), perm: "metadata: read"}); err != nil {
		code := map[connect.Code]string{connect.CodeNotFound: "not_found", connect.CodeUnauthenticated: "unauthorized",
			connect.CodePermissionDenied: "forbidden", connect.CodeResourceExhausted: "rate_limited"}[connect.CodeOf(err)]
		if code == "" {
			code = "unreachable"
		}
		fail("/repository", code, err)
		return res, nil
	}
	if strings.TrimSpace(req.Msg.Ref) == "" {
		d.Warnings = append(d.Warnings, &componentv1.FieldError{Path: "/ref", Code: "missing",
			Message: fmt.Sprintf("No ref given: Kild follows the default branch (%s).", repo.DefaultBranch)})
		return res, nil
	}
	rp := refPath(req.Msg.Ref)
	_, err = st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/git/ref/" + escapePath(rp)), what: "read " + rp + " in " + rr.full(), perm: "contents: read"})
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		kind, name := "Branch", strings.TrimPrefix(rp, "heads/")
		if strings.HasPrefix(rp, "tags/") {
			kind, name = "Tag", strings.TrimPrefix(rp, "tags/")
		}
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/ref", Code: "not_found", Message: fmt.Sprintf(
			"%s %s does not exist in %s. Why: it has not been pushed yet, or it was renamed or deleted. Fix: push it (`git push origin %s`), or pick an existing one such as the default branch %s.",
			kind, name, rr.full(), name, repo.DefaultBranch)})
	case err != nil:
		fail("/ref", "unreachable", err)
	}
	return res, nil
}

func (s *source) ListRepositories(ctx context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	st := s.st()
	q, limit := strings.ToLower(strings.TrimSpace(req.Msg.Query)), int(req.Msg.Limit)
	insts, err := st.installations(ctx)
	if err != nil {
		return nil, err
	}
	out := &sourcev1.ListRepositoriesResponse{}
	full := func() bool { return limit > 0 && len(out.Repositories) >= limit }
	var firstErr error
	for _, in := range insts {
		if full() {
			break
		}
		if in.SuspendedAt != nil {
			st.log.Warn("skipping a suspended GitHub App installation; unsuspend it in the account's GitHub Apps settings", "account", in.Account.Login)
			continue
		}
		tok, err := st.token(ctx, in.ID)
		if err == nil {
			err = paginate(st, call{method: http.MethodGet, path: "/installation/repositories", what: "list repositories of " + in.Account.Login, perm: "metadata: read"},
				func(r call) (*resp, error) { return st.send(ctx, tok, r) },
				func(p *struct {
					Repositories []ghRepository `json:"repositories"`
				}) bool {
					for _, r := range p.Repositories {
						st.mu.Lock()
						st.inst[strings.ToLower(r.FullName)] = in.ID
						st.mu.Unlock()
						if q != "" && !strings.Contains(strings.ToLower(r.FullName), q) {
							continue
						}
						if full() {
							return false
						}
						out.Repositories = append(out.Repositories, r.proto())
					}
					return !full()
				})
		}
		if err != nil {
			st.log.Warn("listing an installation's repositories failed", "account", in.Account.Login, "err", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(out.Repositories) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return connect.NewResponse(out), nil
}

func (s *source) ListChangedFiles(ctx context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	st := s.st()
	rr, err := parseRepo(req.Msg.Repository)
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
		Files []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		} `json:"files"`
	}
	// No paging parameters on purpose: GitHub then lists up to 300 files in one answer.
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/compare/" + url.PathEscape(req.Msg.Base) + "..." + url.PathEscape(req.Msg.Head)),
		out: &cmp, what: fmt.Sprintf("compare %s...%s in %s", req.Msg.Base, req.Msg.Head, rr.full()), perm: "contents: read"}); err != nil {
		return nil, err
	}
	for _, f := range cmp.Files {
		res.Paths = append(res.Paths, f.Filename)
		if f.PreviousFilename != "" {
			res.Paths = append(res.Paths, f.PreviousFilename)
		}
	}
	slices.Sort(res.Paths)
	res.Paths = slices.Compact(res.Paths)
	res.Truncated = len(cmp.Files) >= githubFileCap
	if limit := st.cfg.MaxChangedFiles; len(res.Paths) > limit {
		res.Paths, res.Truncated = res.Paths[:limit], true
	}
	return connect.NewResponse(res), nil
}

func (s *source) IssueCloneCredentials(ctx context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	st := s.st()
	rr, err := parseRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	inst, err := st.installation(ctx, rr)
	if err != nil {
		return nil, err
	}
	t, err := st.mint(ctx, inst, map[string]any{"repositories": []string{rr.name}, "permissions": map[string]string{"contents": "read"}})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: st.cfg.WebURL + "/" + rr.full() + ".git", Username: "x-access-token",
		Password: t.Token, ExpiresAtMs: t.ExpiresAt.UnixMilli()}), nil
}

// IssueRegistryCredentials is an installation token that may read the packages
// of one owner. GitHub's registry signs it in and then answers "denied" to a
// pull (https://github.com/orgs/community/discussions/171423, seen in December
// 2026), so the core tries it before it uses it.
func (s *source) IssueRegistryCredentials(ctx context.Context, req *connect.Request[sourcev1.IssueRegistryCredentialsRequest]) (*connect.Response[sourcev1.IssueRegistryCredentialsResponse], error) {
	st := s.st()
	// The token goes to the registry of the forge it is from, and to no other.
	if req.Msg.Host != "ghcr.io" || st.cfg.WebURL != "https://github.com" {
		return nil, connect.NewError(connect.CodeUnimplemented, fmt.Errorf("the GitHub App of %s has no login for %s", st.cfg.WebURL, req.Msg.Host))
	}
	insts, err := st.installations(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(insts, func(in ghInstallation) bool { return strings.EqualFold(in.Account.Login, req.Msg.Owner) })
	if i < 0 || insts[i].SuspendedAt != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the GitHub App is not installed for %s (or is suspended there), so it cannot read its images. Install it at %s", req.Msg.Owner, installURL(st.cfg)))
	}
	if insts[i].Permissions["packages"] == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"the GitHub App may not read the packages of %s: it was made before Kild asked for that. Everything else goes on working. To allow it, open the App's settings on GitHub, set Repository permissions, Packages to \"Read-only\" and save, then accept the change where the App is installed",
			insts[i].Account.Login))
	}
	t, err := st.mint(ctx, insts[i].ID, map[string]any{"permissions": map[string]string{"packages": "read"}})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&sourcev1.IssueRegistryCredentialsResponse{Username: "x-access-token", Password: t.Token, ExpiresAtMs: t.ExpiresAt.UnixMilli()}), nil
}

type ghCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	DetailsURL string `json:"details_url"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
}

type ghStatus struct {
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"target_url"`
}

func (s *source) GetCIState(ctx context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	st := s.st()
	rr, err := parseRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	if req.Msg.Commit == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("commit is required"))
	}
	send := func(r call) (*resp, error) { return st.repoDo(ctx, rr, r) }
	sha := url.PathEscape(req.Msg.Commit)
	var runs []ghCheckRun
	if err := paginate(st, call{method: http.MethodGet, path: rr.path("/commits/" + sha + "/check-runs"), what: "list check runs of " + rr.full() + "@" + req.Msg.Commit, perm: "checks: read"}, send,
		func(p *struct {
			CheckRuns []ghCheckRun `json:"check_runs"`
		}) bool {
			runs = append(runs, p.CheckRuns...)
			return true
		}); err != nil {
		return nil, err
	}
	var statuses []ghStatus
	if !req.Msg.ActionsOnly {
		if err := paginate(st, call{method: http.MethodGet, path: rr.path("/commits/" + sha + "/status"), what: "read the commit status of " + rr.full() + "@" + req.Msg.Commit, perm: "statuses: read"}, send,
			func(p *struct {
				Statuses []ghStatus `json:"statuses"`
			}) bool {
				statuses = append(statuses, p.Statuses...)
				return true
			}); err != nil {
			return nil, err
		}
	}
	state, checks := aggregateCI(runs, statuses, ciFilter{only: req.Msg.OnlyChecks, actionsOnly: req.Msg.ActionsOnly, actionsSlug: st.cfg.ActionsAppSlug, ownContext: st.cfg.StatusContext})
	return connect.NewResponse(&sourcev1.GetCIStateResponse{State: state, Checks: checks}), nil
}

type ciFilter struct {
	only        []string
	actionsOnly bool
	actionsSlug string
	ownContext  string // Kild's own status prefix: never CI, or waiting for CI would wait for itself
}

func runState(r ghCheckRun) sourcev1.CIState {
	if r.Status != "completed" {
		return sourcev1.CIState_CI_STATE_PENDING
	}
	switch r.Conclusion {
	case "success":
		return sourcev1.CIState_CI_STATE_SUCCESS
	case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
		return sourcev1.CIState_CI_STATE_FAILURE
	}
	return sourcev1.CIState_CI_STATE_NONE // neutral, skipped, stale: never block
}

func statusState(state string) sourcev1.CIState {
	switch state {
	case "success":
		return sourcev1.CIState_CI_STATE_SUCCESS
	case "failure", "error":
		return sourcev1.CIState_CI_STATE_FAILURE
	}
	return sourcev1.CIState_CI_STATE_PENDING
}

// aggregateCI combines check runs and statuses (D17): failure beats pending
// beats success; checks that do not count (skipped, neutral) leave NONE.
// A check named in only_checks that has not reported yet is pending.
func aggregateCI(runs []ghCheckRun, statuses []ghStatus, f ciFilter) (sourcev1.CIState, []*sourcev1.Check) {
	keep := func(name string) bool { return len(f.only) == 0 || slices.Contains(f.only, name) }
	seen := map[string]bool{}
	checks := []*sourcev1.Check{}
	for _, r := range runs {
		if (f.actionsOnly && r.App.Slug != f.actionsSlug) || !keep(r.Name) {
			continue
		}
		u := r.HTMLURL
		if u == "" {
			u = r.DetailsURL
		}
		seen[r.Name] = true
		checks = append(checks, &sourcev1.Check{Name: r.Name, State: runState(r), Url: u})
	}
	if !f.actionsOnly {
		for _, s := range statuses {
			if s.Context == f.ownContext || strings.HasPrefix(s.Context, f.ownContext+"/") || !keep(s.Context) {
				continue
			}
			seen[s.Context] = true
			checks = append(checks, &sourcev1.Check{Name: s.Context, State: statusState(s.State), Url: s.TargetURL})
		}
	}
	for _, name := range f.only {
		if !seen[name] {
			checks = append(checks, &sourcev1.Check{Name: name, State: sourcev1.CIState_CI_STATE_PENDING})
		}
	}
	has := map[sourcev1.CIState]bool{}
	for _, c := range checks {
		has[c.State] = true
	}
	for _, s := range []sourcev1.CIState{sourcev1.CIState_CI_STATE_FAILURE, sourcev1.CIState_CI_STATE_PENDING, sourcev1.CIState_CI_STATE_SUCCESS} {
		if has[s] {
			return s, checks
		}
	}
	return sourcev1.CIState_CI_STATE_NONE, checks
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (s *source) ReportStatus(ctx context.Context, req *connect.Request[sourcev1.ReportStatusRequest]) (*connect.Response[sourcev1.ReportStatusResponse], error) {
	st := s.st()
	r := req.Msg
	rr, err := parseRepo(r.Repository)
	if err != nil {
		return nil, err
	}
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	var id string
	switch r.Kind {
	case sourcev1.ReportKind_REPORT_KIND_COMMIT_STATUS:
		state := map[string]string{"pending": "pending", "queued": "pending", "in_progress": "pending", "success": "success", "failure": "failure", "error": "error"}[r.State]
		if state == "" {
			return nil, bad("state %q is not one of pending, success, failure, error", r.State)
		}
		if r.Commit == "" {
			return nil, bad("commit is required for a commit status")
		}
		ctxName := st.cfg.StatusContext
		if r.Environment != "" {
			ctxName += "/" + r.Environment
		}
		body := map[string]string{"state": state, "context": ctxName, "description": truncate(r.Description, 140)}
		if r.Url != "" {
			body["target_url"] = r.Url
		}
		if _, err := st.repoDo(ctx, rr, call{method: http.MethodPost, path: rr.path("/statuses/" + url.PathEscape(r.Commit)), body: body,
			what: "post the commit status " + ctxName + " on " + rr.full(), perm: "statuses: write"}); err != nil {
			return nil, err
		}
		// GitHub keeps the latest status per context, so the same (repo, sha, context) is the same status.
		sum := sha256.Sum256([]byte(strings.ToLower(rr.full()) + "|" + r.Commit + "|" + ctxName))
		id = "status_" + hex.EncodeToString(sum[:12])
	case sourcev1.ReportKind_REPORT_KIND_DEPLOYMENT:
		if r.Environment == "" || r.Commit == "" {
			return nil, bad("environment and commit are required for a deployment report")
		}
		state := r.State
		if !slices.Contains([]string{"pending", "queued", "in_progress", "success", "failure", "error", "inactive"}, state) {
			return nil, bad("state %q is not one of pending, queued, in_progress, success, failure, error, inactive", r.State)
		}
		defer s.lock("deploy|" + strings.ToLower(rr.full()) + "|" + r.Commit + "|" + r.Environment)()
		dep, err := s.deployment(ctx, st, rr, r)
		if err != nil {
			return nil, err
		}
		body := map[string]any{"state": state, "description": truncate(r.Description, 140), "environment": r.Environment}
		if r.Url != "" {
			body["environment_url"] = r.Url
		}
		if _, err := st.repoDo(ctx, rr, call{method: http.MethodPost, path: rr.path("/deployments/" + itoa(dep) + "/statuses"), body: body,
			what: "post a deployment status on " + rr.full(), perm: "deployments: write"}); err != nil {
			return nil, err
		}
		id = itoa(dep)
	case sourcev1.ReportKind_REPORT_KIND_PR_COMMENT:
		if r.PrNumber == 0 {
			return nil, bad("pr_number is required for a PR comment")
		}
		defer s.lock("comment|" + strings.ToLower(rr.full()) + "|" + strconv.Itoa(int(r.PrNumber)))()
		cid, err := s.prComment(ctx, st, rr, r)
		if err != nil {
			return nil, err
		}
		id = itoa(cid)
	case sourcev1.ReportKind_REPORT_KIND_APPROVAL_CHECK:
		defer s.lock("check|" + strings.ToLower(rr.full()) + "|" + r.Commit + "|" + r.ExternalId)()
		cid, err := s.approvalCheck(ctx, st, rr, r)
		if err != nil {
			return nil, err
		}
		id = itoa(cid)
	default:
		return nil, bad("kind is required (commit status, deployment, PR comment or approval check)")
	}
	st.log.Info("reported to GitHub", "repository", rr.full(), "kind", r.Kind.String(), "state", r.State, "id", id)
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: id}), nil
}

// deployment reuses the deployment for (sha, environment) or creates one.
func (s *source) deployment(ctx context.Context, st *state, rr repoRef, r *sourcev1.ReportStatusRequest) (int64, error) {
	var found []struct {
		ID int64 `json:"id"`
	}
	q := url.Values{"sha": {r.Commit}, "environment": {r.Environment}, "per_page": {"1"}}
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/deployments?" + q.Encode()), out: &found,
		what: "list deployments of " + rr.full(), perm: "deployments: read"}); err != nil {
		return 0, err
	}
	if len(found) > 0 {
		return found[0].ID, nil
	}
	var dep struct {
		ID int64 `json:"id"`
	}
	body := map[string]any{"ref": r.Commit, "environment": r.Environment, "auto_merge": false, "required_contexts": []string{},
		"description": truncate(r.Description, 140), "transient_environment": r.PrNumber > 0}
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodPost, path: rr.path("/deployments"), body: body, out: &dep,
		what: "create a deployment on " + rr.full(), perm: "deployments: write"}); err != nil {
		return 0, err
	}
	if dep.ID == 0 {
		return 0, connect.NewError(connect.CodeUnavailable, errors.New("GitHub accepted the deployment but returned no id (it may be merging the base branch); retry"))
	}
	return dep.ID, nil
}

// prComment edits Kild's single comment on a pull request in place, or creates it.
func (s *source) prComment(ctx context.Context, st *state, rr repoRef, r *sourcev1.ReportStatusRequest) (int64, error) {
	type comment struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	bot := ""
	if st.cfg.AppSlug != "" {
		bot = strings.ToLower(st.cfg.AppSlug) + "[bot]"
	}
	var mine int64
	n := strconv.Itoa(int(r.PrNumber))
	send := func(q call) (*resp, error) { return st.repoDo(ctx, rr, q) }
	if err := paginate(st, call{method: http.MethodGet, path: rr.path("/issues/" + n + "/comments"), what: "list comments of " + rr.full() + "#" + n, perm: "pull_requests: read"}, send,
		func(p *[]comment) bool {
			for _, c := range *p {
				if strings.HasPrefix(c.Body, commentMarker) && (bot == "" || strings.EqualFold(c.User.Login, bot)) {
					mine = c.ID
					return false
				}
			}
			return true
		}); err != nil {
		return 0, err
	}
	body := map[string]string{"body": commentMarker + "\n" + r.Body}
	var out comment
	if mine != 0 {
		_, err := send(call{method: http.MethodPatch, path: rr.path("/issues/comments/" + itoa(mine)), body: body, out: &out,
			what: "edit Kild's comment on " + rr.full() + "#" + n, perm: "pull_requests: write"})
		if connect.CodeOf(err) != connect.CodeNotFound { // deleted meanwhile: post a new one
			return mine, err
		}
	}
	if _, err := send(call{method: http.MethodPost, path: rr.path("/issues/" + n + "/comments"), body: body, out: &out,
		what: "comment on " + rr.full() + "#" + n, perm: "pull_requests: write"}); err != nil {
		return 0, err
	}
	return out.ID, nil
}

// pollCursor is the opaque Poll cursor: each ref's last head and ETag, and
// the repository's default branch (also behind an ETag).
type pollCursor struct {
	Refs          map[string]pollRef `json:"refs"`
	DefaultBranch string             `json:"defaultBranch,omitempty"`
	RepoETag      string             `json:"repoEtag,omitempty"`
}

type pollRef struct {
	SHA  string `json:"sha,omitempty"` // empty: the ref did not exist
	ETag string `json:"etag,omitempty"`
}

func (s *source) Poll(ctx context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	st := s.st()
	rr, err := parseRepo(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	first := len(req.Msg.Cursor) == 0
	var cur pollCursor
	if !first {
		if err := json.Unmarshal(req.Msg.Cursor, &cur); err != nil {
			st.log.Warn("unreadable poll cursor; starting over without events", "repository", rr.full(), "err", err)
			first, cur = true, pollCursor{}
		}
	}
	if cur.Refs == nil {
		cur.Refs = map[string]pollRef{}
	}
	refs := req.Msg.Refs
	if len(refs) == 0 {
		var repo ghRepository
		etag := cur.RepoETag
		if cur.DefaultBranch == "" {
			etag = ""
		}
		rs, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path(""), out: &repo, etag: etag, what: "read " + rr.full(), perm: "metadata: read"})
		if err != nil {
			return nil, err
		}
		if rs.status != http.StatusNotModified {
			cur.DefaultBranch, cur.RepoETag = repo.DefaultBranch, rs.header.Get("ETag")
		}
		refs = []string{"refs/heads/" + cur.DefaultBranch}
	}
	res := &sourcev1.PollResponse{}
	for _, ref := range refs {
		rp := refPath(ref)
		full := "refs/" + rp
		old, known := cur.Refs[full]
		var obj struct {
			Object struct {
				SHA  string `json:"sha"`
				Type string `json:"type"`
			} `json:"object"`
		}
		rs, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/git/ref/" + escapePath(rp)), out: &obj, etag: old.ETag, what: "read " + full + " in " + rr.full(), perm: "contents: read"})
		switch {
		case rs != nil && rs.status == http.StatusNotFound:
			if known && old.SHA != "" && !first {
				// Make sure the ref, not the whole repository, is gone before saying so.
				if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path(""), what: "read " + rr.full(), perm: "metadata: read"}); err != nil {
					return nil, err
				}
				res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_REF_DELETED, Repository: rr.full(), Ref: full, Before: old.SHA})
			}
			cur.Refs[full] = pollRef{}
			continue
		case err != nil:
			return nil, err
		case rs.status == http.StatusNotModified:
			continue
		}
		sha := obj.Object.SHA
		if obj.Object.Type == "tag" { // annotated tag: follow it to the commit
			var tag struct {
				Object struct {
					SHA string `json:"sha"`
				} `json:"object"`
			}
			if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/git/tags/" + url.PathEscape(sha)), out: &tag, what: "read tag " + full, perm: "contents: read"}); err != nil {
				return nil, err
			}
			sha = tag.Object.SHA
		}
		cur.Refs[full] = pollRef{SHA: sha, ETag: rs.header.Get("ETag")}
		if first || !known || old.SHA == sha {
			continue
		}
		ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: rr.full(), Ref: full, Commit: sha, Before: old.SHA, Created: old.SHA == ""}
		var c struct {
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Name string `json:"name"`
				} `json:"author"`
			} `json:"commit"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		}
		if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/commits/" + url.PathEscape(sha)), out: &c, what: "read commit " + sha}); err == nil {
			ev.Message, ev.Author = c.Commit.Message, c.Commit.Author.Name
			if c.Author != nil && c.Author.Login != "" {
				ev.Author = c.Author.Login
			}
		} else {
			st.log.Debug("commit details unavailable for a polled push", "commit", sha, "err", err)
		}
		res.Events = append(res.Events, ev)
	}
	res.Cursor, _ = json.Marshal(cur)
	return connect.NewResponse(res), nil
}
