package resp

import (
	"container/list"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/kvs"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
)

func cmdDel(c *conn, a [][]byte) {
	keys := make([]string, 0, len(a)-1)
	for _, b := range a[1:] {
		k, ok := c.k(b)
		if !ok {
			return
		}
		keys = append(keys, k)
	}
	if len(keys) == 1 {
		_, deleted, err := c.del(keys[0], 0)
		if err != nil {
			c.storeErr(err)
			return
		}
		c.w.boolInt(deleted)
		return
	}
	n := 0
	if c.update(keys[0], func() (bool, error) { // which exist, then all of those at once on the versions read
		vs, err := c.versions(keys)
		if err != nil {
			return false, err
		}
		var ops []*kvv1.Op
		seen := map[string]bool{} // a key named twice is deleted, and counted, once
		for i, v := range vs {
			if v > 0 && !seen[keys[i]] {
				seen[keys[i]] = true
				ops = append(ops, &kvv1.Op{Op: &kvv1.Op_Delete{Delete: &kvv1.DeleteRequest{Key: keys[i], IfVersion: v}}})
			}
		}
		if n = len(ops); n == 0 {
			return true, nil
		}
		return c.bulk(ops)
	}) {
		c.w.integer(int64(n))
	}
}

func cmdExists(c *conn, a [][]byte) {
	keys := make([]string, len(a)-1)
	for i, b := range a[1:] {
		k, ok := c.k(b)
		if !ok {
			return
		}
		keys[i] = k
	}
	vs, err := c.versions(keys)
	if err != nil {
		c.storeErr(err)
		return
	}
	n := int64(0)
	for _, v := range vs { // a key named twice counts twice, as in Redis
		if v > 0 {
			n++
		}
	}
	c.w.integer(n)
}

func cmdExpire(c *conn, a [][]byte) {
	name := strings.ToUpper(string(a[0]))
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	n, ok := integer(a[2])
	if !ok {
		c.fail("ERR value is not an integer or out of range")
		return
	}
	at, ok := absolute(n, !strings.HasPrefix(name, "P"), !strings.HasSuffix(name, "AT"))
	if !ok {
		c.fail("ERR invalid expire time in '" + strings.ToLower(name) + "' command")
		return
	}
	var nx, xx, gt, lt bool
	for _, o := range a[3:] {
		switch strings.ToUpper(string(o)) {
		case "NX":
			nx = true
		case "XX":
			xx = true
		case "GT":
			gt = true
		case "LT":
			lt = true
		default:
			c.fail("ERR Unsupported option " + opName(string(o)))
			return
		}
	}
	if nx && (xx || gt || lt) {
		c.fail("ERR NX and XX, GT or LT options at the same time are not compatible")
		return
	}
	if gt && lt {
		c.fail("ERR GT and LT options at the same time are not compatible")
		return
	}
	set := false
	if c.update(k, func() (bool, error) {
		version := uint64(0)
		if nx || xx || gt || lt {
			e, err := c.get(k)
			if err != nil {
				return false, err
			}
			cur := e.GetExpiresAtMs() // 0: never, which GT and LT read as the far future
			if e == nil || nx && cur != 0 || xx && cur == 0 || gt && (cur == 0 || at <= cur) || lt && cur != 0 && at >= cur {
				set = false
				return true, nil
			}
			version = e.Version
		}
		if at <= now() { // expired already: Redis deletes it and answers 1
			applied, deleted, err := c.del(k, version)
			set = deleted
			return applied || version == 0, err
		}
		applied, found, err := c.expire(k, at, version)
		set = applied
		return applied || !found, err
	}) {
		c.w.boolInt(set)
	}
}

func cmdPersist(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	had := false
	if c.update(k, func() (bool, error) {
		e, err := c.get(k)
		if err != nil {
			return false, err
		}
		if had = e.GetExpiresAtMs() > 0; !had {
			return true, nil
		}
		applied, _, err := c.expire(k, 0, e.Version)
		return applied, err
	}) {
		c.w.boolInt(had)
	}
}

func cmdTTL(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	e, err := c.get(k)
	if err != nil {
		c.storeErr(err)
		return
	}
	switch {
	case e == nil:
		c.w.integer(-2)
	case e.ExpiresAtMs == 0:
		c.w.integer(-1)
	default:
		left := max(e.ExpiresAtMs-now(), 0)
		switch strings.ToUpper(string(a[0])) {
		case "TTL":
			c.w.integer((left + 500) / 1000) // rounded as Redis does (expire.c ttlGenericCommand)
		case "PTTL":
			c.w.integer(left)
		case "EXPIRETIME":
			c.w.integer((e.ExpiresAtMs + 500) / 1000)
		default:
			c.w.integer(e.ExpiresAtMs)
		}
	}
}

func cmdType(c *conn, a [][]byte) {
	k, ok := c.k(a[1])
	if !ok {
		return
	}
	e, err := c.get(k)
	switch {
	case err != nil:
		c.storeErr(err)
	case e == nil:
		c.w.simple("none")
	default:
		c.w.simple("string")
	}
}

