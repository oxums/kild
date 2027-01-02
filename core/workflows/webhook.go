package workflows

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oxums/kild/core/webhooks/outbound"
)

// How the calls of a webhook are checked. An address is on the open internet, and not everybody who has it may start
// the workflow: it is in the settings of the sender and in the logs of whatever is on the way.
const (
	HookOpen     = "open"     // not at all
	HookSecret   = "secret"   // the secret itself is in a header, as GitLab and Telegram do it
	HookGitHub   = "github"   // https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
	HookStripe   = "stripe"   // https://docs.stripe.com/webhooks#verify-manually
	HookStandard = "standard" // https://github.com/standard-webhooks/standard-webhooks, also Svix, Clerk, Resend
)

var HookKinds = []string{HookOpen, HookSecret, HookGitHub, HookStripe, HookStandard}

const (
	githubSignature = "X-Hub-Signature-256"
	stripeSignature = "Stripe-Signature"
)

// secretHeaders may carry the secret itself. Authorization may too, as a bearer.
var secretHeaders = []string{"X-Webhook-Secret", "X-Gitlab-Token", "X-Telegram-Bot-Api-Secret-Token"}

// idHeaders name a call, if it is sent again the same way.
var idHeaders = []string{"Webhook-Id", "Idempotency-Key"}

// CheckHook says what is wrong with a call, or nothing. A secret is compared in a time that tells nothing about it, and
// the signature is made of the body as it came. key names the call, the same when it is sent again: only what is signed
// is believed, or a call that somebody recorded would start a run under every new name.
func CheckHook(kind string, secrets []string, h http.Header, body []byte, tolerance time.Duration, now time.Time) (key string, err error) {
	if kind != HookOpen && len(secrets) == 0 {
		return "", hookWrong("No secret is set to check it with. Set the one that the sender uses.")
	}
	switch kind {
	case HookOpen, HookSecret:
		if kind == HookSecret {
			if err := hasSecret(secrets, h); err != nil {
				return "", err
			}
		}
		for _, name := range idHeaders {
			if id := h.Get(name); id != "" {
				return hookKey(id), nil
			}
		}
		return "", nil
	case HookGitHub:
		got, ok := strings.CutPrefix(h.Get(githubSignature), "sha256=")
		if !ok {
			return "", hookWrong("It has no " + githubSignature + " header. Set the secret in the webhook's settings at GitHub too.")
		}
		if !signed(secrets, string(body), got) {
			return "", errOther
		}
		return hookKey("sha256:" + hash(body)), nil // the id of a delivery is not signed, and all bodies differ
	case HookStripe:
		at, sigs := "", []string{}
		for _, part := range strings.Split(h.Get(stripeSignature), ",") {
			switch k, v, _ := strings.Cut(strings.TrimSpace(part), "="); k {
			case "t":
				at = v
			case "v1": // several while a secret is being changed
				sigs = append(sigs, v)
			}
		}
		if at == "" || len(sigs) == 0 {
			return "", hookWrong("It has no usable " + stripeSignature + " header. Only Stripe may call this address.")
		}
		if !slices.ContainsFunc(sigs, func(sig string) bool { return signed(secrets, at+"."+string(body), sig) }) {
			return "", errOther
		}
		sec, err := strconv.ParseInt(at, 10, 64)
		if err != nil {
			return "", errOther
		}
		if err := inTime(time.Unix(sec, 0), tolerance, now); err != nil {
			return "", err
		}
		var ev struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(body, &ev) // one without an id is known by what it says
		return hookKey(cmp.Or(ev.ID, "sha256:"+hash(body))), nil
	case HookStandard:
		x := http.Header{}
		for _, name := range []string{outbound.HeaderID, outbound.HeaderTimestamp, outbound.HeaderSignature} {
			x.Set(name, cmp.Or(h.Get(name), h.Get("svix"+strings.TrimPrefix(name, "webhook"))))
		}
		err := errOther
		for _, s := range secrets {
			switch e := outbound.Verify(s, x, body, tolerance, now); {
			case e == nil:
				return hookKey(x.Get(outbound.HeaderID)), nil
			case errors.Is(e, outbound.ErrMissingHeaders), errors.Is(e, outbound.ErrBadTimestamp):
				return "", hookWrong("It has no usable webhook-id, webhook-timestamp and webhook-signature headers.")
			case errors.Is(e, outbound.ErrTimestampRange):
				sec, _ := strconv.ParseInt(x.Get(outbound.HeaderTimestamp), 10, 64)
				err = inTime(time.Unix(sec, 0), tolerance, now)
			}
		}
		return "", err
	}
	return "", hookWrong(fmt.Sprintf("This Kild does not know the check %q.", kind))
}

// hookWrong says why a call was refused, to those who may see the address. The sender is not told.
type hookWrong string

func (r hookWrong) Error() string { return string(r) }

var errOther error = hookWrong("Its signature was made with another secret, or something on the way changed the body. Compare the secret at the sender with the one here.")

