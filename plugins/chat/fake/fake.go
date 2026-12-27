// Package fake is chat/fake: a chat platform kept in memory, for dev mode, UI
// work, the parity harness and the conformance suite. It never talks to a
// real Discord or Slack. Requests are signed like Slack's (an HMAC over the
// timestamp and body, X-Fake-Signature and X-Fake-Timestamp), so the core's
// handling of refused, replayed and late requests is exercised for real.
// Memory is also the in-process platform core/chatops's tests drive
// (rate limits, removed bots and expired reply tokens on demand).
package fake

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
	"github.com/lu2000luk/kild/gen/kild/chat/v1/chatv1connect"
	"github.com/lu2000luk/kild/plugins/chat/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "chat/fake"

// Config is the instance config.
type Config struct {
	Secret     string    `json:"signingSecret"`
	Channels   string    `json:"channels"` // comma-separated
	MaxText    int       `json:"maxText"`
	ReplyTTLMs int64     `json:"replyTtlMs"`
	LatencyMs  int       `json:"latencyMs"`
	EchoURL    string    `json:"echoUrl"`
	Chaos      sim.Chaos `json:"chaos"`
}

// DefaultSecret signs requests when the config leaves the secret empty.
const DefaultSecret = "fake-signing-secret"

var schema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake chat",
  "properties": {
    "signingSecret": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Signing secret",
      "description": "Requests to the interactions URL are signed with it (X-Fake-Signature: hex HMAC-SHA256 of timestamp.body). Empty: fake-signing-secret.", "x-ui": {"group": "Simulation", "order": 1}},
    "channels": {"type": "string", "default": "ops,deploys", "title": "Channels",
      "description": "Comma-separated channel ids the bot is in. Posting anywhere else fails as a removed bot does.", "x-ui": {"group": "Simulation", "order": 2}},
    "maxText": {"type": "integer", "default": 2000, "minimum": 100, "maximum": 40000, "title": "Longest message",
      "description": "Characters a message may have, as Discord's 2000 and Slack's 4000.", "x-ui": {"group": "Simulation", "order": 3}},
    "replyTtlMs": {"type": "integer", "default": 900000, "minimum": 1000, "maximum": 3600000, "title": "Reply token lifetime",
      "description": "How long an interaction can still be answered (Discord: 15 minutes, Slack: 30).", "x-ui": {"group": "Simulation", "order": 4, "unit": "ms"}},
    "latencyMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 60000, "title": "Delay per call",
      "x-ui": {"group": "Simulation", "order": 5, "unit": "ms"}},
    "echoUrl": {"type": "string", "default": "", "title": "Echo URL",
      "description": "Also POST each message, edit and answer the bot sends here as JSON (fake.Echo), to watch the bot from a test or a demo. Empty: kept in memory only.", "x-ui": {"group": "Simulation", "order": 6}}
  }
}`)

var (
	shared   = map[string]*Memory{} // messages survive a reconfigure within one process
	sharedMu sync.Mutex
)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Fake chat", Icon: "message-circle",
		Description: "A chat platform kept in memory. For dev mode, UI work and tests; never talks to Discord or Slack.",
		Schema:      schema,
		New: func(raw json.RawMessage) (kit.Platform, error) {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return nil, err
			}
			m := Shared(c.Secret, splitList(c.Channels)...)
			m.mu.Lock()
			if c.MaxText > 0 {
				m.maxText = c.MaxText
			}
			if c.ReplyTTLMs > 0 {
				m.replyTTL = time.Duration(c.ReplyTTLMs) * time.Millisecond
			}
			m.latency = time.Duration(c.LatencyMs) * time.Millisecond
			m.echo = c.EchoURL
			m.mu.Unlock()
			return m, nil
		},
		Fake: true,
	}))
}

// Shared is the platform every instance with this secret and these
// channels uses in this process (tests reach it to read what was posted).
func Shared(secret string, channels ...string) *Memory {
	key := secret + "|" + strings.Join(channels, ",")
	sharedMu.Lock()
	defer sharedMu.Unlock()
	m := shared[key]
	if m == nil {
		m = NewMemory(secret, channels...)
		shared[key] = m
	}
	return m
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		s = "ops,deploys"
	}
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// Handler serves kild.chat.v1 over m, as the plugin does (core tests).
func Handler(m *Memory) chatv1connect.ChatServiceHandler {
	h := &kit.Handler{}
	h.Set(m)
	return h
}

// Sign returns the X-Fake-Signature of body sent at ts (Unix seconds).
func Sign(secret string, ts int64, body []byte) string {
	if secret == "" {
		secret = DefaultSecret
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%d.", ts)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Request is the JSON body of a fake interaction.
type Request struct {
	Type    string `json:"type"` // ping, command, button, suggest
	ID      string `json:"id,omitempty"`
	User    Who    `json:"user,omitzero"`
	Team    Who    `json:"team,omitzero"`
	Channel Who    `json:"channel,omitzero"`
	Text    string `json:"text,omitempty"`
	Action  string `json:"action,omitempty"`
	Message string `json:"message,omitempty"`
	// Fields and Focus: a command's options by name, and the one being typed (suggest).
	Fields map[string]string `json:"fields,omitempty"`
	Focus  string            `json:"focus,omitempty"`
	Prefix string            `json:"prefix,omitempty"` // typed before the command when it is not "/"
}

// Who is a user, team or channel.
type Who struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// Posted is one message the bot posted.
type Posted struct {
	ID      string
	Channel string
	Message *chatv1.Message
	Updates int
}

// Reply is one answer through a reply token.
type Reply struct {
	Token   string
	Message *chatv1.Message
	Private bool
	Replace bool
}

// Memory is a platform in memory.
type Memory struct {
	mu       sync.Mutex
	secret   string
	channels []string
	maxText  int
	replyTTL time.Duration
	latency  time.Duration
	now      func() time.Time
	seq      int
	posted   []*Posted
	replies  []*Reply
	tokens   map[string]time.Time // reply token → expiry
	limited  int                  // the next n Send/Update calls answer 429
	wait     time.Duration
	calls    int
	removed  map[string]bool // channels the bot was removed from
	echo     string          // POST what the bot sends here too ("" none)
}

// NewMemory is a platform whose bot is in channels.
func NewMemory(secret string, channels ...string) *Memory {
	if secret == "" {
		secret = DefaultSecret
	}
	if len(channels) == 0 {
		channels = []string{"ops", "deploys"}
	}
	return &Memory{secret: secret, channels: channels, maxText: 2000, replyTTL: 15 * time.Minute, now: time.Now,
		tokens: map[string]time.Time{}, removed: map[string]bool{}}
}

// SetNow replaces the clock (tests).
func (m *Memory) SetNow(now func() time.Time) {
	m.mu.Lock()
	m.now = now
	m.mu.Unlock()
}

// RateLimit makes the next n Send and Update calls answer 429 with wait.
func (m *Memory) RateLimit(n int, wait time.Duration) {
	m.mu.Lock()
	m.limited, m.wait = n, wait
	m.mu.Unlock()
}

// Remove takes the bot out of a channel, as someone kicking it would.
func (m *Memory) Remove(channel string) {
	m.mu.Lock()
	m.removed[channel] = true
	m.mu.Unlock()
}

// Expire makes a reply token unusable now.
func (m *Memory) Expire(token string) {
	m.mu.Lock()
	m.tokens[token] = time.Time{}
	m.mu.Unlock()
}

// Posted lists the messages in a channel, oldest first (copies).
func (m *Memory) Posted(channel string) []Posted {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Posted
	for _, p := range m.posted {
		if p.Channel == channel {
			out = append(out, Posted{ID: p.ID, Channel: p.Channel, Message: proto.Clone(p.Message).(*chatv1.Message), Updates: p.Updates})
		}
	}
	return out
}

// Replies lists the answers given through reply tokens, oldest first.
func (m *Memory) Replies() []Reply {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Reply, len(m.replies))
	for i, r := range m.replies {
		out[i] = *r
	}
	return out
}

// Calls counts Send and Update calls that reached the platform, 429s included.
func (m *Memory) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *Memory) Caps() *chatv1.Capabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &chatv1.Capabilities{Platform: "fake", MaxText: uint32(m.maxText), MaxFields: 25, MaxButtons: 5, MaxActionId: 100, //nolint:gosec // bounded by the schema
		ReplyTtlMs: m.replyTTL.Milliseconds(), Scopes: "nothing: it is a fake", CommandPrefix: "/", InteractionsSetting: "nowhere: sign requests with the fake's signing secret"}
}

func (m *Memory) Validate(context.Context, string) *chatv1.ValidateResponse {
	return &chatv1.ValidateResponse{Ok: true, Message: "Connected as @kild-fake in Fake Team.", BotName: "kild-fake", TeamName: "Fake Team"}
}

func (m *Memory) Ingest(_ context.Context, r *chatv1.IngestRequest) *chatv1.IngestResponse {
	sig, ts := r.Headers["x-fake-signature"], r.Headers["x-fake-timestamp"]
	if sig == "" || ts == "" {
		return kit.Refuse("no X-Fake-Signature or X-Fake-Timestamp header")
	}
	if err := kit.Fresh(ts, r.NowUnixMs, r.WindowMs); err != nil {
		return kit.Refuse(err.Error())
	}
	n, _ := strconv.ParseInt(ts, 10, 64)
	want := Sign(m.secret, n, r.Body)
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return kit.Refuse("the signature does not match the signing secret")
	}
	var q Request
	if err := json.Unmarshal(r.Body, &q); err != nil {
		return kit.Bad("the body is not JSON: " + err.Error())
	}
	switch q.Type {
	case "ping":
		return kit.JSON([]byte(`{"type":"pong"}`))
	case "command", "button", "suggest":
	default:
		return kit.Bad("unknown interaction type " + strconv.Quote(q.Type))
	}
	if q.ID == "" {
		return kit.Bad("an interaction needs an id")
	}
	if q.Type == "suggest" {
		_, empty := m.Choices(nil)
		res := kit.JSON(empty)
		res.Interaction = &chatv1.Interaction{Id: q.ID, Kind: "suggest", UserId: q.User.ID, UserName: q.User.Name, TeamId: q.Team.ID, TeamName: q.Team.Name,
			ChannelId: q.Channel.ID, ChannelName: q.Channel.Name, Text: q.Text, Fields: q.Fields, Focus: q.Focus}
		return res
	}
	private := false
	if q.Type == "command" {
		first, _, _ := strings.Cut(strings.TrimSpace(q.Text), " ")
		private = slices.Contains(r.PrivateCommands, strings.ToLower(first))
	}
	token := "rt_" + q.ID
	exp := time.UnixMilli(r.NowUnixMs).Add(m.replyTTL)
	m.mu.Lock()
	m.tokens[token] = exp
	m.mu.Unlock()
	kind := "command"
	if q.Type == "button" {
		kind = "button"
	}
	ack, _ := json.Marshal(map[string]any{"type": "deferred", "private": private})
	res := kit.JSON(ack)
	res.Interaction = &chatv1.Interaction{Id: q.ID, Kind: kind, UserId: q.User.ID, UserName: q.User.Name, TeamId: q.Team.ID, TeamName: q.Team.Name,
		ChannelId: q.Channel.ID, ChannelName: q.Channel.Name, Text: q.Text, ActionId: q.Action, MessageId: q.Message,
		ReplyToken: token, ReplyExpiresUnixMs: exp.UnixMilli(), Private: private, Fields: q.Fields, CommandPrefix: q.Prefix}
	return res
}

// Choices is every suggestion as {"type":"choices","choices":[{"name","value"}]}.
func (m *Memory) Choices(list []*chatv1.Choice) (string, []byte) {
	out := make([]map[string]string, len(list))
	for i, c := range list {
		out[i] = map[string]string{"name": c.Name, "value": c.Value}
	}
	b, _ := json.Marshal(map[string]any{"type": "choices", "choices": out})
	return "application/json", b
}

// enter waits the latency; it returns with m.mu held.
func (m *Memory) enter(ctx context.Context) error {
	m.mu.Lock()
	d := m.latency
	m.mu.Unlock()
	if d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	m.mu.Lock()
	return nil
}

// post checks the channel and the rate limit; m.mu is held.
func (m *Memory) post(channel string) error {
	m.calls++
	if m.limited > 0 {
		m.limited--
		return kit.RateLimited("the fake platform", m.wait)
	}
	if !slices.Contains(m.channels, channel) || m.removed[channel] {
		return kit.Errorf(connect.CodePermissionDenied, "the bot is not in channel %s (missing access): invite it to the channel again, or pick another channel in the project's chat subscriptions", channel)
	}
	return nil
}

func (m *Memory) Send(ctx context.Context, channel string, msg *chatv1.Message) (string, error) {
	if err := m.enter(ctx); err != nil {
		return "", err
	}
	defer m.mu.Unlock()
	if err := m.post(channel); err != nil {
		return "", err
	}
	m.seq++
	p := &Posted{ID: "m" + strconv.Itoa(m.seq), Channel: channel, Message: proto.Clone(msg).(*chatv1.Message)}
	m.posted = append(m.posted, p)
	m.emit(Echo{Kind: "send", Channel: channel, MessageID: p.ID, Message: msg})
	return p.ID, nil
}

func (m *Memory) Update(ctx context.Context, channel, id string, msg *chatv1.Message) error {
	if err := m.enter(ctx); err != nil {
		return err
	}
	defer m.mu.Unlock()
	if err := m.post(channel); err != nil {
		return err
	}
	for _, p := range m.posted {
		if p.ID == id && p.Channel == channel {
			p.Message, p.Updates = proto.Clone(msg).(*chatv1.Message), p.Updates+1
			m.emit(Echo{Kind: "update", Channel: channel, MessageID: id, Message: msg})
			return nil
		}
	}
	return kit.Errorf(connect.CodeNotFound, "no message %s in channel %s: it was deleted; Kild posts a new one", id, channel)
}

func (m *Memory) Respond(ctx context.Context, token string, msg *chatv1.Message, private, replace bool) error {
	if err := m.enter(ctx); err != nil {
		return err
	}
	defer m.mu.Unlock()
	exp, ok := m.tokens[token]
	if !ok {
		return kit.Errorf(connect.CodeNotFound, "unknown reply token")
	}
	if !m.now().Before(exp) {
		return kit.Errorf(connect.CodeFailedPrecondition, "the reply token expired (it works for %s): Kild posts the answer in the channel instead", m.replyTTL)
	}
	m.replies = append(m.replies, &Reply{Token: token, Message: proto.Clone(msg).(*chatv1.Message), Private: private, Replace: replace})
	m.emit(Echo{Kind: "respond", Token: token, Private: private, Message: msg})
	return nil
}

// Echo is what the bot sent, as POSTed to the echoUrl.
type Echo struct {
	Kind      string          `json:"kind"` // send, update, respond
	Channel   string          `json:"channel,omitempty"`
	MessageID string          `json:"messageId,omitempty"`
	Token     string          `json:"token,omitempty"` // respond: the reply token ("rt_" + interaction id)
	Private   bool            `json:"private,omitempty"`
	Message   *chatv1.Message `json:"message"`
}

// emit POSTs e to the echo URL in the background; m.mu is held.
func (m *Memory) emit(e Echo) {
	if m.echo == "" {
		return
	}
	e.Message = proto.Clone(e.Message).(*chatv1.Message)
	to := m.echo
	go func() {
		b, _ := json.Marshal(e)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(b))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = res.Body.Close()
		} // shortcut: best effort, a lost echo is only a missed line in a demo
	}()
}
