// Package discord is chat/discord: one Discord application as Kild's chat
// bot (D209). Interactions arrive over HTTP at the application's
// Interactions Endpoint URL; Ingest checks the Ed25519 signature before it
// parses anything, answers PINGs, and acknowledges commands and button
// presses with a deferred response. Messages are one embed plus rows of
// buttons, and never ping anyone. Every command is one of its own with typed
// options (D398), some with suggestions while someone types.
//
// Sources (Discord developer docs, read 2026-12-20):
//   - https://discord.com/developers/docs/interactions/overview (signature check, PING, 401 on a bad signature)
//   - https://discord.com/developers/docs/interactions/receiving-and-responding (callback types 1, 5, 6; flags 64; the 15 minute token; @original and follow-ups)
//   - https://discord.com/developers/docs/interactions/application-commands (bulk overwrite, option type 3, name rules)
//   - https://docs.discord.com/developers/interactions/application-commands and .../receiving-and-responding, read 2026-12-27
//     (100 global commands of 25 options, names 1 to 32 and descriptions 1 to 100 characters, required options first, min_value,
//     autocomplete: type 4 in, type 8 out with at most 25 choices of 100 characters within 3 s; the bulk overwrite drops commands not in it)
//   - https://discord.com/developers/docs/resources/message (embed limits, allowed_mentions)
//   - https://discord.com/developers/docs/components/reference (action rows, buttons, custom_id)
//   - https://discord.com/developers/docs/topics/opcodes-and-status-codes (JSON error codes)
//   - https://discord.com/developers/docs/topics/rate-limits (429, retry_after)
//   - https://discord.com/developers/docs/reference (User-Agent: DiscordBot ($url, $versionNumber))
package discord

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/plugins/chat/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "chat/discord"

// Discord's fixed limits (not preferences, so not config).
const (
	replyTTL      = 15 * time.Minute // an interaction token works for 15 minutes
	embedTotal    = 6000
	embedTitle    = 256
	embedText     = 4096
	fieldName     = 256
	fieldValue    = 1024
	footerText    = 2048
	buttonLabel   = 80
	buttonsPerRow = 5
	maxRows       = 5
	flagEphemeral = 64
	codeMissing   = 50001 // Missing Access
	codeNoPerm    = 50013 // Missing Permissions
	codeNoChannel = 10003 // Unknown Channel
	codeNoMessage = 10008 // Unknown Message
	codeNoWebhook = 10015 // Unknown Webhook
	codeBadToken  = 50027 // Invalid Webhook Token
	defaultBase   = "https://discord.com/api/v10"
	userAgent     = "DiscordBot (https://github.com/oxums/kild, 1.0)"
	setupScopes   = "OAuth2 scopes bot and applications.commands; bot permissions View Channel, Send Messages, Embed Links"
	maxPrefix     = 24 // leaves room for the longest command
	maxChoices    = 25
	choiceText    = 100 // a choice's name and value
	noChoices     = `{"type":8,"data":{"choices":[]}}`
)

// Config is the instance config.
type Config struct {
	ApplicationID string `json:"applicationId"`
	PublicKey     string `json:"publicKey"`
	BotToken      string `json:"botToken"`
	CommandPrefix string `json:"commandPrefix"` // configs from before D398 have a commandName: ignored
	APIBase       string `json:"apiBase"`
	TimeoutMs     int    `json:"timeoutMs"`
	ColorInfo     string `json:"colorInfo"`
	ColorSuccess  string `json:"colorSuccess"`
	ColorWarning  string `json:"colorWarning"`
	ColorCritical string `json:"colorCritical"`
}

