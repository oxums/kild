package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
)

// signature is GitHub's x-hub-signature-256 value for body.
func signature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type hookRepo struct {
	FullName string `json:"full_name"`
}

type hookPayload struct {
	Action     string   `json:"action"`
	Repository hookRepo `json:"repository"`
	Sender     struct {
		Login string `json:"login"`
	} `json:"sender"`

	// push
	Ref        string `json:"ref"`
	Before     string `json:"before"`
	After      string `json:"after"`
	Created    bool   `json:"created"`
	Deleted    bool   `json:"deleted"`
	Forced     bool   `json:"forced"`
	HeadCommit *struct {
		Message string `json:"message"`
		Author  struct {
			Name     string `json:"name"`
			Username string `json:"username"`
		} `json:"author"`
	} `json:"head_commit"`

	// pull_request
	Number      uint32 `json:"number"`
	PullRequest *struct {
		Title string `json:"title"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref  string    `json:"ref"`
			SHA  string    `json:"sha"`
			Repo *hookRepo `json:"repo"`
		} `json:"head"`
		Base struct {
			Repo *hookRepo `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`

	// check_suite / workflow_run
	CheckSuite  *ciRun `json:"check_suite"`
	WorkflowRun *ciRun `json:"workflow_run"`

	// status
	SHA     string `json:"sha"`
	State   string `json:"state"`
	Context string `json:"context"`
}

type ciRun struct {
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func (s *source) ParseWebhook(ctx context.Context, req *connect.Request[sourcev1.ParseWebhookRequest]) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	st := s.st()
	h := map[string]string{}
	for k, v := range req.Msg.Headers {
		h[strings.ToLower(k)] = v
	}
	secret := st.cfg.WebhookSecret
	if secret == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"a GitHub webhook arrived but no webhookSecret is set in the g/github instance, so it cannot be verified and was refused. "+
				"Fix: set a webhook secret in the App's settings (%s) and the same value in webhookSecret. Polling keeps working meanwhile", appSettings(st.cfg)))
	}
	got := h["x-hub-signature-256"]
	if got == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the GitHub webhook has no x-hub-signature-256 header, so it was refused. Why: the App has no webhook secret on GitHub, or the request did not come from GitHub. Fix: set the webhook secret at %s to the value of webhookSecret",
			appSettings(st.cfg)))
	}
	if !hmac.Equal([]byte(got), []byte(signature(secret, req.Msg.Body))) {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the GitHub webhook signature does not match, so it was refused. Why: the webhook secret on GitHub differs from webhookSecret in Kild, or a proxy changed the body. Fix: set both to the same value (App settings: %s)",
			appSettings(st.cfg)))
	}
	event := h["x-github-event"]
	none := connect.NewResponse(&sourcev1.ParseWebhookResponse{})
	if event == "check_run" { // Approve or Reject on an approval check (approvals.go)
		return s.checkRunEvent(ctx, st, req.Msg.Body, h["x-github-delivery"])
	}
	switch event {
	case "push", "pull_request", "check_suite", "workflow_run", "status":
	case "installation_repositories":
		st.forgetInstallations() // repositories moved between installations
		return none, nil
	case "installation":
		// created, deleted, suspend, unsuspend and new_permissions_accepted all change
		// whether approval checks work: the core asks GetCapabilities(include_access) again
		// (https://docs.github.com/en/webhooks/webhook-events-and-payloads#installation).
		st.forgetInstallations()
		return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{
			{Type: sourcev1.EventType_EVENT_TYPE_ACCESS_CHANGED, DeliveryId: h["x-github-delivery"]}}}), nil
	default: // ping, check_run, stars…: nothing to act on
		return none, nil
	}
	var p hookPayload
	if err := json.Unmarshal(req.Msg.Body, &p); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the %s webhook body is not JSON Kild can read (%v). Set the App's webhook content type to application/json", event, err))
	}
	ev := &sourcev1.SourceEvent{Repository: p.Repository.FullName, DeliveryId: h["x-github-delivery"], Author: p.Sender.Login}
	switch event {
	case "push":
		ev.Ref, ev.Before, ev.Forced, ev.Created = p.Ref, p.Before, p.Forced, p.Created
		if p.Deleted {
			ev.Type = sourcev1.EventType_EVENT_TYPE_REF_DELETED
			break
		}
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_PUSH, p.After
		if hc := p.HeadCommit; hc != nil {
			ev.Message = hc.Message
			if a := hc.Author.Username; a != "" {
				ev.Author = a
			} else if hc.Author.Name != "" {
				ev.Author = hc.Author.Name
			}
		}
	case "pull_request":
		pr := p.PullRequest
		if pr == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pull_request webhook without pull_request"))
		}
		switch p.Action {
		case "opened", "reopened":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_OPENED
		case "synchronize", "edited":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_UPDATED
		case "closed":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_CLOSED
		default:
			return none, nil
		}
		ev.PrNumber, ev.Ref, ev.Commit, ev.Before, ev.Message = p.Number, pr.Head.Ref, pr.Head.SHA, p.Before, pr.Title
		if pr.User.Login != "" {
			ev.Author = pr.User.Login
		}
		// A head repository GitHub no longer shows (deleted fork) counts as a fork.
		ev.PrFromFork = pr.Head.Repo == nil || pr.Base.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, pr.Base.Repo.FullName)
	case "check_suite", "workflow_run":
		run := p.CheckSuite
		if event == "workflow_run" {
			run = p.WorkflowRun
		}
		if p.Action != "completed" || run == nil {
			return none, nil
		}
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_CI_FINISHED, run.HeadSHA
		if run.HeadBranch != "" {
			ev.Ref = "refs/heads/" + run.HeadBranch
		}
		ev.CiState = runState(ghCheckRun{Status: "completed", Conclusion: run.Conclusion})
		if ev.CiState == sourcev1.CIState_CI_STATE_NONE {
			ev.CiState = sourcev1.CIState_CI_STATE_SUCCESS // neutral or skipped: finished, not blocking
		}
	case "status":
		own := st.cfg.StatusContext
		if p.State == "pending" || p.Context == own || strings.HasPrefix(p.Context, own+"/") {
			return none, nil // not finished, or Kild's own status echoing back
		}
		ev.Type, ev.Commit, ev.CiState = sourcev1.EventType_EVENT_TYPE_CI_FINISHED, p.SHA, statusState(p.State)
	}
	return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{ev}}), nil
}
