package github

// Approval checks (source contract: approval_checks). A pending approval is a
// check run with Approve and Reject requested actions; GitHub sends
// check_run.requested_action when one is pressed
// (https://docs.github.com/rest/checks/runs, "requested actions": identifiers
// of at most 20 characters, external_id carries Kild's id). The check run is
// found again by name and external_id on its commit, so it is edited in place.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

const (
	actionApprove = "kild-approve"
	actionReject  = "kild-reject"
)

type ghCheckRunRef struct {
	ID         int64  `json:"id"`
	ExternalID string `json:"external_id"`
	HeadSHA    string `json:"head_sha"`
}

// approvalCheck creates or edits the approval check run of r.ExternalId on r.Commit.
func (s *source) approvalCheck(ctx context.Context, st *state, rr repoRef, r *sourcev1.ReportStatusRequest) (int64, error) {
	bad := func(format string, a ...any) error {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
	}
	if r.Commit == "" || r.ExternalId == "" {
		return 0, bad("commit and external_id are required for an approval check")
	}
	name := r.CheckName
	if name == "" {
		name = "Kild approval"
	}
	body := map[string]any{"name": name, "head_sha": r.Commit, "external_id": r.ExternalId,
		"output": map[string]string{"title": truncate(r.Description, 200), "summary": truncate(r.Body, 60000)}}
	if r.Url != "" {
		body["details_url"] = r.Url
	}
	switch r.State {
	case "pending":
		body["status"] = "in_progress"
		body["actions"] = []map[string]string{
			{"label": "Approve", "identifier": actionApprove, "description": "Let this deploy start"},
			{"label": "Reject", "identifier": actionReject, "description": "Cancel this deploy"},
		}
	case "success", "failure", "neutral":
		body["status"], body["conclusion"], body["actions"] = "completed", r.State, []any{}
	default:
		return 0, bad("state %q is not one of pending, success, failure, neutral", r.State)
	}
	var found struct {
		CheckRuns []ghCheckRunRef `json:"check_runs"`
	}
	q := url.Values{"check_name": {name}, "filter": {"latest"}, "per_page": {"100"}}
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/commits/" + url.PathEscape(r.Commit) + "/check-runs?" + q.Encode()), out: &found,
		what: "list check runs of " + rr.full() + "@" + r.Commit, perm: "checks: read"}); err != nil {
		return 0, err
	}
	var out ghCheckRunRef
	for _, c := range found.CheckRuns {
		if c.ExternalID == r.ExternalId {
			delete(body, "head_sha")
			_, err := st.repoDo(ctx, rr, call{method: http.MethodPatch, path: rr.path("/check-runs/" + itoa(c.ID)), body: body, out: &out,
				what: "update the approval check on " + rr.full(), perm: "checks: write"})
			if connect.CodeOf(err) != connect.CodeNotFound {
				return c.ID, err
			}
			body["head_sha"] = r.Commit
			break
		}
	}
	if _, err := st.repoDo(ctx, rr, call{method: http.MethodPost, path: rr.path("/check-runs"), body: body, out: &out,
		what: "create the approval check on " + rr.full(), perm: "checks: write"}); err != nil {
		return 0, err
	}
	return out.ID, nil
}

