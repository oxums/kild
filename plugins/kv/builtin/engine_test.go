package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
)

// clock is a settable test clock.
type clock struct{ ms atomic.Int64 }

func (c *clock) now() time.Time      { return time.UnixMilli(c.ms.Load()) }
func (c *clock) add(d time.Duration) { c.ms.Add(d.Milliseconds()) }
func newClock() *clock               { c := &clock{}; c.ms.Store(1_700_000_000_000); return c }

func req[T any](m *T) *connect.Request[T] { return connect.NewRequest(m) }

const testRes = "kv_01jabcdefghjkmnpqrstvwxyz0"

type rig struct {
	t   *testing.T
	e   *Engine
	db  *projdb.Manager
	c   *clock
	dir string
	cfg *config.Resolver
	s   string
}

func newRig(t *testing.T, st *kvv1.Settings, set map[string]any) *rig {
	t.Helper()
	dir := t.TempDir()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range set {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{t: t, dir: dir, cfg: cfg, c: newClock(), s: "prj_test/" + testRes}
	r.open()
	if _, err := r.e.Ensure(context.Background(), req(&kvv1.EnsureRequest{Store: r.s, Settings: st})); err != nil {
		t.Fatal(err)
	}
	return r
}

// open (re)starts the engine on the same directory, as a restart does.
func (r *rig) open() {
	r.db = projdb.New(projdb.Options{Dir: filepath.Join(r.dir, "appdata"), Config: r.cfg})
	r.e = NewEngine(r.db, r.cfg, "builtin")
	r.e.Now = r.c.now
	db := r.db
	r.t.Cleanup(func() { _ = db.Close() })
}

func (r *rig) put(key, val string) *kvv1.PutResponse {
	r.t.Helper()
	return r.putReq(&kvv1.PutRequest{Key: key, Value: []byte(val)})
}

func (r *rig) putReq(p *kvv1.PutRequest) *kvv1.PutResponse {
	r.t.Helper()
	p.Store = r.s
	res, err := r.e.Put(context.Background(), req(p))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg
}

func (r *rig) get(key string) (*kvv1.Entry, error) {
	res, err := r.e.Get(context.Background(), req(&kvv1.GetRequest{Store: r.s, Key: key}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Entry, nil
}

func (r *rig) list(prefix, cursor string, limit uint32) *kvv1.ListResponse {
	r.t.Helper()
	res, err := r.e.List(context.Background(), req(&kvv1.ListRequest{Store: r.s, Prefix: prefix, Cursor: cursor, Limit: limit}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg
}

func (r *rig) stats() *kvv1.StatsResponse {
	r.t.Helper()
	res, err := r.e.Stats(context.Background(), req(&kvv1.StatsRequest{Store: r.s}))
	if err != nil {
		r.t.Fatal(err)
	}
	return res.Msg
}

// watch collects events until n arrived or the deadline passed.
func (r *rig) watch(m *kvv1.WatchRequest, n int, within time.Duration) ([]*kvv1.WatchResponse, error) {
	m.Store = r.s
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	var got []*kvv1.WatchResponse
	stop := errors.New("enough")
	err := r.e.WatchTo(ctx, m, func(ev *kvv1.WatchResponse) error {
		got = append(got, ev)
		if len(got) >= n {
			return stop
		}
		return nil
	})
	if errors.Is(err, stop) {
		err = nil
	}
	return got, err
}

// Edge case 1: two writers compare-and-set one key: exactly one wins.
func TestCASRace(t *testing.T) {
	r := newRig(t, nil, nil)
	base := r.put("k", "0").Version
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: "k", Value: []byte(fmt.Sprint(i)), IfVersion: base}))
			if err != nil {
				t.Error(err)
				return
			}
			if res.Msg.Applied {
				wins.Add(1)
			} else if res.Msg.Version == base {
				t.Errorf("a refused writer was told the old version %d", base)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d writers won", wins.Load())
	}
}

// Concurrent writers on one file: every increment lands (one writer per file).
func TestConcurrentWriters(t *testing.T) {
	r := newRig(t, nil, nil)
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.e.Incr(context.Background(), req(&kvv1.IncrRequest{Store: r.s, Key: "n", Delta: 1})); err != nil {
				t.Error(err)
			}
			if _, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: "other", Value: []byte("x")})); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if e, err := r.get("n"); err != nil || string(e.Value) != "50" {
		t.Fatalf("after 50 increments: %v %v", e, err)
	}
	if st := r.stats(); st.Version != 100 || st.Keys != 2 {
		t.Fatalf("stats: %v", st)
	}
}

