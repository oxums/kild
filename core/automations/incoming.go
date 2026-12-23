package automations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// Incoming addresses: POST /v1/automations/{id}/incoming/{trigger}, signed as
// Standard Webhooks says (webhook-id, webhook-timestamp, webhook-signature over
// id.timestamp.body). The signature proves who sent it, the timestamp that it is
// fresh, and the id, remembered, that it is new.

// IncomingPath is where a trigger's requests go, below the server's address.
func IncomingPath(automation, trigger string) string {
	return "/v1/automations/" + automation + "/incoming/" + trigger
}

// ErrRefused is the one answer to an incoming request that proves nothing: an
// address that does not exist and a wrong signature are not told apart.
var ErrRefused = errors.New("the request was refused: its address, signature or time is not right. " +
	"Sign it as Standard Webhooks describes with the address's current secret (kild automations secret <automation>), and check that the sender's clock is right")

// IncomingAnswer says what an incoming request led to.
type IncomingAnswer struct {
	RunID     string `json:"runId,omitempty" doc:"The run it started, or that waits."`
	Duplicate bool   `json:"duplicate,omitempty" doc:"This webhook-id was received before; nothing new was started."`
	Message   string `json:"message"`
}

type seen struct {
	At    time.Time `json:"at"`
	Done  bool      `json:"done"` // it was acted on
	RunID string    `json:"runId,omitempty"`
}

func adSecret(automation, trigger string) string {
	return "automation:" + automation + ":" + trigger + ":secret"
}

// Incoming checks a request and starts the automation. The body is data for the agent, whatever it is.
func (s *Service) Incoming(ctx context.Context, automation, trigger string, h http.Header, body []byte) (*IncomingAnswer, error) {
	a, err := s.load(ctx, s.Store, automation)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrRefused
	}
	if err != nil {
		return nil, err
	}
	t := a.trigger(trigger)
	if t == nil || t.Type != TriggerIncoming || a.Secrets[trigger] == "" {
		return nil, ErrRefused
	}
	secret, err := s.Store.Sealer().Open(ctx, s.Store, adSecret(automation, trigger), a.Secrets[trigger])
	if err != nil {
		return nil, fmt.Errorf("the address's secret could not be opened: %w. Make a new one: kild automations secret %s --rotate", err, automation)
	}
	now := s.Now()
	if err := outbound.Verify(string(secret), h, body, SetTolerance.Get(s.Config, config.Instance), now); err != nil {
		return nil, ErrRefused
	}
	msgID := h.Get("webhook-id")
	sum := sha256.Sum256([]byte(automation + "\x00" + trigger + "\x00" + msgID))
	key := hex.EncodeToString(sum[:])
	mark, old, err := s.remember(ctx, automation, key, now)
	if err != nil {
		return nil, err
	}
	if old && mark.Done {
		return &IncomingAnswer{RunID: mark.RunID, Duplicate: true, Message: "This webhook-id was received before, so nothing new was started."}, nil
	}

	on, err := s.on(ctx, a)
	if err != nil {
		return nil, err // the sender tries again
	}
	out := &IncomingAnswer{}
	if !a.Enabled || !on { // remembered all the same: it must not start something once it is on again
		out.Message = "This automation is off, so nothing was started."
	} else if foreign(body) {
		out.Message = "The request is about a pull request from a fork. Forks start nothing."
	} else {
		mask, err := s.masker(ctx, a.ProjectID)
		if err != nil {
			return nil, err
		}
		var data any = string(body)
		if json.Valid(body) {
			data = json.RawMessage(body)
		}
		parents, err := s.runsIn(ctx, a.ProjectID, string(body))
		if err != nil {
			return nil, err
		}
		run, err := s.admit(ctx, start{automation: automation, trigger: trigger, key: "hook:" + key, at: mark.At, parents: parents,
			cause:      AutomationCause{Type: TriggerIncoming, Trigger: trigger, Title: "Incoming request " + clean(msgID[:min(len(msgID), 100)]), At: mark.At},
			attachment: quote(attachment{Type: "incoming", Time: mark.At, Data: data}, mask, SetEventBytes.Get(s.Config, config.Instance))})
		if err != nil {
			return nil, err
		}
		if out.Message = "Received."; run != nil {
			out.RunID = run.ID
		} else {
			out.Message = "Received, but no run was started: a limit was reached (one at a time with one waiting, automations.max_per_hour, or the budget), or it came from the automation's own pull request."
		}
	}
	mark.Done, mark.RunID = true, out.RunID
	return out, s.putSeen(ctx, automation, key, mark)
}

