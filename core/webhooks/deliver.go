package webhooks

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

const maskedValue = "••••••••"

// Schedule parses webhooks.retry.schedule: the delays between attempts.
// A broken value falls back to the default (and is logged).
func (s *Service) Schedule() []time.Duration {
	raw := setSchedule.Get(s.cfg, config.Instance)
	out, err := ParseSchedule(raw)
	if err != nil {
		s.log.Warn("webhooks.retry.schedule is not valid; using the default", "value", raw, "err", err)
		out, _ = ParseSchedule(setSchedule.Default.(string))
	}
	return out
}

// ParseSchedule reads "5s,5m,30m": comma-separated Go durations, none negative.
func ParseSchedule(raw string) ([]time.Duration, error) {
	var out []time.Duration
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		d, err := time.ParseDuration(part)
		if err != nil || d < 0 {
			return nil, fmt.Errorf("%q is not a duration like 5s, 5m or 2h", part)
		}
		out = append(out, d)
	}
	return out, nil
}

func (s *Service) deliverJob(ctx context.Context, j *domain.Job) error {
	var a jobArgs
	if err := json.Unmarshal(j.Args, &a); err != nil {
		return fmt.Errorf("webhook job args: %w", err)
	}
	_, err := s.attempt(ctx, a.Delivery, a.Token)
	if errors.Is(err, store.ErrNotFound) {
		return nil // pruned or deleted meanwhile
	}
	return err
}

// attempt sends a delivery once. token "" is a manual attempt (redelivery,
// test): it runs whatever the state and never moves the retry schedule. A
// scheduled attempt runs only if its token is still the delivery's.
func (s *Service) attempt(ctx context.Context, id, token string) (*WebhookDelivery, error) {
	manual := token == ""
	d, err := s.getDelivery(ctx, s.st, id)
	if err != nil {
		return nil, err
	}
	if !manual && d.Token != token {
		return d, nil // superseded by a redelivery or a resend
	}
	ep, err := s.getEndpoint(ctx, s.st, d.WebhookID)
	if errors.Is(err, store.ErrNotFound) {
		return s.finish(ctx, d.ID, token, WebhookAttempt{At: s.now(), Manual: manual, ErrorCode: "config",
			Error: "Not sent: the webhook was deleted. Nothing to fix; deliveries of deleted webhooks are kept until webhooks.log.retention."})
	}
	if err != nil {
		return nil, err
	}
	var a WebhookAttempt
	if ep.Paused && !manual {
		a = WebhookAttempt{At: s.now(), URL: ep.URL, ErrorCode: "paused",
			Error: "Not sent: the webhook is paused (" + nonEmpty(ep.PausedReason, "paused") + "). Resume it, then use Resend failed to send what it missed."}
	} else {
		a = s.send(ctx, ep, d)
	}
	a.Manual = manual
	return s.finish(ctx, d.ID, token, a)
}

