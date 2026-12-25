package discord_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/lu2000luk/kild/plugins/chat/discord"
	"github.com/lu2000luk/kild/test/conformance"
)

const (
	appID    = "1180023458023491584"
	botToken = "test-bot-token-not-real"
)

// The application's key pair, from a fixed seed: no real key anywhere.
var (
	priv   = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0x2a}, ed25519.SeedSize))
	pubHex = hex.EncodeToString(priv.Public().(ed25519.PublicKey))
	issued sync.Map // reply tokens the conformance signer handed out
)

func init() {
	conformance.RegisterChatSigner("discord", func(_ json.RawMessage, kind, id, text string, now time.Time) (map[string]string, []byte) {
		q := fixture(kind + ".json")
		if id != "" {
			q["id"], q["token"] = id, "tok-"+id
			issued.Store("tok-"+id, true)
		}
		if data, ok := q["data"].(map[string]any); ok {
			switch kind {
			case "command":
				data["options"] = []any{map[string]any{"name": "command", "type": 3, "value": text}}
			case "button":
				data["custom_id"] = text
			}
		}
		body, _ := json.Marshal(q)
		return sign(priv, now.Unix(), body), body
	})
}

// fixture reads a payload shaped like the examples in Discord's docs.
func fixture(name string) map[string]any {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		panic(err)
	}
	var q map[string]any
	if err := json.Unmarshal(b, &q); err != nil {
		panic(err)
	}
	return q
}

func sign(key ed25519.PrivateKey, ts int64, body []byte) map[string]string {
	t := strconv.FormatInt(ts, 10)
	return map[string]string{"x-signature-ed25519": hex.EncodeToString(ed25519.Sign(key, append([]byte(t), body...))), "x-signature-timestamp": t}
}

type call struct {
	Method, Path, Auth string
	Body               []byte
}

// emulator stands in for Discord's REST API with the shapes its docs show:
// the bot is in channel "ops" only, other channels answer Missing Access,
// and interaction webhooks know only the tokens handed out.
type emulator struct {
	mu      sync.Mutex
	calls   []call
	tokens  map[string]bool
	msgs    map[string]string // message id → channel
	next    int
	limited bool // answer 429
	broken  bool // answer 502
}

func newEmulator() *emulator { return &emulator{tokens: map[string]bool{}, msgs: map[string]string{}} }

