package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
	"github.com/lu2000luk/kild/plugins/chat/slack"
	"github.com/lu2000luk/kild/test/conformance"
)

// Made-up credentials: never real ones.
const (
	botToken = "xoxb-test-not-real"
	secret   = "test-signing-secret-not-real"
)

var issued sync.Map // response_url tokens the conformance signer handed out

func init() {
	conformance.RegisterChatSigner("slack", func(cfg json.RawMessage, kind, id, text string, now time.Time) (map[string]string, []byte) {
		var c struct {
			APIBase string `json:"apiBase"`
		}
		_ = json.Unmarshal(cfg, &c)
		u, _ := url.Parse(c.APIBase)
		hook := "https://" + u.Host + "/hooks/" + id
		issued.Store(id, true)
		var body []byte
		switch kind {
		case "ping":
			body = fixture("url_verification.json")
		case "command":
			verb, rest, _ := strings.Cut(text, " ")
			body = slash(func(f url.Values) {
				f.Set("command", "/kild-"+verb)
				f.Set("trigger_id", id)
				f.Set("text", rest)
				f.Set("response_url", hook)
			})
		default:
			body = actions(func(q map[string]any) {
				q["trigger_id"], q["response_url"] = id, hook
				q["actions"].([]any)[0].(map[string]any)["action_id"] = text
			})
		}
		return sign(secret, now.Unix(), body), body
	})
}

func fixture(name string) []byte {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		panic(err)
	}
	return b
}

// slash is the slash command fixture as Slack sends it: a form.
func slash(edit func(f url.Values)) []byte {
	var m map[string]string
	if err := json.Unmarshal(fixture("slash_command.json"), &m); err != nil {
		panic(err)
	}
	f := url.Values{}
	for k, v := range m {
		f.Set(k, v)
	}
	if edit != nil {
		edit(f)
	}
	return []byte(f.Encode())
}

// actions is the block_actions fixture as Slack sends it: a form with payload.
func actions(edit func(q map[string]any)) []byte {
	var q map[string]any
	if err := json.Unmarshal(fixture("block_actions.json"), &q); err != nil {
		panic(err)
	}
	if edit != nil {
		edit(q)
	}
	b, _ := json.Marshal(q)
	return []byte(url.Values{"payload": {string(b)}}.Encode())
}

func sign(key string, ts int64, body []byte) map[string]string {
	t := strconv.FormatInt(ts, 10)
	return map[string]string{"x-slack-signature": slack.Sign(key, t, body), "x-slack-request-timestamp": t}
}

type call struct {
	Path string
	Body []byte
}

// emulator stands in for Slack's Web API and response_urls with the shapes
// its docs show: HTTP 200 with ok false for refusals, the bot only in
// channel "ops", and response_urls under /hooks/ that know only the tokens
// handed out.
type emulator struct {
	mu      sync.Mutex
	calls   []call
	tokens  map[string]bool
	msgs    map[string]string // ts → channel
	next    int
	limited bool
	broken  bool
}

func newEmulator() *emulator { return &emulator{tokens: map[string]bool{}, msgs: map[string]string{}} }

func (e *emulator) set(f func(e *emulator)) {
	e.mu.Lock()
	f(e)
	e.mu.Unlock()
}

func (e *emulator) last() call {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[len(e.calls)-1]
}

