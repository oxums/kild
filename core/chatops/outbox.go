package chatops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// One queue per channel (edge case 10): messages go out in order, a 429
// is waited out (the platform's Retry-After, at most chat.send.max_wait)
// and tried again, and an edit of a message that is still waiting replaces
// the waiting edit, so a flood of deployment states becomes one edit with
// the newest. Slack allows about one message per second per channel and
// Discord answers 429 with retry_after; both are honoured the same way.

// ErrQueueFull is returned when a channel's queue holds chat.send.queue messages.
var ErrQueueFull = errors.New("the chat channel's send queue is full (chat.send.queue): the platform is rate limiting it; the notification is retried later")

// post is one message to send or edit.
type post struct {
	instance, channel string
	collapse          string // non-empty: a later post with the same key replaces this one while it waits
	upsert            string // non-empty: the record chat.message id; edit the message it names, else send and remember it
	msg               *chatv1.Message
	shows             messageRef // with upsert: what the record says once it went out
	done              []chan result
}

type result struct {
	id  string
	err error
}

type queue struct {
	mu      sync.Mutex
	items   []*post
	running bool
}

// Post sends msg to a channel through its queue and waits for the outcome.
func (s *Service) Post(ctx context.Context, instance, channel string, msg *chatv1.Message) (string, error) {
	return s.enqueue(ctx, &post{instance: instance, channel: channel, msg: msg}, true)
}