var schema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Discord",
  "properties": {
    "applicationId": {"type": "string", "pattern": "^[0-9]{15,22}$", "title": "Application ID",
      "description": "Developer Portal › your application › General Information › Application ID.", "x-ui": {"group": "Application", "order": 1}},
    "publicKey": {"type": "string", "pattern": "^[0-9a-fA-F]{64}$", "title": "Public key",
      "description": "Developer Portal › your application › General Information › Public Key (64 hex characters). Kild refuses every interaction it cannot verify with it.", "x-ui": {"group": "Application", "order": 2}},
    "botToken": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Bot token", "x-action": "test",
      "description": "Developer Portal › your application › Bot › Reset Token. Invite the bot with the scopes bot and applications.commands and the permissions View Channel, Send Messages and Embed Links. Stored sealed, never shown again.",
      "x-ui": {"group": "Application", "order": 3, "widget": "password"}},
    "commandPrefix": {"type": "string", "default": "", "maxLength": 25, "title": "Command prefix",
      "description": "Put before every command's name. Empty: /status, /deploy, /logs and so on. Set it (kild- gives /kild-status) when another bot in your server has commands with the same names. Up to 24 lower-case letters, digits, - or _. Registered when the instance is tested or saved.", "x-ui": {"group": "Commands", "order": 4}},
    "colorInfo": {"type": "string", "default": "#0A84FF", "pattern": "^#[0-9a-fA-F]{6}$", "format": "color", "title": "Info colour",
      "description": "The bar beside an info message.", "x-ui": {"group": "Appearance", "order": 5}},
    "colorSuccess": {"type": "string", "default": "#30D158", "pattern": "^#[0-9a-fA-F]{6}$", "format": "color", "title": "Success colour", "x-ui": {"group": "Appearance", "order": 6}},
    "colorWarning": {"type": "string", "default": "#FF9F0A", "pattern": "^#[0-9a-fA-F]{6}$", "format": "color", "title": "Warning colour", "x-ui": {"group": "Appearance", "order": 7}},
    "colorCritical": {"type": "string", "default": "#FF453A", "pattern": "^#[0-9a-fA-F]{6}$", "format": "color", "title": "Critical colour", "x-ui": {"group": "Appearance", "order": 8}},
    "apiBase": {"type": "string", "default": "https://discord.com/api/v10", "pattern": "^https?://", "title": "API address",
      "description": "Only change it for a proxy in front of Discord's API.", "x-ui": {"group": "Advanced", "advanced": true, "order": 10, "widget": "url"}},
    "timeoutMs": {"type": "integer", "default": 15000, "minimum": 1000, "maximum": 120000, "title": "Request timeout",
      "description": "How long one call to Discord may take.", "x-ui": {"group": "Advanced", "advanced": true, "order": 11, "unit": "ms"}}
  }
}`)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Discord", Icon: "svgl:discord",
		Description: "Run Kild from Discord with /status, /deploy, /logs and more, and get deploys, approvals and alerts in your channels.",
		Schema:      schema, New: build}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

type platform struct {
	app    string
	prefix string // before every command's name
	key    ed25519.PublicKey
	bot    *kit.API // Authorization: Bot <token>
	hook   *kit.API // interaction webhooks: the token is in the path
	colors map[string]int
}

func build(raw json.RawMessage) (kit.Platform, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return nil, err
	}
	app := strings.TrimSpace(c.ApplicationID)
	if _, err := strconv.ParseUint(app, 10, 64); err != nil {
		return nil, fmt.Errorf("the application id %q is not a Discord id: copy the number from Developer Portal › your application › General Information › Application ID", app)
	}
	key, err := hex.DecodeString(strings.TrimSpace(c.PublicKey))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("the public key is not 64 hex characters: copy it from Developer Portal › your application › General Information › Public Key")
	}
	token := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(c.BotToken), "Bot "))
	if token == "" {
		return nil, errors.New("no bot token: make one in Developer Portal › your application › Bot › Reset Token and paste it here")
	}
	prefix, err := commandPrefix(c.CommandPrefix)
	if err != nil {
		return nil, err
	}
	colors := map[string]int{}
	for sev, v := range map[string][2]string{"info": {c.ColorInfo, "#0A84FF"}, "success": {c.ColorSuccess, "#30D158"},
		"warning": {c.ColorWarning, "#FF9F0A"}, "critical": {c.ColorCritical, "#FF453A"}} {
		s := cmp.Or(strings.TrimSpace(v[0]), v[1])
		n, err := strconv.ParseUint(strings.TrimPrefix(s, "#"), 16, 32)
		if err != nil || len(s) != 7 || s[0] != '#' {
			return nil, fmt.Errorf("the %s colour %q is not a colour like #0A84FF: fix it under Appearance", sev, s)
		}
		colors[sev] = int(n)
	}
	base := strings.TrimRight(cmp.Or(strings.TrimSpace(c.APIBase), defaultBase), "/")
	if u, err := url.Parse(base); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("the API address %q is not an http(s) URL: leave it empty for %s", base, defaultBase)
	}
	client := &http.Client{Timeout: time.Duration(cmp.Or(c.TimeoutMs, 15000)) * time.Millisecond}
	ua := func(r *http.Request) { r.Header.Set("User-Agent", userAgent) }
	return &platform{app: app, prefix: prefix, key: ed25519.PublicKey(key), colors: colors,
		bot: &kit.API{Name: "Discord", Base: base, Client: client, Auth: func(r *http.Request) {
			ua(r)
			r.Header.Set("Authorization", "Bot "+token)
		}},
		hook: &kit.API{Name: "Discord", Base: base, Client: client, Auth: ua}}, nil
}

// commandPrefix applies Discord's CHAT_INPUT name rule (1 to 32 lower-case
// letters, digits, - or _) to what goes before every command's name.
func commandPrefix(s string) (string, error) {
	prefix := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "/"))
	ok := utf8.RuneCountInString(prefix) <= maxPrefix
	for _, r := range prefix {
		ok = ok && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_')
	}
	if !ok {
		return "", fmt.Errorf("the command prefix %q cannot start a Discord command's name: use up to %d lower-case letters, digits, - or _, such as kild-, or leave it empty", s, maxPrefix)
	}
	return prefix, nil
}

func (p *platform) Caps() *chatv1.Capabilities {
	return &chatv1.Capabilities{Platform: "discord", MaxText: embedText, MaxFields: 25, MaxButtons: buttonsPerRow * maxRows, MaxActionId: 100,
		ReplyTtlMs: replyTTL.Milliseconds(), Scopes: setupScopes, CommandPrefix: "/" + p.prefix,
		InteractionsSetting: "Developer Portal › your application › General Information › Interactions Endpoint URL"}
}

// ---- Ingest ----

type user struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name"`
}

