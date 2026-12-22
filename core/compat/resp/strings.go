package resp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/kvs"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

// ---- the store ----

// storeErr answers a store's error in the words Redis clients know.
func (c *conn) storeErr(err error) {
	msg := kvs.Message(err)
	switch {
	case c.ctx.Err() != nil:
		c.fail("ERR the connection is closing")
	case errors.Is(err, kvs.ErrNoStore):
		c.fail("ERR " + msg)
	case errors.Is(err, kvs.ErrNotKV):
		c.fail("ERR this key-value store was deleted")
	default:
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition:
			if strings.HasSuffix(msg, "reset it or use a second counter") { // its end: the message quotes the key and the value
				c.fail("ERR increment or decrement would overflow")
			} else {
				c.fail("ERR value is not an integer or out of range")
			}
		case connect.CodeResourceExhausted:
			c.fail("OOM command not allowed: " + msg)
		case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled: // canceled: kv.op_timeout, as the connection lives
			c.fail("ERR the store of " + c.res.Name + " is unreachable: " + msg + ". Check its component in Settings › Components")
		case connect.CodeNotFound:
			c.fail("ERR the store is not ready yet: " + msg + ". Retry in a moment")
		default:
			c.fail("ERR " + msg)
		}
	}
}

func call[T any](c *conn, f func(ctx context.Context) (*connect.Response[T], error)) (*T, error) {
	ctx, cancel := context.WithTimeout(c.ctx, kvs.SetOpTimeout.Get(c.s.cfg, config.Instance))
	defer cancel()
	res, err := kvs.Call(ctx, c.s.kv, c.kv, func() (*connect.Response[T], error) { return f(ctx) })
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// key turns an argument into a store key, or answers why it cannot be one.
func (c *conn) k(b []byte) (string, bool) {
	k := storeKey(b)
	if why := builtin.StoreKey(k, int(c.kv.Settings.KeyMaxBytes)); why != "" {
		c.fail("ERR " + why)
		return "", false
	}
	return k, true
}

// get reads a key; nil when it is absent.
func (c *conn) get(key string) (*kvv1.Entry, error) {
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.GetResponse], error) {
		return c.kv.Backend.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Store: c.kv.StoreName(), Key: key}))
	})
	if kvs.KeyMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return m.Entry, nil
}

// mget reads several keys at one moment; an absent one has version 0. A key
// named twice is read once, so naming one a million times costs no memory.
func (c *conn) mget(keys []string) ([]*kvv1.Entry, error) {
	at := make(map[string]int, len(keys))
	ask := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, ok := at[k]; !ok {
			at[k] = len(ask)
			ask = append(ask, k)
		}
	}
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.BatchGetResponse], error) {
		return c.kv.Backend.BatchGet(ctx, connect.NewRequest(&kvv1.BatchGetRequest{Store: c.kv.StoreName(), Keys: ask}))
	})
	if err != nil {
		return nil, err
	}
	if len(m.Entries) != len(ask) {
		return nil, fmt.Errorf("the store answered %d of %d keys", len(m.Entries), len(ask))
	}
	out := make([]*kvv1.Entry, len(keys))
	for i, k := range keys {
		out[i] = m.Entries[at[k]]
	}
	return out, nil
}

// atOnce is how many values are read together: kv.bulk.max, or fewer so that
// the largest ones stay inside kv.compat.max_command_bytes.
func (c *conn) atOnce() int {
	return min(kvs.SetBulkMax.Get(c.s.cfg, c.res.Chain()), max(1, SetMaxCommand.Get(c.s.cfg, c.res.Chain())/max(1, int(min(c.kv.Settings.ValueMaxBytes, 1<<30))))) //nolint:gosec // bounded
}

// versions are the keys' versions, 0 for an absent one. The store answers
// with the values, so they are read some at a time and dropped.
func (c *conn) versions(keys []string) ([]uint64, error) {
	out := make([]uint64, 0, len(keys))
	for part := range slices.Chunk(keys, c.atOnce()) {
		es, err := c.mget(part)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			out = append(out, e.GetVersion())
		}
	}
	return out, nil
}

