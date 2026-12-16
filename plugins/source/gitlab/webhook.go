package gitlab

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

const zeroSHA = "0000000000000000000000000000000000000000"

// SignStandard is the webhook-signature value GitLab sends with a signing
// token (Standard Webhooks): v1,base64(HMAC-SHA256(key, id.timestamp.body))
// with key the base64 after "whsec_".
func SignStandard(signingToken, id, timestamp string, body []byte) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(signingToken), "whsec_"))
	if err != nil {
		return "", fmt.Errorf("the signing token is not whsec_<base64> (%v). Copy it again from the webhook's settings in GitLab", err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// verify checks a delivery against the signing token (preferred) or the secret token.
func (st *state) verify(h map[string]string, body []byte) error {
	c := st.cfg
	hooks := c.URL + "/<group>/<project>/-/hooks"
	if c.SigningToken != "" {
		got := h["webhook-signature"]
		if got == "" {
			return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
				"the GitLab webhook has no webhook-signature header, so it was refused. Why: the webhook in GitLab has no signing token, or the request did not come from GitLab. Fix: add the signing token in %s, or clear signingToken in Kild", hooks))
		}
		want, err := SignStandard(c.SigningToken, h["webhook-id"], h["webhook-timestamp"], body)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err)
		}
		for _, sig := range strings.Fields(got) {
			if hmac.Equal([]byte(sig), []byte(want)) {
				return nil
			}
		}
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the GitLab webhook signature does not match, so it was refused. Why: the signing token in GitLab differs from signingToken in Kild, or a proxy changed the body. Fix: copy the signing token again (%s)", hooks))
	}
	if c.WebhookSecret == "" {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"a GitLab webhook arrived but the g/gitlab instance has no webhook secret, so it cannot be verified and was refused. Fix: set a secret token on the webhook (%s) and the same value in webhookSecret. Polling keeps working meanwhile", hooks))
	}
	if subtle.ConstantTimeCompare([]byte(h["x-gitlab-token"]), []byte(c.WebhookSecret)) != 1 {
		return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the GitLab webhook's secret token does not match, so it was refused. Why: the webhook's secret token differs from webhookSecret in Kild. Fix: set both to the same value (%s)", hooks))
	}
	return nil
}

type hookProject struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
}

type hookPayload struct {
	ObjectKind   string      `json:"object_kind"`
	Ref          string      `json:"ref"`
	Before       string      `json:"before"`
	After        string      `json:"after"`
	UserUsername string      `json:"user_username"`
	Project      hookProject `json:"project"`
	User         struct {
		Username string `json:"username"`
	} `json:"user"`
	Commits []struct {
		ID      string `json:"id"`
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commits"`
	ObjectAttributes struct {
		IID             uint32              `json:"iid"`
		Action          string              `json:"action"`
		Title           string              `json:"title"`
		SourceBranch    string              `json:"source_branch"`
		SourceProjectID int64               `json:"source_project_id"`
		TargetProjectID int64               `json:"target_project_id"`
		OldRev          string              `json:"oldrev"`
		LastCommit      struct{ ID string } `json:"last_commit"`
		Target          hookProject         `json:"target"`
		// pipeline
		Status string `json:"status"`
		SHA    string `json:"sha"`
		Ref    string `json:"ref"`
		Tag    bool   `json:"tag"`
	} `json:"object_attributes"`
}

func (s *source) ParseWebhook(_ context.Context, req *connect.Request[sourcev1.ParseWebhookRequest]) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	st := s.st()
	h := map[string]string{}
	for k, v := range req.Msg.Headers {
		h[strings.ToLower(k)] = v
	}
	if err := st.verify(h, req.Msg.Body); err != nil {
		return nil, err
	}
	none := connect.NewResponse(&sourcev1.ParseWebhookResponse{})
	event := h["x-gitlab-event"]
	switch event {
	case "Push Hook", "Tag Push Hook", "Merge Request Hook", "Pipeline Hook":
	default: // notes, issues, test hooks of other kinds…: nothing to act on
		return none, nil
	}
	var p hookPayload
	if err := json.Unmarshal(req.Msg.Body, &p); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the %s body is not JSON Kild can read (%v)", event, err))
	}
	delivery := h["idempotency-key"]
	if delivery == "" {
		delivery = h["x-gitlab-event-uuid"]
	}
	ev := &sourcev1.SourceEvent{Repository: p.Project.PathWithNamespace, DeliveryId: delivery, Author: p.UserUsername}
	if ev.Author == "" {
		ev.Author = p.User.Username
	}
	a := p.ObjectAttributes
	switch event {
	case "Push Hook", "Tag Push Hook":
		ev.Ref, ev.Before, ev.Created = p.Ref, p.Before, p.Before == zeroSHA
		if p.After == zeroSHA {
			ev.Type = sourcev1.EventType_EVENT_TYPE_REF_DELETED
			break
		}
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_PUSH, p.After
		for _, c := range p.Commits {
			if c.ID == p.After {
				ev.Message = c.Message
			}
		}
		// GitLab sends no forced flag: a push whose before is not in its commit list may be forced, so the
		// core diffs on the clone when the forge's list is unreliable (ListChangedFiles truncated).
	case "Merge Request Hook":
		switch a.Action {
		case "open", "reopen":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_OPENED
		case "update":
			if a.OldRev == "" {
				return none, nil // title, labels, approvals: no new code
			}
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_UPDATED
		case "close", "merge":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_CLOSED
		default:
			return none, nil
		}
		ev.PrNumber, ev.Ref, ev.Commit, ev.Before, ev.Message = a.IID, a.SourceBranch, a.LastCommit.ID, a.OldRev, a.Title
		if a.Target.PathWithNamespace != "" {
			ev.Repository = a.Target.PathWithNamespace
		}
		ev.PrFromFork = a.SourceProjectID != a.TargetProjectID
	case "Pipeline Hook":
		switch a.Status {
		case "success", "failed", "canceled", "skipped":
		default:
			return none, nil // still running
		}
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_CI_FINISHED, a.SHA
		if a.Ref != "" && !a.Tag {
			ev.Ref = "refs/heads/" + a.Ref
		}
		ev.CiState = ciState(a.Status, false)
		if ev.CiState == sourcev1.CIState_CI_STATE_NONE {
			ev.CiState = sourcev1.CIState_CI_STATE_SUCCESS // skipped: finished, not blocking
		}
	}
	if ev.Repository == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the %s has no project path", event))
	}
	return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{ev}}), nil
}