type interaction struct {
	ID   string `json:"id"`
	Type int    `json:"type"`
	Data struct {
		Name    string `json:"name"`
		Options []struct {
			Name    string `json:"name"`
			Type    int    `json:"type"`
			Value   any    `json:"value"`
			Focused bool   `json:"focused"`
		} `json:"options"`
		CustomID string `json:"custom_id"`
	} `json:"data"`
	GuildID   string `json:"guild_id"`
	ChannelID string `json:"channel_id"`
	Channel   struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"channel"`
	Member struct {
		User *user `json:"user"`
	} `json:"member"`
	User    *user  `json:"user"`
	Token   string `json:"token"`
	Message struct {
		ID string `json:"id"`
	} `json:"message"`
}

func (p *platform) Ingest(_ context.Context, r *chatv1.IngestRequest) *chatv1.IngestResponse {
	sigHex, ts := r.Headers["x-signature-ed25519"], r.Headers["x-signature-timestamp"]
	if sigHex == "" || ts == "" {
		return kit.Refuse("no X-Signature-Ed25519 or X-Signature-Timestamp header: not a request from Discord")
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return kit.Refuse("the X-Signature-Ed25519 header is not a hex Ed25519 signature")
	}
	if !ed25519.Verify(p.key, append([]byte(ts), r.Body...), sig) {
		return kit.Refuse("the signature does not match the application's public key: a forged request, or the instance holds another application's key (Developer Portal › General Information › Public Key)")
	}
	if err := kit.Fresh(ts, r.NowUnixMs, r.WindowMs); err != nil {
		return kit.Refuse(err.Error())
	}
	var q interaction
	if err := json.Unmarshal(r.Body, &q); err != nil {
		return kit.Bad("the interaction is not JSON: " + err.Error())
	}
	if q.Type == 1 {
		return kit.JSON([]byte(`{"type":1}`))
	}
	if q.ID == "" || q.Token == "" {
		return kit.Bad("the interaction has no id or token")
	}
	u := q.User
	if q.Member.User != nil {
		u = q.Member.User
	}
	if u == nil {
		u = &user{}
	}
	in := &chatv1.Interaction{Id: q.ID, UserId: u.ID, UserName: cmp.Or(u.GlobalName, u.Username), TeamId: q.GuildID,
		ChannelId: cmp.Or(q.ChannelID, q.Channel.ID), ChannelName: q.Channel.Name, ReplyToken: q.Token,
		ReplyExpiresUnixMs: time.UnixMilli(r.NowUnixMs).Add(replyTTL).UnixMilli()}
	var ack []byte
	switch q.Type {
	case 2, 4:
		verb, ok := strings.CutPrefix(strings.ToLower(q.Data.Name), p.prefix)
		if !ok || !kit.IsCommand(verb) {
			if q.Type == 4 {
				return kit.JSON([]byte(noChoices))
			}
			return kit.JSON(p.gone(q.Data.Name))
		}
		in.Kind, in.Text, in.Fields = "command", verb, map[string]string{}
		for _, o := range q.Data.Options {
			switch v := o.Value.(type) {
			case string:
				in.Fields[o.Name] = strings.TrimSpace(v)
			case float64:
				in.Fields[o.Name] = strconv.FormatFloat(v, 'f', -1, 64)
			}
			if o.Focused {
				in.Focus = o.Name
			}
		}
		if q.Type == 4 {
			in.Kind = "suggest"
			ack = []byte(noChoices)
			break
		}
		in.Private = slices.Contains(r.PrivateCommands, verb)
		ack = []byte(`{"type":5}`)
		if in.Private {
			ack = []byte(`{"type":5,"data":{"flags":64}}`)
		}
	case 3:
		if q.Data.CustomID == "" {
			return kit.Bad("the component interaction has no custom_id")
		}
		in.Kind, in.ActionId, in.MessageId = "button", q.Data.CustomID, q.Message.ID
		ack = []byte(`{"type":6}`)
	default:
		return kit.Bad(fmt.Sprintf("interaction type %d is not one Kild handles (it takes commands and button presses)", q.Type))
	}
	res := kit.JSON(ack)
	res.Interaction = in
	return res
}

// gone answers a command Kild no longer has, only to the person who ran it:
// Discord apps keep showing the old /kild until they are restarted.
func (p *platform) gone(name string) []byte {
	c := "/" + p.prefix
	b, _ := json.Marshal(map[string]any{"type": 4, "data": map[string]any{"flags": flagEphemeral, "allowed_mentions": mentions{Parse: []string{}},
		"content": fmt.Sprintf("/%s is no longer a command. Each of Kild's commands has its own name now: %sstatus, %sdeploy, %slogs and more; %shelp lists them.\n"+
			"If they do not show when you type /, restart Discord. Still not there? A Kild admin opens Settings › Chat in Kild and presses Test on this bot, which registers them; then restart Discord again.",
			name, c, c, c, c)}})
	return b
}

// Choices is the answer to an autocomplete interaction (type 8).
func (p *platform) Choices(list []*chatv1.Choice) (string, []byte) {
	type choice struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	out := []choice{}
	for _, c := range list {
		if len(out) == maxChoices {
			break
		}
		if c.Name == "" || c.Value == "" || runes(c.Value) > choiceText {
			continue // Discord refuses the whole answer for one of these
		}
		out = append(out, choice{kit.Clip(c.Name, choiceText), c.Value})
	}
	b, _ := json.Marshal(map[string]any{"type": 8, "data": map[string]any{"choices": out}})
	return "application/json", b
}

// ---- rendering ----

type embedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

type embedFooter struct {
	Text string `json:"text"`
}

type embed struct {
	Title       string       `json:"title,omitempty"`
	Description string       `json:"description,omitempty"`
	URL         string       `json:"url,omitempty"`
	Color       int          `json:"color,omitempty"`
	Fields      []embedField `json:"fields,omitempty"`
	Footer      *embedFooter `json:"footer,omitempty"`
}

type button struct {
	Type     int    `json:"type"`
	Style    int    `json:"style"`
	Label    string `json:"label"`
	CustomID string `json:"custom_id"`
}

type row struct {
	Type       int      `json:"type"`
	Components []button `json:"components"`
}

type mentions struct {
	Parse []string `json:"parse"`
}

type message struct {
	Content         string   `json:"content"` // always sent empty, so an Update clears any old content
	Embeds          []embed  `json:"embeds"`
	Components      []row    `json:"components"`
	AllowedMentions mentions `json:"allowed_mentions"`
	Flags           int      `json:"flags,omitempty"`
}

func runes(s string) int { return utf8.RuneCountInString(s) }

// clip is kit.Clip that also cuts to nothing when no room is left.
func clip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	return kit.Clip(s, n)
}

// escaper: the text of a message is plain (chat.proto), Discord reads Markdown.
// The message of an error in a log is written by strangers and must not become
// a link with another name on it. Not the underscore: it is in addresses.
var escaper = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "*", `\*`, "~", `\~`, "`", "\\`", "|", `\|`, "<", `\<`, "\n#", "\n\\#", "\n>", "\n\\>")

func plain(s string) string { return escaper.Replace("\n" + s)[1:] } // a # that begins the text begins a line too

var format = kit.Format{Escape: plain, Bold: "**", Italic: "*", Strike: "~~", Bullet: "- "}

func (p *platform) render(m *chatv1.Message) *message {
	e := embed{Title: clip(plain(m.Title), embedTitle), URL: m.Link, Color: p.colors[m.Severity]}
	if e.URL != "" && e.Title == "" {
		e.Title = clip(cmp.Or(m.LinkLabel, "Open in Kild"), embedTitle) // an embed's url only shows on its title
	}
	left := embedTotal - runes(e.Title)
	room := min(embedText, left)
	if m.Code && m.Text != "" {
		const fence = len("```\n\n```")
		if room > fence {
			e.Description = "```\n" + clip(strings.ReplaceAll(m.Text, "```", "``\u200b`"), room-fence) + "\n```"
		}
	} else if m.Markdown {
		e.Description = kit.Markdown(m.Text, room, format)
	} else {
		e.Description = clip(plain(m.Text), room)
	}
	left -= runes(e.Description)
	for _, f := range m.Fields {
		name, value := clip(cmp.Or(plain(f.Name), "\u200b"), fieldName), clip(cmp.Or(plain(f.Value), "\u200b"), fieldValue)
		if runes(name)+runes(value) > left {
			break
		}
		left -= runes(name) + runes(value)
		e.Fields = append(e.Fields, embedField{Name: name, Value: value, Inline: true})
	}
	if t := clip(m.Footer, min(footerText, left)); t != "" {
		e.Footer = &embedFooter{Text: t}
	}
	if e.Title == "" && e.Description == "" && len(e.Fields) == 0 && e.Footer == nil {
		e.Description = "\u200b" // Discord refuses an empty embed
	}
	out := &message{Embeds: []embed{e}, Components: []row{}, AllowedMentions: mentions{Parse: []string{}}}
	seen := map[string]bool{}
	for _, b := range m.Buttons {
		last := len(out.Components) - 1
		if b.ActionId == "" || seen[b.ActionId] || (last == maxRows-1 && len(out.Components[last].Components) == buttonsPerRow) {
			continue // custom_id must be set and unique within a message
		}
		seen[b.ActionId] = true
		if last < 0 || len(out.Components[last].Components) == buttonsPerRow {
			out.Components = append(out.Components, row{Type: 1})
			last++
		}
		style := 2
		switch b.Style {
		case "primary":
			style = 1
		case "danger":
			style = 4
		}
		out.Components[last].Components = append(out.Components[last].Components,
			button{Type: 2, Style: style, Label: clip(cmp.Or(b.Label, b.ActionId), buttonLabel), CustomID: b.ActionId})
	}
	return out
}

// ---- Send, Update, Respond ----

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// fail turns a Discord answer into an error that says what, why and the fix.
func fail(a *kit.Answer, channel, msgID string) error {
	if a.Status < 300 {
		return nil
	}
	var e apiError
	_ = json.Unmarshal(a.Body, &e) // a non-JSON body leaves the code at 0
	said := fmt.Sprintf("HTTP %d", a.Status)
	if e.Message != "" {
		said = fmt.Sprintf("%s, code %d", e.Message, e.Code)
	}
	switch {
	case a.Status == http.StatusTooManyRequests:
		return kit.RateLimited("Discord", a.RetryAfter())
	case a.Status == http.StatusUnauthorized:
		return kit.Errorf(connect.CodeUnauthenticated, "the bot token was refused (%s): reset it in the Developer Portal › your application › Bot and paste it into the instance", said)
	case e.Code == codeMissing:
		return kit.Errorf(connect.CodePermissionDenied, "the bot cannot see channel %s (%s): invite the bot to the channel's server with the scopes bot and applications.commands, and give it View Channel, Send Messages and Embed Links in that channel", channel, said)
	case e.Code == codeNoPerm || a.Status == http.StatusForbidden:
		return kit.Errorf(connect.CodePermissionDenied, "the bot may not post in channel %s (%s): invite the bot to the channel and give it View Channel, Send Messages and Embed Links (the channel's settings › Permissions, or Server Settings › Roles)", channel, said)
	case e.Code == codeNoChannel:
		return kit.Errorf(connect.CodeNotFound, "there is no channel %s (%s): it was deleted or the id is wrong; pick another channel in the project's chat subscriptions", channel, said)
	case e.Code == codeNoMessage:
		return kit.Errorf(connect.CodeNotFound, "message %s in channel %s is gone (%s): someone deleted it; Kild posts a new one", msgID, channel, said)
	case a.Status >= 500:
		return kit.Errorf(connect.CodeUnavailable, "Discord had a problem (%s): Kild retries by itself; see https://discordstatus.com", said)
	}
	return kit.Errorf(connect.CodeUnknown, "Discord refused the message (%s): if it keeps happening, report it with this text", said)
}

func (p *platform) Send(ctx context.Context, channel string, m *chatv1.Message) (string, error) {
	a, err := p.bot.Do(ctx, http.MethodPost, "/channels/"+url.PathEscape(channel)+"/messages", p.render(m))
	if err != nil {
		return "", err
	}
	if err := fail(a, channel, ""); err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(a.Body, &out) != nil || out.ID == "" {
		return "", kit.Errorf(connect.CodeUnknown, "Discord took the message but gave no message id (%q): check the API address under Advanced", kit.Clip(string(a.Body), 200))
	}
	return out.ID, nil
}

func (p *platform) Update(ctx context.Context, channel, id string, m *chatv1.Message) error {
	a, err := p.bot.Do(ctx, http.MethodPatch, "/channels/"+url.PathEscape(channel)+"/messages/"+url.PathEscape(id), p.render(m))
	if err != nil {
		return err
	}
	return fail(a, channel, id)
}

func (p *platform) Respond(ctx context.Context, token string, m *chatv1.Message, private, replace bool) error {
	body := p.render(m)
	method, path := http.MethodPost, "/webhooks/"+p.app+"/"+url.PathEscape(token)
	if replace {
		method, path = http.MethodPatch, path+"/messages/@original"
	} else if private {
		body.Flags = flagEphemeral
	}
	a, err := p.hook.Do(ctx, method, path, body)
	if err != nil {
		return err
	}
	var e apiError
	_ = json.Unmarshal(a.Body, &e) // a non-JSON body leaves the code at 0
	if a.Status == http.StatusUnauthorized || e.Code == codeBadToken || e.Code == codeNoWebhook {
		return kit.Errorf(connect.CodeFailedPrecondition, "the reply token expired or is unknown (Discord: %s, code %d; a token works for %s): Kild posts the answer in the channel instead", cmp.Or(e.Message, http.StatusText(a.Status)), e.Code, replyTTL)
	}
	return fail(a, "of the interaction", "@original")
}

// ---- Validate ----

func errText(err error) string {
	if ce := new(connect.Error); errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

type option struct {
	Type         int    `json:"type"` // 3 string, 4 integer
	Name         string `json:"name"`
	Description  string `json:"description"`
	Required     bool   `json:"required"`
	Autocomplete bool   `json:"autocomplete,omitempty"`
	MinValue     int    `json:"min_value,omitempty"`
}

type command struct {
	Type        int      `json:"type"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Options     []option `json:"options"`
}