func (c *conn) put(p *kvv1.PutRequest) (bool, error) {
	p.Store = c.kv.StoreName()
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.PutResponse], error) {
		return c.kv.Backend.Put(ctx, connect.NewRequest(p))
	})
	return m.GetApplied(), err
}

func (c *conn) bulk(ops []*kvv1.Op) (bool, error) {
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.BulkResponse], error) {
		return c.kv.Backend.Bulk(ctx, connect.NewRequest(&kvv1.BulkRequest{Store: c.kv.StoreName(), Ops: ops}))
	})
	return m.GetApplied(), err
}

func (c *conn) del(key string, ifVersion uint64) (applied, deleted bool, err error) {
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.DeleteResponse], error) {
		return c.kv.Backend.Delete(ctx, connect.NewRequest(&kvv1.DeleteRequest{Store: c.kv.StoreName(), Key: key, IfVersion: ifVersion}))
	})
	return m.GetApplied(), m.GetDeleted(), err
}

// expire changes a key's expiry (0: never); found is false when it is absent.
func (c *conn) expire(key string, at int64, ifVersion uint64) (applied, found bool, err error) {
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.ExpireResponse], error) {
		return c.kv.Backend.Expire(ctx, connect.NewRequest(&kvv1.ExpireRequest{Store: c.kv.StoreName(), Key: key, ExpiresAtMs: at, IfVersion: ifVersion}))
	})
	if kvs.KeyMissing(err) {
		return false, false, nil
	}
	return m.GetApplied(), err == nil, err
}