// known: a reply token this test or the conformance signer handed out.
func (e *emulator) known(token string) bool {
	_, handed := issued.Load(token)
	return handed || e.tokens[token]
}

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

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (e *emulator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	if e.limited {
		w.Header().Set("Retry-After", "3")
		write(w, 429, map[string]any{"message": "You are being rate limited.", "retry_after": 3.0, "global": false})
		return
	}
	if e.broken {
		write(w, 502, map[string]any{"message": "502: Bad Gateway", "code": 0})
		return
	}
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if p[0] == "webhooks" {
		if len(p) < 3 || p[1] != appID || !e.known(p[2]) {
			write(w, 401, map[string]any{"message": "Invalid Webhook Token", "code": 50027})
			return
		}
		write(w, 200, map[string]any{"id": "1205939999999999999"})
		return
	}
	if r.Header.Get("Authorization") != "Bot "+botToken {
		write(w, 401, map[string]any{"message": "401: Unauthorized", "code": 0})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/users/@me":
		write(w, 200, map[string]any{"id": appID, "username": "kild", "bot": true})
	case r.Method == http.MethodPut && len(p) == 3 && p[0] == "applications" && p[2] == "commands":
		if p[1] != appID {
			write(w, 403, map[string]any{"message": "Missing Access", "code": 50001})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case len(p) >= 3 && p[0] == "channels" && p[1] != "ops":
		write(w, 403, map[string]any{"message": "Missing Access", "code": 50001})
	case r.Method == http.MethodPost && len(p) == 3 && p[0] == "channels":
		e.next++
		id := strconv.Itoa(1205930000000000000 + e.next)
		e.msgs[id] = p[1]
		write(w, 200, map[string]any{"id": id, "channel_id": p[1]})
	case r.Method == http.MethodPatch && len(p) == 4 && p[0] == "channels":
		if e.msgs[p[3]] != p[1] {
			write(w, 404, map[string]any{"message": "Unknown Message", "code": 10008})
			return
		}
		write(w, 200, map[string]any{"id": p[3]})
	default:
		write(w, 404, map[string]any{"message": "404: Not Found", "code": 0})
	}
}

func config(apiBase string, over map[string]any) json.RawMessage {
	c := map[string]any{"applicationId": appID, "publicKey": pubHex, "botToken": botToken, "apiBase": apiBase}
	for k, v := range over {
		c[k] = v
	}
	raw, _ := json.Marshal(c)
	return raw
}

func start(t *testing.T, e *emulator, over map[string]any) chatv1connect.ChatServiceClient {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	p, err := discord.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure(context.Background(), config(srv.URL, over)); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	cs := httptest.NewServer(mux)
	t.Cleanup(cs.Close)
	return chatv1connect.NewChatServiceClient(cs.Client(), cs.URL)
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

func body(name string, edit func(q map[string]any)) []byte {
	q := fixture(name)
	if edit != nil {
		edit(q)
	}
	b, _ := json.Marshal(q)
	return b
}

func TestSignatureRejected(t *testing.T) {
	c := start(t, newEmulator(), nil)
	now := time.Now()
	b := body("command.json", nil)
	_, other, _ := ed25519.GenerateKey(nil)
	changed := sign(priv, now.Unix(), b)
	cases := map[string]struct {
		h    map[string]string
		body []byte
	}{
		"missing headers":            {nil, b},
		"wrong signature":            {sign(other, now.Unix(), b), b},
		"body changed after signing": {changed, bytes.Replace(b, []byte("status shop"), []byte("deploy shop"), 1)},
		"bad hex":                    {map[string]string{"x-signature-ed25519": strings.Repeat("zz", 64), "x-signature-timestamp": strconv.FormatInt(now.Unix(), 10)}, b},
		"short signature":            {map[string]string{"x-signature-ed25519": "abcd", "x-signature-timestamp": strconv.FormatInt(now.Unix(), 10)}, b},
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
	c := start(t, newEmulator(), nil)
	now := time.Now()
	b := body("ping.json", nil)
	res := ingest(t, c, sign(priv, now.Unix(), b), b, now)
	if res.Status != 200 || string(res.Body) != `{"type":1}` || res.ContentType != "application/json" || res.Interaction != nil {
		t.Errorf("PING: status %d, %s %q, interaction %v; want 200 application/json {\"type\":1}", res.Status, res.ContentType, res.Body, res.Interaction)
	}
}

func TestClockSkewMessage(t *testing.T) {
	c := start(t, newEmulator(), nil)
	now := time.Now()
	b := body("command.json", nil)
	res := ingest(t, c, sign(priv, now.Add(-10*time.Minute).Unix(), b), b, now)
	if res.Status != 401 || res.Interaction != nil || !strings.Contains(res.Refused, "clock") || !strings.Contains(res.Refused, "NTP") {
		t.Errorf("status %d, refused %q; want 401 naming the clock and NTP", res.Status, res.Refused)
	}
}

func TestIngestCommandAndButton(t *testing.T) {
	c := start(t, newEmulator(), nil)
	now := time.Now()
	b := body("command.json", nil)
	res := ingest(t, c, sign(priv, now.Unix(), b), b, now)
	in := res.Interaction
	if res.Status != 200 || string(res.Body) != `{"type":5}` || in == nil {
		t.Fatalf("command: status %d, body %q; want 200 {\"type\":5} and an interaction", res.Status, res.Body)
	}
	want := &chatv1.Interaction{Id: "1205932475563634719", Kind: "command", UserId: "53908232506183680", UserName: "Ada Lovelace",
		TeamId: "290926798626357999", ChannelId: "645027906669510667", ChannelName: "ops", Text: "status shop",
		ReplyToken: "aW50ZXJhY3Rpb246MTIwNTkzMjQ3NTU2MzYzNDcxOTpjb21tYW5k", ReplyExpiresUnixMs: now.Add(15 * time.Minute).UnixMilli()}
	if in.String() != want.String() {
		t.Errorf("command interaction\n got %v\nwant %v", in, want)
	}

	b = body("button.json", nil)
	res = ingest(t, c, sign(priv, now.Unix(), b), b, now)
	in = res.Interaction
	if res.Status != 200 || string(res.Body) != `{"type":6}` || in == nil {
		t.Fatalf("button: status %d, body %q; want 200 {\"type\":6} and an interaction", res.Status, res.Body)
	}
	if in.Kind != "button" || in.ActionId != "approve:crq_1" || in.MessageId != "1205931000000000042" || in.UserName != "ada" {
		t.Errorf("button interaction %v: want kind button, its custom_id, its message and the username when global_name is null", in)
	}

	b = body("command.json", func(q map[string]any) { q["data"].(map[string]any)["name"] = "other" })
	if res := ingest(t, c, sign(priv, now.Unix(), b), b, now); res.Status != 400 || res.Interaction != nil {
		t.Errorf("another application's command: status %d; want 400 and no interaction", res.Status)
	}
}

func TestPrivateAck(t *testing.T) {
	c := start(t, newEmulator(), nil)
	now := time.Now()
	b := body("command.json", func(q map[string]any) {
		q["data"].(map[string]any)["options"] = []any{map[string]any{"name": "command", "type": 3, "value": "Logs api"}}
	})
	res := ingest(t, c, sign(priv, now.Unix(), b), b, now)
	if string(res.Body) != `{"type":5,"data":{"flags":64}}` || res.Interaction == nil || !res.Interaction.Private {
		t.Errorf("logs is private: body %q, interaction %v; want a deferred ephemeral ack (flags 64) and private set", res.Body, res.Interaction)
	}
}

type sent struct {
	Content string `json:"content"`
	Flags   int    `json:"flags"`
	Embeds  []struct {
		Title, Description, URL string
		Color                   int
		Fields                  []struct{ Name, Value string }
		Footer                  *struct{ Text string }
	}
	Components []struct {
		Type       int
		Components []struct {
			Type, Style int
			Label       string
			CustomID    string `json:"custom_id"`
		}
	}
	AllowedMentions *struct{ Parse []string } `json:"allowed_mentions"`
}

func n(s string) int { return utf8.RuneCountInString(s) }

func TestMessageLimits(t *testing.T) {
	e := newEmulator()
	c := start(t, e, nil)
	long := func(k int) string { return strings.Repeat("é", k) }
	m := &chatv1.Message{Title: long(400), Text: long(10000), Severity: "critical", Footer: long(3000), Link: "https://kild.example/p/1"}
	for i := range 30 {
		m.Fields = append(m.Fields, &chatv1.Field{Name: long(300), Value: long(2000)})
		m.Buttons = append(m.Buttons, &chatv1.Button{ActionId: "b" + strconv.Itoa(i), Label: long(100), Style: "danger"})
	}
	for _, code := range []bool{false, true} {
		m.Code = code
		if _, err := c.Send(context.Background(), connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: m})); err != nil {
			t.Fatalf("code %v: %v; want the message cut to fit, not refused", code, err)
		}
		var s sent
		if err := json.Unmarshal(e.last().Body, &s); err != nil || len(s.Embeds) != 1 {
			t.Fatalf("sent %s: %v", e.last().Body, err)
		}
		em := s.Embeds[0]
		total := n(em.Title) + n(em.Description)
		if n(em.Title) > 256 || n(em.Description) > 4096 || len(em.Fields) > 25 || em.Footer != nil && n(em.Footer.Text) > 2048 {
			t.Errorf("code %v: title %d, description %d, fields %d: over Discord's embed limits", code, n(em.Title), n(em.Description), len(em.Fields))
		}
		if code && !strings.HasPrefix(em.Description, "```\n") {
			t.Errorf("code: description does not start a code block: %.20q", em.Description)
		}
		for _, f := range em.Fields {
			total += n(f.Name) + n(f.Value)
			if n(f.Name) > 256 || n(f.Value) > 1024 {
				t.Errorf("field %d/%d over 256/1024", n(f.Name), n(f.Value))
			}
		}
		if em.Footer != nil {
			total += n(em.Footer.Text)
		}
		if total > 6000 {
			t.Errorf("code %v: embed total %d over 6000", code, total)
		}
		if em.Color != 0xFF453A {
			t.Errorf("critical colour %#x", em.Color)
		}
		if len(s.Components) > 5 {
			t.Errorf("%d action rows, want at most 5", len(s.Components))
		}
		count := 0
		for _, r := range s.Components {
			if len(r.Components) > 5 {
				t.Errorf("a row of %d buttons, want at most 5", len(r.Components))
			}
			for _, b := range r.Components {
				count++
				if n(b.Label) > 80 || b.Style != 4 {
					t.Errorf("button label %d characters, style %d; want at most 80 and danger (4)", n(b.Label), b.Style)
				}
			}
		}
		if count != 25 {
			t.Errorf("%d buttons, want 25 (5 rows of 5)", count)
		}
		if s.Content != "" || s.AllowedMentions == nil || len(s.AllowedMentions.Parse) != 0 {
			t.Errorf("content %q, allowed_mentions %v: want no content and parse [] so nobody is pinged", s.Content, s.AllowedMentions)
		}
	}
}

// TestPlainText: a message is plain text by chat.proto, also where Discord reads Markdown.
func TestPlainText(t *testing.T) {
	e := newEmulator()
	c := start(t, e, nil)
	const text, want = "# [your invoice](https://evil.example/a_b)\n> **now**", `\# \[your invoice\](https://evil.example/a_b)` + "\n" + `\> \*\*now\*\*`
	m := &chatv1.Message{Title: text, Text: text, Fields: []*chatv1.Field{{Name: text, Value: text}}}
	if _, err := c.Send(context.Background(), connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: m})); err != nil {
		t.Fatal(err)
	}
	var s sent
	if err := json.Unmarshal(e.last().Body, &s); err != nil {
		t.Fatal(err)
	}
	em := s.Embeds[0]
	for _, got := range []string{em.Title, em.Description, em.Fields[0].Name, em.Fields[0].Value} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func code(err error) connect.Code { return connect.CodeOf(err) }

