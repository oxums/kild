// Package slack is chat/slack: one Slack app in one workspace as Kild's chat
// bot (D209). Slash commands and button presses arrive over HTTP at the
// app's Request URLs; Ingest checks the signing secret's HMAC before it
// parses anything, answers Slack's URL verification and SSL checks, and
// acknowledges the rest at once. Messages are Block Kit blocks with a plain
// text fallback. Every command is one of its own (D398): /kild-status,
// /kild-deploy and so on, with a prefix because Slack has a /status itself.
// Slack's commands have no typed options and no API to register them with a
// bot token, so Manifest writes them, with a description and a usage hint,
// for the admin to paste. The older single command (/kild status) still works.
//
// Sources (Slack developer docs, read 2026-12-20):
//   - https://docs.slack.dev/authentication/verifying-requests-from-slack (v0 signature, 5 minute window, constant-time compare)
//   - https://docs.slack.dev/interactivity/implementing-slash-commands (form fields, ssl_check, ack within 3 s, response_type)
//   - https://docs.slack.dev/interactivity/handling-user-interaction (block_actions payload, response_url: 5 uses in 30 minutes, replace_original)
//   - https://docs.slack.dev/reference/events/url_verification (the challenge)
//   - https://docs.slack.dev/reference/methods/chat.postMessage and chat.update (errors, text and block limits)
//   - https://docs.slack.dev/reference/methods/auth.test
//   - https://docs.slack.dev/reference/block-kit/blocks (50 blocks, header 150, section 3000, fields 10 x 2000, actions 25, context 10)
//   - https://docs.slack.dev/messaging/formatting-message-text (escape &, <, >; <url|label> links)
//   - https://docs.slack.dev/apis/web-api/rate-limits (429 and Retry-After)
//   - https://docs.slack.dev/reference/app-manifest and .../app-manifests/configuring-apps-with-app-manifests, read 2026-12-27
//     (50 slash commands; command 32 characters with its slash, description, usage_hint, url; settings.interactivity)
//   - https://slack.com/help/articles/201259356-Slash-commands-in-Slack (built in: /status, /remind and more)
package slack

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/plugins/chat/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "chat/slack"

// Slack's fixed limits (not preferences, so not config).
const (
	replyTTL     = 30 * time.Minute // a response_url works 5 times within 30 minutes
	maxBlocks    = 50
	sectionText  = 3000
	headerText   = 150
	fieldText    = 2000
	buttonText   = 75
	fallbackText = 3000
	maxPrefix    = 23 // a command has 32 characters with its slash, the longest name 8
	defaultBase  = "https://slack.com/api"
	reinstallFix = "reinstall the app (api.slack.com/apps › your app › Install App) and paste the new Bot User OAuth Token (xoxb-…) into the instance"
)

// transport carries every request; tests swap it for an emulator's TLS client.
var transport http.RoundTripper = http.DefaultTransport

