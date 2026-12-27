package chatops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// Answer is what the interactions URL answers the platform.
type Answer struct {
	Status      int
	ContentType string
	Body        []byte
}

func plain(status int, text string) Answer {
	return Answer{Status: status, ContentType: "text/plain; charset=utf-8", Body: []byte(text)}
}

// Ingest handles one request to /v1/chat/{instance}/interactions. The
// component verifies the signature before anything is parsed (edge case 1);
// a verified interaction is deduplicated (edge case 2), remembered until it
// is answered (edge case 12) and run in the background, so the platform
// gets its acknowledgement at once (edge case 3).
func (s *Service) Ingest(ctx context.Context, instance string, method string, headers map[string]string, body []byte) Answer {
	if !s.on() {
		return plain(404, "Kild chat operations are turned off (flags.chat).")
	}
	started := time.Now()
	c, err := s.Components.Chat(instance)
	if err != nil {
		return plain(404, "No chat instance "+instance+" runs on this Kild.")
	}
	res, err := c.Ingest(ctx, connect.NewRequest(&chatv1.IngestRequest{Method: method, Headers: headers, Body: body,
		NowUnixMs: s.Now().UnixMilli(), WindowMs: SetSignatureWindow.Get(s.Config, config.Instance).Milliseconds(),
		PrivateCommands: s.privateCommands()}))
	if err != nil {
		s.Log.Warn("chat ingest failed", "instance", instance, "err", err)
		return plain(503, "The chat component could not read the request; Kild logged why.")
	}
	m := res.Msg
	if m.Refused != "" {
		s.refused.Add(1)
		s.Log.Warn("chat request refused", "instance", instance, "why", m.Refused, "refused_total", s.refused.Load())
	}
	out := Answer{Status: int(m.Status), ContentType: m.ContentType, Body: m.Body}
	in := m.Interaction
	if in == nil || m.Refused != "" {
		return out
	}
	if in.Kind == "suggest" {
		return s.suggest(ctx, c, instance, in, out, started.Add(SetSuggestWait.Get(s.Config, config.Instance)))
	}
	fresh, err := s.claim(ctx, instance, in.Id)
	if err != nil {
		s.Log.Warn("chat dedupe failed", "instance", instance, "err", err)
		return plain(503, "Kild could not record the interaction; the platform may send it again.")
	}
	if !fresh {
		return out // a retry: acknowledged again, run once
	}
	platform := s.platform(ctx, instance)
	pend := pending{Instance: instance, Platform: platform, Interaction: jsonRaw(in)}
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: KindPending, ID: key(instance, in.Id), Data: jsonRaw(pend)}); err != nil {
		s.Log.Warn("remembering a chat interaction", "err", err)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.run(instance, platform, in)
	}()
	return out
}

// claim marks an interaction seen; false when it was seen within
// chat.dedupe.window. The idempotency key table gives an atomic insert.
func (s *Service) claim(ctx context.Context, instance, id string) (bool, error) {
	now := s.Now().UTC()
	_, claimed, err := s.Store.ClaimIdempotencyKey(ctx, &store.IdempotencyKey{Owner: "chat:" + instance, Key: id, Fingerprint: "chat",
		CreatedAt: now, ExpiresAt: now.Add(SetDedupeWindow.Get(s.Config, config.Instance))})
	return claimed, err
}

// pending is an interaction not answered yet (record chat.pending).
type pending struct {
	Instance    string          `json:"instance"`
	Platform    string          `json:"platform"`
	Interaction json.RawMessage `json:"interaction"` // protojson-free: the generated struct's JSON
}

// run executes an interaction and answers it.
func (s *Service) run(instance, platform string, in *chatv1.Interaction) {
	ctx, cancel := context.WithTimeout(s.ctx, SetCommandTimeout.Get(s.Config, config.Instance))
	defer cancel()
	r := s.handle(ctx, instance, platform, in)
	if ctx.Err() != nil && s.ctx.Err() == nil {
		r = private(say("warning", "That took too long", fmt.Sprintf("Kild stopped waiting after %s (chat.command.timeout). It may still finish: check in Kild.", SetCommandTimeout.Get(s.Config, config.Instance))))
	}
	if s.ctx.Err() != nil {
		return // shutting down: the pending record answers after the restart
	}
	s.answer(context.WithoutCancel(ctx), instance, in, r)
	if err := s.Store.DeleteRecord(context.WithoutCancel(ctx), KindPending, key(instance, in.Id)); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.Log.Warn("forgetting an answered chat interaction", "err", err)
	}
}