// finish records an attempt on the delivery, schedules the next one or
// settles it, updates the endpoint's health, and pauses it when needed.
func (s *Service) finish(ctx context.Context, id, token string, a WebhookAttempt) (*WebhookDelivery, error) {
	var out *WebhookDelivery
	manual := token == ""
	var pausedEp *Endpoint
	s.mu.Lock()
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		d, err := s.getDelivery(ctx, tx, id)
		if err != nil {
			return err
		}
		a.N = 1
		if n := len(d.Attempts); n > 0 {
			a.N = d.Attempts[n-1].N + 1
		}
		d.Attempts = append(d.Attempts, a)
		if keep := setMaxAttempts.Get(s.cfg, config.Instance); len(d.Attempts) > keep {
			d.Attempts = d.Attempts[len(d.Attempts)-keep:]
		}
		ep, err := s.getEndpoint(ctx, tx, d.WebhookID)
		if errors.Is(err, store.ErrNotFound) {
			ep = nil
		} else if err != nil {
			return err
		}
		ours := !manual && d.Token == token // this attempt owns the schedule
		settled := false                    // the delivery reached a final outcome
		switch {
		case a.OK:
			d.Status, d.Token, d.NextAttemptAt, settled = StatusSucceeded, "", nil, true
		case ours:
			d.AutoAttempts++
			sched := s.Schedule()
			retry := ep != nil && !ep.Paused && a.ErrorCode != "gone" && a.ErrorCode != "paused" && a.ErrorCode != "config" &&
				!d.Test && d.AutoAttempts <= len(sched)
			if retry {
				wait := sched[d.AutoAttempts-1]
				if ra := a.retryAfter; ra > 0 {
					wait = max(wait, min(ra, setRetryAfterCap.Get(s.cfg, config.Instance)))
				}
				d.Status = StatusRetrying
				if err := s.schedule(ctx, tx, d, s.now().Add(wait)); err != nil {
					return err
				}
			} else {
				d.Status, d.Token, d.NextAttemptAt, settled = StatusFailed, "", nil, true
			}
		case d.Token == "": // manual failure with nothing scheduled
			d.Status, settled = StatusFailed, true
		}
		if d.Status != StatusRetrying || !ours {
			if err := s.putDelivery(ctx, tx, d); err != nil {
				return err
			}
		}
		out = d
		if ep == nil || d.Test {
			return nil
		}
		if s.updateHealth(ep, d, a, settled) {
			pausedEp = ep
			if d.Token != "" { // just paused: settle instead of retrying into the pause
				d.Status, d.Token, d.NextAttemptAt = StatusFailed, "", nil
				if err := s.putDelivery(ctx, tx, d); err != nil {
					return err
				}
			}
		}
		return s.saveEndpoint(ctx, tx, ep)
	})
	s.mu.Unlock()
	if err == nil && pausedEp != nil {
		s.tellPaused(ctx, pausedEp)
	}
	return out, err
}

// updateHealth folds an attempt into the endpoint; true when it just got paused.
func (s *Service) updateHealth(ep *Endpoint, d *WebhookDelivery, a WebhookAttempt, settled bool) bool {
	now := s.now()
	if a.ErrorCode == "paused" {
		return false
	}
	if a.OK {
		ep.FailingSince = nil
	} else if ep.FailingSince == nil {
		t := a.At
		ep.FailingSince = &t
	}
	if settled {
		if a.OK {
			ep.FailedInARow = 0
		} else {
			ep.FailedInARow++
		}
		ep.Recent = append(ep.Recent, WebhookRecent{DeliveryID: d.ID, OK: a.OK, StatusCode: a.StatusCode, At: a.At})
		if keep := setRecent.Get(s.cfg, config.Instance); len(ep.Recent) > keep {
			ep.Recent = ep.Recent[len(ep.Recent)-keep:]
		}
	}
	if ep.Paused {
		return false
	}
	switch {
	case a.ErrorCode == "gone":
		ep.pause(PausedByGone, fmt.Sprintf("the endpoint answered 410 Gone at %s, which asks senders to stop", a.At.UTC().Format(time.RFC3339)), now)
	case ep.FailingSince != nil && now.Sub(*ep.FailingSince) >= setPauseAfter.Get(s.cfg, config.Instance):
		ep.pause(PausedByFailures, fmt.Sprintf("every attempt failed since %s (webhooks.pause.after is %s)",
			ep.FailingSince.UTC().Format(time.RFC3339), setPauseAfter.Get(s.cfg, config.Instance)), now)
	case setPauseAfterFailures.Get(s.cfg, config.Instance) > 0 && ep.FailedInARow >= setPauseAfterFailures.Get(s.cfg, config.Instance):
		ep.pause(PausedByFailures, fmt.Sprintf("%d deliveries in a row failed every attempt (webhooks.pause.after_failures)", ep.FailedInARow), now)
	default:
		return false
	}
	return true
}

func (e *Endpoint) pause(by, reason string, now time.Time) {
	e.Paused, e.PausedBy, e.PausedReason, e.PausedAt = true, by, reason, &now
}

func (s *Service) tellPaused(ctx context.Context, ep *Endpoint) {
	s.notifyMu.RLock()
	n := s.notify
	s.notifyMu.RUnlock()
	if n == nil {
		return
	}
	data, _ := json.Marshal(ep.View())
	err := n.Send(context.WithoutCancel(ctx), notify.Notification{
		Event: "webhook.paused", Severity: notify.Warning,
		Title:     cut("Webhook “"+ep.Name+"” paused", 200),
		Body:      "Kild stopped sending to " + ep.URL + ": " + ep.PausedReason + ". Fix the receiver, then resume the webhook and resend what it missed (kild webhooks resume " + ep.ID + ").",
		Link:      "/p/" + ep.ProjectID + "/webhooks?webhook=" + ep.ID,
		ProjectID: ep.ProjectID, ResourceID: ep.ID, DedupKey: "webhook.paused:" + ep.ID,
		Fields: map[string]string{"Webhook": ep.Name, "URL": ep.URL}, Data: data,
	})
	if err != nil {
		s.log.Warn("could not notify about a paused webhook", "webhook", ep.ID, "err", err)
	}
}