// commands is what the bulk overwrite registers.
func (p *platform) commands() []command {
	out := make([]command, len(kit.Commands))
	for i, c := range kit.Commands {
		out[i] = command{Type: 1, Name: p.prefix + c.Name, Description: c.Description, Options: []option{}}
		for _, f := range c.Fields {
			o := option{Type: 3, Name: f.Name, Description: f.Description, Required: f.Required, Autocomplete: f.Suggest}
			if f.Number {
				o.Type, o.MinValue = 4, 1
			}
			out[i].Options = append(out[i].Options, o)
		}
	}
	return out
}

func (p *platform) Validate(ctx context.Context, _ string) *chatv1.ValidateResponse {
	a, err := p.bot.Do(ctx, http.MethodGet, "/users/@me", nil)
	if err == nil {
		err = fail(a, "", "")
	}
	if err != nil {
		return &chatv1.ValidateResponse{Message: errText(err)}
	}
	var me user
	if json.Unmarshal(a.Body, &me) != nil || me.Username == "" {
		return &chatv1.ValidateResponse{Message: fmt.Sprintf("Discord's answer about the bot was not a user (%q): check the API address under Advanced, or leave it empty", kit.Clip(string(a.Body), 200))}
	}
	cmds := p.commands()
	names := fmt.Sprintf("Kild's %d commands (/%sstatus, /%sdeploy, /%slogs and more)", len(cmds), p.prefix, p.prefix, p.prefix)
	a, err = p.bot.Do(ctx, http.MethodPut, "/applications/"+p.app+"/commands", cmds)
	if err != nil {
		return &chatv1.ValidateResponse{BotName: me.Username, Message: errText(err)}
	}
	if a.Status == http.StatusForbidden || a.Status == http.StatusNotFound {
		var e apiError
		_ = json.Unmarshal(a.Body, &e) // a non-JSON body leaves the message empty
		return &chatv1.ValidateResponse{BotName: me.Username, Message: fmt.Sprintf("Connected as @%s, but Discord would not register %s (%s): the application id %s does not belong to this bot token; copy both from the same application in the Developer Portal",
			me.Username, names, cmp.Or(e.Message, http.StatusText(a.Status)), p.app)}
	}
	if err := fail(a, "", ""); err != nil {
		return &chatv1.ValidateResponse{BotName: me.Username, Message: fmt.Sprintf("Connected as @%s, but %s were not registered: %s", me.Username, names, errText(err))}
	}
	return &chatv1.ValidateResponse{Ok: true, BotName: me.Username, Message: fmt.Sprintf("Connected as @%s; %s are registered.", me.Username, names)}
}
