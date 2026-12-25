package conformance

import (
	"bytes"
	"fmt"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/gen/kild/kv/v1/kvv1connect"
)

// The kv suite (D207, D271): a store keeps versioned keys with expiry,
// compare-and-set, atomic bulk writes, increments and lists by prefix. Every
// scenario makes a store of its own and drops it afterwards. kv/builtin and
// kv/fake run it in-process, kv/redis against miniredis. Ordered lists and
// watch run only where Capabilities say so.

func kvClient(t *T) kvv1connect.KVServiceClient {
	c := t.Conn()
	return kvv1connect.NewKVServiceClient(c.HTTPClient, c.BaseURL)
}

func kvCaps(t *T) *kvv1.Capabilities {
	res, err := kvClient(t).GetCapabilities(t.Context(), connect.NewRequest(&kvv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

func kvNew(t *T) string {
	name := fmt.Sprintf("conf/kv%d", time.Now().UnixNano()%1_000_000_000_000)
	_, err := kvClient(t).Ensure(t.Context(), connect.NewRequest(&kvv1.EnsureRequest{Store: name, Settings: &kvv1.Settings{ValueMaxBytes: 4096}}))
	t.Must(err, "Ensure")
	t.Cleanup(func() { _, _ = kvClient(t).Drop(t.Context(), connect.NewRequest(&kvv1.DropRequest{Store: name})) })
	return name
}

func kvPut(t *T, s, key, val string) *kvv1.PutResponse {
	res, err := kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: key, Value: []byte(val), ContentType: "text/plain"}))
	t.Must(err, "Put "+key)
	return res.Msg
}