func cmdRename(c *conn, a [][]byte) {
	nx := strings.EqualFold(string(a[0]), "RENAMENX")
	from, ok := c.k(a[1])
	if !ok {
		return
	}
	to, ok := c.k(a[2])
	if !ok {
		return
	}
	missing, taken := false, false
	if !c.update(from, func() (bool, error) {
		es, err := c.mget([]string{from, to})
		if err != nil {
			return false, err
		}
		src, dst := es[0], es[1]
		if missing = src.GetVersion() == 0; missing {
			return true, nil
		}
		if taken = nx && dst.GetVersion() > 0; taken || from == to {
			return true, nil
		}
		return c.bulk([]*kvv1.Op{
			{Op: &kvv1.Op_Put{Put: &kvv1.PutRequest{Key: to, Value: src.Value, ContentType: src.ContentType, ExpiresAtMs: src.ExpiresAtMs, IfAbsent: nx}}},
			{Op: &kvv1.Op_Delete{Delete: &kvv1.DeleteRequest{Key: from, IfVersion: src.Version}}},
		})
	}) {
		return
	}
	switch {
	case missing:
		c.fail("ERR no such key")
	case nx:
		c.w.boolInt(!taken)
	default:
		c.w.simple("OK")
	}
}

// ---- listing ----

// cursors are a store's open scans. A Redis cursor is a number (clients parse
// it as one), a store's list token is not, so the number is a random name for
// the token. The oldest are forgotten past kv.compat.scan_cursors.
type cursors struct {
	mu    sync.Mutex
	order *list.List // of uint64, oldest first
	open  map[uint64]cursor
}

type cursor struct {
	token, prefix string
}

func (s *Server) cursorsOf(id string) *cursors {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.cursors[id]
	if t == nil {
		t = &cursors{order: list.New(), open: map[uint64]cursor{}}
		s.cursors[id] = t
	}
	return t
}

func (t *cursors) add(c cursor, limit int) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.order.Len() >= limit {
		delete(t.open, t.order.Remove(t.order.Front()).(uint64))
	}
	id := rand.Uint64N(1<<53-1) + 1 // JavaScript clients read it as a number; not a secret
	t.open[id] = c
	t.order.PushBack(id)
	return id
}

func (t *cursors) get(id uint64) (cursor, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.open[id]
	return c, ok
}

func (c *conn) list(prefix, token string, limit int) (*kvv1.ListResponse, error) {
	return call(c, func(ctx context.Context) (*connect.Response[kvv1.ListResponse], error) {
		return c.kv.Backend.List(ctx, connect.NewRequest(&kvv1.ListRequest{Store: c.kv.StoreName(), Prefix: prefix, Cursor: token, Limit: uint32(limit)})) //nolint:gosec // bounded by kv.list.max
	})
}

func cmdScan(c *conn, a [][]byte) {
	id, err := strconv.ParseUint(string(a[1]), 10, 64)
	if err != nil {
		c.fail("ERR invalid cursor")
		return
	}
	pattern, count, others := []byte("*"), 10, false
	for i := 2; i < len(a); i += 2 {
		if i+1 >= len(a) {
			c.fail("ERR syntax error")
			return
		}
		switch strings.ToUpper(string(a[i])) {
		case "MATCH":
			pattern = a[i+1]
		case "COUNT":
			n, err := strconv.Atoi(string(a[i+1]))
			if err != nil {
				c.fail("ERR value is not an integer or out of range")
				return
			}
			if n < 1 {
				c.fail("ERR syntax error")
				return
			}
			count = n
		case "TYPE":
			others = !strings.EqualFold(string(a[i+1]), "string")
		default:
			c.fail("ERR syntax error")
			return
		}
	}
	at := cursor{prefix: listPrefix(pattern)}
	t := c.s.cursorsOf(c.res.ID)
	if id != 0 {
		var ok bool
		if at, ok = t.get(id); !ok {
			c.fail("ERR invalid cursor: this scan is not open any more (Kild restarted, or more than kv.compat.scan_cursors scans were started since). Start again with SCAN 0")
			return
		}
	}
	if others { // no other types here
		c.w.array(2)
		c.w.str("0")
		c.w.array(0)
		return
	}
	m, err := c.list(at.prefix, at.token, min(count, kvs.SetListMax.Get(c.s.cfg, c.kv.Chain())))
	if err != nil {
		c.storeErr(err)
		return
	}
	next := "0"
	if m.Cursor != "" {
		next = strconv.FormatUint(t.add(cursor{token: m.Cursor, prefix: at.prefix}, SetCursors.Get(c.s.cfg, c.res.Chain())), 10)
	}
	keys := matching(m.Entries, pattern)
	c.w.array(2)
	c.w.str(next)
	c.w.array(len(keys))
	for _, k := range keys {
		c.w.bulk(k)
	}
}

func matching(es []*kvv1.Entry, pattern []byte) [][]byte {
	out := make([][]byte, 0, len(es))
	for _, e := range es {
		if k := redisKey(e.Key); globMatch(pattern, k) {
			out = append(out, k)
		}
	}
	return out
}