// answer replies through the reply token, or, when it expired, with an
// ordinary channel message (edge case 4). A private answer is never posted
// in the channel: the channel is told to run it again instead.
func (s *Service) answer(ctx context.Context, instance string, in *chatv1.Interaction, r *reply) {
	if r == nil || r.msg == nil {
		return
	}
	msg := s.fit(ctx, instance, r.msg)
	if s.Now().UnixMilli() < in.ReplyExpiresUnixMs {
		c, err := s.Components.Chat(instance)
		if err == nil {
			cctx, cancel := s.callCtx(ctx)
			// A command's deferred answer is replaced (its privacy was set at the
			// acknowledgement); a button's answer is a new message.
			_, err = c.Respond(cctx, connect.NewRequest(&chatv1.RespondRequest{ReplyToken: in.ReplyToken, Message: msg,
				Private: r.private || in.Private, Replace: in.Kind == "command"}))
			cancel()
			if err == nil {
				return
			}
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			s.Log.Warn("answering a chat interaction", "instance", instance, "err", err)
		}
	}
	if in.ChannelId == "" {
		return
	}
	if r.private || in.Private {
		msg = &chatv1.Message{Severity: "info", Text: fmt.Sprintf("%s, the answer to your Kild command was ready after the platform's reply window closed, and it is only for you: run it again.", in.UserName)}
	}
	if _, err := s.Post(ctx, instance, in.ChannelId, msg); err != nil {
		s.Log.Warn("posting a chat answer in its channel", "instance", instance, "err", err)
	}
}

// recoverPending answers what a restart interrupted (edge case 12): "run it
// again" while the reply token works, else nothing; the records go.
func (s *Service) recoverPending(ctx context.Context) {
	l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: KindPending}, store.Page{Limit: 1000})
	if err != nil {
		s.Log.Warn("reading interrupted chat interactions", "err", err)
		return
	}
	for _, rec := range l.Items {
		var p pending
		var in chatv1.Interaction
		if json.Unmarshal(rec.Data, &p) == nil && json.Unmarshal(p.Interaction, &in) == nil && s.Now().UnixMilli() < in.ReplyExpiresUnixMs {
			s.answer(ctx, p.Instance, &in, private(say("warning", "Interrupted", "Kild restarted while running this, so it may not have finished. Check in Kild, then run it again.")))
		}
		if err := s.Store.DeleteRecord(ctx, KindPending, rec.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.Log.Warn("forgetting an interrupted chat interaction", "err", err)
		}
	}
}

// ---- capabilities (cached) ----

type capsEntry struct {
	caps *chatv1.Capabilities
	at   time.Time
}

func (s *Service) caps(ctx context.Context, instance string) *chatv1.Capabilities {
	if e, ok := s.capsSeen.Load(instance); ok && s.Now().Sub(e.(capsEntry).at) < time.Minute {
		return e.(capsEntry).caps
	}
	c, err := s.Components.Chat(instance)
	if err != nil {
		return &chatv1.Capabilities{}
	}
	cctx, cancel := s.callCtx(ctx)
	defer cancel()
	res, err := c.GetCapabilities(cctx, connect.NewRequest(&chatv1.GetCapabilitiesRequest{}))
	if err != nil {
		return &chatv1.Capabilities{}
	}
	s.capsSeen.Store(instance, capsEntry{res.Msg.Capabilities, s.Now()})
	return res.Msg.Capabilities
}

func (s *Service) platform(ctx context.Context, instance string) string {
	return s.caps(ctx, instance).GetPlatform()
}

// fit cuts a message's text to the platform's limit with a pointer to the
// full view (edge case 11). Without a link it says where to look.
func (s *Service) fit(ctx context.Context, instance string, m *chatv1.Message) *chatv1.Message {
	max := int(s.caps(ctx, instance).GetMaxText())
	r := []rune(m.Text)
	if max <= 0 || len(r) <= max {
		return m
	}
	tail := "\n… cut here: the full text is in Kild."
	if m.Link != "" {
		tail = "\n… cut here: the full text is at " + m.Link
	}
	keep := max - len([]rune(tail))
	if keep < 0 {
		keep = 0
	}
	cut := proto.Clone(m).(*chatv1.Message)
	cut.Text = strings.TrimRight(string(r[:keep]), "\n") + tail
	return cut
}
