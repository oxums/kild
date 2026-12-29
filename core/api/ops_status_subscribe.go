package api

// Status page subscriptions by email and webhook (D218, D284): the public
// form and links under statuspage.page.path (subscribe, confirm,
// unsubscribe), the JSON twin for apps, the admin list, and the fan-out of
// incident updates. The model and the rules are core/statuspage
// (subscribe.go, fanout.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/statuspage"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

var (
	setSubEmail = config.NewBool("statuspage.subscribers.email", true, config.GroupOf("statuspage.page"),
		config.Desc("Email subscriptions", "Visitors may subscribe to incident updates by email (a confirmation link first). Needs email set up (notify.smtp.host) and server.public_url."))
	setSubWebhook = config.NewBool("statuspage.subscribers.webhook", true, config.GroupOf("statuspage.page"),
		config.Desc("Webhook subscriptions", "Visitors may have incident updates posted to a webhook, signed with Standard Webhooks; they confirm by email."))
	setSubMax = config.NewInt("statuspage.subscribers.max", 10_000, config.GroupOf("statuspage.page"), config.Range(1, 1_000_000),
		config.Desc("Most subscribers", "New subscriptions are refused past this many, with the Atom feed offered instead."))
	setSubRate = config.NewInt("statuspage.subscribers.send_rate", 20, config.GroupOf("statuspage.page"), config.UnitOf("per s"), config.Range(1, 10_000),
		config.Desc("Send rate", "Emails and webhooks sent per second while an update goes out, so the mail server is not flooded."))
	setSubBatch = config.NewInt("statuspage.subscribers.batch", 100, config.GroupOf("statuspage.page"), config.Range(1, 5000), config.IsAdvanced(),
		config.Desc("Batch size", "Subscribers read and sent per step; progress is saved after each, so a restart resumes."))
	setSubFailures = config.NewInt("statuspage.subscribers.max_failures", 5, config.GroupOf("statuspage.page"), config.Range(1, 1000),
		config.Desc("Failures before disabling", "A subscriber whose sends fail this many times in a row is disabled (a hard bounce disables at once). Re-enable it in the list."))
	setSubConfirm = config.NewDuration("statuspage.confirm.lifetime", 24*time.Hour, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(600_000, 30*86_400_000),
		config.Desc("Confirmation link lifetime", "How long a confirmation link works; unconfirmed subscriptions are deleted after it."))
	setSubResend = config.NewDuration("statuspage.confirm.resend_after", 2*time.Minute, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(0, 86_400_000), config.IsAdvanced(),
		config.Desc("Resend confirmation after", "Subscribing again sends a new confirmation link only after this, so a form cannot mail-bomb an address."))
	setSubPerAddr = config.NewInt("statuspage.subscribe.per_address", 5, config.GroupOf("statuspage.page"), config.Range(1, 10_000), config.IsAdvanced(),
		config.Desc("Subscribe attempts per visitor", "Attempts one client address may make per statuspage.subscribe.window."))
	setSubGlobal = config.NewInt("statuspage.subscribe.global", 120, config.GroupOf("statuspage.page"), config.Range(1, 1_000_000), config.IsAdvanced(),
		config.Desc("Subscribe attempts in total", "Attempts from everyone together per statuspage.subscribe.window; past it the form asks to try later."))
	setSubWindow = config.NewDuration("statuspage.subscribe.window", 10*time.Minute, config.GroupOf("statuspage.page"), config.UnitOf("ms"), config.Range(10_000, 86_400_000), config.IsAdvanced(),
		config.Desc("Subscribe limit window", "The window the two subscribe limits count in."))
)

func (s *Server) subscriptions() *statuspage.Subscriptions {
	c := s.statusCache()
	c.subOnce.Do(func() {
		c.subs = &statuspage.Subscriptions{Records: s.st, Log: s.log.With("area", "statuspage"), Send: statusSender{s},
			Limits: func() statuspage.Limits {
				return statuspage.Limits{EmailOn: setSubEmail.Get(s.cfg, config.Instance), WebhookOn: setSubWebhook.Get(s.cfg, config.Instance),
					EmailConfigured: s.p2.notify != nil && s.p2.notify.EmailConfigured() && notify.DashboardURL(s.cfg) != "",
					Max:             setSubMax.Get(s.cfg, config.Instance), ConfirmLifetime: setSubConfirm.Get(s.cfg, config.Instance),
					PerAddress: setSubPerAddr.Get(s.cfg, config.Instance), Global: setSubGlobal.Get(s.cfg, config.Instance),
					Window: setSubWindow.Get(s.cfg, config.Instance), Resend: setSubResend.Get(s.cfg, config.Instance)}
			}}
	})
	return c.subs
}

