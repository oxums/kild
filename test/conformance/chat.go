package conformance

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
)

// The chat suite (D209, D259): a platform refuses every request it cannot
// verify before parsing it, answers PINGs and signed commands with an
// acknowledgement and a neutral interaction, posts and edits messages cut
// to its limits, and says when it may not post. Platform packages run the
// suite against an emulator of their API; chat/fake runs it as it is.
//
// The signed scenarios need a way to sign like the platform does: a test
// registers one with RegisterChatSigner (skipped when there is none). The
// channel the bot is in comes from the instance config's
// "conformanceChannel" (default "ops").

// ChatSigner signs a body for a platform at now. kind is "ping", "command"
// (text: the command's name and its arguments), "suggest" (text: a
// command's name and what is typed so far in its service field) or "button"
// (text: the action id); the
// signer builds the platform's body for it and returns it with its headers.
type ChatSigner func(cfg json.RawMessage, kind, id, text string, now time.Time) (headers map[string]string, body []byte)

var (
	chatSignersMu sync.RWMutex
	chatSigners   = map[string]ChatSigner{}
)

// RegisterChatSigner makes the signed scenarios run for a platform (the
// Capabilities.platform name).
func RegisterChatSigner(platform string, s ChatSigner) {
	chatSignersMu.Lock()
	chatSigners[platform] = s
	chatSignersMu.Unlock()
}

func chatClient(t *T) chatv1connect.ChatServiceClient {
	c := t.Conn()
	return chatv1connect.NewChatServiceClient(c.HTTPClient, c.BaseURL)
}

