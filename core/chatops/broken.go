package chatops

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
)

// Broken is a channel the bot could not post in (record chat.broken).
type Broken struct {
	Instance string    `json:"instance"`
	Channel  string    `json:"channel"`
	Error    string    `json:"error" doc:"What the platform said, why, and the fix."`
	Since    time.Time `json:"since"`
}

// loadBroken reads the broken channels once at start, so a restart does not tell admins again.
func (s *Service) loadBroken(ctx context.Context) {
	recs, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: KindBroken}, store.Page{Limit: 1000})
	if err != nil {
		s.Log.Warn("reading broken chat channels", "err", err)
		return
	}
	for _, r := range recs.Items {
		s.broken.Store(r.ID, true)
	}
}

// channelBroken marks a channel broken and tells admins, once until it
// works again (edge case 9).
func (s *Service) channelBroken(instance, channel string, cause error) {
	k := key(instance, channel)
	if _, told := s.broken.LoadOrStore(k, true); told {
		return
	}
	ctx := context.WithoutCancel(s.ctx)
	b := Broken{Instance: instance, Channel: channel, Error: cause.Error(), Since: s.Now().UTC()}
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: KindBroken, ID: k, Data: jsonRaw(b)}); err != nil {
		s.Log.Warn("marking a chat channel broken", "channel", k, "err", err)
	}
	s.Log.Warn("chat channel broken", "instance", instance, "channel", channel, "err", cause)
	if s.Notify == nil {
		return
	}
	n := notify.Notification{Event: "chat.channel_broken", Severity: notify.Warning, DedupKey: "chat.broken:" + k,
		Title: "Kild cannot post in a chat channel",
		Body: "The bot of chat instance " + instance + " could not post in channel " + channel + ": " + cause.Error() +
			"\nInvite the bot back to the channel (or give it the permissions it lost), then press Test on the subscription. Messages for the channel wait until then.",
		Link:   "/settings?section=Chat",
		Fields: map[string]string{"Instance": instance, "Channel": channel}}
	if err := s.Notify.Send(ctx, n); err != nil {
		s.Log.Warn("telling admins about a broken chat channel", "err", err)
	}
}

// healthy clears a channel's broken mark after a successful post.
func (s *Service) healthy(instance, channel string) {
	k := key(instance, channel)
	if _, was := s.broken.LoadAndDelete(k); !was {
		return
	}
	if err := s.Store.DeleteRecord(context.WithoutCancel(s.ctx), KindBroken, k); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.Log.Warn("clearing a chat channel's broken mark", "channel", k, "err", err)
	}
}

// BrokenChannels lists the channels the bot cannot post in.
func (s *Service) BrokenChannels(ctx context.Context) ([]Broken, error) {
	recs, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: KindBroken}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	out := make([]Broken, 0, len(recs.Items))
	for _, r := range recs.Items {
		var b Broken
		if json.Unmarshal(r.Data, &b) == nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func jsonRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