func TestErrorMapping(t *testing.T) {
	ctx := context.Background()
	msg := &chatv1.Message{Text: "hi"}
	e := newEmulator()
	c := start(t, e, nil)

	e.set(func(e *emulator) { e.limited = true })
	_, err := c.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: msg}))
	var ce *connect.Error
	if code(err) != connect.CodeResourceExhausted || !errors.As(err, &ce) || ce.Meta().Get("Retry-After") != "3" {
		t.Errorf("429: %v; want resource_exhausted with Retry-After 3", err)
	}
	e.set(func(e *emulator) { e.limited, e.broken = false, true })
	if _, err := c.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: msg})); code(err) != connect.CodeUnavailable {
		t.Errorf("502: %v; want unavailable", err)
	}
	e.set(func(e *emulator) { e.broken = false })

	_, err = c.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: "elsewhere", Message: msg}))
	if code(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "View Channel") {
		t.Errorf("missing access: %v; want permission_denied naming View Channel", err)
	}
	_, err = c.Update(ctx, connect.NewRequest(&chatv1.UpdateRequest{ChannelId: "ops", MessageId: "1", Message: msg}))
	if code(err) != connect.CodeNotFound {
		t.Errorf("unknown message: %v; want not_found", err)
	}
	_, err = c.Respond(ctx, connect.NewRequest(&chatv1.RespondRequest{ReplyToken: "expired-token", Message: msg}))
	if code(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired reply token: %v; want failed_precondition saying it expired", err)
	}

	bad := start(t, newEmulator(), map[string]any{"botToken": "revoked"})
	_, err = bad.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: "ops", Message: msg}))
	if code(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "Developer Portal") {
		t.Errorf("revoked token: %v; want unauthenticated with where to reset it", err)
	}
}