// statusPath is statuspage.page.path, with a leading slash.
func (s *Server) statusPath() string {
	return "/" + strings.Trim(setStatusPath.Get(s.cfg, config.Instance), "/")
}

// statusLink is an absolute link under the page on this server.
func (s *Server) statusLink(sub, tok string) string {
	u := notify.DashboardURL(s.cfg) + s.statusPath() + "/" + sub
	if tok != "" {
		u += "?t=" + url.QueryEscape(tok)
	}
	return u
}

// subscriptionsOpen: someone can reach a page that offers the form.
func (s *Server) subscriptionsOpen() bool {
	return monitors.Flag.On(s.cfg, config.Instance) && (setStatusEnabled.Get(s.cfg, config.Instance) || setPublishSite.Get(s.cfg, config.Instance) != "")
}

// subscribeBlocker says why the form is not offered, with the fix ("": it is).
func (s *Server) subscribeBlocker() string {
	l := s.subscriptions().Limits()
	switch {
	case !monitors.Flag.On(s.cfg, config.Instance):
		return "Uptime features are off. Turn them on: kild config set flags.uptime true."
	case !s.subscriptionsOpen():
		return "Nobody can see the form: turn the status page on, or publish a static copy."
	case s.p2.notify == nil || !s.p2.notify.EmailConfigured():
		return "This server cannot send email, and every subscription is confirmed by email. Set it up in Settings › Notifications › Email (notify.smtp.host and notify.smtp.from)."
	case notify.DashboardURL(s.cfg) == "":
		return "Links in mail need this server's public address. Set server.public_url, for example kild config set server.public_url https://kild.example.com."
	case !l.EmailOn && !l.WebhookOn:
		return "Both kinds of subscription are off. Turn one on below."
	}
	return ""
}

// statusSender mails confirmation links.
type statusSender struct{ s *Server }

func (ss statusSender) Confirm(ctx context.Context, sub *statuspage.Subscriber, tok string) error {
	s := ss.s
	title := setStatusTitle.Get(s.cfg, config.Instance)
	what := "incident updates of " + title + " by email"
	if sub.Kind == "webhook" {
		what = "incident updates of " + title + " posted to " + sub.URL
	}
	return s.p2.notify.SendEmail(ctx, sub.Email, notify.Notification{Event: "status.confirm", Severity: notify.Info,
		Title: "Confirm your subscription to " + title,
		Body: "Someone, hopefully you, asked to get " + what + ".\n\nConfirm with the link below; it works for " + setSubConfirm.Get(s.cfg, config.Instance).String() +
			". If it was not you, ignore this email and nothing happens.",
		Link: s.statusLink("confirm", tok)})
}

// statusDeliverer sends one update: email through core/notify (with the
// RFC 8058 one-click header), webhooks through the guarded outbound client,
// signed (Standard Webhooks) and tried twice.
type statusDeliverer struct{ s *Server }