// Config is the instance config.
type Config struct {
	BotToken      string `json:"botToken"`
	SigningSecret string `json:"signingSecret"`
	CommandName   string `json:"commandName"`
	// CommandPrefix: nil (left out, or from before D398) is kild-, "" is none.
	CommandPrefix *string `json:"commandPrefix"`
	APIBase       string  `json:"apiBase"`
	ResponseHosts string  `json:"responseHosts"`
	TimeoutMs     int     `json:"timeoutMs"`
	// Emoji: nil (left out) is the default, "" is none.
	EmojiInfo     *string `json:"emojiInfo"`
	EmojiSuccess  *string `json:"emojiSuccess"`
	EmojiWarning  *string `json:"emojiWarning"`
	EmojiCritical *string `json:"emojiCritical"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Slack",
  "properties": {
    "botToken": {"type": "string", "writeOnly": true, "x-secret": true, "pattern": "^xoxb-", "title": "Bot token", "x-action": "test",
      "description": "api.slack.com/apps › your app › OAuth & Permissions › Bot User OAuth Token (starts with xoxb-). The app needs the bot scopes commands and chat:write (chat:write.public to post in public channels without inviting it). Stored sealed, never shown again.",
      "x-ui": {"group": "App", "order": 1, "widget": "password"}},
    "signingSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Signing secret",
      "description": "api.slack.com/apps › your app › Basic Information › App Credentials › Signing Secret. Kild refuses every request it cannot verify with it.",
      "x-ui": {"group": "App", "order": 2, "widget": "password"}},
    "commandPrefix": {"type": "string", "default": "kild-", "maxLength": 24, "title": "Command prefix",
      "description": "Put before every command's name: kild- gives /kild-status, /kild-deploy and so on. Slack has a /status of its own, so without a prefix that one never reaches Kild; enter / for none. Up to 23 lower-case letters, digits, - or _. After a change, paste the app manifest from the setup guide in Settings › Chat into your app again.", "x-ui": {"group": "Commands", "order": 3}},
    "commandName": {"type": "string", "default": "/kild", "title": "Single command",
      "description": "An app set up before every command had its own name has one that takes the rest as text, such as /kild status api. It still works under this name.", "x-ui": {"group": "Commands", "order": 4, "advanced": true}},
    "emojiInfo": {"type": "string", "default": "ℹ️", "title": "Info emoji",
      "description": "Shown before the title of an info message (Slack blocks have no colour). Empty: none.", "x-ui": {"group": "Appearance", "order": 5}},
    "emojiSuccess": {"type": "string", "default": "✅", "title": "Success emoji", "x-ui": {"group": "Appearance", "order": 6}},
    "emojiWarning": {"type": "string", "default": "⚠️", "title": "Warning emoji", "x-ui": {"group": "Appearance", "order": 7}},
    "emojiCritical": {"type": "string", "default": "🔴", "title": "Critical emoji", "x-ui": {"group": "Appearance", "order": 8}},
    "apiBase": {"type": "string", "default": "https://slack.com/api", "pattern": "^https?://", "title": "API address",
      "description": "Only change it for a proxy in front of Slack's Web API.", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "widget": "url"}},
    "responseHosts": {"type": "string", "default": "hooks.slack.com", "title": "Response hosts",
      "description": "Comma-separated hosts a response_url may point at. Kild never answers a request whose response_url is elsewhere. GovSlack: add hooks.slack-gov.com.",
      "x-ui": {"group": "Advanced", "advanced": true, "order": 11}},
    "timeoutMs": {"type": "integer", "default": 15000, "minimum": 1000, "maximum": 120000, "title": "Request timeout",
      "description": "How long one call to Slack may take.", "x-ui": {"group": "Advanced", "advanced": true, "order": 12, "unit": "ms"}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Slack", Icon: "svgl:slack",
		Description: "Run Kild from Slack with /kild-status, /kild-deploy, /kild-logs and more, and get deploys, approvals and alerts in your channels.",
		Schema:      schema, New: build}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

type platform struct {
	secret  []byte
	command string // the older single command, with its slash
	prefix  string // before every command's name
	hosts   []string
	api     *kit.API // Web API, Authorization: Bearer xoxb-…
	hooks   *kit.API // response_urls: no credentials
	emoji   map[string]string
}

func build(raw json.RawMessage) (kit.Platform, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(c.BotToken)
	if !strings.HasPrefix(token, "xoxb-") {
		what := "no bot token"
		if token != "" {
			what = fmt.Sprintf("the bot token starts with %q, not xoxb-: it is not a Bot User OAuth Token", kit.Clip(token, 5))
		}
		return nil, fmt.Errorf("%s: copy the Bot User OAuth Token (xoxb-…) from api.slack.com/apps › your app › OAuth & Permissions and paste it here", what)
	}
	secret := strings.TrimSpace(c.SigningSecret)
	if secret == "" {
		return nil, errors.New("no signing secret: copy it from api.slack.com/apps › your app › Basic Information › App Credentials › Signing Secret and paste it here")
	}
	command := strings.TrimSpace(c.CommandName)
	if command == "" {
		command = "/kild"
	}
	if !strings.HasPrefix(command, "/") {
		command = "/" + command
	}
	prefix := "kild-"
	if c.CommandPrefix != nil {
		prefix = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(*c.CommandPrefix), "/"))
	}
	if len(prefix) > maxPrefix || strings.Trim(prefix, "abcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return nil, fmt.Errorf("the command prefix %q cannot start a Slack command's name: use up to %d lower-case letters, digits, - or _, such as kild-", *c.CommandPrefix, maxPrefix)
	}
	var hosts []string
	for h := range strings.SplitSeq(cmp.Or(c.ResponseHosts, "hooks.slack.com"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			hosts = append(hosts, h)
		}
	}
	base := strings.TrimRight(cmp.Or(strings.TrimSpace(c.APIBase), defaultBase), "/")
	if u, err := url.Parse(base); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("the API address %q is not an http(s) URL: leave it empty for %s", base, defaultBase)
	}
	client := &http.Client{Transport: transport, Timeout: time.Duration(cmp.Or(c.TimeoutMs, 15000)) * time.Millisecond}
	emoji := map[string]string{}
	for sev, v := range map[string]struct {
		set *string
		def string
	}{"info": {c.EmojiInfo, "ℹ️"}, "success": {c.EmojiSuccess, "✅"}, "warning": {c.EmojiWarning, "⚠️"}, "critical": {c.EmojiCritical, "🔴"}} {
		emoji[sev] = v.def
		if v.set != nil {
			emoji[sev] = strings.TrimSpace(*v.set)
		}
	}
	return &platform{secret: []byte(secret), command: command, prefix: prefix, hosts: hosts, emoji: emoji,
		api: &kit.API{Name: "Slack", Base: base, Client: client, Auth: func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+token)
		}},
		hooks: &kit.API{Name: "Slack", Base: base, Client: client}}, nil
}

func (p *platform) Caps() *chatv1.Capabilities {
	return &chatv1.Capabilities{Platform: "slack", MaxText: sectionText, MaxFields: 10, MaxButtons: 25, MaxActionId: 255,
		ReplyTtlMs: replyTTL.Milliseconds(), CommandPrefix: "/" + p.prefix,
		Scopes:              "Bot token scopes commands and chat:write (chat:write.public to post in public channels without inviting the bot)",
		InteractionsSetting: "api.slack.com/apps › your app › Interactivity & Shortcuts › Request URL, and the Request URL of every command under Slash Commands (all this URL)"}
}

// Manifest is the app manifest with every command, the scopes and the interactions URL.
func (p *platform) Manifest(interactionsURL string) string {
	type m = map[string]any
	var cmds []m
	for _, c := range kit.Commands {
		v := m{"command": "/" + p.prefix + c.Name, "description": c.Description, "url": interactionsURL, "should_escape": false}
		if u := c.Usage(); u != "" {
			v["usage_hint"] = u
		}
		cmds = append(cmds, v)
	}
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	_ = e.Encode(m{ // plain strings: cannot fail
		"display_information": m{"name": "Kild", "description": "Run Kild from Slack"},
		"features":            m{"bot_user": m{"display_name": "Kild"}, "slash_commands": cmds},
		"oauth_config":        m{"scopes": m{"bot": []string{"commands", "chat:write", "chat:write.public"}}},
		"settings":            m{"interactivity": m{"is_enabled": true, "request_url": interactionsURL}},
	})
	return strings.TrimSpace(b.String())
}

// ---- Ingest ----

// Sign is Slack's X-Slack-Signature of body sent at ts (Unix seconds).
func Sign(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("v0:" + ts + ":"))
	_, _ = mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// replyURL checks a response_url: https on one of the response hosts, so a
// forged request can never make Kild post somewhere else.
func (p *platform) replyURL(s string) error {
	u, err := url.Parse(s)
	if err == nil && u.Scheme == "https" && u.User == nil && (slices.Contains(p.hosts, strings.ToLower(u.Hostname())) || slices.Contains(p.hosts, strings.ToLower(u.Host))) {
		return nil
	}
	return fmt.Errorf("the response_url %q is not https on %s (Response hosts): a forged request, or Slack answers from another host (GovSlack: add hooks.slack-gov.com under Advanced › Response hosts)",
		kit.Clip(s, 120), strings.Join(p.hosts, ", "))
}

func (p *platform) Ingest(_ context.Context, r *chatv1.IngestRequest) *chatv1.IngestResponse {
	sig, ts := r.Headers["x-slack-signature"], r.Headers["x-slack-request-timestamp"]
	if sig == "" || ts == "" {
		return kit.Refuse("no X-Slack-Signature or X-Slack-Request-Timestamp header: not a request from Slack")
	}
	if !hmac.Equal([]byte(sig), []byte(Sign(string(p.secret), ts, r.Body))) {
		return kit.Refuse("the signature does not match the signing secret: a forged request, or the instance holds another app's secret (api.slack.com/apps › Basic Information › Signing Secret)")
	}
	if err := kit.Fresh(ts, r.NowUnixMs, r.WindowMs); err != nil {
		return kit.Refuse(err.Error())
	}
	if b := bytes.TrimSpace(r.Body); len(b) > 0 && b[0] == '{' {
		var v struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(b, &v) != nil || v.Type != "url_verification" || v.Challenge == "" {
			return kit.Bad("Kild takes slash commands and button presses, not Events API events: clear Event Subscriptions › Request URL, or point it elsewhere")
		}
		out, _ := json.Marshal(map[string]string{"challenge": v.Challenge})
		return kit.JSON(out)
	}
	form, err := url.ParseQuery(string(r.Body))
	if err != nil {
		return kit.Bad("the body is not a form: " + err.Error())
	}
	exp := time.UnixMilli(r.NowUnixMs).Add(replyTTL).UnixMilli()
	switch {
	case form.Get("ssl_check") == "1":
		return &chatv1.IngestResponse{Status: 200, ContentType: "text/plain; charset=utf-8"}
	case form.Get("payload") != "":
		return p.blockActions(form.Get("payload"), exp)
	case form.Get("command") != "":
		return p.slashCommand(form, r.PrivateCommands, exp)
	}
	return kit.Bad("the form is neither a slash command nor an interaction payload")
}

func (p *platform) slashCommand(f url.Values, private []string, exp int64) *chatv1.IngestResponse {
	text, typed := strings.TrimSpace(f.Get("text")), ""
	verb, own := strings.CutPrefix(strings.ToLower(f.Get("command")), "/"+p.prefix)
	switch {
	case own && kit.IsCommand(verb):
		text = strings.TrimSpace(verb + " " + text)
	case strings.EqualFold(f.Get("command"), p.command):
		typed = p.command + " "
	default:
		return kit.Bad(fmt.Sprintf("the command %s is not one of this instance's (/%sstatus, /%sdeploy and so on, or %s): fix its Command prefix, paste the app manifest from Settings › Chat into the app again, or point %s's Request URL at its own instance",
			f.Get("command"), p.prefix, p.prefix, p.command, f.Get("command")))
	}
	if f.Get("trigger_id") == "" {
		return kit.Bad("the slash command has no trigger_id")
	}
	if err := p.replyURL(f.Get("response_url")); err != nil {
		return kit.Bad(err.Error())
	}
	first, _, _ := strings.Cut(text, " ")
	in := &chatv1.Interaction{Id: f.Get("trigger_id"), Kind: "command", UserId: f.Get("user_id"), UserName: f.Get("user_name"),
		TeamId: f.Get("team_id"), TeamName: f.Get("team_domain"), ChannelId: f.Get("channel_id"), ChannelName: f.Get("channel_name"),
		Text: text, ReplyToken: f.Get("response_url"), ReplyExpiresUnixMs: exp, CommandPrefix: typed, Private: slices.Contains(private, strings.ToLower(first))}
	res := kit.JSON([]byte(`{"response_type":"in_channel"}`))
	if in.Private {
		res = kit.JSON([]byte(`{"response_type":"ephemeral"}`))
	}
	res.Interaction = in
	return res
}

type who struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Domain   string `json:"domain"`
}

func (p *platform) blockActions(raw string, exp int64) *chatv1.IngestResponse {
	var q struct {
		Type      string `json:"type"`
		User      who    `json:"user"`
		Team      who    `json:"team"`
		Channel   who    `json:"channel"`
		Container struct {
			MessageTs string `json:"message_ts"`
			ChannelID string `json:"channel_id"`
		} `json:"container"`
		Message struct {
			Ts string `json:"ts"`
		} `json:"message"`
		Actions []struct {
			ActionID string `json:"action_id"`
			ActionTs string `json:"action_ts"`
		} `json:"actions"`
		ResponseURL string `json:"response_url"`
		TriggerID   string `json:"trigger_id"`
	}
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		return kit.Bad("the interaction payload is not JSON: " + err.Error())
	}
	if q.Type != "block_actions" || len(q.Actions) == 0 || q.Actions[0].ActionID == "" {
		return kit.Bad(fmt.Sprintf("interaction %q is not a button press Kild handles (it takes block_actions)", q.Type))
	}
	if err := p.replyURL(q.ResponseURL); err != nil {
		return kit.Bad(err.Error())
	}
	id := cmp.Or(q.TriggerID, q.Actions[0].ActionTs+"."+q.User.ID)
	res := &chatv1.IngestResponse{Status: 200, ContentType: "text/plain; charset=utf-8"}
	res.Interaction = &chatv1.Interaction{Id: id, Kind: "button", UserId: q.User.ID, UserName: cmp.Or(q.User.Name, q.User.Username),
		TeamId: q.Team.ID, TeamName: q.Team.Domain, ChannelId: cmp.Or(q.Channel.ID, q.Container.ChannelID), ChannelName: q.Channel.Name,
		ActionId: q.Actions[0].ActionID, MessageId: cmp.Or(q.Container.MessageTs, q.Message.Ts), ReplyToken: q.ResponseURL, ReplyExpiresUnixMs: exp}
	return res
}

// ---- rendering ----

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// chunks escapes s for mrkdwn and splits it into pieces of at most n
// characters each, never inside an entity, preferring a line break in the
// second half of a piece.
func chunks(s string, n int) []string {
	var out []string
	var cur []string // escaped runes
	size := 0
	for _, r := range s {
		e := escaper.Replace(string(r))
		k := utf8.RuneCountInString(e)
		if size+k > n && len(cur) > 0 {
			cut := len(cur)
			for i := len(cur) - 1; i > len(cur)/2; i-- {
				if cur[i] == "\n" {
					cut = i
					break
				}
			}
			out = append(out, strings.Join(cur[:cut], ""))
			cur = slices.Delete(cur, 0, min(cut+1, len(cur))) // the line break itself is dropped
			size = 0
			for _, x := range cur {
				size += utf8.RuneCountInString(x)
			}
		}
		cur = append(cur, e)
		size += k
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, ""))
	}
	return out
}

// fit escapes s and cuts it to n characters, ending in kit.Cut when it cut.
func fit(s string, n int) string {
	if whole := chunks(s, n); len(whole) <= 1 {
		return strings.Join(whole, "")
	}
	return chunks(s, n-1)[0] + kit.Cut
}

type text struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji bool   `json:"emoji,omitempty"`
}

func plain(s string) *text { return &text{Type: "plain_text", Text: s, Emoji: true} }

// format: mrkdwn has its own marks. https://docs.slack.dev/messaging/formatting-message-text
var format = kit.Format{Escape: escaper.Replace, EscapeCode: escaper.Replace, Bold: "*", Italic: "_", Strike: "~", Bullet: "• "}

func mrkdwn(s string) *text { return &text{Type: "mrkdwn", Text: s} }

type element struct {
	Type     string `json:"type"`
	Text     *text  `json:"text,omitempty"`
	ActionID string `json:"action_id,omitempty"`
	Value    string `json:"value,omitempty"`
	Style    string `json:"style,omitempty"`
}

type block struct {
	Type     string  `json:"type"`
	Text     *text   `json:"text,omitempty"`
	Fields   []*text `json:"fields,omitempty"`
	Elements []any   `json:"elements,omitempty"`
}

type message struct {
	Channel         string  `json:"channel,omitempty"`
	Ts              string  `json:"ts,omitempty"`
	Text            string  `json:"text"`
	Blocks          []block `json:"blocks"`
	UnfurlLinks     *bool   `json:"unfurl_links,omitempty"`
	ResponseType    string  `json:"response_type,omitempty"`
	ReplaceOriginal *bool   `json:"replace_original,omitempty"`
}

func (p *platform) render(m *chatv1.Message) *message {
	emoji := strings.TrimSpace(p.emoji[m.Severity])
	body := m.Text
	if m.Code {
		body = strings.ReplaceAll(body, "```", "``\u200b`")
	}
	var head []block
	if m.Title != "" {
		head = append(head, block{Type: "header", Text: plain(kit.Clip(strings.TrimSpace(emoji+" "+m.Title), headerText))})
	} else if emoji != "" && body != "" && !m.Code {
		body = emoji + " " + body
	}
	var tail []block
	var fields []*text
	for _, f := range m.Fields {
		if f.Name == "" && f.Value == "" {
			continue
		}
		fields = append(fields, mrkdwn(strings.TrimSpace("*"+fit(f.Name, 300)+"*\n"+fit(f.Value, fieldText-310))))
	}
	if len(fields) > 0 {
		tail = append(tail, block{Type: "section", Fields: fields})
	}
	var buttons []any
	seen := map[string]bool{}
	for _, b := range m.Buttons {
		if b.ActionId == "" || seen[b.ActionId] {
			continue // action_id must be set and unique within a message
		}
		seen[b.ActionId] = true
		e := element{Type: "button", Text: plain(kit.Clip(cmp.Or(b.Label, b.ActionId), buttonText)), ActionID: b.ActionId, Value: b.ActionId}
		if b.Style == "primary" || b.Style == "danger" {
			e.Style = b.Style
		}
		buttons = append(buttons, e)
	}
	if len(buttons) > 0 {
		tail = append(tail, block{Type: "actions", Elements: buttons})
	}
	var notes []any
	if m.Footer != "" {
		notes = append(notes, mrkdwn(fit(m.Footer, sectionText)))
	}
	if m.Link != "" {
		u := strings.NewReplacer("&", "&amp;", "<", "%3C", ">", "%3E", "|", "%7C").Replace(m.Link)
		label := strings.ReplaceAll(fit(cmp.Or(m.LinkLabel, "Open in Kild"), 200), "|", "¦")
		notes = append(notes, mrkdwn("<"+u+"|"+label+">"))
	}
	if len(notes) > 0 {
		tail = append(tail, block{Type: "context", Elements: notes})
	}
	blocks := head
	if body != "" {
		room := maxBlocks - len(head) - len(tail)
		limit := sectionText
		if m.Code {
			limit -= len("``````")
		}
		parts := []string{}
		if m.Markdown {
			if t := kit.Markdown(body, limit, format); t != "" { // Slack refuses an empty section
				parts = append(parts, t)
			}
		} else {
			parts = chunks(body, limit)
		}
		if len(parts) > room {
			parts = parts[:room] // unreachable while max_text is 3000; guards Slack's 50 blocks
		}
		for _, s := range parts {
			if m.Code {
				s = "```" + s + "```"
			}
			blocks = append(blocks, block{Type: "section", Text: mrkdwn(s)})
		}
	}
	blocks = append(blocks, tail...)
	fallback := strings.TrimSpace(strings.TrimSpace(emoji+" "+m.Title) + "\n" + m.Text)
	if m.Title == "" {
		fallback = strings.TrimSpace(m.Text)
	}
	if m.Markdown {
		fallback = kit.Markdown(fallback, fallbackText, format)
	} else {
		fallback = fit(fallback, fallbackText)
	}
	return &message{Text: cmp.Or(fallback, "Kild"), Blocks: blocks}
}

// ---- Web API ----

type answer struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error"`
	Needed string `json:"needed"`
	Ts     string `json:"ts"`
	User   string `json:"user"`
	Team   string `json:"team"`
}