// Edge case 2: an expired key read before the sweeper ran: not found.
func TestExpiredHidden(t *testing.T) {
	r := newRig(t, nil, nil)
	r.putReq(&kvv1.PutRequest{Key: "t", Value: []byte("x"), ExpiresAtMs: r.c.now().Add(time.Minute).UnixMilli()})
	r.put("keep", "y")
	r.c.add(time.Minute)
	if _, err := r.get("t"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expired key: %v", err)
	}
	if l := r.list("", "", 10); len(l.Entries) != 1 || l.Entries[0].Key != "keep" {
		t.Fatalf("list shows an expired key: %v", l.Entries)
	}
	bg, err := r.e.BatchGet(context.Background(), req(&kvv1.BatchGetRequest{Store: r.s, Keys: []string{"t"}}))
	if err != nil || bg.Msg.Entries[0].Version != 0 {
		t.Fatalf("batch get of an expired key: %v %v", bg, err)
	}
	// A put on it treats it as absent; if-absent succeeds.
	if p := r.putReq(&kvv1.PutRequest{Key: "t", Value: []byte("new"), IfAbsent: true}); !p.Applied {
		t.Fatalf("if-absent on an expired key: %v", p)
	}
	if st := r.stats(); st.Keys != 2 {
		t.Fatalf("keys %d after replacing an expired key, want 2", st.Keys)
	}
}

// The sweeper deletes expired keys in batches, each an expire change.
func TestSweeper(t *testing.T) {
	r := newRig(t, nil, map[string]any{"kv.sweep.batch": 10})
	for i := range 25 {
		r.putReq(&kvv1.PutRequest{Key: fmt.Sprintf("k%02d", i), Value: []byte("x"), ExpiresAtMs: r.c.now().Add(time.Second).UnixMilli()})
	}
	r.put("stay", "y")
	since := r.stats().Version
	if n, err := r.e.Sweep(context.Background(), r.s); err != nil || n != 0 {
		t.Fatalf("sweep before expiry: %d %v", n, err)
	}
	r.c.add(2 * time.Second)
	if n, err := r.e.Sweep(context.Background(), r.s); err != nil || n != 25 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if st := r.stats(); st.Keys != 1 {
		t.Fatalf("keys after sweep: %v", st)
	}
	evs, err := r.watch(&kvv1.WatchRequest{Since: since}, 25, time.Second)
	if err != nil || len(evs) != 25 || evs[0].Type != kvv1.EventType_EVENT_TYPE_EXPIRE {
		t.Fatalf("expire events: %d %v", len(evs), err)
	}
}

// Edge case 3: a list while keys are written: unchanged keys appear once, none is skipped.
func TestListStableUnderWrites(t *testing.T) {
	r := newRig(t, nil, nil)
	for i := range 100 {
		r.put(fmt.Sprintf("k%03d", i), "v")
	}
	seen := map[string]int{}
	cursor := ""
	page := 0
	for {
		l := r.list("k", cursor, 7)
		for _, e := range l.Entries {
			seen[e.Key]++
		}
		// Meanwhile: keys before and after the cursor, deletes and rewrites of untouched ones.
		r.put(fmt.Sprintf("k%03d-new%d", page*7, page), "n")
		r.put(fmt.Sprintf("a-before-%d", page), "n")
		r.put(fmt.Sprintf("k%03d", 99-page), "rewritten")
		page++
		if cursor = l.Cursor; cursor == "" {
			break
		}
	}
	for i := range 100 {
		k := fmt.Sprintf("k%03d", i)
		if seen[k] != 1 {
			t.Fatalf("%s seen %d times", k, seen[k])
		}
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s seen %d times", k, n)
		}
	}
}