func (d statusDeliverer) Deliver(ctx context.Context, sub *statuspage.Subscriber, m statuspage.Message) error {
	s := d.s
	title := setStatusTitle.Get(s.cfg, config.Instance)
	page := s.statusPageURL(ctx)
	unsub := s.statusLink("unsubscribe", sub.UnsubToken)
	word := statusWord(m.Status)
	if sub.Kind == "email" {
		err := s.p2.notify.SendEmail(ctx, sub.Email, notify.Notification{Event: "status.update", Severity: notify.Info,
			Title: title + ": " + m.Title + " (" + word + ")", Body: m.Body, Link: page, Unsubscribe: unsub,
			Fields: map[string]string{"Status": word, "Impact": m.Impact}, Time: m.At})
		var de *notify.DeliveryError
		if errors.As(err, &de) && de.Permanent {
			return &statuspage.PermanentError{Err: err}
		}
		return err
	}
	body, err := json.Marshal(map[string]any{"type": "incident.updated", "timestamp": m.At.UTC().Format(time.RFC3339Nano),
		"page": map[string]string{"title": title, "url": page}, "incident": m, "unsubscribe": unsub})
	if err != nil {
		return err
	}
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL, bytes.NewReader(body))
		if err != nil {
			return &statuspage.PermanentError{Err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		if err := outbound.SetHeaders(req.Header, domain.NewID("msg"), time.Now(), body, sub.Secret); err != nil {
			return err
		}
		res, err := outbound.Client(s.cfg).Do(req)
		if err != nil {
			last = fmt.Errorf("posting to %s failed: %w", webhookHost(sub.URL), err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		_ = res.Body.Close()
		switch {
		case res.StatusCode >= 200 && res.StatusCode < 300:
			return nil
		case res.StatusCode == http.StatusGone:
			return &statuspage.PermanentError{Err: fmt.Errorf("%s answered 410 Gone: the webhook was removed", webhookHost(sub.URL))}
		}
		last = fmt.Errorf("%s answered %s (only 2xx counts; redirects are not followed)", webhookHost(sub.URL), res.Status)
	}
	return last
}

func webhookHost(u string) string {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return p.Host
	}
	return "the webhook"
}

func statusWord(st string) string {
	if st == "" {
		return ""
	}
	w := strings.ReplaceAll(st, "_", " ")
	return strings.ToUpper(w[:1]) + w[1:]
}

// enqueueStatusUpdate queues an incident's newest update for subscribers.
func (s *Server) enqueueStatusUpdate(ctx context.Context, inc *statuspage.Incident) {
	if !monitors.Flag.On(s.cfg, config.Instance) || len(inc.Updates) == 0 {
		return
	}
	u := inc.Updates[0]
	m := statuspage.Message{IncidentID: inc.ID, Kind: inc.Kind, Title: inc.Title, Status: u.Status, Impact: inc.Impact, Body: u.Body, At: u.At}
	if err := s.subscriptions().Enqueue(ctx, m); err != nil {
		s.log.Warn("status page: queueing the update for subscribers failed", "incident", inc.ID, "err", err)
		return
	}
	s.statusCache().poke()
	s.touchPublish()
}

// runStatusSubscriptions drains queued updates and purges expired
// confirmations until ctx ends.
func (s *Server) runStatusSubscriptions(ctx context.Context) {
	host, _ := os.Hostname()
	owner := host + ":" + strconv.Itoa(os.Getpid())
	purge := time.Now()
	c := s.statusCache()
	for {
		if monitors.Flag.On(s.cfg, config.Instance) {
			f := statuspage.FanoutLimits{Rate: float64(setSubRate.Get(s.cfg, config.Instance)), Batch: setSubBatch.Get(s.cfg, config.Instance), MaxFailures: setSubFailures.Get(s.cfg, config.Instance)}
			if s.p2.notify != nil {
				if err := s.subscriptions().Drain(ctx, statusDeliverer{s}, f, owner, nil); err != nil && ctx.Err() == nil {
					s.log.Warn("status page: sending updates to subscribers", "err", err)
				}
			}
			if time.Since(purge) > time.Hour {
				purge = time.Now()
				if n, err := s.subscriptions().Purge(ctx); err == nil && n > 0 {
					s.log.Info("status page: deleted unconfirmed subscriptions", "count", n)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wakeCh():
		case <-time.After(15 * time.Second):
		}
	}
}

// serveStatusLinks answers the form and the links under the page's path.
// It reports whether it handled the request.
func (s *Server) serveStatusLinks(w http.ResponseWriter, r *http.Request, path string) bool {
	at := strings.TrimRight(r.URL.Path, "/")
	link, ok := strings.CutPrefix(at, path+"/")
	if !ok || (link != "subscribe" && link != "confirm" && link != "unsubscribe") {
		return false
	}
	if !s.subscriptionsOpen() {
		return false
	}
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer") // the links carry tokens
	title := setStatusTitle.Get(s.cfg, config.Instance)
	show := func(status int, n statuspage.Notice) {
		n.Title = title
		if n.Back == "" {
			n.Back = s.statusPageURL(r.Context())
		}
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", statuspage.NoticeCSP())
		w.WriteHeader(status)
		_ = statuspage.RenderNotice(w, n)
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	switch {
	case link == "subscribe" && r.Method == http.MethodPost:
		if err := r.ParseForm(); err != nil {
			show(http.StatusBadRequest, statuspage.Notice{Head: "The form could not be read", Sub: "Go back to the status page and try again.", Tone: "degraded"})
			return true
		}
		if r.PostForm.Get("website") != "" { // the hidden field: a bot filled it
			show(http.StatusOK, subscribedNotice())
			return true
		}
		kind, hook := "email", strings.TrimSpace(r.PostForm.Get("webhook"))
		if hook != "" {
			kind = "webhook"
		}
		status, n := s.subscribeOutcome(s.statusSubscribe(r.Context(), kind, r.PostForm.Get("email"), hook, s.clientIP(r)))
		if status == http.StatusTooManyRequests {
			h.Set("Retry-After", strconv.Itoa(int(setSubWindow.Get(s.cfg, config.Instance)/time.Second)))
		}
		show(status, n)
	case link == "confirm" && r.Method == http.MethodGet:
		sub, st := s.subscriptions().Peek(r.Context(), r.URL.Query().Get("t"))
		switch st {
		case statuspage.LinkOK:
			show(http.StatusOK, statuspage.Notice{Head: "Confirm your subscription", Sub: "Updates about " + title + " will go to " + sub.String() + ".",
				Action: path + "/confirm", Token: r.URL.Query().Get("t"), Button: "Confirm"})
		case statuspage.LinkAlready:
			show(http.StatusOK, statuspage.Notice{Head: "You are subscribed", Sub: "This link was used already; there is nothing more to do."})
		default:
			show(http.StatusGone, expiredNotice())
		}
	case link == "confirm" && r.Method == http.MethodPost:
		if err := r.ParseForm(); err != nil {
			show(http.StatusBadRequest, expiredNotice())
			return true
		}
		sub, st, err := s.subscriptions().Confirm(r.Context(), r.PostForm.Get("t"))
		switch {
		case err != nil:
			s.log.Warn("status page: confirming a subscription", "err", err)
			show(http.StatusServiceUnavailable, statuspage.Notice{Head: "That did not work", Sub: "Kild could not save the subscription (the database is busy). Open the link again in a minute.", Tone: "degraded"})
		case st == statuspage.LinkOK:
			n := statuspage.Notice{Head: "You are subscribed", Sub: "Each update about " + title + " goes to " + sub.String() + ". Every message has a one-click unsubscribe link."}
			if sub.Kind == "webhook" {
				n.Secret = sub.Secret
			}
			show(http.StatusOK, n)
		case st == statuspage.LinkAlready:
			show(http.StatusOK, statuspage.Notice{Head: "You are subscribed", Sub: "This link was used already; there is nothing more to do."})
		default:
			show(http.StatusGone, expiredNotice())
		}
	case link == "unsubscribe" && r.Method == http.MethodGet:
		show(http.StatusOK, statuspage.Notice{Head: "Unsubscribe from " + title + "?", Sub: "You will get no more incident updates. You can subscribe again at any time.",
			Action: path + "/unsubscribe", Token: r.URL.Query().Get("t"), Button: "Unsubscribe"})
	case link == "unsubscribe" && r.Method == http.MethodPost:
		_ = r.ParseForm()
		tok := r.PostForm.Get("t")
		if tok == "" { // RFC 8058: the mail client posts List-Unsubscribe=One-Click to the URL itself
			tok = r.URL.Query().Get("t")
		}
		if !s.subscriptions().Unsubscribe(r.Context(), tok) {
			show(http.StatusServiceUnavailable, statuspage.Notice{Head: "That did not work", Sub: "Kild could not remove the subscription (the database is busy). Try again in a minute.", Tone: "degraded"})
			return true
		}
		show(http.StatusOK, statuspage.Notice{Head: "You are unsubscribed", Sub: "No more updates will be sent. Subscribe again on the status page at any time."})
	default:
		h.Set("Allow", map[string]string{"subscribe": "POST", "confirm": "GET, POST", "unsubscribe": "GET, POST"}[link])
		show(http.StatusMethodNotAllowed, statuspage.Notice{Head: "Use the form on the status page", Sub: "This address takes the Subscribe form or the links in the emails.", Tone: "degraded"})
	}
	return true
}

func subscribedNotice() statuspage.Notice {
	return statuspage.Notice{Head: "Check your inbox", Sub: "If the address can receive mail, a confirmation link is on its way. Nothing starts until you open it."}
}

func expiredNotice() statuspage.Notice {
	return statuspage.Notice{Head: "This link has expired or was used", Sub: "Subscribe again on the status page to get a new one.", Tone: "degraded"}
}

// statusSubscribe validates what the subscriptions package cannot (the
// webhook URL, the public address) and subscribes.
func (s *Server) statusSubscribe(ctx context.Context, kind, email, hook, client string) error {
	if !s.subscriptionsOpen() {
		return &statuspage.OffError{What: "Subscriptions are off", Fix: "An admin turns the status page on (statuspage.page.enabled) or publishes a copy, and the uptime flag (flags.uptime)."}
	}
	if kind == "webhook" {
		if _, err := outbound.CheckURL(hook, false); err != nil {
			return &statuspage.InvalidError{Msg: "The webhook URL is not valid: " + err.Error() + "."}
		}
		if len(hook) > 2048 {
			return &statuspage.InvalidError{Msg: "The webhook URL is longer than 2048 characters."}
		}
	}
	return s.subscriptions().Subscribe(ctx, kind, email, hook, client)
}

// subscribeOutcome is what the form shows for a subscribe result.
func (s *Server) subscribeOutcome(err error) (int, statuspage.Notice) {
	var off *statuspage.OffError
	var bad *statuspage.InvalidError
	switch {
	case err == nil:
		return http.StatusOK, subscribedNotice()
	case errors.Is(err, statuspage.ErrRateLimited):
		return http.StatusTooManyRequests, statuspage.Notice{Head: "Too many attempts", Sub: "This page took many subscriptions in a short time. Try again in a few minutes.", Tone: "degraded"}
	case errors.Is(err, statuspage.ErrFull):
		return http.StatusServiceUnavailable, statuspage.Notice{Head: "Subscriptions are full", Sub: "This page has as many subscribers as it may have. Follow the Atom feed under Subscribe instead.", Tone: "degraded"}
	case errors.As(err, &off):
		return http.StatusServiceUnavailable, statuspage.Notice{Head: off.What, Sub: off.Fix, Tone: "degraded"}
	case errors.As(err, &bad):
		return http.StatusUnprocessableEntity, statuspage.Notice{Head: "Check the address", Sub: bad.Msg, Tone: "degraded"}
	}
	s.log.Warn("status page: subscribe", "err", err)
	return http.StatusServiceUnavailable, statuspage.Notice{Head: "That did not work", Sub: "Kild could not save the subscription (the database is busy). Try again in a minute.", Tone: "degraded"}
}

// SubscriberView is a subscriber as admins see it: no tokens, no secret.
type SubscriberView struct {
	ID             string    `json:"id"`
	Kind           string    `json:"kind" enum:"email,webhook"`
	Email          string    `json:"email"`
	URL            string    `json:"url,omitempty"`
	State          string    `json:"state" enum:"unconfirmed,active,disabled"`
	DisabledReason string    `json:"disabledReason,omitempty"`
	Failures       int       `json:"failures"`
	CreatedAt      time.Time `json:"createdAt"`
	ConfirmedAt    time.Time `json:"confirmedAt,omitzero"`
	LastSentAt     time.Time `json:"lastSentAt,omitzero"`
}

func subscriberView(sub *statuspage.Subscriber) SubscriberView {
	st := "active"
	switch {
	case sub.Disabled:
		st = "disabled"
	case !sub.Confirmed:
		st = "unconfirmed"
	}
	return SubscriberView{ID: sub.ID, Kind: sub.Kind, Email: sub.Email, URL: sub.URL, State: st, DisabledReason: sub.DisabledReason, Failures: sub.Failures,
		CreatedAt: sub.CreatedAt, ConfirmedAt: sub.ConfirmedAt, LastSentAt: sub.LastSentAt}
}

func (s *Server) registerStatusSubscribe() {
	tags := []string{"Status page"}
	admin := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}

	type statusSubscribeIn struct {
		Body struct {
			Email   string `json:"email" maxLength:"254" doc:"Where the confirmation link goes (and, without webhook, the updates)."`
			Webhook string `json:"webhook,omitempty" maxLength:"2048" doc:"An https:// URL to post updates to, signed with Standard Webhooks; confirmed through the email."`
		}
	}
	type statusSubscribeOut struct {
		Body struct {
			Message string `json:"message"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "subscribe-status-page", Method: http.MethodPost, Path: "/v1/status-page/subscribe", Tags: tags, Security: public, DefaultStatus: http.StatusAccepted,
		Summary: "Subscribe to incident updates (anyone)",
		Description: "Sends a confirmation link; nothing starts until it is opened. Answers the same whether or not the address is already subscribed. " +
			"Limited per client address and in total (statuspage.subscribe.*): 429 past them. The HTML form posts to {statuspage.page.path}/subscribe."},
		func(ctx context.Context, in *statusSubscribeIn) (*statusSubscribeOut, error) {
			kind := "email"
			if in.Body.Webhook != "" {
				kind = "webhook"
			}
			status, n := s.subscribeOutcome(s.statusSubscribe(ctx, kind, in.Body.Email, in.Body.Webhook, s.clientIP(requestFrom(ctx))))
			if status != http.StatusOK {
				return nil, problem(status, map[int]string{429: "rate_limited", 422: "invalid", 503: "unavailable"}[status], n.Head, n.Sub)
			}
			out := &statusSubscribeOut{}
			out.Body.Message = n.Head + ". " + n.Sub
			return out, nil
		})

	type statusSubscribersIn struct {
		Cursor string `query:"cursor"`
		Limit  int    `query:"limit" minimum:"0" maximum:"500" doc:"Default 100."`
	}
	type statusSubscribersOut struct {
		Body struct {
			Items []SubscriberView `json:"items" doc:"By id. Never public."`
			Next  string           `json:"next,omitempty"`
			// Blocker says why the page offers no subscribe form right now, with the fix; empty: it does.
			Blocker string `json:"blocker,omitempty"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-status-subscribers", Method: http.MethodGet, Path: "/v1/status-page/subscribers", Tags: tags,
		Summary: "List the status page's subscribers (admins)"},
		func(ctx context.Context, in *statusSubscribersIn) (*statusSubscribersOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			subs, next, err := s.subscriptions().List(ctx, in.Cursor, cmpOr(in.Limit, 100))
			if err != nil {
				return nil, s.fail(err)
			}
			out := &statusSubscribersOut{}
			out.Body.Items, out.Body.Next, out.Body.Blocker = make([]SubscriberView, 0, len(subs)), next, s.subscribeBlocker()
			for _, sub := range subs {
				out.Body.Items = append(out.Body.Items, subscriberView(sub))
			}
			return out, nil
		})

	type statusSubscriberIn struct {
		ID string `path:"subscriberId"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-status-subscriber", Method: http.MethodDelete, Path: "/v1/status-page/subscribers/{subscriberId}", Tags: tags, DefaultStatus: http.StatusNoContent,
		Summary: "Remove a subscriber (admins)", Description: "They get no more updates and are not told. They may subscribe again."},
		func(ctx context.Context, in *statusSubscriberIn) (*struct{}, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.subscriptions().Delete(ctx, in.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			s.auditStatus(ctx, "statuspage.subscriber.deleted", in.ID)
			return nil, nil
		})
	type statusSubscriberOut struct{ Body SubscriberView }
	huma.Register(s.api, huma.Operation{OperationID: "enable-status-subscriber", Method: http.MethodPost, Path: "/v1/status-page/subscribers/{subscriberId}/enable", Tags: tags,
		Summary: "Re-enable a disabled subscriber (admins)", Description: "Clears its failures; the next update is sent to it again."},
		func(ctx context.Context, in *statusSubscriberIn) (*statusSubscriberOut, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			sub, err := s.subscriptions().Enable(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &statusSubscriberOut{Body: subscriberView(sub)}, nil
		})
}