// call posts one Web API method and turns a refusal into an error that
// says what, why and the fix.
func (p *platform) call(ctx context.Context, method, channel string, in any) (*answer, error) {
	a, err := p.api.Do(ctx, http.MethodPost, "/"+method, in)
	if err != nil {
		return nil, err
	}
	switch {
	case a.Status == http.StatusTooManyRequests:
		return nil, kit.RateLimited("Slack", a.RetryAfter())
	case a.Status >= 500:
		return nil, kit.Errorf(connect.CodeUnavailable, "Slack had a problem (HTTP %d on %s): Kild retries by itself; see https://slack-status.com", a.Status, method)
	}
	var r answer
	if err := json.Unmarshal(a.Body, &r); err != nil {
		return nil, kit.Errorf(connect.CodeUnknown, "Slack's answer to %s was not JSON (HTTP %d, %q): check the API address under Advanced, or leave it empty", method, a.Status, kit.Clip(string(a.Body), 200))
	}
	if r.OK {
		return &r, nil
	}
	where := ""
	if channel != "" {
		where = " in channel " + channel
	}
	switch r.Error {
	case "invalid_auth", "account_inactive", "token_revoked", "not_authed", "token_expired":
		return nil, kit.Errorf(connect.CodeUnauthenticated, "Slack refused the bot token (%s): %s", r.Error, reinstallFix)
	case "not_in_channel":
		return nil, kit.Errorf(connect.CodePermissionDenied, "the bot is not a member of channel %s (not_in_channel): invite the bot with /invite @yourbot in that channel, or add the chat:write.public scope and reinstall the app", channel)
	case "channel_not_found":
		return nil, kit.Errorf(connect.CodeNotFound, "Slack has no channel %s the bot can see (channel_not_found): check the channel id (channel details › About, at the bottom); for a private channel invite the bot with /invite @yourbot", channel)
	case "is_archived":
		return nil, kit.Errorf(connect.CodePermissionDenied, "channel %s is archived (is_archived): unarchive it, or pick another channel in the project's chat subscriptions", channel)
	case "is_inactive":
		return nil, kit.Errorf(connect.CodePermissionDenied, "channel %s is archived or inactive (is_inactive): unarchive it, or pick another channel in the project's chat subscriptions", channel)
	case "missing_scope":
		return nil, kit.Errorf(connect.CodePermissionDenied, "the app lacks the scope %s (missing_scope)%s: add it under api.slack.com/apps › your app › OAuth & Permissions › Bot Token Scopes, then reinstall the app and paste the new token", cmp.Or(r.Needed, "named in Slack's docs for "+method), where)
	case "message_not_found", "cant_update_message":
		return nil, kit.Errorf(connect.CodeNotFound, "the message%s can no longer be edited (%s): someone deleted it or it is not the bot's; Kild posts a new one", where, r.Error)
	case "ratelimited":
		return nil, kit.RateLimited("Slack", a.RetryAfter())
	}
	return nil, kit.Errorf(connect.CodeUnknown, "Slack refused %s%s (%s): see https://docs.slack.dev/reference/methods/%s for what it means", method, where, r.Error, method)
}