// Edge case 4: a prefix holding % or _ is literal; so is a prefix ending in 0xff-like bytes.
func TestPrefixLiteral(t *testing.T) {
	r := newRig(t, nil, nil)
	for _, k := range []string{"a%b", "a%c", "axb", "a_b", "acb", "a", "b", "ÿ", "ÿx"} {
		r.put(k, "v")
	}
	keys := func(p string) []string {
		var out []string
		for _, e := range r.list(p, "", 100).Entries {
			out = append(out, e.Key)
		}
		return out
	}
	if got := keys("a%"); fmt.Sprint(got) != "[a%b a%c]" {
		t.Fatalf("a%%: %v", got)
	}
	if got := keys("a_"); fmt.Sprint(got) != "[a_b]" {
		t.Fatalf("a_: %v", got)
	}
	if got := keys("ÿ"); fmt.Sprint(got) != "[ÿ ÿx]" {
		t.Fatalf("ÿ: %v", got)
	}
	if got := keys(""); len(got) != 9 {
		t.Fatalf("all: %v", got)
	}
	if PrefixEnd("a\xff\xff") != "b" || PrefixEnd("\xff") != "" || PrefixEnd("") != "" {
		t.Fatal("PrefixEnd")
	}
	if _, err := r.e.List(context.Background(), req(&kvv1.ListRequest{Store: r.s, Prefix: "b", Cursor: "a"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a cursor from another prefix: %v", err)
	}
}

// Edge case 5: increment of a missing key, a non-number and past the largest integer.
func TestIncr(t *testing.T) {
	r := newRig(t, nil, nil)
	incr := func(k string, d int64) (*kvv1.IncrResponse, error) {
		res, err := r.e.Incr(context.Background(), req(&kvv1.IncrRequest{Store: r.s, Key: k, Delta: d}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	if res, err := incr("n", 7); err != nil || res.Value != 7 {
		t.Fatalf("missing key: %v %v", res, err)
	}
	if res, err := incr("n", -10); err != nil || res.Value != -3 {
		t.Fatalf("negative delta: %v %v", res, err)
	}
	r.put("word", "seven")
	if _, err := incr("word", 1); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "not a whole number") {
		t.Fatalf("non-number: %v", err)
	}
	r.put("big", "9223372036854775806")
	if res, err := incr("big", 1); err != nil || res.Value != 9223372036854775807 {
		t.Fatalf("to the max: %v %v", res, err)
	}
	if _, err := incr("big", 1); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "64-bit") {
		t.Fatalf("overflow: %v", err)
	}
	r.put("small", "-9223372036854775808")
	if _, err := incr("small", -1); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("underflow: %v", err)
	}
	if e, _ := r.get("big"); string(e.Value) != "9223372036854775807" {
		t.Fatalf("a refused increment changed the value: %q", e.Value)
	}
	// An increment keeps an expiry the key has.
	r.putReq(&kvv1.PutRequest{Key: "t", Value: []byte("1"), ExpiresAtMs: r.c.now().Add(time.Hour).UnixMilli()})
	if _, err := incr("t", 1); err != nil {
		t.Fatal(err)
	}
	if e, _ := r.get("t"); e.ExpiresAtMs == 0 || string(e.Value) != "2" {
		t.Fatalf("increment dropped the expiry: %v", e)
	}
}

// Edge case 6: a slow watcher is dropped with the resync signal; the writer never waits.
func TestWatchSlowReader(t *testing.T) {
	r := newRig(t, nil, map[string]any{"kv.watch.buffer": 16})
	since := r.put("a", "0").Version
	release, started := make(chan struct{}), make(chan struct{})
	done := make(chan []*kvv1.WatchResponse, 1)
	go func() {
		var got []*kvv1.WatchResponse
		_ = r.e.WatchTo(context.Background(), &kvv1.WatchRequest{Store: r.s, Since: since}, func(ev *kvv1.WatchResponse) error {
			if len(got) == 0 {
				close(started)
				<-release // the reader stalls on its first event
			}
			got = append(got, ev)
			if ev.Type == kvv1.EventType_EVENT_TYPE_RESYNC {
				return io.EOF
			}
			return nil
		})
		done <- got
	}()
	r.put("a", "1")
	<-started
	// Writers that waited for the reader would never finish, as it stays stuck until
	// release: no time limit on the writes themselves, which are slow on Windows CI disks.
	wrote := make(chan error, 1)
	go func() {
		for i := range 200 { // far past the buffer while the reader is stuck
			if _, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: "a", Value: []byte(fmt.Sprint(i))})); err != nil {
				wrote <- err
				return
			}
		}
		wrote <- nil
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("writers waited for the reader")
	}
	close(release)
	select {
	case got := <-done:
		if len(got) == 0 || got[len(got)-1].Type != kvv1.EventType_EVENT_TYPE_RESYNC {
			t.Fatalf("slow reader did not get resync: %d events", len(got))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the slow reader was never dropped")
	}
}

