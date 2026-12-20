package rotation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// Hooks: the hook rotator asks a function of the environment (fn:<id>) or a
// webhook to make and install the value. Each call is a POST of a JSON body
// signed with Standard Webhooks (webhook-id, webhook-timestamp,
// webhook-signature, https://www.standardwebhooks.com) whose webhook-id,
// also sent as Idempotency-Key, is "<run id>.<step>": the same for a retry
// and a resumed run, so the receiver can answer twice the same way. Webhooks
// go through core/webhooks/outbound, which refuses loopback, private,
// link-local and metadata addresses at connect time (after DNS, so a
// rebinding name is refused too) and never follows redirects.

// HookPrefixFunction marks a function hook.
const HookPrefixFunction = "fn:"

// HookBody is what a hook receives.
type HookBody struct {
	Type          string `json:"type" doc:"secret.rotation.<step>"`
	RunID         string `json:"runId"`
	Step          string `json:"step" enum:"create,set,test,finish,rollback" doc:"create: answer {\"value\": \"…\"} with the new value. set: install value where it is checked. test: check value works. finish: retire previous. rollback: drop value, previous stays."`
	ProjectID     string `json:"projectId"`
	EnvironmentID string `json:"environmentId"`
	Owner         string `json:"owner" doc:"The resource the variable belongs to, or shared."`
	OwnerName     string `json:"ownerName"`
	Variable      string `json:"variable"`
	Value         string `json:"value,omitempty" doc:"set, test, rollback: the new value."`
	Previous      string `json:"previous,omitempty" doc:"finish: the old value to retire."`
	At            string `json:"at"`
}

// callHook calls the run's hook for step, retrying failures
// (rotation.hook.attempts, each limited to rotation.hook.timeout). For
// create it returns the new value. After the last attempt the error is a
// failure (the run ends).
func (e *Engine) callHook(ctx context.Context, r *Run, step, value, previous string) (string, error) {
	c := e.chain(r)
	attempts, timeout := SetHookAttempts.Get(e.cfg, c), SetHookTimeout.Get(e.cfg, c)
	if r.HookSecret == "" {
		return "", failf("the hook has no signing secret: save the rotation settings again to make one")
	}
	secret, err := e.host.Open(ctx, r.ProjectID, r.EnvironmentID, HookSecretOwner(r.Owner), r.Name, r.HookSecret)
	if err != nil {
		return "", failf("the hook's signing secret can't be opened (%v): save the rotation settings again to make a new one", err)
	}
	body, err := json.Marshal(HookBody{Type: "secret.rotation." + step, RunID: r.ID, Step: step, ProjectID: r.ProjectID, EnvironmentID: r.EnvironmentID,
		Owner: r.Owner, OwnerName: r.OwnerName, Variable: r.Name, Value: value, Previous: previous, At: e.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return "", err
	}
	msgID := r.ID + "." + step
	var last string
	for i := 1; i <= attempts; i++ {
		v, why := e.hookOnce(ctx, r, step, msgID, secret, body, timeout)
		if why == "" {
			return v, nil
		}
		last = why
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if i < attempts {
			e.Sleep(ctx, time.Duration(i)*time.Second)
		}
	}
	return "", failf("the hook failed %d time(s) at %s: %s. Nothing was switched if this was before the switch. Check the hook, then rotate again", attempts, step, last)
}

// hookOnce makes one call; why says what went wrong ("" when it worked).
func (e *Engine) hookOnce(ctx context.Context, r *Run, step, msgID, secret string, body []byte, timeout time.Duration) (value, why string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Idempotency-Key", msgID)
	if err := outbound.SetHeaders(h, msgID, e.Now(), body, secret); err != nil {
		return "", "signing: " + err.Error()
	}
	var status int
	var resp []byte
	if fn, ok := strings.CutPrefix(r.Hook, HookPrefixFunction); ok {
		var err error
		if status, resp, err = e.host.Invoke(ctx, r, fn, h, body); err != nil {
			return "", err.Error()
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Hook, bytes.NewReader(body))
		if err != nil {
			return "", err.Error()
		}
		req.Header = h
		res, err := e.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Sprintf("no answer within rotation.hook.timeout (%s)", timeout)
			}
			return "", err.Error()
		}
		resp, _ = io.ReadAll(io.LimitReader(res.Body, 64<<10))
		_ = res.Body.Close()
		status = res.StatusCode
	}
	if status < 200 || status > 299 {
		return "", fmt.Sprintf("it answered HTTP %d", status)
	}
	if step != StepCreate {
		return "", ""
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(resp, &out); err != nil || strings.TrimSpace(out.Value) == "" {
		return "", `it answered without a value: reply {"value": "<the new value>"} to create`
	}
	return out.Value, ""
}

// HookSecretOwner is the seal owner of a hook's signing secret (vars.Seal binding).
func HookSecretOwner(owner string) string { return "rotation.hook:" + owner }