func (p *platform) Send(ctx context.Context, channel string, m *chatv1.Message) (string, error) {
	body := p.render(m)
	body.Channel = channel
	body.UnfurlLinks = new(bool)
	r, err := p.call(ctx, "chat.postMessage", channel, body)
	if err != nil {
		return "", err
	}
	if r.Ts == "" {
		return "", kit.Errorf(connect.CodeUnknown, "Slack took the message but gave no ts: check the API address under Advanced, or leave it empty")
	}
	return r.Ts, nil
}

func (p *platform) Update(ctx context.Context, channel, id string, m *chatv1.Message) error {
	body := p.render(m)
	body.Channel, body.Ts = channel, id
	_, err := p.call(ctx, "chat.update", channel, body)
	return err
}

func (p *platform) Respond(ctx context.Context, token string, m *chatv1.Message, private, replace bool) error {
	if err := p.replyURL(token); err != nil {
		return kit.Errorf(connect.CodeInvalidArgument, "%v", err)
	}
	body := p.render(m)
	body.ResponseType = "in_channel"
	if private {
		body.ResponseType = "ephemeral"
	}
	body.ReplaceOriginal = &replace
	a, err := p.hooks.Do(ctx, http.MethodPost, token, body)
	if err != nil {
		return err
	}
	said := strings.TrimSpace(string(a.Body))
	switch {
	case a.Status == http.StatusNotFound || a.Status == http.StatusGone || strings.Contains(said, "expired_url") || strings.Contains(said, "used_url"):
		return kit.Errorf(connect.CodeFailedPrecondition, "the reply token expired (Slack: %s; a response_url works 5 times within %s): Kild posts the answer in the channel instead", cmp.Or(kit.Clip(said, 100), http.StatusText(a.Status)), replyTTL)
	case a.Status == http.StatusTooManyRequests:
		return kit.RateLimited("Slack", a.RetryAfter())
	case a.Status >= 500:
		return kit.Errorf(connect.CodeUnavailable, "Slack had a problem answering through the response_url (HTTP %d): Kild retries by itself; see https://slack-status.com", a.Status)
	case a.Status >= 300 || strings.Contains(said, `"ok":false`):
		return kit.Errorf(connect.CodeUnknown, "Slack refused the answer (HTTP %d, %q): see https://docs.slack.dev/interactivity/handling-user-interaction", a.Status, kit.Clip(said, 300))
	}
	return nil
}

// ---- Validate ----

func (p *platform) Validate(ctx context.Context, _ string) *chatv1.ValidateResponse {
	r, err := p.call(ctx, "auth.test", "", nil)
	if err != nil {
		if ce := new(connect.Error); errors.As(err, &ce) {
			return &chatv1.ValidateResponse{Message: ce.Message()}
		}
		return &chatv1.ValidateResponse{Message: err.Error()}
	}
	return &chatv1.ValidateResponse{Ok: true, BotName: r.User, TeamName: r.Team, Message: fmt.Sprintf(
		"Connected as @%s in %s. Its commands are /%sstatus, /%sdeploy, /%slogs and more; if Slack does not offer them, paste the app manifest from the setup guide into your app.", r.User, r.Team, p.prefix, p.prefix, p.prefix)}
}