// Edge case 7: watch resuming from a version older than the buffer: OutOfRange (410).
func TestWatchTooOld(t *testing.T) {
	r := newRig(t, nil, map[string]any{"kv.watch.buffer": 16})
	for i := range 40 {
		r.put("k", fmt.Sprint(i))
	}
	_, err := r.watch(&kvv1.WatchRequest{Since: 3}, 1, time.Second)
	if connect.CodeOf(err) != connect.CodeOutOfRange || !errors.Is(err, ErrTooOld) || !strings.Contains(err.Error(), "kv.watch.buffer") {
		t.Fatalf("too old: %v", err)
	}
	if _, err := r.watch(&kvv1.WatchRequest{Since: 1000}, 1, time.Second); connect.CodeOf(err) != connect.CodeOutOfRange {
		t.Fatalf("since ahead of the store: %v", err)
	}
	evs, err := r.watch(&kvv1.WatchRequest{Since: 40 - 16}, 16, time.Second)
	if err != nil || len(evs) != 16 {
		t.Fatalf("the oldest kept version still works: %d %v", len(evs), err)
	}
}

// Edge case 8: a value of zero bytes, and one a byte over the limit.
func TestValueSizes(t *testing.T) {
	r := newRig(t, &kvv1.Settings{ValueMaxBytes: 1000}, nil)
	if p := r.putReq(&kvv1.PutRequest{Key: "empty"}); !p.Applied {
		t.Fatal("empty value refused")
	}
	if e, err := r.get("empty"); err != nil || e.Value == nil || len(e.Value) != 0 || e.Size != 0 {
		t.Fatalf("empty value: %v %v", e, err)
	}
	if p := r.putReq(&kvv1.PutRequest{Key: "full", Value: make([]byte, 1000)}); !p.Applied {
		t.Fatal("a value at the limit was refused")
	}
	_, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: "over", Value: make([]byte, 1001)}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "1001 bytes") {
		t.Fatalf("a byte over: %v", err)
	}
}

// Edge case 11: an export during writes is one consistent snapshot.
func TestExportSnapshot(t *testing.T) {
	r := newRig(t, nil, nil)
	for i := range 1000 {
		r.put(fmt.Sprintf("k%04d", i), "old")
	}
	first := true
	var vals []string
	err := r.e.ExportTo(context.Background(), &kvv1.ExportRequest{Store: r.s}, func(p *kvv1.ExportResponse) error {
		if first { // writes land between the pages of one export
			first = false
			for i := range 1000 {
				r.put(fmt.Sprintf("k%04d", i), "new")
			}
			r.put("zzz-added", "new")
		}
		for _, e := range p.Entries {
			vals = append(vals, string(e.Value))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) != 1000 {
		t.Fatalf("exported %d keys, want the 1000 of the snapshot", len(vals))
	}
	for i, v := range vals {
		if v != "old" {
			t.Fatalf("key %d exported %q: the export mixed two states", i, v)
		}
	}
}

// Edge case 12: the quota is reached: ResourceExhausted naming the setting; deletes still work.
func TestKVFull(t *testing.T) {
	r := newRig(t, &kvv1.Settings{ValueMaxBytes: 1 << 20}, map[string]any{"kv.file.max_bytes": 1 << 20})
	big := bytes.Repeat([]byte("x"), 60_000)
	var full error
	n := 0
	for ; n < 100 && full == nil; n++ {
		_, full = r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: fmt.Sprintf("k%d", n), Value: big}))
	}
	if connect.CodeOf(full) != connect.CodeResourceExhausted || !strings.Contains(full.Error(), "kv.file.max_bytes") || !strings.Contains(full.Error(), "delete keys") {
		t.Fatalf("put into a full store: %v", full)
	}
	for i := range n - 1 {
		if _, err := r.e.Delete(context.Background(), req(&kvv1.DeleteRequest{Store: r.s, Key: fmt.Sprintf("k%d", i)})); err != nil {
			t.Fatalf("delete in a full store: %v", err)
		}
	}
	if _, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: "again", Value: big})); err != nil {
		t.Fatalf("put after deleting: %v", err)
	}
}

