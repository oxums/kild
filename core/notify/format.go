package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"maps"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// Format renders n for a channel type: slack (incoming-webhook JSON with a
// severity-coloured attachment of Block Kit blocks), discord (an embed),
// webhook (the Standard Webhooks envelope {type, timestamp, data}), email
// (multipart/alternative plain text + HTML; contentType carries the
// boundary) and inapp (the notification as JSON). Relative links become
// absolute with DashboardURL(cfg). core/webhooks reuses it for Slack and
// Discord formatted endpoints.
func Format(cfg *config.Resolver, channelType string, n Notification) (contentType string, body []byte, err error) {
	if cfg == nil {
		cfg = config.NewResolver(nil, nil)
	}
	if n.Time.IsZero() {
		n.Time = time.Now().UTC()
	}
	base := DashboardURL(cfg)
	link := absLink(base, n.Link)
	switch channelType {
	case TypeSlack:
		body, err = json.Marshal(slackPayload(cfg, n, link))
		return "application/json", body, err
	case TypeDiscord:
		body, err = json.Marshal(discordPayload(cfg, n, link))
		return "application/json", body, err
	case TypeWebhook:
		body, err = json.Marshal(map[string]any{"type": n.Event, "timestamp": n.Time.UTC().Format(time.RFC3339Nano), "data": n})
		return "application/json", body, err
	case TypeInapp:
		body, err = json.Marshal(n)
		return "application/json", body, err
	case TypeEmail:
		return emailBody(cfg, n, link, base)
	}
	return "", nil, fmt.Errorf("notify: no format for channel type %q", channelType)
}

func absLink(base, link string) string {
	switch {
	case link == "":
		return ""
	case strings.HasPrefix(link, "/"):
		if base == "" {
			return "" // shortcut: without server.public_url external channels get no link; set it to fix
		}
		return base + link
	}
	return link
}

func sortedFields(n Notification) []string { return slices.Sorted(maps.Keys(n.Fields)) }

func severityLabel(s Severity) string {
	switch s {
	case Critical:
		return "Critical"
	case Warning:
		return "Warning"
	}
	return "Info"
}

func eventTitle(name string) string {
	if t, ok := LookupEvent(name); ok {
		return t.Title
	}
	return name
}

// ---- Slack (https://api.slack.com/reference/block-kit, legacy attachments for the colour bar) ----

var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func slackPayload(cfg *config.Resolver, n Notification, link string) map[string]any {
	title := "*" + slackEscaper.Replace(n.Title) + "*"
	if link != "" {
		title = "*<" + link + "|" + slackEscaper.Replace(n.Title) + ">*"
	}
	text := title
	if n.Body != "" {
		text += "\n" + slackEscaper.Replace(truncate(n.Body, 2900))
	}
	blocks := []any{map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}}}
	if keys := sortedFields(n); len(keys) > 0 {
		var fields []any
		for _, k := range keys[:min(len(keys), 10)] { // Slack allows 10 fields per section
			fields = append(fields, map[string]any{"type": "mrkdwn", "text": "*" + slackEscaper.Replace(k) + "*\n" + slackEscaper.Replace(truncate(n.Fields[k], 1900))})
		}
		blocks = append(blocks, map[string]any{"type": "section", "fields": fields})
	}
	if link != "" {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": []any{map[string]any{
			"type": "button", "text": map[string]any{"type": "plain_text", "text": "Open in " + setSenderName.Get(cfg, config.Instance)}, "url": link}}})
	}
	blocks = append(blocks, map[string]any{"type": "context", "elements": []any{map[string]any{"type": "mrkdwn",
		"text": severityLabel(n.Severity) + " · " + slackEscaper.Replace(eventTitle(n.Event)) + " · <!date^" + strconv.FormatInt(n.Time.Unix(), 10) + "^{date_short_pretty} {time}|" + n.Time.UTC().Format(time.RFC1123) + ">"}}})
	return map[string]any{
		"text":        severityLabel(n.Severity) + ": " + slackEscaper.Replace(n.Title), // notification and fallback text; <!channel> in it would call everybody
		"username":    setSenderName.Get(cfg, config.Instance),
		"attachments": []any{map[string]any{"color": severityColor(cfg, n.Severity), "blocks": blocks}},
	}
}

// ---- Discord (https://discord.com/developers/docs/resources/message#embed-object) ----

// Discord reads Markdown; text can be a stranger's (the message of an error in a
// log), and must not become a link with another name on it. Not the underscore: it is in addresses.
var discordEscaper = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "*", `\*`, "~", `\~`, "`", "\\`", "|", `\|`, "<", `\<`, "\n#", "\n\\#", "\n>", "\n\\>")

func discordText(s string) string { return discordEscaper.Replace("\n" + s)[1:] } // a # that begins the text begins a line too