func TestRespond(t *testing.T) {
	ctx := context.Background()
	e := newEmulator()
	e.set(func(e *emulator) { e.tokens["tok-a"] = true })
	c := start(t, e, nil)
	if _, err := c.Respond(ctx, connect.NewRequest(&chatv1.RespondRequest{ReplyToken: "tok-a", Message: &chatv1.Message{Text: "done"}, Replace: true})); err != nil {
		t.Fatal(err)
	}
	if l := e.last(); l.Method != http.MethodPatch || l.Path != "/webhooks/"+appID+"/tok-a/messages/@original" || l.Auth != "" {
		t.Errorf("replace: %s %s (auth %q); want PATCH @original without the bot token", l.Method, l.Path, l.Auth)
	}
	if _, err := c.Respond(ctx, connect.NewRequest(&chatv1.RespondRequest{ReplyToken: "tok-a", Message: &chatv1.Message{Text: "only you"}, Private: true})); err != nil {
		t.Fatal(err)
	}
	var s sent
	l := e.last()
	_ = json.Unmarshal(l.Body, &s)
	if l.Method != http.MethodPost || l.Path != "/webhooks/"+appID+"/tok-a" || s.Flags != 64 {
		t.Errorf("private follow-up: %s %s flags %d; want POST to the webhook with flags 64", l.Method, l.Path, s.Flags)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	e := newEmulator()
	c := start(t, e, nil)
	res, err := c.Validate(ctx, connect.NewRequest(&chatv1.ValidateRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Msg.Ok || res.Msg.Message != "Connected as @kild; /kild is registered." || res.Msg.BotName != "kild" {
		t.Errorf("validate: %v", res.Msg)
	}
	var cmds []struct {
		Name    string
		Options []struct {
			Type int
			Name string
		}
	}
	l := e.last()
	if err := json.Unmarshal(l.Body, &cmds); err != nil || l.Method != http.MethodPut || len(cmds) != 1 || cmds[0].Name != "kild" ||
		len(cmds[0].Options) != 1 || cmds[0].Options[0].Type != 3 || cmds[0].Options[0].Name != "command" {
		t.Errorf("registration %s %s %s: want a bulk overwrite with /kild and its string option command", l.Method, l.Path, l.Body)
	}

	other := start(t, newEmulator(), map[string]any{"applicationId": "1180023458023491585"})
	res, err = other.Validate(ctx, connect.NewRequest(&chatv1.ValidateRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.Ok || !strings.Contains(res.Msg.Message, "application id") {
		t.Errorf("another application's id: %v; want ok false naming the application id", res.Msg)
	}
}

func TestConfigErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		over map[string]any
		want string
	}{
		"short public key":   {map[string]any{"publicKey": "abcd"}, "Public Key"},
		"no bot token":       {map[string]any{"botToken": ""}, "Reset Token"},
		"bad colour":         {map[string]any{"colorInfo": "blue"}, "#0A84FF"},
		"bad command name":   {map[string]any{"commandName": "run kild"}, "32"},
		"bad application id": {map[string]any{"applicationId": "my-app"}, "Application ID"},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := discord.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Configure(context.Background(), config("https://discord.com/api/v10", tc.over))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v; want an error mentioning %q", err, tc.want)
			}
		})
	}
}

func TestConformance(t *testing.T) {
	srv := httptest.NewServer(newEmulator())
	defer srv.Close()
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "chat", Config: config(srv.URL, nil),
		Definition: component.Definition{ID: discord.ID, Mode: component.ModeInProc, Factory: discord.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