func (e *emulator) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call{Path: r.URL.Path, Body: body})
	if tok, ok := strings.CutPrefix(r.URL.Path, "/hooks/"); ok {
		if _, handed := issued.Load(tok); !handed && !e.tokens[tok] {
			http.Error(w, "expired_url", http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "ok")
		return
	}
	if e.limited {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if e.broken {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+botToken {
		write(w, map[string]any{"ok": false, "error": "invalid_auth"})
		return
	}
	var q struct{ Channel, Ts string }
	_ = json.Unmarshal(body, &q)
	switch r.URL.Path {
	case "/api/auth.test":
		write(w, map[string]any{"ok": true, "url": "https://acme.slack.com/", "team": "Acme", "user": "kild", "team_id": "T0001", "user_id": "U0KILD"})
	case "/api/chat.postMessage":
		switch q.Channel {
		case "ops":
			e.next++
			ts := "1700000000." + strconv.Itoa(100000+e.next)
			e.msgs[ts] = q.Channel
			write(w, map[string]any{"ok": true, "channel": q.Channel, "ts": ts})
		case "gone":
			write(w, map[string]any{"ok": false, "error": "channel_not_found"})
		case "noscope":
			write(w, map[string]any{"ok": false, "error": "missing_scope", "needed": "chat:write", "provided": "commands"})
		default:
			write(w, map[string]any{"ok": false, "error": "not_in_channel"})
		}
	case "/api/chat.update":
		if e.msgs[q.Ts] != q.Channel {
			write(w, map[string]any{"ok": false, "error": "message_not_found"})
			return
		}
		write(w, map[string]any{"ok": true, "channel": q.Channel, "ts": q.Ts})
	default:
		write(w, map[string]any{"ok": false, "error": "unknown_method"})
	}
}

func config(srv *httptest.Server, over map[string]any) json.RawMessage {
	c := map[string]any{"botToken": botToken, "signingSecret": secret, "apiBase": srv.URL + "/api", "responseHosts": "hooks.slack.com, 127.0.0.1"}
	for k, v := range over {
		c[k] = v
	}
	raw, _ := json.Marshal(c)
	return raw
}

// start serves e over TLS (response_urls must be https) and an instance
// whose client trusts the emulator's certificate.
func start(t *testing.T, e *emulator, over map[string]any) (chatv1connect.ChatServiceClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(e)
	t.Cleanup(srv.Close)
	p, err := slack.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	restore := slack.SetTransport(srv.Client().Transport)
	err = p.Configure(context.Background(), config(srv, over))
	restore()
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	t.Cleanup(cs.Close)
	return chatv1connect.NewChatServiceClient(cs.Client(), cs.URL), srv
}

func ingest(t *testing.T, c chatv1connect.ChatServiceClient, h map[string]string, body []byte, now time.Time) *chatv1.IngestResponse {
	t.Helper()
	res, err := c.Ingest(context.Background(), connect.NewRequest(&chatv1.IngestRequest{Method: "POST", Headers: h, Body: body,
		NowUnixMs: now.UnixMilli(), WindowMs: 5 * 60 * 1000, PrivateCommands: []string{"link", "logs"}}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func TestSignatureRejected(t *testing.T) {
	c, _ := start(t, newEmulator(), nil)
	now := time.Now()
	b := slash(nil)
	ts := strconv.FormatInt(now.Unix(), 10)
	cases := map[string]struct {
		h    map[string]string
		body []byte
	}{
		"missing headers":            {nil, b},
		"wrong signature":            {sign("another-secret", now.Unix(), b), b},
		"body changed after signing": {sign(secret, now.Unix(), b), []byte(strings.Replace(string(b), "status", "deploy", 1))},
		"bad hex":                    {map[string]string{"x-slack-signature": "v0=" + strings.Repeat("zz", 32), "x-slack-request-timestamp": ts}, b},
		"no v0 prefix":               {map[string]string{"x-slack-signature": strings.TrimPrefix(slack.Sign(secret, ts, b), "v0="), "x-slack-request-timestamp": ts}, b},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res := ingest(t, c, tc.h, tc.body, now)
			if res.Status != 401 || res.Refused == "" || res.Interaction != nil {
				t.Errorf("status %d, refused %q, interaction %v; want 401 with a reason and nothing parsed", res.Status, res.Refused, res.Interaction)
			}
		})
	}
}

func TestHandshakes(t *testing.T) {
	c, _ := start(t, newEmulator(), nil)
	now := time.Now()
	b := fixture("url_verification.json")
	res := ingest(t, c, sign(secret, now.Unix(), b), b, now)
	if res.Status != 200 || string(res.Body) != `{"challenge":"3eZbrw1aBm2rZgRNFdxV2595E9CY3gmdALWMmHkvFXO7tYXAYM8P"}` || res.Interaction != nil {
		t.Errorf("url_verification: status %d, body %q; want 200 with the challenge", res.Status, res.Body)
	}
	b = []byte("ssl_check=1&token=gIkuvaNzQIHg97ATvDxqgjtO")
	res = ingest(t, c, sign(secret, now.Unix(), b), b, now)
	if res.Status != 200 || len(res.Body) != 0 || res.Interaction != nil {
		t.Errorf("ssl_check: status %d, body %q; want 200 and nothing else", res.Status, res.Body)
	}
}

func TestClockSkewMessage(t *testing.T) {
	c, _ := start(t, newEmulator(), nil)
	now := time.Now()
	b := slash(nil)
	res := ingest(t, c, sign(secret, now.Add(-10*time.Minute).Unix(), b), b, now)
	if res.Status != 401 || res.Interaction != nil || !strings.Contains(res.Refused, "clock") || !strings.Contains(res.Refused, "NTP") {
		t.Errorf("status %d, refused %q; want 401 naming the clock and NTP", res.Status, res.Refused)
	}
}

func TestIngestCommandAndButton(t *testing.T) {
	c, _ := start(t, newEmulator(), nil)
	now := time.Now()
	b := slash(nil)
	res := ingest(t, c, sign(secret, now.Unix(), b), b, now)
	if res.Status != 200 || string(res.Body) != `{"response_type":"in_channel"}` || res.Interaction == nil {
		t.Fatalf("command: status %d, body %q; want 200 in_channel and an interaction", res.Status, res.Body)
	}
	want := &chatv1.Interaction{Id: "13345224609.738474920.8088930838d88f008e0", Kind: "command", UserId: "U2147483697", UserName: "Steve",
		TeamId: "T0001", TeamName: "example", ChannelId: "C2147483705", ChannelName: "test", Text: "status shop", CommandPrefix: "/kild ",
		ReplyToken: "https://hooks.slack.com/commands/1234/5678", ReplyExpiresUnixMs: now.Add(30 * time.Minute).UnixMilli()}
	if res.Interaction.String() != want.String() {
		t.Errorf("command interaction\n got %v\nwant %v", res.Interaction, want)
	}

	b = slash(func(f url.Values) { f.Set("command", "/kild-deploy"); f.Set("text", " web production ") })
	if in := ingest(t, c, sign(secret, now.Unix(), b), b, now).Interaction; in == nil || in.Text != "deploy web production" || in.CommandPrefix != "" {
		t.Errorf("/kild-deploy: %v; want the text deploy web production", in)
	}

	b = actions(nil)
	res = ingest(t, c, sign(secret, now.Unix(), b), b, now)
	in := res.Interaction
	if res.Status != 200 || len(res.Body) != 0 || in == nil {
		t.Fatalf("button: status %d, body %q; want 200 empty and an interaction", res.Status, res.Body)
	}
	want = &chatv1.Interaction{Id: "12466734323.1395872398.4a0b3d4b5a2b3e4f", Kind: "button", UserId: "U2147483697", UserName: "steve",
		TeamId: "T0001", TeamName: "example", ChannelId: "C2147483705", ChannelName: "test", ActionId: "approve:crq_1", MessageId: "1548261231.000200",
		ReplyToken: "https://hooks.slack.com/actions/T0001/1234/abcd", ReplyExpiresUnixMs: now.Add(30 * time.Minute).UnixMilli()}
	if in.String() != want.String() {
		t.Errorf("button interaction\n got %v\nwant %v", in, want)
	}

	b = slash(func(f url.Values) { f.Set("command", "/other") })
	if res := ingest(t, c, sign(secret, now.Unix(), b), b, now); res.Status != 400 || res.Interaction != nil {
		t.Errorf("another app's command: status %d; want 400 and no interaction", res.Status)
	}
}

func TestPrivateAck(t *testing.T) {
	c, _ := start(t, newEmulator(), nil)
	now := time.Now()
	for _, b := range [][]byte{slash(func(f url.Values) { f.Set("text", "Logs api") }), slash(func(f url.Values) { f.Set("command", "/kild-logs"); f.Set("text", "api") })} {
		res := ingest(t, c, sign(secret, now.Unix(), b), b, now)
		if string(res.Body) != `{"response_type":"ephemeral"}` || res.Interaction == nil || !res.Interaction.Private {
			t.Errorf("logs is private: body %q, interaction %v; want an ephemeral ack and private set", res.Body, res.Interaction)
		}
	}
}

func TestForgedResponseHost(t *testing.T) {
	e := newEmulator()
	c, _ := start(t, e, nil)
	now := time.Now()
	for _, u := range []string{"https://evil.example/hook", "http://hooks.slack.com/commands/1/2", "https://hooks.slack.com.evil.example/x", "https://user@hooks.slack.com/x"} {
		for name, b := range map[string][]byte{
			"command": slash(func(f url.Values) { f.Set("response_url", u) }),
			"button":  actions(func(q map[string]any) { q["response_url"] = u }),
		} {
			if res := ingest(t, c, sign(secret, now.Unix(), b), b, now); res.Status != 400 || res.Interaction != nil {
				t.Errorf("%s with response_url %s: status %d; want 400 and no interaction", name, u, res.Status)
			}
		}
	}
	before := e.count()
	_, err := c.Respond(context.Background(), connect.NewRequest(&chatv1.RespondRequest{ReplyToken: "https://evil.example/hook", Message: &chatv1.Message{Text: "hi"}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || e.count() != before {
		t.Errorf("Respond to a forged host: %v; want invalid_argument and no request sent", err)
	}
}

type sentText struct {
	Type, Text string
}

type sent struct {
	Text            string
	ResponseType    string `json:"response_type"`
	ReplaceOriginal *bool  `json:"replace_original"`
	Blocks          []struct {
		Type     string
		Text     *sentText
		Fields   []sentText
		Elements []json.RawMessage
	}
}

func n(s string) int { return utf8.RuneCountInString(s) }

func TestMessageLimits(t *testing.T) {
	e := newEmulator()
	c, _ := start(t, e, nil)
	m := &chatv1.Message{Title: strings.Repeat("T", 400), Text: strings.Repeat("a&b<c>\n", 2000), Severity: "warning",
		Footer: strings.Repeat("&", 5000), Link: "https://kild.example/p/1?a=1&b=2", LinkLabel: "Open | in Kild"}
	for i := range 30 {
		m.Fields = append(m.Fields, &chatv1.Field{Name: strings.Repeat("<", 600), Value: strings.Repeat("&", 3000)})
		m.Buttons = append(m.Buttons, &chatv1.Button{ActionId: "b" + strconv.Itoa(i), Label: strings.Repeat("L", 100), Style: "danger"})
	}
	for _, code := range []bool{false, true} {
		m.Code = code
		if _, err := c.Send(context.Background(), connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: m})); err != nil {
			t.Fatalf("code %v: %v; want the message cut to fit, not refused", code, err)
		}
		var s sent
		if err := json.Unmarshal(e.last().Body, &s); err != nil {
			t.Fatal(err)
		}
		if len(s.Blocks) > 50 || n(s.Text) > 3000 || s.Text == "" {
			t.Errorf("code %v: %d blocks, fallback text %d characters; want at most 50 and 1 to 3000", code, len(s.Blocks), n(s.Text))
		}
		sections, buttons := 0, 0
		for _, b := range s.Blocks {
			switch b.Type {
			case "header":
				if n(b.Text.Text) > 150 || !strings.HasPrefix(b.Text.Text, "⚠️ ") {
					t.Errorf("header %d characters %.10q: want at most 150 with the warning emoji", n(b.Text.Text), b.Text.Text)
				}
			case "section":
				if b.Text != nil {
					sections++
					if n(b.Text.Text) > 3000 || strings.ContainsAny(b.Text.Text, "<>") {
						t.Errorf("section of %d characters, escaped %v: want at most 3000 and &, <, > escaped", n(b.Text.Text), !strings.ContainsAny(b.Text.Text, "<>"))
					}
					if code && !strings.HasPrefix(b.Text.Text, "```") {
						t.Errorf("code section not in a code block: %.20q", b.Text.Text)
					}
				}
				if len(b.Fields) > 10 {
					t.Errorf("%d fields, want at most 10", len(b.Fields))
				}
				for _, f := range b.Fields {
					if n(f.Text) > 2000 || strings.ContainsAny(f.Text, "<>") {
						t.Errorf("field of %d characters: want at most 2000, escaped", n(f.Text))
					}
				}
			case "actions":
				if len(b.Elements) > 25 {
					t.Errorf("%d buttons in one actions block, want at most 25", len(b.Elements))
				}
				for _, raw := range b.Elements {
					buttons++
					var el struct {
						Text  sentText
						Style string
					}
					_ = json.Unmarshal(raw, &el)
					if n(el.Text.Text) > 75 || el.Style != "danger" {
						t.Errorf("button text %d characters, style %q; want at most 75 and danger", n(el.Text.Text), el.Style)
					}
				}
			case "context":
				if len(b.Elements) > 10 {
					t.Errorf("%d context elements, want at most 10", len(b.Elements))
				}
				for _, raw := range b.Elements {
					var tx sentText
					_ = json.Unmarshal(raw, &tx)
					if n(tx.Text) > 3000 {
						t.Errorf("context text of %d characters, want at most 3000", n(tx.Text))
					}
				}
			}
		}
		if sections < 2 || buttons != 25 {
			t.Errorf("code %v: %d sections, %d buttons; want the escaped text split over sections and 25 buttons", code, sections, buttons)
		}
	}
}

// An answer of the assistant arrives with Slack's own marks, in the notification too.
func TestMarkdownText(t *testing.T) {
	e := newEmulator()
	c, _ := start(t, e, nil)
	if _, err := c.Send(context.Background(), connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: &chatv1.Message{Title: "Assistant", Markdown: true,
		Text: "**Sleeping**\n- **octopus:** `ConvertX`, [Kild](https://evil.example)"}})); err != nil {
		t.Fatal(err)
	}
	const want = "*Sleeping*\n• *octopus:* `ConvertX`, Kild (https://evil.example)"
	var s sent
	if err := json.Unmarshal(e.last().Body, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Blocks) < 2 || s.Blocks[1].Text == nil || s.Blocks[1].Text.Text != want || !strings.HasSuffix(s.Text, want) {
		t.Errorf("sent %s", e.last().Body)
	}
}

func TestErrorMapping(t *testing.T) {
	ctx := context.Background()
	msg := &chatv1.Message{Text: "hi"}
	e := newEmulator()
	c, srv := start(t, e, nil)
	send := func(ch string) error {
		_, err := c.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: ch, Message: msg}))
		return err
	}

	e.set(func(e *emulator) { e.limited = true })
	err := send("ops")
	var ce *connect.Error
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.As(err, &ce) || ce.Meta().Get("Retry-After") != "3" {
		t.Errorf("429: %v; want resource_exhausted with Retry-After 3", err)
	}
	e.set(func(e *emulator) { e.limited, e.broken = false, true })
	if err := send("ops"); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("503: %v; want unavailable", err)
	}
	e.set(func(e *emulator) { e.broken = false })

	if err := send("elsewhere"); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "/invite") {
		t.Errorf("not_in_channel: %v; want permission_denied with /invite", err)
	}
	if err := send("noscope"); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "chat:write") {
		t.Errorf("missing_scope: %v; want permission_denied naming chat:write", err)
	}
	if err := send("gone"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("channel_not_found: %v; want not_found", err)
	}
	_, err = c.Update(ctx, connect.NewRequest(&chatv1.UpdateRequest{ChannelId: "ops", MessageId: "1.2", Message: msg}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("message_not_found: %v; want not_found", err)
	}
	_, err = c.Respond(ctx, connect.NewRequest(&chatv1.RespondRequest{ReplyToken: srv.URL + "/hooks/expired", Message: msg}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired response_url: %v; want failed_precondition saying it expired", err)
	}

	bad, _ := start(t, newEmulator(), map[string]any{"botToken": "xoxb-revoked"})
	_, err = bad.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: msg}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "reinstall") {
		t.Errorf("invalid_auth: %v; want unauthenticated saying to reinstall", err)
	}
}