// Edge case 13: deleting a namespace: in batches, resumable, later writes kept.
func TestNamespaceDelete(t *testing.T) {
	r := newRig(t, nil, map[string]any{"kv.clear.batch": 100})
	ctx := context.Background()
	var ops []*kvv1.Op
	for i := range 1050 {
		ops = append(ops, &kvv1.Op{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Ns: "sess", Key: fmt.Sprintf("k%04d", i), Value: []byte("x")}}})
	}
	if _, err := r.e.Bulk(ctx, req(&kvv1.BulkRequest{Store: r.s, Ops: ops})); err != nil {
		t.Fatal(err)
	}
	r.put("default", "stays")
	// An interrupted clear (cancelled after its first batches) leaves a smaller namespace; running it again finishes.
	cctx, cancel := context.WithCancel(ctx)
	batches := 0
	r.e.onClearBatch = func() {
		if batches++; batches == 3 {
			cancel()
		}
	}
	if _, err := r.e.Clear(cctx, req(&kvv1.ClearRequest{Store: r.s, Ns: "sess"})); err == nil {
		t.Fatal("the interrupted clear did not stop")
	}
	if left := r.stats().Keys; left != 1051-300 {
		t.Fatalf("after 3 batches of 100: %d keys left", left)
	}
	r.e.onClearBatch = nil
	res, err := r.e.Clear(ctx, req(&kvv1.ClearRequest{Store: r.s, Ns: "sess"}))
	if err != nil {
		t.Fatal(err)
	}
	st := r.stats()
	if st.Keys != 1 || len(st.Namespaces) != 1 || st.Namespaces[0].Name != "" {
		t.Fatalf("after clear: %v (second run deleted %d)", st, res.Msg.Deleted)
	}
	if e, err := r.get("default"); err != nil || string(e.Value) != "stays" {
		t.Fatalf("the default namespace: %v %v", e, err)
	}
	evs, err := r.watch(&kvv1.WatchRequest{Since: st.Version - 1, AllNamespaces: true}, 1, time.Second)
	if err != nil || len(evs) != 1 || evs[0].Type != kvv1.EventType_EVENT_TYPE_CLEAR || evs[0].Ns != "sess" {
		t.Fatalf("clear event: %v %v", evs, err)
	}
}

