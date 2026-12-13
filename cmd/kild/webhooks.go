package main

// kild webhooks: signed outgoing webhooks and their delivery log
// (core/webhooks, core/api/ops_webhooks.go), plus two receiver-side tools:
// verify (check a delivery's signature) and listen (a local receiver).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/webhooks"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

func webhookProject(project string) (string, error) {
	if project != "" {
		return project, nil
	}
	l, err := findLink(".")
	if err != nil {
		return "", err
	}
	if l == nil {
		return "", &cliError{What: "No project given", Why: "This directory is not linked, so there is no project to default to.",
			Fix: "Link it, or pass the project id:", Cmd: "kild link\nkild webhooks --project prj_…", Code: "not_linked"}
	}
	return l.ProjectID, nil
}

func listWebhooks(cmd *cobra.Command, c *apiClient, project string) ([]webhooks.Webhook, error) {
	id, err := webhookProject(project)
	if err != nil {
		return nil, err
	}
	var hooks []webhooks.Webhook
	err = c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(id)+"/webhooks", nil, nil, &hooks)
	return hooks, err
}

// resolveWebhook finds a webhook by id (anywhere) or name (in the project).
func resolveWebhook(cmd *cobra.Command, project, arg string) (*apiClient, *webhooks.Webhook, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, nil, err
	}
	if strings.HasPrefix(arg, "webhook_") {
		var h webhooks.Webhook
		if err := c.do(cmd.Context(), http.MethodGet, "/v1/webhooks/"+url.PathEscape(arg), nil, nil, &h); err != nil {
			return nil, nil, err
		}
		return c, &h, nil
	}
	hooks, err := listWebhooks(cmd, c, project)
	if err != nil {
		return nil, nil, err
	}
	h, err := match("webhook", arg, hooks, func(h webhooks.Webhook) string { return h.ID }, func(h webhooks.Webhook) string { return h.Name })
	return c, &h, err
}

// dots draws recent delivery outcomes, oldest first.
func (t *tw) dots(recent []webhooks.WebhookRecent) string {
	var b strings.Builder
	for _, r := range recent {
		g := map[bool]string{true: "●", false: "●"}[r.OK]
		if !t.uni {
			g = map[bool]string{true: "+", false: "x"}[r.OK]
		}
		b.WriteString(t.paint(map[bool]role{true: rGreen, false: rRed}[r.OK], g))
	}
	return b.String()
}

func printWebhook(t *tw, h webhooks.Webhook) {
	g, state := gOK, "active"
	switch {
	case h.Paused:
		g, state = gWarn, "paused: "+h.PausedReason
	case h.FailingSince != nil:
		g, state = gFail, "failing since "+ago(*h.FailingSince)
	}
	facts := []string{h.EffectiveFormat, strings.Join(h.Events, ",")}
	if h.SuccessRate != nil {
		facts = append(facts, fmt.Sprintf("%.0f%% ok", *h.SuccessRate*100))
	}
	t.step("", g, t.paint(rBold, h.Name)+t.paint(rDim, t.dot()+h.ID))
	t.step("", gNone, h.URL)
	t.step("", gNone, t.paint(rDim, strings.Join(facts, t.dot())+t.dot()+state)+"  "+t.dots(h.Recent))
}

func deliveryGlyph(status string) glyph {
	switch status {
	case webhooks.StatusSucceeded:
		return gOK
	case webhooks.StatusFailed:
		return gFail
	case webhooks.StatusRetrying:
		return gWarn
	}
	return gInfo
}

func printAttempt(t *tw, a webhooks.WebhookAttempt) {
	g, head := gOK, fmt.Sprintf("%d in %dms", a.StatusCode, a.DurationMs)
	if !a.OK {
		g = gFail
		if a.StatusCode == 0 {
			head = a.ErrorCode
		}
	}
	if a.Manual {
		head += t.paint(rDim, t.dot()+"manual")
	}
	t.step(fmt.Sprintf("#%d", a.N), g, head+t.paint(rDim, t.dot()+a.At.Local().Format("Jan 2 15:04:05")))
	if a.Error != "" {
		t.step("", gNone, a.Error)
	}
}