// remember stores a webhook-id's first sight; old: it was seen before.
func (s *Service) remember(ctx context.Context, automation, key string, now time.Time) (seen, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.Store.GetRecord(ctx, kindSeen, key)
	if err == nil {
		var m seen
		return m, true, json.Unmarshal(rec.Data, &m)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return seen{}, false, err
	}
	m := seen{At: now.UTC()}
	return m, false, s.putSeen(ctx, automation, key, m)
}

func (s *Service) putSeen(ctx context.Context, automation, key string, m seen) error {
	data, _ := json.Marshal(m)
	return s.Store.PutRecord(ctx, &store.Record{Kind: kindSeen, ID: key, Scope: "automation", ScopeID: automation, Data: data, CreatedAt: m.At})
}

// foreign reports a forge's message about a pull request from a fork, sent on
// by a script: GitHub, Gitea and Forgejo (pull request, workflow run, check and
// comment events), GitLab and Bitbucket. One that does not say where the change
// comes from counts as a fork's.
func foreign(body []byte) bool {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return false
	}
	at := func(v any, keys ...string) any {
		for _, k := range keys {
			o, _ := v.(map[string]any)
			v = o[k]
		}
		return v
	}
	differ := func(from, to any) bool {
		return from == nil || to == nil || fmt.Sprint(from) != fmt.Sprint(to)
	}
	switch {
	case m["pull_request"] != nil:
		return differ(at(m, "pull_request", "head", "repo", "full_name"), at(m, "pull_request", "base", "repo", "full_name"))
	case m["pullrequest"] != nil:
		return differ(at(m, "pullrequest", "source", "repository", "full_name"), at(m, "pullrequest", "destination", "repository", "full_name"))
	case m["workflow_run"] != nil:
		return differ(at(m, "workflow_run", "head_repository", "full_name"), at(m, "repository", "full_name"))
	case m["check_suite"] != nil:
		return at(m, "check_suite", "head_branch") == nil // GitHub leaves it out for forks
	case m["check_run"] != nil:
		return at(m, "check_run", "check_suite", "head_branch") == nil
	case at(m, "issue", "pull_request") != nil:
		return true // a comment does not say
	}
	for _, k := range []string{"object_attributes", "merge_request"} {
		if from, to := at(m, k, "source_project_id"), at(m, k, "target_project_id"); (from != nil || to != nil) && differ(from, to) {
			return true
		}
	}
	return false
}

// AutomationSecret is an incoming address and what signs requests to it.
type AutomationSecret struct {
	Trigger string `json:"trigger"`
	Path    string `json:"path" doc:"Where to POST, below this server's address."`
	Secret  string `json:"secret" doc:"whsec_…: signs requests as Standard Webhooks describes."`
}

func (s *Service) newSecret(ctx context.Context, ks secrets.KeyStore, a *record, trigger string) (string, error) {
	secret := outbound.NewSecret()
	sealed, err := s.Store.Sealer().Seal(ctx, ks, secrets.Project(a.ProjectID), adSecret(a.ID, trigger), []byte(secret))
	if err != nil {
		return "", err
	}
	if a.Secrets == nil {
		a.Secrets = map[string]string{}
	}
	a.Secrets[trigger] = sealed
	return secret, nil
}

// Secret shows the secret of an incoming address, or makes a new one (the old one stops at once).
func (s *Service) Secret(ctx context.Context, automation, trigger string, rotate bool) (*AutomationSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &AutomationSecret{}
	return out, s.Store.Tx(ctx, func(tx store.Tx) error {
		a, err := s.load(ctx, tx, automation)
		if err != nil {
			return err
		}
		t := a.trigger(trigger)
		if t == nil || t.Type != TriggerIncoming {
			return fmt.Errorf("%w: automation %q has no incoming address %s: kild automations show %s lists them", store.ErrNotFound, a.Name, trigger, automation)
		}
		out.Trigger, out.Path = t.ID, IncomingPath(a.ID, t.ID)
		if rotate {
			if out.Secret, err = s.newSecret(ctx, tx, a, trigger); err != nil {
				return err
			}
			a.Version++
			return s.save(ctx, tx, a)
		}
		plain, err := s.Store.Sealer().Open(ctx, tx, adSecret(a.ID, t.ID), a.Secrets[trigger])
		if err != nil {
			return fmt.Errorf("the secret could not be opened: %w. Make a new one: kild automations secret %s --rotate", err, automation)
		}
		out.Secret = string(plain)
		return nil
	})
}