// enqueue adds p (or folds it into a waiting post with the same collapse
// key) and, when wait, waits for its outcome.
func (s *Service) enqueue(ctx context.Context, p *post, wait bool) (string, error) {
	k := key(p.instance, p.channel)
	s.outMu.Lock()
	q := s.outbox[k]
	if q == nil {
		q = &queue{}
		s.outbox[k] = q
	}
	s.outMu.Unlock()
	var ch chan result
	if wait {
		ch = make(chan result, 1)
	}
	q.mu.Lock()
	folded := false
	if p.collapse != "" {
		for i, w := range q.items {
			if i > 0 && w.collapse == p.collapse { // never the head: it may be on the wire
				w.msg, w.shows = p.msg, p.shows // the newest state wins; the waiting post keeps its place
				if ch != nil {
					w.done = append(w.done, ch)
				}
				folded = true
				break
			}
		}
	}
	if !folded {
		if len(q.items) >= SetSendQueue.Get(s.Config, config.Instance) {
			q.mu.Unlock()
			return "", ErrQueueFull
		}
		if ch != nil {
			p.done = append(p.done, ch)
		}
		q.items = append(q.items, p)
	}
	start := !q.running
	q.running = true
	q.mu.Unlock()
	if start {
		s.wg.Add(1)
		go func() { defer s.wg.Done(); s.drain(q) }()
	}
	if ch == nil {
		return "", nil
	}
	select {
	case r := <-ch:
		return r.id, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// drain sends a queue's posts one at a time until it is empty.
func (s *Service) drain(q *queue) {
	for {
		q.mu.Lock()
		if len(q.items) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		p := q.items[0]
		q.mu.Unlock()
		id, err := s.deliver(p)
		if err != nil && p.upsert != "" && s.ctx.Err() == nil { // given up: the next start must not bring it as news
			if ref, rerr := s.message(s.ctx, p.upsert); rerr == nil && ref.MessageID == "" {
				s.rememberMessage(s.ctx, p.upsert, p.shows)
			}
		}
		q.mu.Lock()
		q.items = q.items[1:]
		done := p.done
		q.mu.Unlock()
		for _, ch := range done {
			ch <- result{id, err}
		}
	}
}

// deliver tries p until it goes out, fails for good or runs out of attempts.
// The head of a queue is never folded into, so p.msg is fixed here.
func (s *Service) deliver(p *post) (string, error) {
	attempts := SetSendRetries.Get(s.Config, config.Instance)
	maxWait := SetSendMaxWait.Get(s.Config, config.Instance)
	var err error
	for i := range attempts {
		var id string
		id, err = s.once(p)
		if err == nil {
			s.healthy(p.instance, p.channel)
			return id, nil
		}
		switch connect.CodeOf(err) {
		case connect.CodeResourceExhausted, connect.CodeUnavailable, connect.CodeDeadlineExceeded:
		case connect.CodePermissionDenied, connect.CodeNotFound:
			s.channelBroken(p.instance, p.channel, err)
			return "", err
		default:
			return "", err
		}
		if i == attempts-1 {
			break
		}
		wait := retryAfter(err, i)
		if wait > maxWait {
			wait = maxWait
		}
		select {
		case <-s.ctx.Done():
			return "", s.ctx.Err()
		case <-time.After(wait):
		}
	}
	return "", fmt.Errorf("gave up after %d tries: %w", attempts, err)
}

// once makes one call: an edit of the remembered message, else a new one.
func (s *Service) once(p *post) (string, error) {
	c, err := s.Components.Chat(p.instance)
	if err != nil {
		return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("the chat instance %s is not running: %w", p.instance, err))
	}
	s.calls.RLock()
	defer s.calls.RUnlock()
	if s.ctx.Err() != nil {
		return "", s.ctx.Err()
	}
	ctx, cancel := s.callCtx(context.WithoutCancel(s.ctx)) // broken off, nobody would know whether the message is there
	defer cancel()
	if p.upsert != "" {
		if ref, _ := s.message(ctx, p.upsert); ref.MessageID != "" {
			_, err := c.Update(ctx, connect.NewRequest(&chatv1.UpdateRequest{ChannelId: p.channel, MessageId: ref.MessageID, Message: p.msg}))
			if err == nil {
				p.shows.MessageID = ref.MessageID
				s.rememberMessage(ctx, p.upsert, p.shows)
			}
			if connect.CodeOf(err) != connect.CodeNotFound {
				return ref.MessageID, err
			}
			// Deleted by someone: post a new one below.
		}
	}
	res, err := c.Send(ctx, connect.NewRequest(&chatv1.SendRequest{ChannelId: p.channel, Message: p.msg}))
	if err != nil {
		return "", err
	}
	if p.upsert != "" {
		p.shows.MessageID = res.Msg.MessageId
		s.rememberMessage(ctx, p.upsert, p.shows)
	}
	return res.Msg.MessageId, nil
}

// retryAfter is the platform's Retry-After, else a backoff from one second.
func retryAfter(err error, attempt int) time.Duration {
	var ce *connect.Error
	if errors.As(err, &ce) {
		if v, perr := strconv.ParseFloat(ce.Meta().Get("Retry-After"), 64); perr == nil && v >= 0 {
			return time.Duration(v * float64(time.Second))
		}
	}
	return time.Second << min(attempt, 6)
}

// scopeOpen marks the record of a message whose deployment goes on; its scope id is the deployment.
const scopeOpen = "open"

// messageRef is the message of a deployment in one channel. It is there before the message is.
type messageRef struct {
	MessageID string `json:"messageId"`       // "": it is still to be sent
	Shows     string `json:"shows,omitempty"` // the state and message of the deployment that it says

	open string // the deployment, until it is over
}

func (s *Service) message(ctx context.Context, id string) (messageRef, error) {
	var m messageRef
	r, err := s.Store.GetRecord(ctx, KindMessage, id)
	if err == nil {
		err = jsonUnmarshal(r.Data, &m)
	}
	return m, err
}

func (s *Service) rememberMessage(ctx context.Context, id string, m messageRef) {
	r := &store.Record{Kind: KindMessage, ID: id, Data: jsonRaw(m)}
	if m.open != "" {
		r.Scope, r.ScopeID = scopeOpen, m.open
	}
	if err := s.Store.PutRecord(ctx, r); err != nil {
		s.Log.Warn("remembering a chat message", "id", id, "err", err)
	}
}