func init() {
	var project string
	hooks := &cobra.Command{
		Use:     "webhooks",
		Aliases: []string{"webhook", "hooks"},
		Short:   "Signed outgoing webhooks: endpoints, test events, the delivery log and redelivery",
		Long: `Webhooks send project events (deployments, crashes, alerts, previews…) to your URLs,
signed following Standard Webhooks (webhook-id, webhook-timestamp, webhook-signature).
Failed deliveries retry for about a day; an endpoint failing for days is paused and
the project is notified. Slack and Discord URLs get chat messages automatically.

Receiving them: verify the signature with any Standard Webhooks library, or try it
locally with kild webhooks listen.`,
		Example: `  kild webhooks                                    # the linked project's webhooks
  kild webhooks create --name ops --url https://example.com/hooks --events 'deployment.*,alert.*'
  kild webhooks test ops
  kild webhooks deliveries ops --status failed
  kild webhooks redeliver msg_01…
  kild webhooks listen --secret whsec_… --port 8789  # a local receiver for development`,
		Args: cobra.NoArgs,
	}
	list := &cobra.Command{Use: "list", Short: "The project's webhooks with their health", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			hs, err := listWebhooks(cmd, c, project)
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(hs)
			}
			if len(hs) == 0 {
				stdout.step("hooks", gInfo, "No webhooks in this project yet. Add one:")
				stdout.printf("%s   %s\n", stdout.label(""), stdout.paint(rAccent, "kild webhooks create --name ops --url https://… --events '*'"))
				return nil
			}
			for i, h := range hs {
				if i > 0 {
					stdout.blank()
				}
				printWebhook(stdout, h)
			}
			return nil
		}}
	hooks.RunE = list.RunE

	events := &cobra.Command{Use: "events", Short: "Event types a webhook can subscribe to", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var types []webhooks.WebhookEventType
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/webhooks/event-types", nil, nil, &types); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(types)
			}
			group := ""
			for _, t := range types {
				if t.Group != group {
					group = t.Group
					stdout.step("", gActive, stdout.paint(rBold, group)+stdout.paint(rDim, stdout.dot()+strings.SplitN(t.Name, ".", 2)[0]+".*"))
				}
				stdout.step("", gNone, fmt.Sprintf("%-28s %s", t.Name, stdout.paint(rDim, t.Description)))
			}
			return nil
		}}

	var in struct {
		name, url, description, format, secret string
		events, envs, headers                  []string
	}
	create := &cobra.Command{Use: "create", Short: "Add a webhook; prints its signing secret", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			pid, err := webhookProject(project)
			if err != nil {
				return err
			}
			body := webhooks.WebhookInput{Name: &in.name, URL: &in.url, Events: &in.events}
			if in.description != "" {
				body.Description = &in.description
			}
			if in.format != "" {
				body.Format = &in.format
			}
			if in.secret != "" {
				body.Secret = &in.secret
			}
			if len(in.envs) > 0 {
				body.Environments = &in.envs
			}
			if len(in.headers) > 0 {
				h := map[string]string{}
				for _, kv := range in.headers {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						k, v, ok = strings.Cut(kv, ":")
					}
					if !ok {
						return &cliError{What: "Bad --header " + kv, Why: "Headers are Name=value.", Fix: "For example:", Cmd: "--header 'Authorization=Bearer s3cret'", Code: "usage"}
					}
					h[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
				body.Headers = &h
			}
			var out struct {
				Webhook webhooks.Webhook `json:"webhook"`
				Secret  string           `json:"secret"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/projects/"+url.PathEscape(pid)+"/webhooks", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("hooks", gOK, "Created "+stdout.paint(rBold, out.Webhook.Name)+stdout.paint(rDim, stdout.dot()+out.Webhook.ID+stdout.dot()+out.Webhook.EffectiveFormat))
			stdout.panel("Signing secret", []string{out.Secret, "", "Verify deliveries with it. Show it again: kild webhooks secret " + out.Webhook.Name})
			stdout.step("next", gInfo, "Send a test event: "+stdout.paint(rAccent, "kild webhooks test "+out.Webhook.ID))
			return nil
		}}
	f := create.Flags()
	f.StringVar(&in.name, "name", "", "a name, shown in the dashboard and notifications (required)")
	f.StringVar(&in.url, "url", "", "the endpoint, https://… (required)")
	f.StringSliceVar(&in.events, "events", []string{"*"}, "event types, groups (deployment.*) or * (see kild webhooks events)")
	f.StringSliceVar(&in.envs, "env", nil, "only these environments (ids; repeatable)")
	f.StringVar(&in.format, "format", "", "auto (default), standard, slack or discord")
	f.StringArrayVar(&in.headers, "header", nil, "custom header Name=value sent with every delivery (repeatable; values are encrypted)")
	f.StringVar(&in.description, "description", "", "a description")
	f.StringVar(&in.secret, "secret", "", "bring your own whsec_… secret instead of a generated one")
	_ = create.MarkFlagRequired("name")
	_ = create.MarkFlagRequired("url")

	del := &cobra.Command{Use: "delete <webhook>", Aliases: []string{"rm"}, Short: "Delete a webhook (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, h, err := resolveWebhook(cmd, project, args[0])
			if err != nil {
				return err
			}
			if !flagYes {
				if !interactive() {
					return &cliError{What: "Deleting a webhook needs confirmation", Why: "It stops all deliveries to " + h.URL + " and there is no terminal to ask in.",
						Fix: "Confirm with --yes:", Cmd: "kild webhooks delete " + h.ID + " --yes", Code: "confirmation_required"}
				}
				ok, err := confirm("delete", fmt.Sprintf("Delete webhook %s (%s)? Deliveries stop at once.", h.Name, h.URL), false)
				if err != nil || !ok {
					if err == nil {
						stderr.step("", gCancel, "Kept the webhook")
					}
					return err
				}
			}
			if err := c.do(cmd.Context(), http.MethodDelete, "/v1/webhooks/"+url.PathEscape(h.ID), url.Values{"confirm": {h.Name}}, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": h.ID})
			}
			stdout.step("hooks", gOK, "Deleted "+h.Name)
			return nil
		}}

	showDelivery := func(d webhooks.WebhookDelivery) error {
		if flagJSON {
			return printJSON(d)
		}
		t := stdout
		t.step("", deliveryGlyph(d.Status), t.paint(rBold, d.EventType)+t.paint(rDim, t.dot()+d.ID+t.dot()+d.Status))
		for _, a := range d.Attempts {
			printAttempt(t, a)
		}
		if d.NextAttemptAt != nil {
			t.step("next", gInfo, "retry "+d.NextAttemptAt.Local().Format("Jan 2 15:04:05"))
		}
		return nil
	}
	test := &cobra.Command{Use: "test <webhook>", Short: "Send a webhook.test event now and show the result", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, h, err := resolveWebhook(cmd, project, args[0])
			if err != nil {
				return err
			}
			var d webhooks.WebhookDelivery
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhooks/"+url.PathEscape(h.ID)+"/test", nil, struct{}{}, &d); err != nil {
				return err
			}
			if err := showDelivery(d); err != nil || flagJSON {
				return err
			}
			if d.Status != webhooks.StatusSucceeded {
				return &cliError{What: "The test event was not delivered", Why: lastErr(d), Fix: "Fix the receiver, then send another test:", Cmd: "kild webhooks test " + h.ID, Code: "delivery_failed"}
			}
			return nil
		}}

	var status, eventType string
	var limit int
	var all bool
	deliveries := &cobra.Command{Use: "deliveries [webhook]", Aliases: []string{"log"}, Short: "The delivery log, newest first", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var c *apiClient
			var path string
			if len(args) == 0 || all {
				var err error
				if c, err = newClient(cmd, true); err != nil {
					return err
				}
				pid, err := webhookProject(project)
				if err != nil {
					return err
				}
				path = "/v1/projects/" + url.PathEscape(pid) + "/webhook-deliveries"
			} else {
				cc, h, err := resolveWebhook(cmd, project, args[0])
				if err != nil {
					return err
				}
				c, path = cc, "/v1/webhooks/"+url.PathEscape(h.ID)+"/deliveries"
			}
			q := url.Values{"limit": {fmt.Sprint(limit)}}
			if status != "" {
				q.Set("status", status)
			}
			if eventType != "" {
				q.Set("eventType", eventType)
			}
			var out struct {
				Items []webhooks.WebhookDeliverySummary `json:"items"`
				Next  string                            `json:"next"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, path, q, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			if len(out.Items) == 0 {
				stdout.step("log", gInfo, "No deliveries match.")
				return nil
			}
			for _, d := range out.Items {
				code := "—"
				if d.StatusCode > 0 {
					code = fmt.Sprint(d.StatusCode)
				}
				stdout.step(code, deliveryGlyph(d.Status), fmt.Sprintf("%-24s %s", d.EventType,
					stdout.paint(rDim, d.ID+stdout.dot()+ago(d.CreatedAt)+stdout.dot()+fmt.Sprintf("%d attempts", d.Attempts))))
			}
			return nil
		}}
	df := deliveries.Flags()
	df.StringVar(&status, "status", "", "only pending, retrying, succeeded or failed")
	df.StringVar(&eventType, "event", "", "only this event type or group (deployment.*)")
	df.IntVar(&limit, "limit", 50, "how many")
	df.BoolVar(&all, "all", false, "every webhook of the project")

	delivery := &cobra.Command{Use: "delivery <delivery-id>", Short: "One delivery: every attempt, its response and the body sent", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var d webhooks.WebhookDelivery
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/webhook-deliveries/"+url.PathEscape(args[0]), nil, nil, &d); err != nil {
				return err
			}
			if err := showDelivery(d); err != nil || flagJSON {
				return err
			}
			var pretty bytes.Buffer
			if json.Indent(&pretty, d.Body, "", "  ") == nil {
				stdout.panel("Body", strings.Split(pretty.String(), "\n"))
			}
			return nil
		}}

	redeliver := &cobra.Command{Use: "redeliver <delivery-id>", Short: "Send a delivery again now (same webhook-id)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var d webhooks.WebhookDelivery
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhook-deliveries/"+url.PathEscape(args[0])+"/redeliver", nil, struct{}{}, &d); err != nil {
				return err
			}
			return showDelivery(d)
		}}

	var since time.Duration
	resend := &cobra.Command{Use: "resend-failed <webhook>", Short: "Retry every failed delivery since a time", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, h, err := resolveWebhook(cmd, project, args[0])
			if err != nil {
				return err
			}
			var out struct {
				Queued int `json:"queued"`
			}
			body := map[string]time.Time{"since": time.Now().Add(-since)}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhooks/"+url.PathEscape(h.ID)+"/resend-failed", nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stdout.step("hooks", gOK, fmt.Sprintf("Queued %d failed deliveries of %s", out.Queued, h.Name))
			return nil
		}}
	resend.Flags().DurationVar(&since, "since", 24*time.Hour, "how far back")

	rotate := &cobra.Command{Use: "rotate-secret <webhook>", Short: "Make a new signing secret (the old one keeps signing for a while)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, h, err := resolveWebhook(cmd, project, args[0])
			if err != nil {
				return err
			}
			var out struct {
				Webhook webhooks.Webhook `json:"webhook"`
				Secret  string           `json:"secret"`
			}
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhooks/"+url.PathEscape(h.ID)+"/rotate-secret", nil, struct{}{}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			lines := []string{out.Secret, ""}
			if u := out.Webhook.PrevSecretUntil; u != nil {
				lines = append(lines, "The previous secret also signs until "+u.Local().Format("Jan 2 15:04")+": update the receiver before then.")
			}
			stdout.panel("New signing secret", lines)
			return nil
		}}

	secret := &cobra.Command{Use: "secret <webhook>", Short: "Show the signing secret (asks first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, h, err := resolveWebhook(cmd, project, args[0])
			if err != nil {
				return err
			}
			if !flagYes && !interactive() {
				return &cliError{What: "Showing a secret needs confirmation", Why: "There is no terminal to ask in.", Fix: "Confirm with --yes:", Cmd: "kild webhooks secret " + h.ID + " --yes", Code: "confirmation_required"}
			}
			if ok, err := confirm("secret", "Show the signing secret of "+h.Name+"? Whoever sees it can forge deliveries.", false); err != nil || !ok {
				return err
			}
			var out webhooks.WebhookSecrets
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhooks/"+url.PathEscape(h.ID)+"/reveal-secret", url.Values{"confirm": {"true"}}, struct{}{}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Println(out.Secret)
			if out.Previous != "" {
				stderr.step("", gInfo, "previous (signs until "+out.PreviousExpires.Local().Format("Jan 2 15:04")+"): "+out.Previous)
			}
			return nil
		}}

	var reason string
	pause := &cobra.Command{Use: "pause <webhook>", Short: "Stop deliveries until resumed", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return toggleWebhook(cmd, project, args[0], "pause", map[string]string{"reason": reason})
		}}
	pause.Flags().StringVar(&reason, "reason", "", "shown on the webhook")
	resume := &cobra.Command{Use: "resume <webhook>", Short: "Resume a paused webhook (resend-failed catches up)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return toggleWebhook(cmd, project, args[0], "resume", struct{}{})
		}}

	for _, c := range []*cobra.Command{list, events, create, del, test, deliveries, delivery, redeliver, resend, rotate, secret, pause, resume} {
		c.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
		hooks.AddCommand(cli(clientFlags(c)))
	}
	hooks.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	hooks.AddCommand(cli(verifyCmd()), cli(listenCmd()))
	root.AddCommand(cli(clientFlags(hooks)))
}