func hasSecret(secrets []string, h http.Header) error {
	var got []string
	if how, b, _ := strings.Cut(h.Get("Authorization"), " "); strings.EqualFold(how, "Bearer") {
		got = append(got, strings.TrimSpace(b))
	}
	for _, name := range secretHeaders {
		if v := h.Get(name); v != "" {
			got = append(got, v)
		}
	}
	if len(got) == 0 {
		return hookWrong("It has no secret. The sender has to put it into the header Authorization: Bearer … or " + secretHeaders[0] + ".")
	}
	for _, g := range got {
		a := sha256.Sum256([]byte(g)) // the same length, whatever came
		for _, s := range secrets {
			if b := sha256.Sum256([]byte(s)); subtle.ConstantTimeCompare(a[:], b[:]) == 1 {
				return nil
			}
		}
	}
	return hookWrong("It has another secret. Compare the one at the sender with the one here.")
}

// signed reports whether sig is the HMAC of text with one of the secrets, in hex.
func signed(secrets []string, text, sig string) bool {
	got, err := hex.DecodeString(sig)
	return err == nil && slices.ContainsFunc(secrets, func(s string) bool { return hmac.Equal(got, mac(s, text)) })
}

func mac(secret, text string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(text))
	return m.Sum(nil)
}

func inTime(at time.Time, tolerance time.Duration, now time.Time) error {
	d := now.Sub(at).Round(time.Second)
	switch {
	case d > tolerance:
		return hookWrong(fmt.Sprintf("It was signed %s ago, and %s is the most (workflows.webhook.tolerance). Somebody sent an old call again, or a clock is wrong.", brief(d), brief(tolerance)))
	case -d > tolerance:
		return hookWrong(fmt.Sprintf("It was signed %s in the future, and %s is the most (workflows.webhook.tolerance). The clock of this server or of the sender is wrong: timedatectl set-ntp true sets this one.", brief(-d), brief(tolerance)))
	}
	return nil
}

// brief is 5m instead of 5m0s.
func brief(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// hookKey is the key of the run that a call starts.
func hookKey(id string) string {
	if key := OnWebhook + ":" + id; !tooLong(key) {
		return key
	}
	return OnWebhook + ":sha256:" + hash([]byte(id))
}

// SignHook is what the sender of a call puts into its headers, for a call that Kild makes to try it out.
func SignHook(kind, secret string, body []byte, now time.Time) http.Header {
	h := http.Header{"Content-Type": {"application/json"}}
	switch at := strconv.FormatInt(now.Unix(), 10); kind {
	case HookSecret:
		h.Set("Authorization", "Bearer "+secret)
	case HookGitHub:
		h.Set(githubSignature, "sha256="+hex.EncodeToString(mac(secret, string(body))))
	case HookStripe:
		h.Set(stripeSignature, "t="+at+",v1="+hex.EncodeToString(mac(secret, at+"."+string(body))))
	case HookStandard:
		_ = outbound.SetHeaders(h, "test_"+rand.Text(), now, body, secret) // without them the call is refused, which says it
	}
	return h
}

// NewHookSecret makes one to put in at the sender. Empty: the sender makes it, or none is needed.
func NewHookSecret(kind string) string {
	switch kind {
	case HookSecret, HookGitHub:
		return rand.Text() + rand.Text() // letters and digits: Telegram takes nothing else
	case HookStandard:
		return outbound.NewSecret()
	}
	return ""
}

// UsableHookSecret says what is wrong with a secret that somebody pasted.
func UsableHookSecret(kind, secret string) error {
	switch {
	case kind == HookOpen:
		return invalid("The code of this workflow takes every call: webhook: \"open\". Write how calls are checked instead, such as webhook: \"secret\", and deploy. Then it has a secret.")
	case kind == HookStripe && !strings.HasPrefix(secret, outbound.SecretPrefix):
		return invalid("The signing secret of Stripe begins with whsec_. It is on the page of the endpoint at Stripe, under Signing secret. An API key (sk_…) is something else.")
	case kind == HookStandard:
		if _, err := outbound.Sign("x", time.Time{}, nil, secret); err != nil {
			return invalid("The signing secret of a standard webhook is whsec_ and then at least 32 characters of base64. Copy the whole one from the sender.")
		}
	case len(secret) < 16 || len(secret) > 500 || strings.ContainsFunc(secret, func(r rune) bool { return r <= ' ' || r > '~' }):
		return invalid("A secret has 16 to 500 letters, digits and signs, and no spaces. Leave it empty and Kild makes one.")
	}
	return nil
}

// notForRuns are headers that the code of a workflow does not see: they would be stored with the run.
var notForRuns = append([]string{"Authorization", "Proxy-Authorization", "Cookie", githubSignature, "X-Hub-Signature", stripeSignature, outbound.HeaderSignature, "Svix-Signature"}, secretHeaders...)

// HookHeaders are the headers of a call for the code of the workflow.
func HookHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for name, v := range h {
		if !slices.ContainsFunc(notForRuns, func(no string) bool { return strings.EqualFold(no, name) }) {
			out[strings.ToLower(name)] = strings.Join(v, ", ")
		}
	}
	return out
}