type checkRunHook struct {
	Action     string   `json:"action"`
	Repository hookRepo `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	} `json:"sender"`
	CheckRun        *ghCheckRunRef `json:"check_run"`
	RequestedAction *struct {
		Identifier string `json:"identifier"`
	} `json:"requested_action"`
}

// checkRunEvent turns an Approve or Reject click into EVENT_TYPE_APPROVAL,
// with the sender's write access checked here (the core cannot ask GitHub).
func (s *source) checkRunEvent(ctx context.Context, st *state, body []byte, delivery string) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	none := connect.NewResponse(&sourcev1.ParseWebhookResponse{})
	var p checkRunHook
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the check_run webhook body is not JSON Kild can read (%v)", err))
	}
	if p.Action != "requested_action" || p.CheckRun == nil || p.RequestedAction == nil ||
		(p.RequestedAction.Identifier != actionApprove && p.RequestedAction.Identifier != actionReject) {
		return none, nil
	}
	rr, err := parseRepo(p.Repository.FullName)
	if err != nil {
		return nil, err
	}
	can, err := s.canWrite(ctx, st, rr, p.Sender.Login)
	if err != nil {
		return nil, err
	}
	ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_APPROVAL, Repository: p.Repository.FullName, Commit: p.CheckRun.HeadSHA,
		Author: p.Sender.Login, DeliveryId: delivery, ExternalId: p.CheckRun.ExternalID, Approve: p.RequestedAction.Identifier == actionApprove,
		SenderCanWrite: can, SenderId: strconv.FormatInt(p.Sender.ID, 10)}
	return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{ev}}), nil
}

// canWrite asks GitHub whether login may push to the repository.
func (s *source) canWrite(ctx context.Context, st *state, rr repoRef, login string) (bool, error) {
	var perm struct {
		Permission string `json:"permission"`
	}
	_, err := st.repoDo(ctx, rr, call{method: http.MethodGet, path: rr.path("/collaborators/" + url.PathEscape(login) + "/permission"), out: &perm,
		what: "read " + login + "'s permission on " + rr.full(), perm: "metadata: read"})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return false, nil // not a collaborator
	}
	if err != nil {
		return false, err
	}
	return strings.EqualFold(perm.Permission, "admin") || strings.EqualFold(perm.Permission, "write") || strings.EqualFold(perm.Permission, "maintain"), nil
}

// checksPermission is what approval checks need from the App.
const checksPermission = "checks: write"

// approvalAccess reads whether the App, and each installation, has "checks:
// write" (two calls: GET /app and the installation list, whose entries carry
// the permissions each installation accepted). An App made before Kild asked
// for it lacks it, and GitHub's API cannot add it: its owner adds it on the
// App's permissions page, then every installation accepts it.
// Docs: https://docs.github.com/en/rest/apps/apps#get-the-authenticated-app,
// https://docs.github.com/en/rest/apps/apps#list-installations-for-the-authenticated-app (same
// installation object as GET /app/installations/{installation_id}),
// https://docs.github.com/en/apps/maintaining-github-apps/modifying-a-github-app-registration
// ("Updated permissions won't take effect on an installation ... until the new permissions are approved").
func (s *source) approvalAccess(ctx context.Context, st *state) *sourcev1.ApprovalChecksAccess {
	out := &sourcev1.ApprovalChecksAccess{Permission: checksPermission}
	var app struct {
		Name        string            `json:"name"`
		Slug        string            `json:"slug"`
		Owner       ghAccount         `json:"owner"`
		Permissions map[string]string `json:"permissions"`
	}
	if _, err := st.appDo(ctx, call{method: http.MethodGet, path: "/app", out: &app, what: "read the GitHub App's permissions"}); err != nil {
		out.Error = connectMessage(err)
		return out
	}
	out.AppName, out.AppGranted = app.Name, writes(app.Permissions["checks"])
	out.AppSettingsUrl = appPage(st.cfg.WebURL, app.Owner, app.Slug) + "/permissions"
	var insts []ghInstallationFull
	if err := paginate(st, call{method: http.MethodGet, path: "/app/installations", what: "list the App's installations"},
		func(r call) (*resp, error) { return st.appDo(ctx, r) },
		func(p *[]ghInstallationFull) bool { insts = append(insts, *p...); return true }); err != nil {
		return &sourcev1.ApprovalChecksAccess{Permission: checksPermission, Error: connectMessage(err)}
	}
	for _, in := range insts {
		org := in.Account.Type == "Organization"
		page := st.cfg.WebURL + "/settings/installations/" + itoa(in.ID)
		if org {
			page = st.cfg.WebURL + "/organizations/" + url.PathEscape(in.Account.Login) + "/settings/installations/" + itoa(in.ID)
		}
		out.Installations = append(out.Installations, &sourcev1.InstallationAccess{Id: itoa(in.ID), Account: in.Account.Login, Organization: org,
			Granted: writes(in.Permissions["checks"]), Suspended: in.SuspendedAt != nil, SettingsUrl: firstSet(in.HTMLURL, page)})
	}
	return out
}

func writes(level string) bool { return level == "write" || level == "admin" }
