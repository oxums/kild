package gitea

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

const zeroSHA = "0000000000000000000000000000000000000000"

// Signature is X-Gitea-Signature (and X-Forgejo-Signature): hex HMAC-SHA256 of the body.
func Signature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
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
	Ref        string `json:"ref"`
	RefType    string `json:"ref_type"`
	Before     string `json:"before"`
	After      string `json:"after"`
	HeadCommit *struct {
		Message string `json:"message"`
		Author  struct {
			Name     string `json:"name"`
			Username string `json:"username"`
		} `json:"author"`
	} `json:"head_commit"`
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
	// status
	SHA     string `json:"sha"`
	State   string `json:"state"`
	Context string `json:"context"`
}

func (s *source) ParseWebhook(_ context.Context, req *connect.Request[sourcev1.ParseWebhookRequest]) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	st := s.st()
	h := map[string]string{}
	for k, v := range req.Msg.Headers {
		h[strings.ToLower(k)] = v
	}
	hooks := st.cfg.URL + "/<owner>/<repo>/settings/hooks"
	if st.cfg.WebhookSecret == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"a webhook arrived but the g/gitea instance has no webhook secret, so it cannot be verified and was refused. Fix: set a secret on the webhook (%s) and the same value in webhookSecret. Polling keeps working meanwhile", hooks))
	}
	got := h["x-gitea-signature"]
	if got == "" {
		got = h["x-forgejo-signature"]
	}
	if got == "" {
		got = h["x-gogs-signature"]
	}
	if got == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the webhook has no X-Gitea-Signature header, so it was refused. Why: the webhook has no secret on the server, or the request did not come from it. Fix: set the secret at %s to the value of webhookSecret", hooks))
	}
	if !hmac.Equal([]byte(strings.ToLower(got)), []byte(Signature(st.cfg.WebhookSecret, req.Msg.Body))) {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf(
			"the webhook signature does not match, so it was refused. Why: the webhook secret differs from webhookSecret in Kild, or a proxy changed the body. Fix: set both to the same value (%s)", hooks))
	}
	event := h["x-gitea-event"]
	if event == "" {
		event = h["x-forgejo-event"]
	}
	if event == "" {
		event = h["x-gogs-event"]
	}
	delivery := h["x-gitea-delivery"]
	if delivery == "" {
		delivery = h["x-forgejo-delivery"]
	}
	none := connect.NewResponse(&sourcev1.ParseWebhookResponse{})
	switch event {
	case "push", "pull_request", "delete", "status":
	default:
		return none, nil
	}
	var p hookPayload
	if err := json.Unmarshal(req.Msg.Body, &p); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the %s webhook body is not JSON Kild can read (%v). Set the webhook's content type to application/json", event, err))
	}
	ev := &sourcev1.SourceEvent{Repository: p.Repository.FullName, DeliveryId: delivery, Author: p.Sender.Login}
	switch event {
	case "push":
		ev.Ref, ev.Before, ev.Created = p.Ref, p.Before, p.Before == zeroSHA || p.Before == ""
		if p.After == zeroSHA {
			ev.Type = sourcev1.EventType_EVENT_TYPE_REF_DELETED
			break
		}
		ev.Type, ev.Commit = sourcev1.EventType_EVENT_TYPE_PUSH, p.After
		if hc := p.HeadCommit; hc != nil {
			ev.Message = hc.Message
			if hc.Author.Username != "" {
				ev.Author = hc.Author.Username
			} else if hc.Author.Name != "" {
				ev.Author = hc.Author.Name
			}
		}
	case "delete":
		ev.Type = sourcev1.EventType_EVENT_TYPE_REF_DELETED
		ev.Ref = "refs/heads/" + p.Ref
		if p.RefType == "tag" {
			ev.Ref = "refs/tags/" + p.Ref
		}
	case "pull_request":
		pr := p.PullRequest
		if pr == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("pull_request webhook without pull_request"))
		}
		switch p.Action {
		case "opened", "reopened":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_OPENED
		case "synchronized", "synchronize":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_UPDATED
		case "closed":
			ev.Type = sourcev1.EventType_EVENT_TYPE_PR_CLOSED
		default:
			return none, nil
		}
		ev.PrNumber, ev.Ref, ev.Commit, ev.Message = p.Number, pr.Head.Ref, pr.Head.SHA, pr.Title
		if pr.User.Login != "" {
			ev.Author = pr.User.Login
		}
		ev.PrFromFork = pr.Head.Repo == nil || pr.Base.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, pr.Base.Repo.FullName)
	case "status":
		own := st.cfg.StatusContext
		if p.State == "pending" || p.Context == own || strings.HasPrefix(p.Context, own+"/") {
			return none, nil
		}
		ev.Type, ev.Commit, ev.CiState = sourcev1.EventType_EVENT_TYPE_CI_FINISHED, p.SHA, ciState(p.State)
		if ev.CiState == sourcev1.CIState_CI_STATE_NONE {
			ev.CiState = sourcev1.CIState_CI_STATE_SUCCESS
		}
	}
	return connect.NewResponse(&sourcev1.ParseWebhookResponse{Events: []*sourcev1.SourceEvent{ev}}), nil
}
