package resp

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/kvs"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
)

// Keyspace notifications [notify]: a subscriber hears of key changes on
// __keyspace@0__:<key> (the event is the message) and __keyevent@0__:<event>
// (the key is), fed by the store's Watch. Redis has them off until
// notify-keyspace-events is set; here they are always on for who subscribes.
//
// [notify]: https://redis.io/docs/latest/develop/pubsub/keyspace-notifications/

const (
	keyspace = "__keyspace@0__:"
	keyevent = "__keyevent@0__:"
)

// subs are a connection's subscriptions.
type subs struct {
	channels, patterns []string // guarded by conn.wmu
	stop               context.CancelFunc
}

func (s *subs) count() int { return len(s.channels) + len(s.patterns) }

func cmdSubscribe(c *conn, a [][]byte) {
	pattern := strings.EqualFold(string(a[0]), "PSUBSCRIBE")
	for _, ch := range a[1:] {
		n := string(ch)
		if !strings.HasPrefix(n, keyspace) && !strings.HasPrefix(n, keyevent) && (!pattern || !strings.HasPrefix(n, "__key")) {
			c.unknown = true
			c.refuse("ERR only key change channels (__keyspace@0__:<key> and __keyevent@0__:<event>) can be subscribed to: a key-value store is not a message bus. Send messages through a Kild queue")
			return
		}
	}
	if c.sub == nil && !c.watch() {
		return
	}
	for _, ch := range a[1:] {
		list, kind := &c.sub.channels, "subscribe"
		if pattern {
			list, kind = &c.sub.patterns, "psubscribe"
		}
		if n := string(ch); !slices.Contains(*list, n) {
			*list = append(*list, n)
		}
		c.w.push(3)
		c.w.str(kind)
		c.w.bulk(ch)
		c.w.integer(int64(c.sub.count()))
	}
}

func cmdUnsubscribe(c *conn, a [][]byte) {
	var names []string
	for _, n := range a[1:] {
		names = append(names, string(n))
	}
	c.unsubscribe(names, strings.EqualFold(string(a[0]), "PUNSUBSCRIBE"), true)
}

// unsubscribe ends some subscriptions, or all of a kind when names is empty.
func (c *conn) unsubscribe(names []string, pattern, answer bool) {
	kind := "unsubscribe"
	var list *[]string
	if c.sub != nil {
		list = &c.sub.channels
	}
	if pattern {
		kind = "punsubscribe"
		if c.sub != nil {
			list = &c.sub.patterns
		}
	}
	none := len(names) == 0
	if none && list != nil {
		names = slices.Clone(*list)
	}
	reply := func(name string, null bool) {
		if !answer {
			return
		}
		c.w.push(3)
		c.w.str(kind)
		if null {
			c.w.null()
		} else {
			c.w.str(name)
		}
		n := 0
		if c.sub != nil {
			n = c.sub.count()
		}
		c.w.integer(int64(n))
	}
	if len(names) == 0 {
		reply("", true)
	}
	for _, n := range names {
		if list != nil {
			*list = slices.DeleteFunc(*list, func(x string) bool { return x == n })
		}
		reply(n, false)
	}
	if c.sub != nil && c.sub.count() == 0 {
		c.sub.stop()
		c.sub = nil
	}
}

func (c *conn) unsubscribeAll() {
	if c.sub != nil {
		c.sub.stop()
	}
}

