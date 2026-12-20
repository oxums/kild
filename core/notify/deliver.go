package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/jobs"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// DeliveryError says what went wrong delivering to a channel, why, and how to fix it.
type DeliveryError struct {
	What      string
	Why       string
	Fix       string
	Status    int  // HTTP status, when there was one
	Permanent bool // retrying will not help
}

func (e *DeliveryError) Error() string {
	s := e.What
	if e.Why != "" {
		s += ": " + e.Why
	}
	if e.Fix != "" {
		s += ". Fix: " + e.Fix
	}
	return s
}

// ChannelTestResult is the outcome of sending a test notification to a channel.
type ChannelTestResult struct {
	OK         bool   `json:"ok"`
	Status     int    `json:"status,omitempty" doc:"HTTP status from Slack, Discord or the webhook endpoint."`
	DurationMs int64  `json:"durationMs"`
	Message    string `json:"message" doc:"What happened (and why, when it failed)."`
	Fix        string `json:"fix,omitempty" doc:"How to fix it: the setting or command."`
}

func (s *Service) deliverJob(ctx context.Context, j *domain.Job) error {
	var d delivery
	if err := json.Unmarshal(j.Args, &d); err != nil {
		return jobs.Permanent(fmt.Errorf("bad delivery payload: %w", err))
	}
	c, err := s.Channel(ctx, d.ChannelID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // the channel was deleted since: nothing to do
	}
	if err != nil {
		return err
	}
	if !c.Enabled {
		return nil
	}
	_, err = s.deliver(ctx, c, d)
	s.recordHealth(ctx, c.ID, err)
	var de *DeliveryError
	if errors.As(err, &de) && de.Permanent {
		return jobs.Permanent(err)
	}
	return err
}

// deliver sends d to one external channel; status is the HTTP status, if any.
func (s *Service) deliver(ctx context.Context, c *NotificationChannel, d delivery) (int, error) {
	switch c.Type {
	case TypeEmail:
		return 0, s.sendMail(ctx, d.To, d.N, d.MsgID)
	case TypeSlack, TypeDiscord, TypeWebhook:
		sec, err := s.open(ctx, c)
		if err != nil {
			return 0, &DeliveryError{What: "could not read the channel's address", Why: err.Error(), Fix: "edit the channel and paste its URL again"}
		}
		return s.post(ctx, c.Type, sec, d)
	case TypeChat:
		if s.chat == nil {
			return 0, &DeliveryError{What: "chat operations are not running", Why: "this server has no component host, or flags.chat is off",
				Fix: "turn chat on: kild config set flags.chat true"}
		}
		return 0, s.chat(ctx, c, d.N)
	}
	return 0, nil // inapp is written at send time
}

func (s *Service) post(ctx context.Context, typ string, sec channelSecret, d delivery) (int, error) {
	if sec.URL == "" {
		return 0, &DeliveryError{What: "the channel has no URL", Fix: "edit the channel and paste its URL", Permanent: true}
	}
	ctype, body, err := Format(s.cfg, typ, d.N)
	if err != nil {
		return 0, &DeliveryError{What: "could not format the message", Why: err.Error(), Permanent: true}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sec.URL, bytes.NewReader(body))
	if err != nil {
		return 0, &DeliveryError{What: "the channel URL is not valid", Why: err.Error(), Fix: "edit the channel and paste its URL again", Permanent: true}
	}
	req.Header.Set("Content-Type", ctype)
	if typ == TypeWebhook {
		if err := outbound.SetHeaders(req.Header, d.MsgID, time.Now(), body, sec.Secret); err != nil {
			return 0, &DeliveryError{What: "could not sign the webhook", Why: err.Error(), Fix: "delete the channel and create it again for a new signing secret", Permanent: true}
		}
	}
	start := time.Now()
	resp, err := outbound.Client(s.cfg).Do(req)
	if err != nil {
		var be *outbound.BlockedError
		if errors.As(err, &be) {
			return 0, &DeliveryError{What: "the address is not allowed", Why: be.Error(), Permanent: true}
		}
		why := err.Error()
		fix := "check that the URL is right and the receiver is up; Kild retries with backoff"
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(why, "Timeout") {
			fix = "the receiver took longer than outbound.timeout (" + time.Since(start).Round(time.Second).String() + "); check it is up, or raise outbound.timeout"
		}
		return 0, &DeliveryError{What: "could not reach " + req.URL.Host, Why: why, Fix: fix}
	}
	defer func() { _ = resp.Body.Close() }()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, httpError(typ, req.URL.Host, resp.StatusCode, strings.TrimSpace(string(snippet)))
}