// turn waits until no other update of this key runs in this process and
// returns what ends the turn. It only keeps many writers of one key from
// outrunning each other for ever: the versions keep the result right.
func (s *Server) turn(ctx context.Context, id string) func() {
	s.mu.Lock()
	t := s.turns[id]
	if t == nil {
		t = &turn{hold: make(chan struct{}, 1)}
		s.turns[id] = t
	}
	t.n++
	s.mu.Unlock()
	held := false
	select {
	case t.hold <- struct{}{}:
		held = true
	case <-ctx.Done(): // the connection ends
	}
	return func() {
		if held {
			<-t.hold
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if t.n--; t.n == 0 {
			delete(s.turns, id)
		}
	}
}

// update runs a read-and-write of a key until nobody changed it in between:
// f reads, writes on the version it read, and reports whether that applied.
// A command on several keys names one; the versions cover the others.
func (c *conn) update(key string, f func() (done bool, err error)) bool {
	defer c.s.turn(c.ctx, c.res.ID+"/"+key)()
	tries := SetRetries.Get(c.s.cfg, config.Instance)
	for i := range tries {
		done, err := f()
		if err != nil {
			c.storeErr(err)
			return false
		}
		if done {
			return true
		}
		if i > 2 { // several writers: step out of each other's way
			select {
			case <-c.ctx.Done():
			case <-time.After(time.Duration(min(i, 20)) * 100 * time.Microsecond):
			}
		}
	}
	c.fail("ERR the key kept changing while this command ran (setting kv.compat.max_retries). Retry, or use one key per writer")
	return false
}

func now() int64 { return time.Now().UnixMilli() }

// defaultExpiry is when a key written without an expiry expires (the store's default expiry).
func (c *conn) defaultExpiry() int64 {
	if d := c.kv.Config.DefaultTTL; d > 0 {
		return now() + d
	}
	return 0
}

// contentType tells the dashboard and the data API how to show a value.
func contentType(v []byte) string {
	if t := bytes.TrimLeft(v, " \t\r\n"); len(t) > 0 && (t[0] == '{' || t[0] == '[') && json.Valid(v) {
		return "application/json"
	}
	if utf8.Valid(v) && bytes.IndexByte(v, 0) < 0 {
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

func (c *conn) fits(v []byte) bool {
	if len(v) > c.maxValue() {
		c.valueTooBig(len(v))
		return false
	}
	return true
}

func (c *conn) value(e *kvv1.Entry) {
	if e == nil || e.Version == 0 {
		c.w.null()
		return
	}
	c.w.bulk(e.Value)
}

// ---- commands ----

func cmdGet(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	e, err := c.get(k)
	if err != nil {
		c.storeErr(err)
		return
	}
	c.value(e)
}

// integer reads a whole number the way Redis does (util.c string2ll): no
// plus sign and no leading zeros.
func integer(b []byte) (int64, bool) {
	n, err := strconv.ParseInt(string(b), 10, 64)
	return n, err == nil && strconv.FormatInt(n, 10) == string(b)
}

// expiry reads the argument of EX, PX, EXAT or PXAT as an absolute time in
// Unix milliseconds, or answers what is wrong. Redis refuses 0 and less here.
func (c *conn) expiry(cmd, opt string, arg []byte) (int64, bool) {
	n, ok := integer(arg)
	if !ok {
		c.fail("ERR value is not an integer or out of range")
		return 0, false
	}
	at, ok := absolute(n, opt == "EX" || opt == "EXAT", opt == "EX" || opt == "PX")
	if n <= 0 || !ok {
		c.fail("ERR invalid expire time in '" + cmd + "' command")
		return 0, false
	}
	return at, true
}

// absolute turns a time into Unix milliseconds; false when it overflows.
func absolute(n int64, seconds, relative bool) (int64, bool) {
	if seconds {
		if n > math.MaxInt64/1000 || n < math.MinInt64/1000 {
			return 0, false
		}
		n *= 1000
	}
	if relative {
		t := now()
		if n > math.MaxInt64-t {
			return 0, false
		}
		n += t
	}
	return n, true
}

type setOpts struct {
	at            int64 // expiry, Unix ms; 0: none given
	keep, get     bool
	absent, there bool // NX, XX
}

func (c *conn) setOpts(a [][]byte) (o setOpts, ok bool) {
	for i := 0; i < len(a); i++ {
		opt := strings.ToUpper(string(a[i]))
		switch {
		case opt == "NX" && !o.there:
			o.absent = true
		case opt == "XX" && !o.absent:
			o.there = true
		case opt == "GET":
			o.get = true
		case opt == "KEEPTTL" && o.at == 0:
			o.keep = true
		case (opt == "EX" || opt == "PX" || opt == "EXAT" || opt == "PXAT") && !o.keep && o.at == 0 && i+1 < len(a):
			i++
			if o.at, ok = c.expiry("set", opt, a[i]); !ok {
				return o, false
			}
		default:
			c.fail("ERR syntax error")
			return o, false
		}
	}
	return o, true
}

func cmdSet(c *conn, a [][]byte) {
	o, ok := c.setOpts(a[3:])
	if !ok {
		return
	}
	c.set(a[1], a[2], o, func(applied bool, old *kvv1.Entry) {
		switch {
		case o.get:
			c.value(old)
		case applied:
			c.w.simple("OK")
		default:
			c.w.null()
		}
	})
}

// set writes a value under o's conditions and lets answer reply.
func (c *conn) set(key, v []byte, o setOpts, answer func(applied bool, old *kvv1.Entry)) {
	k, ok := c.k(key)
	if !ok || !c.fits(v) {
		return
	}
	if o.at > 0 && o.at <= now() { // EXAT in the past: written and gone at once
		c.setPast(k, o, answer)
		return
	}
	req := func() *kvv1.PutRequest {
		p := &kvv1.PutRequest{Key: k, Value: v, ContentType: contentType(v), KeepTtl: o.keep, ExpiresAtMs: o.at, IfAbsent: o.absent}
		if !o.keep && o.at == 0 {
			p.ExpiresAtMs = c.defaultExpiry()
		}
		return p
	}
	if !o.get && !o.there { // one write, no read
		applied, err := c.put(req())
		if err != nil {
			c.storeErr(err)
			return
		}
		answer(applied, nil)
		return
	}
	var old *kvv1.Entry
	applied := false
	if c.update(k, func() (bool, error) {
		var err error
		if old, err = c.get(k); err != nil {
			return false, err
		}
		if old == nil && o.there || old != nil && o.absent {
			applied = false
			return true, nil
		}
		p := req()
		if old == nil {
			p.IfAbsent = true
		} else {
			p.IfVersion = old.Version
		}
		applied, err = c.put(p)
		return applied, err
	}) {
		answer(applied, old)
	}
}

func (c *conn) setPast(k string, o setOpts, answer func(bool, *kvv1.Entry)) {
	var old *kvv1.Entry
	applied := false
	if c.update(k, func() (bool, error) {
		var err error
		if old, err = c.get(k); err != nil {
			return false, err
		}
		if applied = (old != nil || !o.there) && (old == nil || !o.absent); !applied || old == nil {
			return true, nil
		}
		done, _, err := c.del(k, old.Version)
		return done, err
	}) {
		answer(applied, old)
	}
}

func cmdSetNX(c *conn, a [][]byte) {
	c.set(a[1], a[2], setOpts{absent: true}, func(applied bool, _ *kvv1.Entry) { c.w.boolInt(applied) })
}

func cmdSetEX(c *conn, a [][]byte) {
	name := strings.ToLower(string(a[0]))
	opt := "EX"
	if name == "psetex" {
		opt = "PX"
	}
	at, ok := c.expiry(name, opt, a[2])
	if !ok {
		return
	}
	c.set(a[1], a[3], setOpts{at: at}, func(bool, *kvv1.Entry) { c.w.simple("OK") })
}

func cmdGetSet(c *conn, a [][]byte) {
	c.set(a[1], a[2], setOpts{get: true}, func(_ bool, old *kvv1.Entry) { c.value(old) })
}

func cmdGetDel(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	var old *kvv1.Entry
	if c.update(k, func() (done bool, err error) {
		if old, err = c.get(k); err != nil || old == nil {
			return true, err
		}
		done, _, err = c.del(k, old.Version)
		return done, err
	}) {
		c.value(old)
	}
}

func cmdGetEX(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	at := int64(-1) // unchanged
	switch opt := strings.ToUpper(string(a[len(a)-1])); {
	case len(a) == 2:
	case len(a) == 3 && opt == "PERSIST":
		at = 0
	case len(a) == 4:
		opt = strings.ToUpper(string(a[2]))
		if opt != "EX" && opt != "PX" && opt != "EXAT" && opt != "PXAT" {
			c.fail("ERR syntax error")
			return
		}
		if at, ok = c.expiry("getex", opt, a[3]); !ok {
			return
		}
	default:
		c.fail("ERR syntax error")
		return
	}
	var e *kvv1.Entry
	if c.update(k, func() (done bool, err error) {
		if e, err = c.get(k); err != nil || e == nil || at < 0 || at == 0 && e.ExpiresAtMs == 0 {
			return true, err
		}
		if at > 0 && at <= now() {
			done, _, err = c.del(k, e.Version)
			return done, err
		}
		done, _, err = c.expire(k, at, e.Version)
		return done, err
	}) {
		c.value(e)
	}
}

func cmdMGet(c *conn, a [][]byte) {
	keys := make([]string, len(a)-1)
	for i, b := range a[1:] {
		k, ok := c.k(b)
		if !ok {
			return
		}
		keys[i] = k
	}
	for i, n := 0, c.atOnce(); i < len(keys); i += n {
		es, err := c.mget(keys[i:min(i+n, len(keys))])
		switch {
		case err != nil && i == 0:
			c.storeErr(err)
			return
		case err != nil: // half an answer cannot turn into an error: the connection ends
			c.result, c.quit = compat.ResultError, true
			return
		case i == 0:
			c.w.array(len(keys))
		}
		for _, e := range es {
			c.value(e)
		}
	}
}

func cmdMSet(c *conn, a [][]byte) {
	name := strings.ToLower(string(a[0]))
	if len(a)%2 != 1 {
		c.fail("ERR wrong number of arguments for '" + name + "' command")
		return
	}
	nx := name == "msetnx"
	at := c.defaultExpiry()
	last := map[string]int{} // a key named twice keeps its last value
	var ops []*kvv1.Op
	for i := 1; i < len(a); i += 2 {
		k, ok := c.k(a[i])
		if !ok || !c.fits(a[i+1]) {
			return
		}
		op := &kvv1.Op{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Key: k, Value: a[i+1], ContentType: contentType(a[i+1]), ExpiresAtMs: at, IfAbsent: nx}}}
		if j, twice := last[k]; twice {
			ops[j] = op
			continue
		}
		last[k] = len(ops)
		ops = append(ops, op)
	}
	applied, err := c.bulk(ops)
	switch {
	case err != nil:
		c.storeErr(err)
	case nx:
		c.w.boolInt(applied)
	default:
		c.w.simple("OK")
	}
}

func cmdStrlen(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	e, err := c.get(k)
	if err != nil {
		c.storeErr(err)
		return
	}
	c.w.integer(int64(len(e.GetValue())))
}

// rewrite replaces a value by f of the old one, keeping its expiry.
func (c *conn) rewrite(key []byte, f func(old *kvv1.Entry) (v []byte, ok bool)) ([]byte, bool) {
	k, ok := c.k(key)
	if !ok {
		return nil, false
	}
	var v []byte
	refused := false
	done := c.update(k, func() (bool, error) {
		old, err := c.get(k)
		if err != nil {
			return false, err
		}
		if v, ok = f(old); !ok {
			refused = true
			return true, nil
		}
		p := &kvv1.PutRequest{Key: k, Value: v, ContentType: contentType(v)}
		if old == nil {
			p.IfAbsent, p.ExpiresAtMs = true, c.defaultExpiry()
		} else {
			p.IfVersion, p.KeepTtl = old.Version, true
		}
		return c.put(p)
	})
	return v, done && !refused
}

func cmdAppend(c *conn, a [][]byte) {
	v, ok := c.rewrite(a[1], func(old *kvv1.Entry) ([]byte, bool) {
		v := append(bytes.Clone(old.GetValue()), a[2]...)
		return v, c.fits(v)
	})
	if ok {
		c.w.integer(int64(len(v)))
	}
}

func cmdIncr(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	delta := int64(1)
	if len(a) == 3 {
		if delta, ok = integer(a[2]); !ok {
			c.fail("ERR value is not an integer or out of range")
			return
		}
	}
	if name := strings.ToUpper(string(a[0])); name == "DECR" || name == "DECRBY" {
		if delta == math.MinInt64 {
			c.fail("ERR decrement would overflow")
			return
		}
		delta = -delta
	}
	m, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.IncrResponse], error) {
		return c.kv.Backend.Incr(ctx, connect.NewRequest(&kvv1.IncrRequest{Store: c.kv.StoreName(), Key: k, Delta: delta, ExpiresAtMs: c.defaultExpiry()}))
	})
	if err != nil {
		c.storeErr(err)
		return
	}
	c.w.integer(m.Value)
}