func discordPayload(cfg *config.Resolver, n Notification, link string) map[string]any {
	color, _ := strconv.ParseInt(strings.TrimPrefix(severityColor(cfg, n.Severity), "#"), 16, 32)
	embed := map[string]any{
		"title":     truncate(discordText(n.Title), 256),
		"color":     color,
		"timestamp": n.Time.UTC().Format(time.RFC3339),
		"footer":    map[string]any{"text": truncate(severityLabel(n.Severity)+" · "+eventTitle(n.Event), 2048)},
	}
	if n.Body != "" {
		embed["description"] = truncate(discordText(n.Body), 4096)
	}
	if link != "" {
		embed["url"] = link
	}
	if keys := sortedFields(n); len(keys) > 0 {
		var fields []any
		for _, k := range keys[:min(len(keys), 25)] { // Discord allows 25 fields
			fields = append(fields, map[string]any{"name": truncate(discordText(k), 256), "value": truncate(discordText(n.Fields[k]), 1024), "inline": len(n.Fields[k]) <= 40})
		}
		embed["fields"] = fields
	}
	return map[string]any{
		"username":         setSenderName.Get(cfg, config.Instance),
		"embeds":           []any{embed},
		"allowed_mentions": map[string]any{"parse": []string{}}, // never ping @everyone from a notification body
	}
}

// ---- email ----

var emailHTML = template.Must(template.New("email").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Title}}</title></head>
<body style="margin:0;padding:0;background:#f5f5f7;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Inter,Helvetica,Arial,sans-serif;color:#1d1d1f">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f5f5f7;padding:24px 12px"><tr><td align="center">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:560px;background:#ffffff;border-radius:14px;overflow:hidden;border:1px solid #e5e5ea">
<tr><td style="height:4px;background:{{.Color}};font-size:0;line-height:0">&nbsp;</td></tr>
<tr><td style="padding:22px 24px 6px">
<div style="font-size:12px;font-weight:600;letter-spacing:.02em;color:{{.Color}};text-transform:uppercase">{{.Severity}} · {{.Event}}</div>
<h1 style="margin:6px 0 0;font-size:19px;line-height:1.35;font-weight:650">{{.Title}}</h1>
</td></tr>
{{if .Body}}<tr><td style="padding:8px 24px 0;font-size:14px;line-height:1.55;color:#3a3a3c;white-space:pre-wrap">{{.Body}}</td></tr>{{end}}
{{if .Fields}}<tr><td style="padding:14px 24px 0"><table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="font-size:13px;border-collapse:collapse">
{{range .Fields}}<tr><td style="padding:6px 12px 6px 0;color:#6e6e73;white-space:nowrap;vertical-align:top;border-top:1px solid #f0f0f2">{{.K}}</td><td style="padding:6px 0;border-top:1px solid #f0f0f2;word-break:break-word">{{.V}}</td></tr>{{end}}
</table></td></tr>{{end}}
{{if .Link}}<tr><td style="padding:20px 24px 4px"><a href="{{.Link}}" style="display:inline-block;background:#1d1d1f;color:#ffffff;text-decoration:none;font-size:14px;font-weight:600;padding:10px 16px;border-radius:9px">Open in {{.Sender}}</a></td></tr>{{end}}
<tr><td style="padding:18px 24px 22px;font-size:12px;line-height:1.5;color:#86868b">{{.When}}{{if .Manage}} · <a href="{{.Manage}}" style="color:#86868b">{{.ManageLabel}}</a>{{end}}</td></tr>
</table></td></tr></table></body></html>`))

type kv struct{ K, V string }

func emailBody(cfg *config.Resolver, n Notification, link, base string) (string, []byte, error) {
	manage, manageLabel := "", "Manage notifications"
	if base != "" {
		manage = base + "/notifications?tab=settings"
	}
	if n.Unsubscribe != "" {
		manage, manageLabel = n.Unsubscribe, "Unsubscribe"
	}
	when := n.Time.UTC().Format("Mon, 2 Jan 2006 15:04 MST")
	sender := setSenderName.Get(cfg, config.Instance)

	var plain strings.Builder
	fmt.Fprintf(&plain, "%s: %s\n\n", severityLabel(n.Severity), n.Title)
	if n.Body != "" {
		plain.WriteString(n.Body + "\n\n")
	}
	var fields []kv
	for _, k := range sortedFields(n) {
		fields = append(fields, kv{k, n.Fields[k]})
		fmt.Fprintf(&plain, "%s: %s\n", k, n.Fields[k])
	}
	if len(fields) > 0 {
		plain.WriteString("\n")
	}
	if link != "" {
		fmt.Fprintf(&plain, "Open in %s: %s\n\n", sender, link)
	}
	plain.WriteString("-- \n" + eventTitle(n.Event) + " · " + when + "\n")
	if manage != "" {
		plain.WriteString(manageLabel + ": " + manage + "\n")
	}

	var html bytes.Buffer
	err := emailHTML.Execute(&html, map[string]any{"Title": n.Title, "Body": n.Body, "Fields": fields, "Link": link, "Manage": manage, "ManageLabel": manageLabel,
		"Color": template.CSS(severityColor(cfg, n.Severity)), "Severity": severityLabel(n.Severity), "Event": eventTitle(n.Event), "When": when, "Sender": sender})
	if err != nil {
		return "", nil, err
	}

	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	for _, part := range []struct{ typ, body string }{{"text/plain; charset=utf-8", plain.String()}, {"text/html; charset=utf-8", html.String()}} {
		w, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {part.typ}, "Content-Transfer-Encoding": {"quoted-printable"}})
		if err != nil {
			return "", nil, err
		}
		qp := quotedprintable.NewWriter(w)
		if _, err := qp.Write([]byte(part.body)); err != nil {
			return "", nil, err
		}
		if err := qp.Close(); err != nil {
			return "", nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return "", nil, err
	}
	return "multipart/alternative; boundary=" + mw.Boundary(), out.Bytes(), nil
}