// ---- one HTTP request ----

func (s *Service) send(ctx context.Context, ep *Endpoint, d *WebhookDelivery) (a WebhookAttempt) {
	start := s.now()
	a = WebhookAttempt{At: start, URL: ep.URL, RequestHeaders: map[string]string{}}
	defer func() { a.DurationMs = s.now().Sub(start).Milliseconds() }()
	fail := func(code, msg string) WebhookAttempt { a.ErrorCode, a.Error = code, msg; return a }

	secret, err := s.open(ctx, s.st, adSecret(ep.ID), ep.Secret)
	if err != nil {
		return fail("config", "Not sent: the signing secret could not be decrypted ("+err.Error()+"). Rotate the secret (kild webhooks rotate-secret "+ep.ID+") and update the receiver.")
	}
	signers := []string{secret}
	if ep.PrevSecret != "" && ep.PrevSecretUntil != nil && start.Before(*ep.PrevSecretUntil) {
		if prev, err := s.open(ctx, s.st, adPrevSecret(ep.ID), ep.PrevSecret); err == nil {
			signers = append(signers, prev)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.URL, bytes.NewReader(d.Body))
	if err != nil {
		return fail("config", "Not sent: the URL is not valid ("+err.Error()+"). Edit the webhook's URL.")
	}
	for name, sealed := range ep.Headers {
		v, err := s.open(ctx, s.st, adHeader(ep.ID, name), sealed)
		if err != nil {
			return fail("config", "Not sent: the value of header "+name+" could not be decrypted. Set it again in the webhook's settings.")
		}
		req.Header.Set(name, v)
		a.RequestHeaders[http.CanonicalHeaderKey(name)] = maskedValue
	}
	req.Header.Set("Content-Type", "application/json")
	if err := outbound.SetHeaders(req.Header, d.ID, start, d.Body, signers...); err != nil {
		return fail("config", "Not sent: the signing secret is malformed ("+err.Error()+"). Rotate it (kild webhooks rotate-secret "+ep.ID+").")
	}
	for k, v := range req.Header {
		if _, custom := a.RequestHeaders[k]; !custom {
			a.RequestHeaders[k] = strings.Join(v, ", ")
		}
	}
	client := s.httpClient()
	if s.client == nil {
		defer client.CloseIdleConnections() // shortcut: a client per attempt (no connection reuse); cache one per config if volume grows
	}
	a.RequestHeaders["User-Agent"] = nonEmpty(req.Header.Get("User-Agent"), s.userAgent())
	res, err := client.Do(req)
	if err != nil {
		code, msg := explain(err, req.URL, outbound.Timeout(s.cfg))
		return fail(code, msg)
	}
	defer func() { _ = res.Body.Close() }()
	limit := setBodyLimit.Get(s.cfg, config.Instance)
	body, _ := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if len(body) > limit {
		body, a.Truncated = body[:limit], true
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20)) // let the connection be reused
	a.StatusCode, a.ResponseBody = res.StatusCode, string(body)
	a.ResponseHeaders = map[string]string{}
	for k, v := range res.Header {
		a.ResponseHeaders[k] = strings.Join(v, ", ")
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		a.OK = true
		return a
	}
	a.ErrorCode, a.Error = "http", explainStatus(res, req.URL)
	if res.StatusCode == http.StatusGone {
		a.ErrorCode = "gone"
	}
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable {
		a.retryAfter = parseRetryAfter(res.Header.Get("Retry-After"), s.now())
	}
	return a
}

func (s *Service) userAgent() string {
	v, _ := s.cfg.Resolve("outbound.user_agent", config.Instance).Value.(string)
	return v
}