// watch starts the connection's event stream from the store's version now, so
// nothing written after the subscription's answer is missed.
func (c *conn) watch() bool {
	caps, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.GetCapabilitiesResponse], error) {
		return c.kv.Backend.GetCapabilities(ctx, connect.NewRequest(&kvv1.GetCapabilitiesRequest{}))
	})
	if err != nil {
		c.storeErr(err)
		return false
	}
	if !caps.Capabilities.GetWatch() {
		c.refuse("ERR this store cannot report key changes: " + c.res.Name + " is kept in " + caps.Capabilities.GetStore() + ", which has no change feed. Bind it to the built-in store to use SUBSCRIBE")
		return false
	}
	st, err := c.stats()
	if err != nil {
		c.storeErr(err)
		return false
	}
	release, ok := c.s.kv.Watcher(c.kv)
	if !ok {
		c.refuse(fmt.Sprintf("ERR too many subscribers: %s has %d open watches (setting kv.watch.max). Share one subscriber per process, or raise the setting", c.res.Name, kvs.SetWatchMax.Get(c.s.cfg, c.kv.Chain())))
		return false
	}
	ctx, cancel := context.WithCancel(c.ctx)
	sub := &subs{stop: cancel}
	c.sub = sub
	buffer := SetEvents.Get(c.s.cfg, c.res.Chain())
	evs := make(chan *kvv1.WatchResponse, buffer)
	k := c.kv
	go func() {
		defer release()
		err := k.Backend.Watch(ctx, &kvv1.WatchRequest{Store: k.StoreName(), Since: st.Version, FromSince: true, HeartbeatMs: uint32(kvs.SetWatchHeartbeat.Get(c.s.cfg, config.Instance).Milliseconds())}, //nolint:gosec // bounded
			func(ev *kvv1.WatchResponse) error {
				if ev.Type == kvv1.EventType_EVENT_TYPE_RESYNC {
					c.kill("this subscriber fell behind the store's change log (setting kv.watch.buffer), so events were lost. Connect again, and read faster or raise the setting")
					return context.Canceled
				}
				select {
				case evs <- ev:
					return nil
				default:
					c.kill(fmt.Sprintf("this subscriber reads too slowly: %d events wait for it (setting kv.compat.event_buffer). Connect again, and read faster or raise the setting", buffer))
					return context.Canceled
				}
			})
		if ctx.Err() == nil { // a feed that ends without an error would leave the subscriber waiting for nothing
			why := "the store closed it"
			if err != nil {
				why = kvs.Message(err)
			}
			c.kill("the store's change feed ended: " + why + ". Connect again")
		}
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-evs:
				c.wmu.Lock()
				for {
					c.event(sub, ev)
					if len(evs) == 0 {
						break
					}
					ev = <-evs
				}
				err := c.w.Flush()
				c.wmu.Unlock()
				if err != nil {
					c.kill("the connection does not take events")
					return
				}
			}
		}
	}()
	return true
}

// names are the Redis events of a change.
func names(ev *kvv1.WatchResponse) []string {
	switch ev.Type {
	case kvv1.EventType_EVENT_TYPE_PUT:
		switch ev.Cause {
		case kvv1.ChangeCause_CHANGE_CAUSE_INCR:
			return []string{"incrby"}
		case kvv1.ChangeCause_CHANGE_CAUSE_TTL:
			if ev.ExpiresAtMs == 0 {
				return []string{"persist"}
			}
			return []string{"expire"}
		}
		if ev.ExpiresAtMs > 0 {
			return []string{"set", "expire"}
		}
		return []string{"set"}
	case kvv1.EventType_EVENT_TYPE_DELETE:
		return []string{"del"}
	case kvv1.EventType_EVENT_TYPE_EXPIRE:
		return []string{"expired"}
	}
	return nil // PING, and CLEAR: Redis reports no key event for a flush
}

// event writes a change to the subscriptions it matches. Callers hold c.wmu.
func (c *conn) event(s *subs, ev *kvv1.WatchResponse) {
	key := redisKey(ev.Key)
	for _, name := range names(ev) {
		c.message(s, keyspace+string(key), []byte(name))
		c.message(s, keyevent+name, key)
	}
}

func (c *conn) message(s *subs, channel string, payload []byte) {
	if slices.Contains(s.channels, channel) {
		c.w.push(3)
		c.w.str("message")
		c.w.str(channel)
		c.w.bulk(payload)
	}
	for _, p := range s.patterns {
		if globMatch([]byte(p), []byte(channel)) {
			c.w.push(4)
			c.w.str("pmessage")
			c.w.str(p)
			c.w.str(channel)
			c.w.bulk(payload)
		}
	}
}