func cmdKeys(c *conn, a [][]byte) {
	limit := SetKeysMax.Get(c.s.cfg, c.res.Chain())
	page := kvs.SetListMax.Get(c.s.cfg, c.kv.Chain())
	var out [][]byte
	prefix, token, read := listPrefix(a[1]), "", 0
	seen := map[string]bool{} // an unordered store may list a key twice
	for {
		m, err := c.list(prefix, token, page)
		if err != nil {
			c.storeErr(err)
			return
		}
		if read += len(m.Entries); read > limit {
			c.refuse(fmt.Sprintf("ERR KEYS read %d keys and stopped (setting kv.compat.keys_max). Use SCAN with MATCH and COUNT, which lists any number a page at a time", limit))
			return
		}
		for _, k := range matching(m.Entries, a[1]) {
			if !seen[string(k)] {
				seen[string(k)] = true
				out = append(out, k)
			}
		}
		if token = m.Cursor; token == "" {
			break
		}
	}
	c.w.array(len(out))
	for _, k := range out {
		c.w.bulk(k)
	}
}

func cmdRandomKey(c *conn, _ [][]byte) {
	page := kvs.SetListMax.Get(c.s.cfg, c.kv.Chain())
	m, err := c.list("", "", page)
	switch {
	case err != nil:
		c.storeErr(err)
	case m.Cursor != "":
		c.refuse(fmt.Sprintf("ERR RANDOMKEY works on stores of up to %d keys (kv.list.max), because picking fairly from more would read them all. Use SCAN", page))
	case len(m.Entries) == 0:
		c.w.null()
	default:
		c.w.bulk(redisKey(m.Entries[rand.IntN(len(m.Entries))].Key))
	}
}

func (c *conn) stats() (*kvv1.StatsResponse, error) {
	return call(c, func(ctx context.Context) (*connect.Response[kvv1.StatsResponse], error) {
		return c.kv.Backend.Stats(ctx, connect.NewRequest(&kvv1.StatsRequest{Store: c.kv.StoreName()}))
	})
}

// size is how many keys the default namespace has, the one Redis clients use.
func size(m *kvv1.StatsResponse) uint64 {
	if len(m.Namespaces) == 0 {
		return m.Keys
	}
	for _, n := range m.Namespaces {
		if n.Name == "" {
			return n.Keys
		}
	}
	return 0
}

func cmdDBSize(c *conn, _ [][]byte) {
	m, err := c.stats()
	switch {
	case err != nil:
		c.storeErr(err)
	case !m.KeysKnown:
		c.refuse("ERR this store does not count its keys. List them with SCAN")
	default:
		c.w.integer(int64(size(m))) //nolint:gosec // a count
	}
}

func cmdFlush(c *conn, a [][]byte) {
	if len(a) > 2 || len(a) == 2 && !strings.EqualFold(string(a[1]), "SYNC") && !strings.EqualFold(string(a[1]), "ASYNC") {
		c.fail("ERR syntax error")
		return
	}
	if !SetFlush.Get(c.s.cfg, c.res.Chain()) {
		c.refuse("ERR " + strings.ToUpper(string(a[0])) + " is turned off, because it deletes every key. Turn on setting kv.compat.allow_flush to allow it, or clear the store on its Keys tab in Kild")
		return
	}
	if _, err := call(c, func(ctx context.Context) (*connect.Response[kvv1.ClearResponse], error) {
		return c.kv.Backend.Clear(ctx, connect.NewRequest(&kvv1.ClearRequest{Store: c.kv.StoreName()}))
	}); err != nil {
		c.storeErr(err)
		return
	}
	c.w.simple("OK")
}

func cmdInfo(c *conn, a [][]byte) {
	want := func(s string) bool {
		if len(a) == 1 {
			return true
		}
		return slices.ContainsFunc(a[1:], func(x []byte) bool {
			n := strings.ToLower(string(x))
			return n == s || n == "all" || n == "default" || n == "everything"
		})
	}
	var b strings.Builder
	if want("server") {
		fmt.Fprintf(&b, "# Server\r\nredis_version:%s\r\nredis_mode:standalone\r\nkild_version:%s\r\nstore:%s\r\nconnection_age_seconds:%d\r\n\r\n", redisVersion, c.s.version, cmpOr(c.kv.Instance, "builtin"), int(time.Since(c.since).Seconds()))
	}
	if want("clients") {
		c.s.mu.Lock()
		n := c.s.open[c.res.ID]
		c.s.mu.Unlock()
		fmt.Fprintf(&b, "# Clients\r\nconnected_clients:%d\r\nmaxclients:%d\r\n\r\n", n, SetMaxClients.Get(c.s.cfg, c.res.Chain()))
	}
	if want("keyspace") {
		m, err := c.stats()
		if err != nil {
			c.storeErr(err)
			return
		}
		b.WriteString("# Keyspace\r\n")
		if n := size(m); m.KeysKnown && n > 0 {
			fmt.Fprintf(&b, "db0:keys=%d,expires=0,avg_ttl=0\r\n", n)
		}
	}
	c.w.str(b.String())
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