// Edge case 14: keys that are empty, not UTF-8 or too long: InvalidArgument.
// Keys a URL path cannot carry are fine in the store (D314); the data API
// refuses them with ValidKey.
func TestKeyValidation(t *testing.T) {
	r := newRig(t, nil, nil)
	bad := []string{"", "\xff\xfe", strings.Repeat("k", 2049)}
	noPath := []string{"/lead", "a//b", ".", "..", "a/./b", "a/..", "../x", "tab\tkey", "nul\x00"}
	for _, k := range noPath {
		if ValidKey(k, 2048) == "" {
			t.Errorf("ValidKey allowed %q in a URL path", k)
		}
	}
	for _, k := range bad {
		_, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Key: k, Value: []byte("x")}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("key %q: %v", k, err)
		}
	}
	for _, k := range append(noPath, "a", "a/b/c", "trailing/", "with space", "ünï/cødé", "a.b", "...", "%_*?[", strings.Repeat("k", 2048)) {
		if p := r.putReq(&kvv1.PutRequest{Key: k, Value: []byte("x")}); !p.Applied {
			t.Errorf("key %q refused", k)
		}
	}
	if _, err := r.e.Put(context.Background(), req(&kvv1.PutRequest{Store: r.s, Ns: "bad\nns", Key: "k"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("namespace with a newline: %v", err)
	}
}

// Edge case 15: a restart: watchers reconnect with since and miss nothing still in the buffer.
func TestWatchResume(t *testing.T) {
	r := newRig(t, nil, nil)
	r.put("a", "1")
	seen := r.put("b", "2").Version
	r.put("c", "3")
	r.put("d", "4")
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	r.open()
	evs, err := r.watch(&kvv1.WatchRequest{Since: seen}, 2, time.Second)
	if err != nil || len(evs) != 2 || evs[0].Key != "c" || evs[1].Key != "d" {
		t.Fatalf("after a restart: %v %v", evs, err)
	}
	// And a live write after the reconnect arrives too.
	go func() { time.Sleep(50 * time.Millisecond); r.put("e", "5") }()
	evs, err = r.watch(&kvv1.WatchRequest{Since: evs[1].Version}, 1, 5*time.Second)
	if err != nil || len(evs) != 1 || evs[0].Key != "e" {
		t.Fatalf("live after reconnect: %v %v", evs, err)
	}
}

// Edge case 16: the clock jumps: an expiry comes early or late by the jump (documented).
func TestTTLClockJump(t *testing.T) {
	r := newRig(t, nil, nil)
	r.putReq(&kvv1.PutRequest{Key: "t", Value: []byte("x"), ExpiresAtMs: r.c.now().Add(time.Hour).UnixMilli()})
	r.c.add(-24 * time.Hour) // back a day: the key lives a day longer
	r.c.add(24*time.Hour + 59*time.Minute)
	if _, err := r.get("t"); err != nil {
		t.Fatalf("before the expiry on the jumped clock: %v", err)
	}
	r.c.add(2 * time.Minute) // forward past it: gone at once, early by any forward jump
	if _, err := r.get("t"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("after the expiry: %v", err)
	}
	if n, _ := r.e.Sweep(context.Background(), r.s); n != 1 {
		t.Fatalf("sweep after the jump: %d", n)
	}
}

// Edge case 17 (store half): a backup and restore brings the keys, versions and expiries back.
func TestBackupRestore(t *testing.T) {
	r := newRig(t, nil, nil)
	r.put("a", "1")
	v := r.putReq(&kvv1.PutRequest{Key: "b", Value: []byte("2"), ExpiresAtMs: r.c.now().Add(time.Hour).UnixMilli()}).Version
	dest := filepath.Join(t.TempDir(), "kv.db")
	if err := r.db.Backup(context.Background(), "prj_test", FileName(testRes), dest); err != nil {
		t.Fatal(err)
	}
	r.put("after", "x")
	if err := r.db.Delete(context.Background(), "prj_test", FileName(testRes)); err != nil {
		t.Fatal(err)
	}
	p, _ := r.db.Path("prj_test", FileName(testRes))
	if err := copyFile(dest, p); err != nil {
		t.Fatal(err)
	}
	r.open()
	if e, err := r.get("b"); err != nil || string(e.Value) != "2" || e.Version != v || e.ExpiresAtMs == 0 {
		t.Fatalf("restored: %v %v", e, err)
	}
	if _, err := r.get("after"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("a key from after the backup: %v", err)
	}
	if st := r.stats(); st.Keys != 2 || st.Version != v {
		t.Fatalf("restored stats: %v", st)
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o600)
}

// Keep-TTL and if-version on expire.
func TestKeepTTLAndExpire(t *testing.T) {
	r := newRig(t, nil, nil)
	exp := r.c.now().Add(time.Hour).UnixMilli()
	r.putReq(&kvv1.PutRequest{Key: "k", Value: []byte("1"), ExpiresAtMs: exp})
	p := r.putReq(&kvv1.PutRequest{Key: "k", Value: []byte("2"), KeepTtl: true})
	if p.ExpiresAtMs != exp {
		t.Fatalf("keep ttl: %v", p)
	}
	res, err := r.e.Expire(context.Background(), req(&kvv1.ExpireRequest{Store: r.s, Key: "k", IfVersion: p.Version - 1}))
	if err != nil || res.Msg.Applied {
		t.Fatalf("expire with a stale version: %v %v", res, err)
	}
	if _, err := r.e.Expire(context.Background(), req(&kvv1.ExpireRequest{Store: r.s, Key: "k", ExpiresAtMs: -1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("negative expiry: %v", err)
	}
}

func TestMissingStore(t *testing.T) {
	r := newRig(t, nil, nil)
	if _, err := r.e.Get(context.Background(), req(&kvv1.GetRequest{Store: "prj_test/kv_other", Key: "a"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing store: %v", err)
	}
	if _, err := r.e.Get(context.Background(), req(&kvv1.GetRequest{Store: "no-slash", Key: "a"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := r.e.Drop(context.Background(), req(&kvv1.DropRequest{Store: r.s})); err != nil {
		t.Fatal(err)
	}
	if _, err := r.get("a"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("after drop: %v", err)
	}
}