func lastErr(d webhooks.WebhookDelivery) string {
	if n := len(d.Attempts); n > 0 {
		return d.Attempts[n-1].Error
	}
	return "No attempt was made."
}

func toggleWebhook(cmd *cobra.Command, project, arg, action string, body any) error {
	c, h, err := resolveWebhook(cmd, project, arg)
	if err != nil {
		return err
	}
	var out webhooks.Webhook
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/webhooks/"+url.PathEscape(h.ID)+"/"+action, nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	printWebhook(stdout, out)
	return nil
}

// ---- receiver side ----

func webhookSecret(flag string) (string, error) {
	if s := firstNonEmpty(flag, os.Getenv("KILD_WEBHOOK_SECRET")); s != "" {
		return s, nil
	}
	return "", &cliError{What: "No signing secret", Why: "Verifying needs the webhook's whsec_… secret.",
		Fix: "Pass it, or set KILD_WEBHOOK_SECRET (show it with kild webhooks secret <webhook>):", Cmd: "--secret whsec_…", Code: "usage"}
}

func verifyCmd() *cobra.Command {
	var secret, id, ts, sig string
	var tolerance time.Duration
	c := &cobra.Command{Use: "verify", Short: "Check a delivery's signature: body on stdin, headers as flags", Args: cobra.NoArgs,
		Long: `Verifies a Standard Webhooks signature the way a receiver should: the HMAC over
webhook-id, webhook-timestamp and the raw body, and the timestamp within the
tolerance (replays outside it are refused). Exit status 0 when valid.`,
		Example: `  kild webhooks verify --secret whsec_… --id msg_01… --timestamp 1767366245 \
    --signature 'v1,K5oZfz…' < body.json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sec, err := webhookSecret(secret)
			if err != nil {
				return err
			}
			body, err := io.ReadAll(io.LimitReader(os.Stdin, 32<<20))
			if err != nil {
				return err
			}
			h := http.Header{}
			h.Set(outbound.HeaderID, id)
			h.Set(outbound.HeaderTimestamp, ts)
			h.Set(outbound.HeaderSignature, sig)
			if err := outbound.Verify(sec, h, body, tolerance, time.Now()); err != nil {
				return &cliError{What: "Signature not valid", Why: err.Error() + ".",
					Fix: "Check the secret is this webhook's current one, the body is byte-for-byte what was received (no re-encoding), and the clock is right.", Code: "bad_signature"}
			}
			if flagJSON {
				return printJSON(map[string]bool{"valid": true})
			}
			stdout.step("verify", gOK, "Signature valid")
			return nil
		}}
	f := c.Flags()
	f.StringVar(&secret, "secret", "", "the whsec_… signing secret; env KILD_WEBHOOK_SECRET")
	f.StringVar(&id, "id", "", "the webhook-id header")
	f.StringVar(&ts, "timestamp", "", "the webhook-timestamp header")
	f.StringVar(&sig, "signature", "", "the webhook-signature header")
	f.DurationVar(&tolerance, "tolerance", outbound.DefaultTolerance, "how old (or early) a timestamp may be")
	return c
}

func listenCmd() *cobra.Command {
	var secret, addr string
	var port, status int
	c := &cobra.Command{Use: "listen", Short: "Run a local receiver that verifies and prints deliveries", Args: cobra.NoArgs,
		Long: `Starts an HTTP receiver on this machine that checks each delivery's signature,
prints it, and answers 204 (or --status, to try retries, 410 pausing and so on).
Point a webhook at it, e.g. through a tunnel, or directly when the Kild server can
reach this machine (private addresses need outbound.allowed_hosts on the server).`,
		Example: `  kild webhooks listen --secret whsec_… --port 8789
  kild webhooks listen --secret whsec_… --status 500   # watch Kild retry`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sec, err := webhookSecret(secret)
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(addr, fmt.Sprint(port)))
			if err != nil {
				return &cliError{What: fmt.Sprintf("Can't listen on %s:%d", addr, port), Why: err.Error() + ".", Fix: "Pick a free port:", Cmd: fmt.Sprintf("kild webhooks listen --port %d", port+1), Code: "port_in_use"}
			}
			t := stderr
			t.step("listen", gActive, "Receiving on "+t.paint(rAccent, "http://"+ln.Addr().String())+t.paint(rDim, t.dot()+"Ctrl+C to stop"))
			srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
				verr := outbound.Verify(sec, r.Header, body, 0, time.Now())
				var env struct {
					Type string `json:"type"`
				}
				_ = json.Unmarshal(body, &env)
				line := fmt.Sprintf("%-24s %s", firstNonEmpty(env.Type, r.Method+" "+r.URL.Path), r.Header.Get(outbound.HeaderID))
				if flagJSON {
					_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"id": r.Header.Get(outbound.HeaderID), "type": env.Type, "valid": verr == nil,
						"body": json.RawMessage(nonJSON(body))})
				} else if verr != nil {
					t.step("bad", gFail, line+t.paint(rDim, t.dot()+verr.Error()))
				} else {
					t.step("ok", gOK, line)
					var pretty bytes.Buffer
					if json.Indent(&pretty, body, "", "  ") == nil {
						fmt.Println(pretty.String())
					}
				}
				if verr != nil {
					http.Error(w, verr.Error(), http.StatusUnauthorized)
					return
				}
				w.WriteHeader(status)
			})}
			go func() { <-cmd.Context().Done(); _ = srv.Close() }()
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		}}
	f := c.Flags()
	f.StringVar(&secret, "secret", "", "the whsec_… signing secret; env KILD_WEBHOOK_SECRET")
	f.StringVar(&addr, "addr", "127.0.0.1", "address to listen on (0.0.0.0 for every interface)")
	f.IntVar(&port, "port", 8789, "port to listen on")
	f.IntVar(&status, "status", http.StatusNoContent, "status code to answer verified deliveries with")
	return c
}

// nonJSON quotes a body that is not JSON, so NDJSON output stays valid.
func nonJSON(b []byte) []byte {
	if json.Valid(b) {
		return b
	}
	q, _ := json.Marshal(string(b))
	return q
}
