// Package resp is the Redis front of key-value stores (P3c, D318): the Redis
// protocol, versions 2 and 3, over a store's kv.v1 contract, so redis-py,
// ioredis, node-redis, go-redis, Jedis and Lettuce use a Kild store as they
// use Redis for caches, sessions, counters and locks. Strings and expiry are
// supported; other commands get the "unknown command" error clients expect
// (Kvrocks and Upstash answer the same way for what they lack).
//
// A connection is one goroutine: it reads a command, runs it against the
// store and buffers the answer, and writes when no more input waits or
// kv.compat.max_pipeline answers did, so a long pipeline costs neither memory
// nor a write per answer. A subscriber has a second one that writes events.
package resp

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
)

var (
	group  = config.GroupOf("Connection strings")
	scoped = config.In(config.ScopeInstance, config.ScopeProject)
	ms     = config.UnitOf("ms")
	bytesU = config.UnitOf("bytes")
)

// Settings of the Redis front.
var (
	SetMaxClients = config.NewInt("kv.compat.max_clients", 1000, config.Range(1, 1_000_000), group, scoped,
		config.Desc("Redis connections per store", "Most Redis connections one key-value store may have open. Past it a new one gets \"max number of clients reached\" and closes, as Redis does."))
	SetMaxPending = config.NewInt("kv.compat.max_pending", 1000, config.Range(1, 1_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Redis connections signing in", "Most connections that have not signed in yet, for each environment and for all of the outside together. Past it a new one is refused, so strangers cannot use up memory."))
	SetMaxPendingAddress = config.NewInt("kv.compat.max_pending_per_address", 50, config.Range(1, 1_000_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Redis connections signing in per address", "Most connections from one outside address (one /64 network for IPv6) that have not signed in yet, so one stranger cannot take every place."))
	SetCloseWait = config.NewDuration("kv.compat.close_wait", time.Second, ms, config.Range(0, 60_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Redis closing time", "How long a client that is disconnected gets to read why."))
	SetMaxValue = config.NewInt("kv.compat.max_value_bytes", 0, bytesU, config.Range(0, 64<<20), group, scoped,
		config.Desc("Largest value over Redis", "Bigger values are refused with an error; the connection stays usable. 0: the store's own limit (its largest value, or kv.value.max_bytes)."))
	SetMaxCommand = config.NewInt("kv.compat.max_command_bytes", 64<<20, bytesU, config.Range(64<<10, 1<<30), group, scoped, config.IsAdvanced(),
		config.Desc("Largest Redis command", "All arguments of one command together (an MSET). This is what one connection may hold in memory at most, so an MGET whose values could be more reads them in parts."))
	SetMaxPipeline = config.NewInt("kv.compat.max_pipeline", 1000, config.Range(1, 1_000_000), group, scoped,
		config.Desc("Buffered pipeline answers", "A pipeline of any length works; answers are written to the client at least every this many commands instead of being collected."))
	SetIdle = config.NewDuration("kv.compat.idle_timeout", 0, ms, config.Range(0, 7*24*3_600_000), group, scoped,
		config.Desc("Idle Redis connection timeout", "Close a Redis connection that sent nothing for this long (subscribers are left alone). 0: never, as Redis does by default; client pools expect that."))
	SetAuthTimeout = config.NewDuration("kv.compat.auth_timeout", 10*time.Second, ms, config.Range(100, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Redis sign-in timeout", "A connection that has not signed in (AUTH or HELLO with AUTH) after this long is closed."))
	SetWriteTimeout = config.NewDuration("kv.compat.write_timeout", 30*time.Second, ms, config.Range(100, 600_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Redis write timeout", "A client that does not read its answers for this long is disconnected."))
	SetKeysMax = config.NewInt("kv.compat.keys_max", 10_000, config.Range(1, 10_000_000), group, scoped,
		config.Desc("Keys the KEYS command reads", "KEYS looks at no more keys than this and then fails, pointing to SCAN, because it holds up the store while it runs."))
	SetMaxDelay = config.NewDuration("kv.compat.max_delay", time.Second, ms, config.Range(0, 60_000), group, scoped,
		config.Desc("Longest Redis slow-down", "A key over dataapi.rate has its commands delayed up to this long; past it they fail with a rate limit error."))
	SetFlush = config.NewBool("kv.compat.allow_flush", false, group, scoped,
		config.Desc("Allow FLUSHDB", "FLUSHDB and FLUSHALL delete every key of the store's default namespace. Off: they are refused, so a test suite pointed at the wrong store cannot empty it."))
	SetEvents = config.NewInt("kv.compat.event_buffer", 1000, config.Range(1, 1_000_000), group, scoped,
		config.Desc("Waiting keyspace events", "Events kept for a subscriber that reads slowly. Past it the connection is closed with an error, as Redis does with client-output-buffer-limit pubsub."))
	SetCursors = config.NewInt("kv.compat.scan_cursors", 1000, config.Range(10, 1_000_000), group, scoped, config.IsAdvanced(),
		config.Desc("Open SCAN cursors", "Cursors remembered per store. The oldest is forgotten past it, and a scan that comes back with it starts over."))
	SetRetries = config.NewInt("kv.compat.max_retries", 50, config.Range(1, 10_000), group, config.In(config.ScopeInstance), config.IsAdvanced(),
		config.Desc("Read-and-write retries", "APPEND, INCRBYFLOAT, RENAME, SET with GET or XX and similar commands read a key and write it only if nobody changed it. They try again this often before they fail."))
)

// Server serves the Redis protocol for every key-value store.
type Server struct {
	c   *compat.Service
	kv  *kvs.Service
	cfg *config.Resolver
	log *slog.Logger
	// allow spends one request of a key's rate.
	allow   func(key, project string) (wait time.Duration, rate int)
	version string

	next atomic.Int64

	mu      sync.Mutex
	conns   map[*conn]bool
	open    map[string]int      // store → signed-in connections
	pending map[string]int      // connections not signed in, by places
	cursors map[string]*cursors // store → open SCAN cursors
	turns   map[string]*turn    // store/key → the updates of it running or waiting
}

type turn struct {
	hold chan struct{} // full while an update runs
	n    int           // updates running or waiting
}

// New makes a Server; compat.Service calls ServePrivate for each environment's listener.
func New(c *compat.Service, kv *kvs.Service, cfg *config.Resolver, log *slog.Logger, version string, allow func(key, project string) (time.Duration, int)) *Server {
	s := &Server{c: c, kv: kv, cfg: cfg, log: log, version: version, allow: allow, conns: map[*conn]bool{}, open: map[string]int{}, pending: map[string]int{}, cursors: map[string]*cursors{}, turns: map[string]*turn{}}
	c.OnSweep(s.sweep)
	return s
}

// ServePrivate accepts connections of an environment's network until ln closes.
func (s *Server) ServePrivate(ln net.Listener, envID string) { s.serve(ln, compat.Via{Env: envID}) }

// ServePublic accepts connections the router sends, each opened by a PROXY
// protocol v2 header with the client's address (L4Route.proxy_protocol).
func (s *Server) ServePublic(ln net.Listener) { s.serve(ln, compat.Via{}) }

func (s *Server) serve(ln net.Listener, via compat.Via) {
	delay := time.Duration(0)
	for {
		nc, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			s.closeEnv(via, "this address is no longer served: the environment has no connection string any more")
			return
		}
		if err != nil { // out of file descriptors: back off, as net/http does
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			time.Sleep(delay)
			continue
		}
		delay = 0
		go s.handle(nc, via)
	}
}

func (s *Server) closeEnv(via compat.Via, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		if c.via.Env == via.Env {
			c.kill(why)
		}
	}
}

// sweep closes connections whose key, store or address may no longer connect.
func (s *Server) sweep() {
	s.mu.Lock()
	all := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		all = append(all, c)
	}
	s.mu.Unlock()
	type via struct {
		key string
		v   compat.Via
	}
	seen := map[via]*compat.Refusal{} // connections of one key and client are answered once
	for _, c := range all {
		id := c.keyID.Load()
		if id == nil {
			continue
		}
		k := via{*id, c.via}
		no, ok := seen[k]
		if !ok {
			_, _, no = s.c.Check(context.Background(), *id, domain.KindKV, c.via)
			seen[k] = no
		}
		if no != nil && no.Code != "unavailable" {
			c.kill(no.Msg)
		}
	}
	s.dropCursors()
}

// dropCursors forgets the scans of stores that are gone or turned off.
func (s *Server) dropCursors() {
	s.mu.Lock()
	ids := slices.Collect(maps.Keys(s.cursors))
	s.mu.Unlock()
	for _, id := range ids { // not under the lock: it may read the database
		if res, err := s.c.Resource(context.Background(), id); errors.Is(err, compat.ErrUnknown) || err == nil && !res.Config.Enabled {
			s.mu.Lock()
			delete(s.cursors, id)
			s.mu.Unlock()
		}
	}
}

func (s *Server) closeWait() time.Duration { return SetCloseWait.Get(s.cfg, config.Instance) }

// place is a count a connection is in until it signs in, and its limit.
type place struct {
	name string
	max  config.IntSetting
}

// places are those of a connection: its environment's or, from outside,
// everybody's and its address's, so strangers never lock out an environment.
func places(v compat.Via) []place {
	if !v.Public() {
		return []place{{"env " + v.Env, SetMaxPending}}
	}
	bits := 64
	if v.Client.Is4() {
		bits = 32
	}
	net, _ := v.Client.Prefix(bits) // the zero prefix for the router's own checks
	return []place{{"outside", SetMaxPending}, {"from " + net.String(), SetMaxPendingAddress}}
}

// deadlines gives every write its own time limit, a short one once the
// connection was killed (checked after setting it, since kill sets one too).
type deadlines struct {
	net.Conn
	write  func() time.Duration
	last   func() time.Duration // once killed
	killed func() bool
}

func (d deadlines) Write(b []byte) (int, error) {
	_ = d.SetWriteDeadline(time.Now().Add(d.write()))
	if d.killed() {
		_ = d.SetWriteDeadline(time.Now().Add(d.last()))
	}
	return d.Conn.Write(b)
}

type conn struct {
	s      *Server
	nc     net.Conn
	via    compat.Via
	id     int64
	since  time.Time
	ctx    context.Context //nolint:containedctx // the connection's life
	cancel context.CancelFunc

	r     reader
	wmu   sync.Mutex // the writer: answers and events
	w     writer
	keyID atomic.Pointer[string] // signed in with this key
	why   atomic.Pointer[string] // the core closes it, and says this

	// Only the connection's own goroutine uses these.
	res       *compat.Resource
	key       *compat.Key
	kv        *kvs.KV // the store as of the current command
	name, lib string
	notify    string // CONFIG SET notify-keyspace-events
	quit      bool
	result    string // of the current command
	unknown   bool
	sub       *subs
}

func (s *Server) handle(nc net.Conn, via compat.Via) {
	defer func() {
		if p := recover(); p != nil { // one client's command must not take Kild down
			s.log.Error("redis front", "panic", p, "stack", string(debug.Stack()))
		}
	}()
	defer func() { _ = nc.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &conn{s: s, nc: nc, via: via, id: s.next.Add(1), since: time.Now(), ctx: ctx, cancel: cancel}
	c.r.Reader = bufio.NewReaderSize(nc, 16<<10)
	c.w.Writer = bufio.NewWriterSize(deadlines{nc, func() time.Duration { return SetWriteTimeout.Get(s.cfg, config.Instance) }, s.closeWait, func() bool { return c.why.Load() != nil }}, 16<<10)
	_ = nc.SetReadDeadline(time.Now().Add(SetAuthTimeout.Get(s.cfg, config.Instance)))
	if via.Public() {
		a, err := proxied(c.r.Reader)
		if err != nil { // not the router
			return
		}
		c.via.Client = a
	} else if a, err := netip.ParseAddrPort(nc.RemoteAddr().String()); err == nil {
		c.via.Client = a.Addr()
	}
	s.mu.Lock()
	full := ""
	for _, p := range places(c.via) {
		if s.pending[p.name] >= p.max.Get(s.cfg, config.Instance) {
			full = p.max.Key
		}
	}
	if full == "" {
		s.wait(c)
		s.conns[c] = true
	}
	s.mu.Unlock()
	if full != "" {
		c.w.fail("ERR max number of clients reached: too many connections have not signed in yet (setting " + full + "). Retry in a moment")
		c.close()
		return
	}
	defer s.forget(c)
	c.loop()
}

func (s *Server) forget(c *conn) {
	c.unsubscribeAll()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
	s.leave(c)
}

// wait counts c as not signed in. Callers hold s.mu.
func (s *Server) wait(c *conn) {
	for _, p := range places(c.via) {
		s.pending[p.name]++
	}
}

// leave takes c out of the counts it is in. Callers hold s.mu.
func (s *Server) leave(c *conn) {
	if c.res == nil {
		for _, p := range places(c.via) {
			if s.pending[p.name]--; s.pending[p.name] <= 0 {
				delete(s.pending, p.name)
			}
		}
		return
	}
	if s.open[c.res.ID]--; s.open[c.res.ID] <= 0 {
		delete(s.open, c.res.ID)
	}
	s.c.Clients(c.res.ID, -1)
}

// kill ends the connection from outside its goroutine: what it runs stops,
// and the client reads why instead of hanging.
func (c *conn) kill(why string) {
	if c.why.CompareAndSwap(nil, &why) {
		c.cancel()
		_ = c.nc.SetReadDeadline(time.Unix(1, 0))
		_ = c.nc.SetWriteDeadline(time.Now().Add(c.s.closeWait()))
	}
}

func (c *conn) limits() limits {
	if c.res == nil {
		return limits{args: preAuthArgs, bulk: preAuthBulk, command: preAuthArgs * (preAuthBulk + argOverhead), strict: true}
	}
	return limits{bulk: max(c.maxValue(), 64<<10), command: SetMaxCommand.Get(c.s.cfg, c.res.Chain())}
}

// maxValue is the largest value a client may write.
func (c *conn) maxValue() int {
	n := int(min(c.kv.Settings.ValueMaxBytes, 1<<30)) //nolint:gosec // bounded
	if v := SetMaxValue.Get(c.s.cfg, c.res.Chain()); v > 0 {
		n = min(n, v)
	}
	return n
}

func (c *conn) loop() {
	waiting := 0
	for !c.quit {
		if c.r.Buffered() == 0 {
			waiting = 0
			if !c.flush() {
				break
			}
		}
		if c.res != nil {
			c.patience()
		}
		if c.why.Load() != nil { // after the deadline is set: kill sets one too
			break
		}
		args, err := c.r.command(c.limits())
		var big *errTooBig
		var proto errProto
		switch {
		case errors.As(err, &big):
			c.run(nil, big)
		case errors.As(err, &proto):
			c.wmu.Lock()
			c.w.fail("ERR " + proto.Error())
			c.wmu.Unlock()
			c.close()
			return
		case err != nil:
			c.close()
			return
		case len(args) == 0:
			continue
		default:
			c.run(args, nil)
		}
		if waiting++; waiting >= SetMaxPipeline.Get(c.s.cfg, c.chain()) {
			waiting = 0
			if !c.flush() {
				break
			}
		}
	}
	c.close()
}

// chain is the config chain of the store signed in to, the instance's before that.
func (c *conn) chain() config.Chain {
	if c.res == nil {
		return config.Instance
	}
	return c.res.Chain()
}

// patience sets how long the next command may take to arrive.
func (c *conn) patience() {
	var until time.Time
	if idle := SetIdle.Get(c.s.cfg, c.res.Chain()); idle > 0 && c.sub == nil {
		until = time.Now().Add(idle)
	}
	_ = c.nc.SetReadDeadline(until)
}

func (c *conn) flush() bool {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.w.Flush() == nil
}

// close says why (when the core closes the connection), then ends it the way
// that lets the client read that: half-close, and wait for its side briefly.
// Closing at once with its commands unread would reset the connection and
// throw the message away.
func (c *conn) close() {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if why := c.why.Load(); why != nil {
		c.w.fail("ERR " + *why)
	}
	if c.w.Flush() != nil {
		return
	}
	if t, ok := c.nc.(interface{ CloseWrite() error }); ok && t.CloseWrite() == nil {
		_ = c.nc.SetReadDeadline(time.Now().Add(c.s.closeWait()))
		_, _ = io.Copy(io.Discard, io.LimitReader(c.nc, 1<<20))
	}
}

// run answers one command.
func (c *conn) run(args [][]byte, big *errTooBig) {
	start := time.Now()
	in := c.r.n
	c.r.n = 0
	name := ""
	if big != nil {
		name = strings.ToUpper(big.name)
	} else {
		name = strings.ToUpper(string(args[0]))
	}
	cmd := commands[name]
	if c.res != nil && (cmd == nil || !cmd.free) && !c.pace() {
		return
	}
	c.wmu.Lock()
	out := c.w.n
	c.result, c.unknown = compat.ResultOK, false
	switch {
	case big != nil:
		c.tooBig(big)
	case cmd == nil && c.res == nil:
		c.refuse(noAuth)
	case cmd == nil:
		c.unknown = true
		c.refuse(unknown(string(args[0])))
	case c.res == nil && !cmd.open:
		c.refuse(noAuth)
	case cmd.arity > 0 && len(args) != cmd.arity || cmd.arity < 0 && len(args) < -cmd.arity:
		c.fail("ERR wrong number of arguments for '" + strings.ToLower(name) + "' command")
	case cmd.write && c.key.Permission == compat.PermRead:
		c.refuse("NOPERM this key may only read. Use a key with read and write permission (the store's Settings, under Connection string)")
	case c.sub != nil && !c.w.v3 && !cmd.subbed:
		c.fail("ERR Can't execute '" + strings.ToLower(name) + "': only (P|S)SUBSCRIBE / (P|S)UNSUBSCRIBE / PING / QUIT / RESET are allowed in this context")
	default:
		if c.res != nil && !cmd.free && !c.refresh() { // QUIT and RESET work while the store does not
			break
		}
		cmd.run(c, args)
	}
	out = c.w.n - out
	c.wmu.Unlock()
	if c.res != nil {
		c.s.c.Record(compat.Request{Resource: c.res, KeyID: c.key.ID, Op: name, Result: c.result, Unknown: c.unknown, In: in, Out: out, Took: time.Since(start), Client: c.via.Client.String()})
	}
}

const noAuth = "NOAUTH Authentication required."

func unknown(name string) string {
	return "ERR unknown command '" + opName(name) + "'. Kild's key-value stores run Redis's string, counter and expiry commands; the store's Settings list them under Connection string"
}

func opName(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

func (c *conn) tooBig(b *errTooBig) {
	if b.all {
		c.refuse(fmt.Sprintf("ERR the command is over %d bytes (setting kv.compat.max_command_bytes), so it did nothing. Send fewer keys per command", SetMaxCommand.Get(c.s.cfg, c.res.Chain())))
		return
	}
	c.valueTooBig(b.size)
}

func (c *conn) valueTooBig(n int) {
	c.refuse(fmt.Sprintf("ERR the value is %d bytes, over the limit of %d (setting kv.compat.max_value_bytes, or the store's largest value), so nothing was written. Keep large values in a bucket and their key here, or raise the limit", n, c.maxValue()))
}

// refresh reads the store's current settings, from memory.
func (c *conn) refresh() bool {
	k, err := c.s.kv.Get(c.ctx, c.res.ID)
	if err != nil {
		c.storeErr(err)
		return false
	}
	c.kv = k
	return true
}

// pace keeps a key inside dataapi.rate: commands wait up to
// kv.compat.max_delay, then fail.
func (c *conn) pace() bool {
	limit, waited := SetMaxDelay.Get(c.s.cfg, c.res.Chain()), time.Duration(0)
	for {
		wait, _ := c.s.allow("compat/"+c.key.ID, c.res.Project)
		if wait <= 0 {
			return true
		}
		if waited+wait > limit {
			c.wmu.Lock()
			c.fail(fmt.Sprintf("ERR rate limited, retry after %d ms (setting dataapi.rate)", max(wait.Milliseconds(), 1)))
			c.wmu.Unlock()
			c.s.c.Record(compat.Request{Resource: c.res, KeyID: c.key.ID, Op: "(rate limited)", Result: compat.ResultRefused, Client: c.via.Client.String()})
			return false
		}
		if c.r.Buffered() == 0 && !c.flush() { // answers do not wait with the next command
			return false
		}
		select {
		case <-c.ctx.Done():
			return false
		case <-time.After(wait):
			waited += wait
		}
	}
}

// fail answers an error the client's command caused, or the store.
func (c *conn) fail(msg string) { c.result = compat.ResultError; c.w.fail(msg) }

// refuse answers something Kild does not let through.
func (c *conn) refuse(msg string) { c.result = compat.ResultRefused; c.w.fail(msg) }

// signIn checks a user name and password and binds the connection to the key's store.
func (c *conn) signIn(user, password string) bool {
	id := ""
	if user == "default" || user == "" {
		id = c.s.c.ByPassword(password)
	}
	if id == "" {
		c.refuse("WRONGPASS invalid username-password pair or user is disabled. The user is default and the password a key of this environment's store: copy the connection string from the store's Settings, or redeploy the service so it gets the current one")
		return false
	}
	res, key, no := c.s.c.Check(c.ctx, id, domain.KindKV, c.via)
	if no != nil {
		if no.Code == "unavailable" { // the password may well be right
			c.fail("ERR " + no.Msg)
		} else {
			c.refuse("WRONGPASS " + no.Msg)
		}
		return false
	}
	k, err := c.s.kv.Get(c.ctx, res.ID)
	if err != nil {
		c.storeErr(err)
		return false
	}
	c.s.mu.Lock()
	limit := SetMaxClients.Get(c.s.cfg, res.Chain())
	same := c.res != nil && c.res.ID == res.ID
	if !same && c.s.open[res.ID] >= limit {
		c.s.mu.Unlock()
		c.refuse(fmt.Sprintf("ERR max number of clients reached: %s has %d open connections (setting kv.compat.max_clients). Use a connection pool, or raise the setting", res.Name, limit))
		c.quit = true
		return false
	}
	if !same {
		if c.sub != nil { // the events of the store signed in to before
			c.sub.stop()
			c.sub = nil
		}
		c.s.leave(c)
		c.s.open[res.ID]++
		c.s.c.Clients(res.ID, 1)
	}
	c.res, c.key, c.kv = res, key, k
	c.s.mu.Unlock()
	c.keyID.Store(&key.ID)
	c.s.c.Used(key.ID)
	return true
}

// signOut returns the connection to how it began (RESET). One that had not
// signed in gets no more time to do it.
func (c *conn) signOut() {
	c.unsubscribe(nil, false, false)
	c.unsubscribe(nil, true, false)
	c.s.mu.Lock()
	was := c.res != nil
	if was {
		c.s.leave(c)
		c.s.wait(c)
	}
	c.res, c.key, c.kv = nil, nil, nil
	c.s.mu.Unlock()
	c.keyID.Store(nil)
	c.name, c.notify, c.w.v3 = "", "", false
	if was {
		_ = c.nc.SetReadDeadline(time.Now().Add(SetAuthTimeout.Get(c.s.cfg, config.Instance)))
	}
}

var proxySig = "\r\n\r\n\x00\r\nQUIT\n"

// proxied reads a PROXY protocol v2 header [proxy] and returns the client's
// address (invalid for LOCAL, the router's own checks).
//
// [proxy]: https://www.haproxy.org/download/2.8/doc/proxy-protocol.txt
func proxied(r *bufio.Reader) (netip.Addr, error) {
	h := make([]byte, 16)
	if _, err := io.ReadFull(r, h); err != nil {
		return netip.Addr{}, err
	}
	if string(h[:12]) != proxySig || h[12]>>4 != 2 {
		return netip.Addr{}, errors.New("no PROXY protocol v2 header")
	}
	body := make([]byte, binary.BigEndian.Uint16(h[14:]))
	if _, err := io.ReadFull(r, body); err != nil {
		return netip.Addr{}, err
	}
	if h[12]&15 == 0 {
		return netip.Addr{}, nil
	}
	switch {
	case h[13]>>4 == 1 && len(body) >= 12:
		return netip.AddrFrom4([4]byte(body[:4])), nil
	case h[13]>>4 == 2 && len(body) >= 36:
		return netip.AddrFrom16([16]byte(body[:16])).Unmap(), nil
	}
	return netip.Addr{}, errors.New("the PROXY header has no IP address")
}

// Public is the loopback listener the router's public routes end at.
func (s *Server) Public() (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	go s.ServePublic(ln)
	return ln.Addr().String(), func() { _ = ln.Close() }, nil
}