// parseRetryAfter reads seconds or an HTTP date (RFC 9110 §10.2.3).
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// explain turns a transport error into an error code and a message that
// says what happened, why, and how to fix it.
func explain(err error, u *url.URL, timeout time.Duration) (string, string) {
	host := u.Hostname()
	var blocked *outbound.BlockedError
	var dns *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var ne net.Error
	switch {
	case errors.As(err, &blocked):
		return "blocked", fmt.Sprintf("Not sent: %s resolves to %s, a private or reserved address. Kild refuses those for user URLs so a webhook cannot reach internal services (SSRF). "+
			"If this receiver is meant to be internal, an admin can allow it in Settings › outbound.allowed_hosts (add %s), or with KILD_OUTBOUND_ALLOWED_HOSTS=%s.", host, blocked.IP, host, host)
	case errors.As(err, &dns):
		if dns.IsTimeout {
			return "dns", fmt.Sprintf("The DNS lookup for %s timed out. The server's DNS resolver is slow or unreachable; check /etc/resolv.conf on the Kild host. Kild will retry.", host)
		}
		return "dns", fmt.Sprintf("%s does not resolve (%s). Check the URL for typos and that the DNS record exists (dig %s). Kild will retry.", host, dns.Err, host)
	case isRefused(err):
		return "refused", fmt.Sprintf("%s refused the connection: nothing listens on port %s there. Check the receiver is running and the port in the URL is right. Kild will retry.", host, portOf(u))
	case errors.As(err, &unknownCA):
		return "tls", fmt.Sprintf("%s's certificate is signed by an authority Kild does not trust (self-signed or private CA). Give the receiver a certificate from a public CA such as Let's Encrypt. Kild never skips verification.", host)
	case errors.As(err, &hostErr):
		return "tls", fmt.Sprintf("The certificate %s presented is not valid for %s (%v). Fix the receiver's certificate or use the host name it was issued for.", host, host, hostErr)
	case errors.As(err, &invalid):
		return "tls", fmt.Sprintf("%s's certificate is not valid (%v). If it expired, renew it on the receiver; also check the Kild server's clock.", host, invalid)
	case errors.As(err, &rec), strings.Contains(err.Error(), "HTTP response to HTTPS client"):
		return "tls", fmt.Sprintf("%s answered plain HTTP on an https:// URL. Serve TLS on that port, or use http:// (needs webhooks.allow_http).", host)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout", fmt.Sprintf("%s did not answer within %s. Answer 2xx right away and do slow work in the background, or raise outbound.timeout. Kild will retry.", host, timeout)
	}
	return "network", fmt.Sprintf("Could not reach %s: %v. Check the receiver is reachable from the Kild server. Kild will retry.", host, err)
}

func explainStatus(res *http.Response, u *url.URL) string {
	code := res.StatusCode
	head := fmt.Sprintf("The endpoint answered %d %s", code, http.StatusText(code))
	switch {
	case code >= 300 && code < 400:
		loc := res.Header.Get("Location")
		return head + ", a redirect" + map[bool]string{true: " to " + loc, false: ""}[loc != ""] + ". Kild never follows redirects (they could lead to internal addresses); set the webhook URL to the final address."
	case code == http.StatusGone:
		return head + ": the receiver asked senders to stop, so the webhook is paused. Fix the receiver, then resume the webhook."
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return head + ": the receiver rejected the request. Check its credentials (custom headers) and that it verifies signatures with this webhook's current secret. Kild will retry."
	case code == http.StatusNotFound:
		return head + ": no such path at " + u.Host + ". Check the URL's path. Kild will retry."
	case code == http.StatusRequestEntityTooLarge:
		return head + ": the payload is larger than the receiver accepts. Raise its body size limit. Kild will retry."
	case code == http.StatusTooManyRequests:
		return head + ": the receiver is rate limiting. Kild waits for its Retry-After (up to webhooks.retry.after_cap) and retries."
	case code >= 500:
		return head + ": the receiver failed. Check its logs; Kild will retry."
	}
	return head + ". Only 2xx answers count as delivered; Kild will retry."
}

func portOf(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "http" {
		return "80"
	}
	return "443"
}

func isRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var se syscall.Errno
	if errors.As(err, &se) && runtime.GOOS == "windows" && se == 10061 { // WSAECONNREFUSED
		return true
	}
	return strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "actively refused")
}
