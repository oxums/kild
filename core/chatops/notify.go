package chatops

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/notify"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// Deliver posts a notification through a chat channel's bot: core/notify's
// poster for channels of type chat (notify.Service.SetChat).
func (s *Service) Deliver(ctx context.Context, c *notify.NotificationChannel, n notify.Notification) error {
	if !s.on() {
		return &notify.DeliveryError{What: "chat operations are turned off", Why: "flags.chat is off", Fix: "kild config set flags.chat true, or disable this channel", Permanent: true}
	}
	if c.ChatDeployments && strings.HasPrefix(n.Event, "deployment.") && n.Event != "deployment.crashed" {
		return nil // the deployment's own message, edited in place, already says it
	}
	msg := &chatv1.Message{Title: n.Title, Text: n.Body, Severity: string(n.Severity), Link: n.Link, LinkLabel: "Open in Kild"}
	if strings.HasPrefix(n.Link, "/") {
		msg.Link = s.link(n.Link)
	}
	if msg.Link == "" {
		msg.LinkLabel = ""
	}
	if n.Event == "notify.test" {
		msg.Severity = "success"
	}
	keys := make([]string, 0, len(n.Fields))
	for k := range n.Fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		msg.Fields = append(msg.Fields, &chatv1.Field{Name: k, Value: n.Fields[k]})
	}
	_, err := s.Post(ctx, c.ChatInstance, c.ChatChannel, s.fit(ctx, c.ChatInstance, msg))
	if err == nil {
		return nil
	}
	de := &notify.DeliveryError{What: "could not post in chat channel " + nonEmpty(c.ChatChannelName, c.ChatChannel), Why: err.Error()}
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied, connect.CodeNotFound:
		de.Permanent, de.Fix = true, "invite the bot to the channel again (or give it back the permission it lost), then press Test"
	case connect.CodeUnauthenticated:
		de.Permanent, de.Fix = true, "the bot's token was refused: paste a new one into the chat instance in Settings › Components"
	default:
		if errors.Is(err, ErrQueueFull) {
			de.Fix = "Kild retries; the platform is rate limiting this channel"
		} else {
			de.Fix = "Kild retries with backoff"
		}
	}
	return de
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