// parseFloat reads a decimal number with 64 bits of mantissa, as the long
// double Redis counts in: a float64 would round whole numbers past 2^53.
// Its range stays a float64's, so no number is thousands of digits long.
func parseFloat(b []byte) (*big.Float, bool) {
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, false
	}
	n, _, err := big.ParseFloat(string(b), 0, 64, big.ToNearestEven)
	return n, err == nil
}

// formatFloat writes 17 decimals without the zeros at the end (util.c ld2string).
func formatFloat(n *big.Float) string {
	s := strings.TrimSuffix(strings.TrimRight(n.Text('f', 17), "0"), ".")
	if s == "-0" {
		return "0"
	}
	return s
}

func cmdIncrFloat(c *conn, a [][]byte) {
	d, ok := parseFloat(a[2])
	if !ok {
		c.fail("ERR value is not a valid float")
		return
	}
	v, ok := c.rewrite(a[1], func(old *kvv1.Entry) ([]byte, bool) {
		n := new(big.Float).SetPrec(64)
		if old != nil {
			if n, ok = parseFloat(old.Value); !ok {
				c.fail("ERR value is not a valid float")
				return nil, false
			}
		}
		n.Add(n, d)
		if f, _ := n.Float64(); math.IsInf(f, 0) {
			c.fail("ERR increment would produce NaN or Infinity")
			return nil, false
		}
		return []byte(formatFloat(n)), true
	})
	if ok {
		c.w.bulk(v)
	}
}