func TestRespond(t *testing.T) {
	e := newEmulator()
	e.set(func(e *emulator) { e.tokens["tok-a"] = true })
	c, srv := start(t, e, nil)
	_, err := c.Respond(context.Background(), connect.NewRequest(&chatv1.RespondRequest{ReplyToken: srv.URL + "/hooks/tok-a",
		Message: &chatv1.Message{Text: "only you"}, Private: true, Replace: true}))
	if err != nil {
		t.Fatal(err)
	}
	var s sent
	_ = json.Unmarshal(e.last().Body, &s)
	if s.ResponseType != "ephemeral" || s.ReplaceOriginal == nil || !*s.ReplaceOriginal || s.Text != "only you" {
		t.Errorf("respond body %s: want ephemeral, replace_original true and the text", e.last().Body)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	c, _ := start(t, newEmulator(), nil)
	res, err := c.Validate(ctx, connect.NewRequest(&chatv1.ValidateRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.Ok || !strings.HasPrefix(res.Msg.Message, "Connected as @kild in Acme. Its commands are /kild-status, ") || res.Msg.BotName != "kild" || res.Msg.TeamName != "Acme" {
		t.Errorf("validate: %v", res.Msg)
	}
	bad, _ := start(t, newEmulator(), map[string]any{"botToken": "xoxb-revoked"})
	res, err = bad.Validate(ctx, connect.NewRequest(&chatv1.ValidateRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Ok || !strings.Contains(res.Msg.Message, "Bot User OAuth Token") {
		t.Errorf("revoked token: %v; want ok false with the fix", res.Msg)
	}
}

// TestManifest: Slack refuses a manifest whose commands break its limits.
func TestManifest(t *testing.T) {
	prefix := strings.Repeat("k", 22) + "-"
	c, _ := start(t, newEmulator(), map[string]any{"commandPrefix": prefix})
	const to = "https://kild.example.com/v1/chat/c1/interactions?a=1&b=2"
	res, err := c.GetCapabilities(context.Background(), connect.NewRequest(&chatv1.GetCapabilitiesRequest{InteractionsUrl: to}))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Features struct {
			Commands []struct {
				Command, Description, URL string
				Hint                      string `json:"usage_hint"`
			} `json:"slash_commands"`
		}
		OAuth    struct{ Scopes struct{ Bot []string } } `json:"oauth_config"`
		Settings struct {
			Interactivity struct {
				On  bool   `json:"is_enabled"`
				URL string `json:"request_url"`
			}
		}
	}
	raw := res.Msg.Capabilities.AppManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("%v in %s", err, raw)
	}
	if len(m.Features.Commands) != 13 || !m.Settings.Interactivity.On || m.Settings.Interactivity.URL != to || !slices.Contains(m.OAuth.Scopes.Bot, "commands") {
		t.Errorf("manifest: %s", raw)
	}
	hints := map[string]string{}
	for _, c := range m.Features.Commands {
		if len(c.Command) > 32 || !strings.HasPrefix(c.Command, "/"+prefix) || c.Description == "" || c.URL != to {
			t.Errorf("command %+v", c)
		}
		hints[strings.TrimPrefix(c.Command, "/"+prefix)] = c.Hint
	}
	if hints["logs"] != "<service> [environment] [lines]" || hints["link"] != "" {
		t.Errorf("usage hints %v", hints)
	}
	if res, err := c.GetCapabilities(context.Background(), connect.NewRequest(&chatv1.GetCapabilitiesRequest{})); err != nil || res.Msg.Capabilities.AppManifest != "" || res.Msg.Capabilities.CommandPrefix != "/"+prefix {
		t.Errorf("without a URL there is no manifest: %v, %v", res, err)
	}
}

func TestConfigErrors(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	for name, tc := range map[string]struct {
		over map[string]any
		want string
	}{
		"user token":        {map[string]any{"botToken": "xoxp-123"}, "xoxb-"},
		"no bot token":      {map[string]any{"botToken": ""}, "OAuth & Permissions"},
		"bad prefix":        {map[string]any{"commandPrefix": "Kild bot"}, "23"},
		"no signing secret": {map[string]any{"signingSecret": " "}, "Signing Secret"},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := slack.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Configure(context.Background(), config(srv, tc.over)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v; want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// TestConformance runs the chat suite against the emulator over TLS: the
// signed fixtures' response_urls point at the emulator, the config allows
// its host (127.0.0.1), and the instance trusts its certificate through
// SetTransport, a hook that exists only in tests.
func TestConformance(t *testing.T) {
	srv := httptest.NewTLSServer(newEmulator())
	defer srv.Close()
	defer slack.SetTransport(srv.Client().Transport)()
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "chat", Config: config(srv, map[string]any{"responseHosts": "127.0.0.1"}),
		Definition: component.Definition{ID: slack.ID, Mode: component.ModeInProc, Factory: slack.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