func httpError(typ, host string, status int, body string) *DeliveryError {
	e := &DeliveryError{What: fmt.Sprintf("%s answered %d %s", host, status, http.StatusText(status)), Status: status}
	if body != "" {
		e.Why = "it said: " + truncate(body, 200)
	}
	switch {
	case status == http.StatusTooManyRequests:
		e.Fix = "the receiver is rate limiting; Kild retries with backoff. Send fewer events to this channel (raise its minimum severity or narrow its events)"
	case status == http.StatusNotFound || status == http.StatusGone:
		e.Permanent = true
		e.Fix = map[string]string{
			TypeSlack:   "the Slack webhook was removed or its app uninstalled; create a new incoming webhook and paste it into the channel",
			TypeDiscord: "the Discord webhook was deleted; create a new one in Server Settings › Integrations › Webhooks and paste it into the channel",
		}[typ]
		if e.Fix == "" {
			e.Fix = "the endpoint does not exist; check the URL"
		}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Permanent = true
		e.Fix = "the receiver refused the request; check the URL's token. Webhook endpoints should verify the Standard Webhooks signature with the channel's whsec_ secret"
	case status == http.StatusRequestTimeout:
		e.Fix = "the receiver timed out; Kild retries with backoff"
	case status >= 400 && status < 500:
		e.Permanent = true
		e.Fix = "the receiver refused the message format; for Slack and Discord check the URL is an incoming webhook of that service"
	default:
		e.Fix = "the receiver had an error; Kild retries with backoff"
	}
	return e
}

// TestChannel sends a test notification to c now (not queued) and records the outcome on the channel.
func (s *Service) TestChannel(ctx context.Context, c *NotificationChannel, by *domain.User) ChannelTestResult {
	n := Notification{Event: "notify.test", Severity: Info, Title: "Test notification from " + c.Name,
		Body:   "If you can read this, the channel works. Sent by " + by.Name + " from the dashboard.",
		Link:   "/notifications?tab=settings",
		Fields: map[string]string{"NotificationChannel": c.Name, "Type": c.Type}, Time: time.Now().UTC()}
	if c.Scope == ScopeProject {
		n.ProjectID = c.ScopeID
	}
	to := c.Emails
	if len(to) == 0 {
		to = []string{by.Email}
	}
	start := time.Now()
	res := ChannelTestResult{}
	var err error
	switch c.Type {
	case TypeInapp:
		item := inboxFrom(n)
		_, err = s.change(ctx, by.ID, func(tx store.Tx) error {
			r := item.record(by.ID)
			if err := tx.PutRecord(ctx, r); err != nil {
				return err
			}
			item.ID, item.CreatedAt = r.ID, r.CreatedAt
			return tx.Emit(store.NewEvent(ctx, domain.TopicUser(by.ID), EvInboxCreated, item.ID, item))
		})
	default:
		res.Status, err = s.deliver(ctx, c, delivery{ChannelID: c.ID, MsgID: domain.NewID("msg"), To: to, N: n})
	}
	res.DurationMs = time.Since(start).Milliseconds()
	s.recordHealth(ctx, c.ID, err)
	if err == nil {
		res.OK, res.Message = true, map[string]string{
			TypeEmail: "Sent. Check the inbox (and the spam folder) of " + strings.Join(to, ", ") + ".",
			TypeInapp: "Sent to your inbox.",
		}[c.Type]
		if res.Message == "" {
			res.Message = "Delivered."
		}
		return res
	}
	var de *DeliveryError
	if errors.As(err, &de) {
		res.Message, res.Fix = de.What, de.Fix
		if de.Why != "" {
			res.Message += ": " + de.Why
		}
		return res
	}
	res.Message = err.Error()
	return res
}