func chatCaps(t *T) *chatv1.Capabilities {
	res, err := chatClient(t).GetCapabilities(t.Context(), connect.NewRequest(&chatv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

func chatChannel(t *T) string {
	var c struct {
		Channel string `json:"conformanceChannel"`
	}
	_ = json.Unmarshal(t.Config(), &c)
	if c.Channel == "" {
		return "ops"
	}
	return c.Channel
}

func chatSigner(t *T) ChatSigner {
	p := chatCaps(t).Platform
	chatSignersMu.RLock()
	s := chatSigners[p]
	chatSignersMu.RUnlock()
	if s == nil {
		t.Skipf("no signer registered for %s (conformance.RegisterChatSigner)", p)
	}
	return s
}

func chatIngest(t *T, headers map[string]string, body []byte, now time.Time) *chatv1.IngestResponse {
	h := map[string]string{"content-type": "application/json"}
	for k, v := range headers {
		h[strings.ToLower(k)] = v
	}
	res, err := chatClient(t).Ingest(t.Context(), connect.NewRequest(&chatv1.IngestRequest{Method: "POST", Headers: h, Body: body,
		NowUnixMs: now.UnixMilli(), WindowMs: 5 * 60 * 1000, PrivateCommands: []string{"link", "logs"}}))
	t.Must(err, "Ingest")
	return res.Msg
}

func init() {
	Register("chat",
		Scenario{Name: "capabilities", Description: "capabilities name the platform, its limits, the reply token lifetime and what the app needs", Run: func(t *T) {
			c := chatCaps(t)
			if c.Platform == "" || c.MaxText == 0 || c.MaxButtons == 0 || c.MaxActionId == 0 || c.ReplyTtlMs <= 0 {
				t.Errorf("capabilities %v: want a platform, max_text, max_buttons, max_action_id and reply_ttl_ms", c)
			}
			if c.Scopes == "" || c.InteractionsSetting == "" {
				t.Errorf("no scopes or interactions_setting: setup and errors must say what the app needs and where the URL goes")
			}
		}},
		Scenario{Name: "validate", Description: "Validate answers with a message whether or not the credentials work", Run: func(t *T) {
			res, err := chatClient(t).Validate(t.Context(), connect.NewRequest(&chatv1.ValidateRequest{InteractionsUrl: "https://kild.example/v1/chat/x/interactions"}))
			t.Must(err, "Validate")
			if res.Msg.Message == "" {
				t.Errorf("Validate gave no message")
			}
		}},
		Scenario{Name: "unsigned-refused", Description: "a request without signature headers is 401, with the reason, and nothing parsed", Run: func(t *T) {
			res := chatIngest(t, nil, []byte(`{"type":1}`), time.Now())
			if res.Status != 401 || res.Refused == "" || res.Interaction != nil {
				t.Errorf("unsigned: status %d, refused %q, interaction %v; want 401 with a reason and no interaction", res.Status, res.Refused, res.Interaction)
			}
		}},
		Scenario{Name: "forged-refused", Description: "made-up signatures in every platform's headers are 401", Run: func(t *T) {
			ts := time.Now().Unix()
			h := map[string]string{
				"x-signature-ed25519": strings.Repeat("ab", 64), "x-signature-timestamp": itoa(ts),
				"x-slack-signature": "v0=" + strings.Repeat("0", 64), "x-slack-request-timestamp": itoa(ts),
				"x-fake-signature": strings.Repeat("0", 64), "x-fake-timestamp": itoa(ts),
			}
			res := chatIngest(t, h, []byte(`{"type":1}`), time.Now())
			if res.Status != 401 || res.Interaction != nil {
				t.Errorf("forged: status %d, interaction %v; want 401 and nothing parsed", res.Status, res.Interaction)
			}
		}},
		Scenario{Name: "signed-ping", Description: "a signed PING is answered at once and is no interaction", Run: func(t *T) {
			sign := chatSigner(t)
			now := time.Now()
			h, b := sign(t.Config(), "ping", "", "", now)
			res := chatIngest(t, h, b, now)
			if res.Status != 200 || res.Interaction != nil || len(res.Body) == 0 {
				t.Errorf("ping: status %d, body %q, interaction %v; want 200 with a body and no interaction", res.Status, res.Body, res.Interaction)
			}
		}},
		Scenario{Name: "signed-command", Description: "a signed command is acknowledged and becomes an interaction with its user, channel, text and reply token", Run: func(t *T) {
			sign := chatSigner(t)
			now := time.Now()
			h, b := sign(t.Config(), "command", "conf-1", "status shop", now)
			res := chatIngest(t, h, b, now)
			in := res.Interaction
			if res.Status != 200 || in == nil {
				t.Fatalf("command: status %d, body %q; want 200 and an interaction", res.Status, res.Body)
			}
			if in.Id == "" || in.Kind != "command" || in.UserId == "" || in.ChannelId == "" || in.ReplyToken == "" || in.ReplyExpiresUnixMs <= now.UnixMilli() {
				t.Errorf("interaction %v: want an id, kind command, a user, a channel and a reply token that works for a while", in)
			}
			if len(in.Fields) > 0 { // the platform's commands have options
				if in.Text != "status" || in.Fields["service"] != "shop" {
					t.Errorf("text %q, fields %v: want status, and shop as its service", in.Text, in.Fields)
				}
			} else if !strings.Contains(in.Text, "status shop") {
				t.Errorf("text %q: want the command's name and what followed it", in.Text)
			}
			if chatCaps(t).CommandPrefix == "" {
				t.Errorf("no command_prefix: help and errors must say how a command is typed")
			}
			if in.Private {
				t.Errorf("status is not a private command, but the acknowledgement was private")
			}
			h, b = sign(t.Config(), "command", "conf-2", "logs api", now)
			if in := chatIngest(t, h, b, now).Interaction; in == nil || !in.Private {
				t.Errorf("logs is in private_commands: want a private acknowledgement")
			}
		}},
		Scenario{Name: "suggest", Description: "a command being filled in is answered at once with no suggestions and names its focused field; Choices writes the platform's answer", Run: func(t *T) {
			choices := []*chatv1.Choice{{Name: "shop · acme / production", Value: "prj_1/env_1/res_1"}}
			out, err := chatClient(t).Choices(t.Context(), connect.NewRequest(&chatv1.ChoicesRequest{Choices: choices}))
			if connect.CodeOf(err) == connect.CodeUnimplemented {
				t.Skipf("the platform shows no suggestions")
			}
			t.Must(err, "Choices")
			if out.Msg.ContentType == "" || !strings.Contains(string(out.Msg.Body), "prj_1/env_1/res_1") {
				t.Errorf("Choices: %s %q; want a body with the choice's value", out.Msg.ContentType, out.Msg.Body)
			}
			sign := chatSigner(t)
			now := time.Now()
			h, b := sign(t.Config(), "suggest", "conf-5", "deploy sho", now)
			res := chatIngest(t, h, b, now)
			in := res.Interaction
			if res.Status != 200 || len(res.Body) == 0 || in == nil {
				t.Fatalf("suggest: status %d, body %q, interaction %v; want 200, an empty answer and an interaction", res.Status, res.Body, in)
			}
			if in.Kind != "suggest" || in.Text != "deploy" || in.Focus != "service" || in.Fields["service"] != "sho" || in.UserId == "" {
				t.Errorf("interaction %v: want kind suggest, text deploy, focus service with what is typed, and a user", in)
			}
		}},
		Scenario{Name: "signed-button", Description: "a signed button press becomes an interaction with its action id", Run: func(t *T) {
			sign := chatSigner(t)
			now := time.Now()
			h, b := sign(t.Config(), "button", "conf-3", "approve:crq_1", now)
			res := chatIngest(t, h, b, now)
			if res.Status != 200 || res.Interaction == nil || res.Interaction.Kind != "button" || res.Interaction.ActionId != "approve:crq_1" {
				t.Errorf("button: status %d, interaction %v; want 200 and a button interaction with its action id", res.Status, res.Interaction)
			}
		}},
		Scenario{Name: "stale-refused", Description: "a correctly signed request older than the window is 401 and the reason names the clock", Run: func(t *T) {
			sign := chatSigner(t)
			then := time.Now().Add(-10 * time.Minute)
			h, b := sign(t.Config(), "command", "conf-4", "status", then)
			res := chatIngest(t, h, b, time.Now())
			if res.Status != 401 || res.Interaction != nil || !strings.Contains(res.Refused, "clock") {
				t.Errorf("stale: status %d, refused %q; want 401 naming the clock", res.Status, res.Refused)
			}
		}},
		Scenario{Name: "send-update", Description: "Send posts a message and Update replaces it; text over the limit and too many buttons are cut, not refused", Run: func(t *T) {
			c := chatCaps(t)
			ch := chatChannel(t)
			var buttons []*chatv1.Button
			for i := range 12 {
				buttons = append(buttons, &chatv1.Button{ActionId: "b" + itoa(int64(i)), Label: "Button"})
			}
			msg := &chatv1.Message{Title: "Kild conformance", Text: strings.Repeat("x", int(c.MaxText)+50), Severity: "info", Buttons: buttons,
				Fields: []*chatv1.Field{{Name: "Service", Value: "api"}}, Link: "https://kild.example/p/1"}
			res, err := chatClient(t).Send(t.Context(), connect.NewRequest(&chatv1.SendRequest{ChannelId: ch, Message: msg}))
			t.Must(err, "Send")
			if res.Msg.MessageId == "" {
				t.Fatalf("Send gave no message id")
			}
			msg.Title, msg.Severity = "Kild conformance, updated", "success"
			_, err = chatClient(t).Update(t.Context(), connect.NewRequest(&chatv1.UpdateRequest{ChannelId: ch, MessageId: res.Msg.MessageId, Message: msg}))
			t.Must(err, "Update")
		}},
		Scenario{Name: "not-in-channel", Description: "posting where the bot is not is CodePermissionDenied or CodeNotFound with the fix", Run: func(t *T) {
			_, err := chatClient(t).Send(t.Context(), connect.NewRequest(&chatv1.SendRequest{ChannelId: "kild-conformance-nowhere", Message: &chatv1.Message{Text: "hi"}}))
			if c := connect.CodeOf(err); !slices.Contains([]connect.Code{connect.CodePermissionDenied, connect.CodeNotFound}, c) {
				t.Errorf("send to an unknown channel: %v (code %v); want permission_denied or not_found", err, c)
			}
		}},
		Scenario{Name: "respond-bad-token", Description: "Respond with a token the platform never gave is an error, never a silent success", Run: func(t *T) {
			_, err := chatClient(t).Respond(t.Context(), connect.NewRequest(&chatv1.RespondRequest{ReplyToken: "kild-conformance-unknown", Message: &chatv1.Message{Text: "hi"}}))
			if err == nil {
				t.Errorf("Respond with an unknown token succeeded")
			}
		}},
	)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
