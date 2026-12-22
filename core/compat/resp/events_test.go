package resp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
)

// TestEvents is the second half of case 7: which events a change makes, over go-redis in both versions.
func TestEvents(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	for _, proto := range []int{2, 3} {
		db := r.client(proto)
		space, event := db.PSubscribe(r.Ctx, "__keyspace@0__:*"), db.Subscribe(r.Ctx, "__keyevent@0__:expired", "__keyevent@0__:incrby")
		for _, s := range []interface{ Close() error }{space, event} {
			defer func() { _ = s.Close() }()
		}
		if _, err := space.Receive(r.Ctx); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := event.Receive(r.Ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, x := range []struct{ args, events string }{
			{"SET k v", "set"}, {"SET k v EX 100", "set expire"}, {"EXPIRE k 50", "expire"}, {"PERSIST k", "persist"}, {"DEL k", "del"},
			{"INCR n", "incrby"}, {"DECRBY n 5", "incrby"}, {"DEL n none", "del"}, {"PSETEX e 200 v", "set expire"}, {"FLUSH", "expired"},
		} {
			if x.args == "FLUSH" { // the sweep finds the key
				time.Sleep(210 * time.Millisecond)
				r.KV.SweepExpired(r.Ctx)
			} else if got := c.do(strings.Fields(x.args)...); strings.HasPrefix(got, "-") {
				t.Fatal(got)
			}
			for _, want := range strings.Fields(x.events) {
				m, err := space.ReceiveTimeout(r.Ctx, 5*time.Second)
				if err != nil {
					t.Fatalf("RESP%d %s: %v", proto, x.args, err)
				}
				if got := fmt.Sprint(m); !strings.Contains(got, ": "+want+">") {
					t.Errorf("RESP%d %s: %s, want %s", proto, x.args, got, want)
				}
			}
		}
		for _, want := range []string{"incrby: n", "incrby: n", "expired: e"} {
			m, err := event.ReceiveTimeout(r.Ctx, 5*time.Second)
			if err != nil || !strings.Contains(fmt.Sprint(m), want) {
				t.Errorf("RESP%d: %v %v, want %s", proto, m, err, want)
			}
		}
	}
}

// TestSubscriber: what a RESP2 and a RESP3 subscriber may do, and how it ends.
func TestSubscriber(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	compattest.Has(t, "a message channel", c.do("SUBSCRIBE", "news"), "-ERR only key change channels", "queue")
	c.want(`*["unsubscribe" nil :0]`, "UNSUBSCRIBE")
	c.send(encode("SUBSCRIBE", "__keyspace@0__:a", "__keyspace@0__:b"))
	for i, k := range []string{"a", "b"} {
		if got := c.reply(); got != fmt.Sprintf(`*["subscribe" "__keyspace@0__:%s" :%d]`, k, i+1) {
			t.Error(got)
		}
	}
	compattest.Has(t, "GET while subscribed", c.do("GET", "a"), "-ERR Can't execute 'get'")
	c.want(`*["pong" ""]`, "PING")
	c.want(`*["pong" "x"]`, "PING", "x")
	c.want(`*["unsubscribe" "__keyspace@0__:a" :1]`, "UNSUBSCRIBE", "__keyspace@0__:a")
	c.want(`*["unsubscribe" "__keyspace@0__:b" :0]`, "UNSUBSCRIBE")
	c.want("nil", "GET", "a")

	v3 := dial(t, r.addr)
	v3.do("HELLO", "3", "AUTH", "default", r.pass)
	v3.want(`>["psubscribe" "__keyspace@0__:*" :1]`, "PSUBSCRIBE", "__keyspace@0__:*")
	c.want("+OK", "SET", "a", "1")
	if got := v3.reply(); got != `>["pmessage" "__keyspace@0__:*" "__keyspace@0__:a" "set"]` {
		t.Error(got)
	}
	v3.want(`"1"`, "GET", "a") // RESP3 runs commands beside its events

	// Signing in to another store leaves the first one's events behind.
	r.Apply(r.env, map[string]*domain.Resource{"res_2": compattest.Res(domain.KindKV, "second", compattest.On(nil))})
	v3.want("+OK", "AUTH", r.StoredKey("res_2").Plain())
	c.want("+OK", "SET", "a", "2")
	time.Sleep(50 * time.Millisecond)
	v3.want("nil", "GET", "a")

	r.Set(kvs.SetWatchMax.Key, 1)
	c.want(`*["subscribe" "__keyspace@0__:a" :1]`, "SUBSCRIBE", "__keyspace@0__:a")
	d := r.in()
	compattest.Has(t, "one subscriber too many", d.do("SUBSCRIBE", "__keyspace@0__:a"), "-ERR too many subscribers", "kv.watch.max")
	c.want("+RESET", "RESET")
	r.Until("the slot", func() bool { return strings.HasPrefix(d.do("SUBSCRIBE", "__keyspace@0__:a"), "*") })
}

// TestSlowSubscriber is the first half of case 7.
func TestSlowSubscriber(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetEvents.Key, 1)
	sub, c := r.in(), r.in()
	sub.want(`*["psubscribe" "__key*" :1]`, "PSUBSCRIBE", "__key*")
	args := []string{"MSET"}
	for i := range 100 {
		args = append(args, fmt.Sprintf("%0500d", i), "v")
	}
	for end := time.Now().Add(20 * time.Second); r.clients() == 2 && time.Now().Before(end); {
		c.want("+OK", args...)
	}
	last, _ := sub.closed()
	compattest.Has(t, "a slow subscriber", last, "-ERR this subscriber reads too slowly", "kv.compat.event_buffer")
	c.want("+PONG", "PING")
}