func kvGet(t *T, s, key string) (*kvv1.Entry, error) {
	res, err := kvClient(t).Get(t.Context(), connect.NewRequest(&kvv1.GetRequest{Store: s, Key: key}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Entry, nil
}

func kvKeys(t *T, s, prefix string, limit uint32) []string {
	var out []string
	cursor := ""
	for range 1000 {
		res, err := kvClient(t).List(t.Context(), connect.NewRequest(&kvv1.ListRequest{Store: s, Prefix: prefix, Cursor: cursor, Limit: limit}))
		t.Must(err, "List")
		for _, e := range res.Msg.Entries {
			out = append(out, e.Key)
		}
		if cursor = res.Msg.Cursor; cursor == "" {
			return out
		}
	}
	t.Fatalf("List never ended")
	return nil
}

func init() {
	Register("kv",
		Scenario{Name: "capabilities", Description: "capabilities name the store", Run: func(t *T) {
			if kvCaps(t).GetStore() == "" {
				t.Errorf("Capabilities.store is empty")
			}
		}},
		Scenario{Name: "missing-store", Description: "a call on a store that was never ensured is CodeNotFound", Run: func(t *T) {
			_, err := kvClient(t).Get(t.Context(), connect.NewRequest(&kvv1.GetRequest{Store: "conf/never-made", Key: "a"}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("Get on a missing store: %v, want NotFound", err)
			}
		}},
		Scenario{Name: "put-get-delete", Description: "a put is read back with its content type and a version; versions grow; a delete removes it; a missing key is NotFound", Run: func(t *T) {
			s := kvNew(t)
			a := kvPut(t, s, "a", "one")
			b := kvPut(t, s, "a", "two")
			if !a.Applied || !b.Applied || b.Version <= a.Version {
				t.Fatalf("versions %d then %d, want growing", a.Version, b.Version)
			}
			e, err := kvGet(t, s, "a")
			t.Must(err, "Get")
			if string(e.Value) != "two" || e.ContentType != "text/plain" || e.Version != b.Version || e.Size != 3 {
				t.Errorf("Get: %v", e)
			}
			d, err := kvClient(t).Delete(t.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: s, Key: "a"}))
			t.Must(err, "Delete")
			if !d.Msg.Applied || !d.Msg.Deleted {
				t.Errorf("Delete: %v", d.Msg)
			}
			if _, err := kvGet(t, s, "a"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("Get after delete: %v, want NotFound", err)
			}
			d, err = kvClient(t).Delete(t.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: s, Key: "a"}))
			t.Must(err, "Delete twice")
			if !d.Msg.Applied || d.Msg.Deleted {
				t.Errorf("deleting a missing key: %v, want applied and not deleted", d.Msg)
			}
		}},
		Scenario{Name: "empty-and-binary", Description: "a zero-byte value and a binary value keep their bytes", Run: func(t *T) {
			s := kvNew(t)
			bin := []byte{0, 1, 2, 0xff, 0xfe}
			_, err := kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "bin", Value: bin}))
			t.Must(err, "Put binary")
			_, err = kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "empty"}))
			t.Must(err, "Put empty")
			if e, err := kvGet(t, s, "bin"); err != nil || !bytes.Equal(e.Value, bin) {
				t.Errorf("binary value: %v %v", e, err)
			}
			if e, err := kvGet(t, s, "empty"); err != nil || len(e.Value) != 0 {
				t.Errorf("empty value: %v %v", e, err)
			}
		}},
		Scenario{Name: "value-limit", Description: "a value over the store's valueMaxBytes is InvalidArgument and nothing is written", Run: func(t *T) {
			s := kvNew(t)
			_, err := kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "big", Value: make([]byte, 4097)}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("Put over the limit: %v", err)
			}
			if _, err := kvGet(t, s, "big"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("a refused value was stored: %v", err)
			}
		}},
		Scenario{Name: "compare-and-set", Description: "if_version and if_absent apply only when they hold and report the current version otherwise", Run: func(t *T) {
			if !kvCaps(t).Cas {
				t.Skipf("the store has no compare-and-set")
			}
			s := kvNew(t)
			c := kvClient(t)
			first, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "k", Value: []byte("1"), IfAbsent: true}))
			t.Must(err, "Put if absent")
			again, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "k", Value: []byte("x"), IfAbsent: true}))
			t.Must(err, "Put if absent twice")
			if !first.Msg.Applied || again.Msg.Applied || again.Msg.Version != first.Msg.Version {
				t.Fatalf("if_absent: %v then %v", first.Msg, again.Msg)
			}
			stale, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "k", Value: []byte("2"), IfVersion: first.Msg.Version + 1000}))
			t.Must(err, "Put stale")
			if stale.Msg.Applied || stale.Msg.Version != first.Msg.Version {
				t.Errorf("stale if_version: %v", stale.Msg)
			}
			ok, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "k", Value: []byte("2"), IfVersion: first.Msg.Version}))
			t.Must(err, "Put current")
			if !ok.Msg.Applied {
				t.Errorf("current if_version refused: %v", ok.Msg)
			}
			d, err := c.Delete(t.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: s, Key: "k", IfVersion: first.Msg.Version}))
			t.Must(err, "Delete stale")
			if d.Msg.Applied || d.Msg.Version != ok.Msg.Version {
				t.Errorf("delete with a stale version: %v", d.Msg)
			}
		}},
		Scenario{Name: "cas-race", Description: "of ten writers setting one key at the same version, exactly one wins", Run: func(t *T) {
			if !kvCaps(t).Cas {
				t.Skipf("the store has no compare-and-set")
			}
			s := kvNew(t)
			base := kvPut(t, s, "race", "0").Version
			var wg sync.WaitGroup
			var mu sync.Mutex
			wins := 0
			for i := range 10 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					res, err := kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "race", Value: []byte(fmt.Sprint(i)), IfVersion: base}))
					if err != nil {
						t.Errorf("Put: %v", err)
						return
					}
					if res.Msg.Applied {
						mu.Lock()
						wins++
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if wins != 1 {
				t.Errorf("%d writers won, want exactly 1", wins)
			}
		}},
		Scenario{Name: "bulk-atomic", Description: "a bulk with one failed condition applies nothing and names the op", Run: func(t *T) {
			s := kvNew(t)
			c := kvClient(t)
			kvPut(t, s, "taken", "x")
			res, err := c.Bulk(t.Context(), connect.NewRequest(&kvv1.BulkRequest{Store: s, Ops: []*kvv1.Op{
				{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Key: "a", Value: []byte("1")}}},
				{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Key: "taken", Value: []byte("2"), IfAbsent: true}}},
			}}))
			t.Must(err, "Bulk")
			if res.Msg.Applied || res.Msg.FailedIndex != 1 {
				t.Fatalf("Bulk: %v, want op 1 failed", res.Msg)
			}
			if _, err := kvGet(t, s, "a"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("op 0 of a failed bulk was applied: %v", err)
			}
			res, err = c.Bulk(t.Context(), connect.NewRequest(&kvv1.BulkRequest{Store: s, Ops: []*kvv1.Op{
				{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Key: "a", Value: []byte("1")}}},
				{Op: &kvv1.Op_Delete{Delete: &kvv1.DeleteRequest{Key: "taken"}}},
			}}))
			t.Must(err, "Bulk")
			if !res.Msg.Applied || len(res.Msg.Versions) != 2 {
				t.Fatalf("Bulk: %v", res.Msg)
			}
			bg, err := c.BatchGet(t.Context(), connect.NewRequest(&kvv1.BatchGetRequest{Store: s, Keys: []string{"a", "taken"}}))
			t.Must(err, "BatchGet")
			if string(bg.Msg.Entries[0].Value) != "1" || bg.Msg.Entries[1].Version != 0 {
				t.Errorf("BatchGet: %v", bg.Msg.Entries)
			}
		}},
		Scenario{Name: "incr", Description: "a missing key starts at the delta; a non-number and an overflow are FailedPrecondition", Run: func(t *T) {
			s := kvNew(t)
			c := kvClient(t)
			for i, want := range []int64{5, 3} {
				d := []int64{5, -2}[i]
				res, err := c.Incr(t.Context(), connect.NewRequest(&kvv1.IncrRequest{Store: s, Key: "n", Delta: d}))
				t.Must(err, "Incr")
				if res.Msg.Value != want {
					t.Errorf("Incr %d: %d, want %d", d, res.Msg.Value, want)
				}
			}
			kvPut(t, s, "word", "hello")
			if _, err := c.Incr(t.Context(), connect.NewRequest(&kvv1.IncrRequest{Store: s, Key: "word", Delta: 1})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("Incr of a word: %v", err)
			}
			kvPut(t, s, "max", "9223372036854775807")
			if _, err := c.Incr(t.Context(), connect.NewRequest(&kvv1.IncrRequest{Store: s, Key: "max", Delta: 1})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("Incr past int64: %v", err)
			}
			if e, _ := kvGet(t, s, "max"); e == nil || string(e.Value) != "9223372036854775807" {
				t.Errorf("an overflowing increment changed the value: %v", e)
			}
		}},
		Scenario{Name: "expiry", Description: "an expired key is gone for every read at once; Expire sets and clears an expiry", Run: func(t *T) {
			s := kvNew(t)
			c := kvClient(t)
			soon := time.Now().Add(2 * time.Second).UnixMilli() // room for a Put and a Get on a slow disk (Windows CI: over 100 ms a write)
			_, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: "t", Value: []byte("x"), ExpiresAtMs: soon}))
			t.Must(err, "Put with expiry")
			if e, err := kvGet(t, s, "t"); err != nil || e.ExpiresAtMs != soon {
				t.Fatalf("Get before expiry: %v %v", e, err)
			}
			t.Eventually(5*time.Second, "the key expires", func() bool { _, err := kvGet(t, s, "t"); return connect.CodeOf(err) == connect.CodeNotFound })
			if keys := kvKeys(t, s, "", 100); len(keys) != 0 {
				t.Errorf("an expired key is listed: %v", keys)
			}
			kvPut(t, s, "p", "x")
			_, err = c.Expire(t.Context(), connect.NewRequest(&kvv1.ExpireRequest{Store: s, Key: "p", ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()}))
			t.Must(err, "Expire")
			_, err = c.Expire(t.Context(), connect.NewRequest(&kvv1.ExpireRequest{Store: s, Key: "p"}))
			t.Must(err, "Expire never")
			if e, err := kvGet(t, s, "p"); err != nil || e.ExpiresAtMs != 0 {
				t.Errorf("Expire 0 did not clear the expiry: %v %v", e, err)
			}
			if _, err := c.Expire(t.Context(), connect.NewRequest(&kvv1.ExpireRequest{Store: s, Key: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("Expire of a missing key: %v", err)
			}
		}},
		Scenario{Name: "list-prefix", Description: "a list by prefix pages with a cursor, returns each key, and takes % and _ literally", Run: func(t *T) {
			s := kvNew(t)
			for _, k := range []string{"user/1", "user/2", "user/3", "user_x", "user%y", "users", "other"} {
				kvPut(t, s, k, "v")
			}
			got := kvKeys(t, s, "user/", 1)
			seen := map[string]int{}
			for _, k := range got {
				seen[k]++
			}
			if len(seen) != 3 || seen["user/1"] == 0 || seen["user/3"] == 0 {
				t.Errorf("list user/: %v", got)
			}
			if got := kvKeys(t, s, "user_", 10); len(got) != 1 || got[0] != "user_x" {
				t.Errorf("list user_ (literal underscore): %v", got)
			}
			if got := kvKeys(t, s, "user%", 10); len(got) != 1 || got[0] != "user%y" {
				t.Errorf("list user%% (literal percent): %v", got)
			}
			if kvCaps(t).OrderedList {
				if got := kvKeys(t, s, "user/", 2); len(got) != 3 || got[0] != "user/1" || got[2] != "user/3" {
					t.Errorf("ordered list: %v", got)
				}
			}
		}},
		Scenario{Name: "namespaces", Description: "the same key in two namespaces is two keys; clearing one leaves the other", Run: func(t *T) {
			s := kvNew(t)
			c := kvClient(t)
			for _, ns := range []string{"", "a"} {
				_, err := c.Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Ns: ns, Key: "k", Value: []byte(ns + "!")}))
				t.Must(err, "Put")
			}
			_, err := c.Clear(t.Context(), connect.NewRequest(&kvv1.ClearRequest{Store: s, Ns: "a"}))
			t.Must(err, "Clear")
			if e, err := kvGet(t, s, "k"); err != nil || string(e.Value) != "!" {
				t.Errorf("default namespace after clearing a: %v %v", e, err)
			}
			if _, err := c.Get(t.Context(), connect.NewRequest(&kvv1.GetRequest{Store: s, Ns: "a", Key: "k"})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("namespace a after Clear: %v", err)
			}
		}},
		Scenario{Name: "any-keys", Description: "every non-empty UTF-8 key round-trips through put, get, list and delete, control characters and // included (D314)", Run: func(t *T) {
			s := kvNew(t)
			c := kvClient(t)
			keys := []string{"nul\x00key", "/lead", "a//b", "a/../b", "..", "line\nbreak", "cache:http://host/x?y=1", "emoji 🔑", "\U0010ff80"}
			for i, k := range keys {
				kvPut(t, s, k, strconv.Itoa(i))
			}
			for i, k := range keys {
				if e, err := kvGet(t, s, k); err != nil || e.Key != k || string(e.Value) != strconv.Itoa(i) {
					t.Errorf("Get %q: %v %v", k, e, err)
				}
				l, err := c.List(t.Context(), connect.NewRequest(&kvv1.ListRequest{Store: s, Prefix: k, Limit: 1000}))
				t.Must(err, "List")
				if len(l.Msg.Entries) != 1 || l.Msg.Entries[0].Key != k {
					t.Errorf("List by prefix %q: %v", k, l.Msg.Entries)
				}
			}
			for _, k := range keys {
				d, err := c.Delete(t.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: s, Key: k}))
				if err != nil || !d.Msg.Deleted {
					t.Errorf("Delete %q: %v %v", k, d, err)
				}
			}
		}},
		Scenario{Name: "bad-keys", Description: "an empty key and a key over the limit are InvalidArgument", Run: func(t *T) {
			s := kvNew(t)
			for _, k := range []string{"", string(make([]byte, 5000))} { // invalid UTF-8 cannot cross the wire (protobuf strings); the data API refuses it, the Redis front escapes it (core/compat/resp)
				_, err := kvClient(t).Put(t.Context(), connect.NewRequest(&kvv1.PutRequest{Store: s, Key: k, Value: []byte("x")}))
				if connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Errorf("Put key %q: %v, want InvalidArgument", k, err)
				}
			}
		}},
		Scenario{Name: "export", Description: "export streams every key with its value", Run: func(t *T) {
			s := kvNew(t)
			for i := range 300 {
				kvPut(t, s, fmt.Sprintf("k%03d", i), "v")
			}
			st, err := kvClient(t).Export(t.Context(), connect.NewRequest(&kvv1.ExportRequest{Store: s}))
			t.Must(err, "Export")
			n := 0
			for st.Receive() {
				for _, e := range st.Msg().Entries {
					if string(e.Value) != "v" {
						t.Errorf("export value %q", e.Value)
					}
					n++
				}
			}
			t.Must(st.Err(), "Export stream")
			if n != 300 {
				t.Errorf("exported %d keys, want 300", n)
			}
		}},
		Scenario{Name: "watch", Description: "watch from a version sends the later changes in order", Run: func(t *T) {
			if !kvCaps(t).Watch {
				t.Skipf("the store has no watch")
			}
			s := kvNew(t)
			v0 := kvPut(t, s, "w/a", "1").Version
			kvPut(t, s, "w/b", "2")
			kvPut(t, s, "other", "3")
			_, err := kvClient(t).Delete(t.Context(), connect.NewRequest(&kvv1.DeleteRequest{Store: s, Key: "w/a"}))
			t.Must(err, "Delete")
			st, err := kvClient(t).Watch(t.Context(), connect.NewRequest(&kvv1.WatchRequest{Store: s, Prefix: "w/", Since: v0}))
			t.Must(err, "Watch")
			defer func() { _ = st.Close() }()
			var got []string
			for len(got) < 2 && st.Receive() {
				e := st.Msg()
				got = append(got, e.Type.String()+" "+e.Key)
			}
			_, err = kvClient(t).Incr(t.Context(), connect.NewRequest(&kvv1.IncrRequest{Store: s, Key: "w/n", Delta: 1}))
			t.Must(err, "Incr")
			_, err = kvClient(t).Expire(t.Context(), connect.NewRequest(&kvv1.ExpireRequest{Store: s, Key: "w/n", ExpiresAtMs: time.Now().Add(time.Hour).UnixMilli()}))
			t.Must(err, "Expire")
			for _, want := range []kvv1.ChangeCause{kvv1.ChangeCause_CHANGE_CAUSE_INCR, kvv1.ChangeCause_CHANGE_CAUSE_TTL} {
				if !st.Receive() || st.Msg().Cause != want {
					t.Errorf("event %v, want cause %v (%v)", st.Msg(), want, st.Err())
				}
			}
			if len(got) != 2 || got[0] != "EVENT_TYPE_PUT w/b" || got[1] != "EVENT_TYPE_DELETE w/a" {
				t.Errorf("watch events %v", got)
			}
		}},
	)
}
