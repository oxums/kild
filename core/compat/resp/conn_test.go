package resp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/netx"
)

// TestSignIn is case 2: HELLO before and with AUTH, and every AUTH form.
func TestSignIn(t *testing.T) {
	r := newRig(t, nil)
	const wrong = "-WRONGPASS invalid username-password pair or user is disabled."
	c := dial(t, r.addr)
	c.want("+PONG", "PING")
	compattest.Has(t, "HELLO 3 alone", c.do("HELLO", "3"), "-NOAUTH HELLO must be called with the client already authenticated")
	compattest.Has(t, "HELLO alone", c.do("HELLO"), "-NOAUTH")
	c.want("-NOPROTO unsupported protocol version", "HELLO", "4", "AUTH", "default", r.pass)
	c.want("-ERR Protocol version is not an integer or out of range", "HELLO", "x")
	c.want("-ERR Syntax error in HELLO option 'AUTH'", "HELLO", "3", "AUTH", "default")
	compattest.Has(t, "HELLO with a wrong key", c.do("HELLO", "3", "AUTH", "default", "nope"), wrong)
	compattest.Has(t, "wrong key", c.do("AUTH", "nope"), wrong, "connection string")
	compattest.Has(t, "empty key", c.do("AUTH", ""), wrong)
	compattest.Has(t, "another user", c.do("AUTH", "admin", r.pass), wrong)
	c.want("-ERR syntax error", "AUTH", "a", "b", "c")
	c.want("-ERR wrong number of arguments for 'auth' command", "AUTH")
	c.want("-"+noAuth, "GET", "a")
	if got := c.do("HELLO", "3", "AUTH", "default", r.pass, "SETNAME", "web"); !strings.HasPrefix(got, `%["server" "redis" "version" "7.2.0" "proto" :3 "id" :`) || !strings.HasSuffix(got, `"mode" "standalone" "role" "master" "modules" *[]]`) {
		t.Errorf("HELLO 3 AUTH: %s", got)
	}
	c.want(`"web"`, "CLIENT", "GETNAME")
	c.want("nil", "GET", "a")
	compattest.Has(t, "HELLO 2 later", c.do("HELLO", "2"), `*["server" "redis"`, `"proto" :2`)
	compattest.Has(t, "a failed AUTH", c.do("AUTH", "nope"), wrong)
	c.want("nil", "GET", "a") // stays signed in, as in Redis

	for _, args := range [][]string{{"AUTH", r.pass}, {"AUTH", "default", r.pass}, {"AUTH", "", r.pass}} {
		c := dial(t, r.addr)
		c.want("+OK", args...)
		c.want("nil", "GET", "a")
	}
	c = dial(t, r.addr)
	c.want("+OK", "AUTH", r.pass)
	c.want("+OK", "AUTH", r.pass) // again: one connection, not two
	if n := r.clients(); n != 5 {
		t.Errorf("%d connections counted, want 5", n)
	}
	for _, proto := range []int{2, 3} {
		if err := r.client(proto).Set(r.Ctx, "a", "1", 0).Err(); err != nil {
			t.Errorf("go-redis with RESP%d: %v", proto, err)
		}
	}
}

// TestNothingBeforeSignIn: every other command is refused, known or not, whatever its arguments.
func TestNothingBeforeSignIn(t *testing.T) {
	r := newRig(t, nil)
	c := dial(t, r.addr)
	open := []string{"PING", "QUIT", "RESET", "AUTH", "HELLO"}
	names := []string{"MULTI", "PUBLISH", "LPUSH", "DEBUG", "EVAL"}
	for _, x := range Commands() {
		names = append(names, x.Name)
	}
	for _, n := range names {
		if slices.Contains(open, n) {
			continue
		}
		for _, args := range [][]string{{n}, {n, "a"}, {n, "a", "b", "c"}} {
			c.want("-"+noAuth, args...)
		}
	}
	c.want("+RESET", "RESET")
	if n := r.refused("LPUSH"); n != 0 {
		t.Error("a stranger's commands are counted on the store")
	}
}

// TestStrangersLimits: before AUTH a length over the limit ends the
// connection, too many wait outside, and a silent one is closed.
func TestStrangersLimits(t *testing.T) {
	r := newRig(t, nil)
	for in, want := range map[string]string{
		"*11\r\n":                  "unauthenticated multibulk length",
		"*1000000000\r\n":          "unauthenticated multibulk length",
		"*1\r\n$16385\r\n":         "unauthenticated bulk length",
		"*1\r\n$536870912\r\n":     "unauthenticated bulk length",
		"*1\r\n$-5\r\n":            "invalid bulk length",
		"*1\r\n$536870913\r\n":     "invalid bulk length",
		"*x\r\n":                   "invalid multibulk length",
		"*1\r\nPING\r\n":           "expected '$', got \"P\"",
		"GET / HTTP/1.1\r\n":       "not a web server",
		"POST / HTTP/1.1\r\n":      "not a web server",
		strings.Repeat("x", 1<<17): "too big mbulk count or inline request",
	} {
		c := dial(t, r.addr)
		c.send(in)
		if last, took := c.closed(); !strings.HasPrefix(last, "-ERR Protocol error: ") || !strings.Contains(last, want) || took > 3*time.Second {
			t.Errorf("%.20q: %q after %s, want %q", in, last, took, want)
		}
	}

	r.Set(SetMaxClients.Key, 3)
	r.Set(SetMaxPending.Key, 3)
	r.Until("the closed ones to be gone", func() bool { r.s.mu.Lock(); defer r.s.mu.Unlock(); return len(r.s.pending) == 0 })
	var held []*raw
	for range 3 {
		c := dial(t, r.addr)
		c.want("+PONG", "PING")
		held = append(held, c)
	}
	last, _ := dial(t, r.addr).closed()
	compattest.Has(t, "the 4th stranger", last, "-ERR max number of clients reached", "kv.compat.max_pending")
	other := r.Env("preview", map[string]*domain.Resource{"res_kv2": compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	dial(t, r.Addr(other, domain.KindKV)).want("+OK", "AUTH", r.StoredKey("res_kv2").Plain()) // another environment has its own places
	for _, c := range held {
		c.want("+OK", "AUTH", r.pass)
	}
	c := dial(t, r.addr) // the three signed in, so there is room to try
	compattest.Has(t, "the 4th client of the store", c.do("AUTH", r.pass), "-ERR max number of clients reached: cache has 3 open connections", "kv.compat.max_clients")
	c.closed()
	_ = held[0].Close()
	r.Until("room", func() bool { return r.clients() == 2 })
	r.in()

	r.Set(SetAuthTimeout.Key, 100)
	c = dial(t, r.addr)
	if _, took := c.closed(); took > 3*time.Second {
		t.Errorf("a silent connection stayed %s", took)
	}
	for _, say := range []string{"PING", "RESET"} { // one that keeps talking has no longer
		c = dial(t, r.addr)
		start := time.Now()
		for time.Since(start) < 5*time.Second {
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.WriteString(c, encode(say)); err != nil {
				break
			}
			if _, err := c.read(); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("a stranger that keeps sending %s stayed %s", say, took)
		}
	}
	held[1].want("+PONG", "PING") // who signed in has no such limit
}

// TestAnnouncedLengths: a length alone allocates nothing.
func TestAnnouncedLengths(t *testing.T) {
	r := newRig(t, nil)
	mem := func() uint64 { var m runtime.MemStats; runtime.GC(); runtime.ReadMemStats(&m); return m.HeapAlloc }
	before := mem()
	for range 20 {
		r.in().send("*1048576\r\n$3\r\nSET\r\n$1\r\na\r\n$1000000\r\nabc")
	}
	time.Sleep(50 * time.Millisecond)
	if now := mem(); now > before+20<<20 {
		t.Errorf("20 announced commands of 1 MB hold %d MB", (now-before)>>20)
	}
	c := r.in()
	c.send("*1048577\r\n")
	if last, _ := c.closed(); last != "-ERR Protocol error: invalid multibulk length" {
		t.Error(last)
	}
}

func TestInline(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	for _, x := range [][2]string{
		{"PING\r\n", "+PONG"}, {"PING\n", "+PONG"}, {"\r\n\r\nPING\r\n", "+PONG"}, {"  SET   a   \"x y\\n\\x41\"  \r\n", "+OK"}, {"GET a\r\n", `"x y\nA"`},
		{"SET a 'it\\'s'\r\n", "+OK"}, {"GET a\r\n", `"it's"`}, {"SET a \"\"\r\n", "+OK"}, {"GET a\r\n", `""`}, {"*0\r\nPING\r\n", "+PONG"}, {"*-1\r\nPING\r\n", "+PONG"},
	} {
		c.send(x[0])
		if got := c.reply(); got != x[1] {
			t.Errorf("%q: %s, want %s", x[0], got, x[1])
		}
	}
	c.send("SET a \"x\r\n")
	if last, _ := c.closed(); last != "-ERR Protocol error: unbalanced quotes in request" {
		t.Error(last)
	}
}

// TestValueLimit is the first half of case 6: too big fails, and the connection stays usable.
func TestValueLimit(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetMaxValue.Key, 1000)
	c := r.in()
	fits, over, huge := strings.Repeat("x", 1000), strings.Repeat("x", 1001), strings.Repeat("x", 300_000)
	c.want("+OK", "SET", "a", fits)
	for _, args := range [][]string{{"SET", "a", over}, {"SET", "a", huge}, {"SETEX", "a", "9", huge}, {"MSET", "b", "1", "a", huge}, {"GETSET", "a", over}, {"APPEND", "a", "y"}} {
		compattest.Has(t, args[0], c.do(args...), "-ERR the value is ", "over the limit of 1000", "kv.compat.max_value_bytes", "nothing was written")
		c.want("+PONG", "PING")
	}
	c.want(":1000", "STRLEN", "a")
	c.want("nil", "GET", "b")
	compattest.Has(t, "long key", c.do("SET", strings.Repeat("k", 3000), "1"), "-ERR the key is 3000 bytes", "kv.key.max_bytes")

	r.Set(SetMaxCommand.Key, 64<<10)
	c.want("+PONG", "PING") // the limits of the command being waited for were read before
	args := []string{"MSET"}
	for i := range 100 {
		args = append(args, fmt.Sprint("m", i), fits)
	}
	compattest.Has(t, "big command", c.do(args...), "-ERR the command is over 65536 bytes", "kv.compat.max_command_bytes", "did nothing")
	c.want(":0", "EXISTS", "m0", "m99")

	// In a pipeline the error stands at its place.
	c.send(encode("SET", "p", "1") + encode("SET", "p", huge) + encode("INCR", "p"))
	for _, want := range []string{"+OK", "-ERR the value is 300000 bytes", ":2"} {
		if got := c.reply(); !strings.HasPrefix(got, want) {
			t.Errorf("pipeline: %s, want %s", got, want)
		}
	}
}

// TestPipeline is the second half of case 6: 10,000 commands answered in order, a bounded number at a time.
func TestPipeline(t *testing.T) {
	r := newRig(t, nil)
	db := r.client(3)
	const n = 10_000
	cmds, err := db.Pipelined(r.Ctx, func(p redis.Pipeliner) error {
		for i := range n {
			if i%10 == 0 {
				p.Incr(r.Ctx, "count")
			} else {
				p.Echo(r.Ctx, fmt.Sprint(i))
			}
		}
		return nil
	})
	if err != nil || len(cmds) != n {
		t.Fatalf("%d answers, %v", len(cmds), err)
	}
	for i, c := range cmds {
		switch c := c.(type) {
		case *redis.IntCmd:
			if c.Val() != int64(i/10+1) {
				t.Fatalf("answer %d: %d", i, c.Val())
			}
		case *redis.StringCmd:
			if c.Val() != fmt.Sprint(i) {
				t.Fatalf("answer %d: %s", i, c.Val())
			}
		}
	}

	// Answers go out every kv.compat.max_pipeline commands though more input waits.
	r.SetProject(SetMaxPipeline.Key, 10)
	c := r.in()
	c.send(strings.Repeat(encode("PING"), 50) + "*1\r\n$4\r\nPI")
	for range 50 {
		if got := c.reply(); got != "+PONG" {
			t.Fatal(got)
		}
	}
	c.send("NG\r\n")
	if got := c.reply(); got != "+PONG" {
		t.Error(got)
	}
}

// TestClientThatDoesNotRead: its connection ends after kv.compat.write_timeout instead of holding memory.
func TestClientThatDoesNotRead(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetWriteTimeout.Key, 100)
	c := r.in()
	c.want("+OK", "SET", "big", strings.Repeat("x", 1<<20))
	go func() {
		for range 200 {
			if _, err := io.WriteString(c, encode("GET", "big")); err != nil {
				return
			}
		}
	}()
	r.Until("the connection to end", func() bool { return r.clients() == 0 })
}

func TestIdle(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetIdle.Key, 150)
	c, sub := r.in(), r.in()
	sub.want(`*["psubscribe" "__key*" :1]`, "PSUBSCRIBE", "__key*")
	if _, took := c.closed(); took > 3*time.Second {
		t.Errorf("an idle connection stayed %s", took)
	}
	r.in().want("+OK", "SET", "a", "1")
	if got := sub.reply(); got != `*["pmessage" "__key*" "__keyspace@0__:a" "set"]` {
		t.Errorf("the subscriber: %s", got)
	}
}

// ends fails unless c is closed within a second with an error that says parts.
func ends(t *testing.T, what string, c *raw, parts ...string) {
	t.Helper()
	last, took := c.closed()
	if !strings.HasPrefix(last, "-ERR ") || took > time.Second {
		t.Errorf("%s: closed after %s with %q", what, took, last)
	}
	compattest.Has(t, what, last, parts...)
}

// TestRotateRevoke is case 8.
func TestRotateRevoke(t *testing.T) {
	r := newRig(t, nil)
	res := r.Resource(id)
	old, sub := r.in(), r.in()
	sub.want(`*["subscribe" "__keyevent@0__:set" :1]`, "SUBSCRIBE", "__keyevent@0__:set")
	fresh, oldID, err := r.Compat.Rotate(r.Ctx, res, "usr_t")
	if err != nil {
		t.Fatal(err)
	}
	r.Compat.Sweep()
	old.want("+OK", "SET", "a", "1")
	if got := sub.reply(); got != `*["message" "__keyevent@0__:set" "a"]` {
		t.Error(got)
	}
	next := dial(t, r.addr)
	next.want("+OK", "AUTH", fresh.Plain())
	reader, err := r.Compat.NewKey(r.Ctx, res, "dashboards", compat.PermRead, "usr_t")
	if err != nil {
		t.Fatal(err)
	}
	ro := dial(t, r.addr)
	ro.want("+OK", "AUTH", reader.Plain())
	ro.want(`"1"`, "GET", "a")
	for _, x := range Commands() {
		if x.Write {
			compattest.Has(t, x.Name+" with a read-only key", ro.do(slices.Concat([]string{x.Name}, []string{"a", "1", "1"}[:max(commands[x.Name].arity, -commands[x.Name].arity)-1])...), "-NOPERM this key may only read")
		}
	}
	ro.want(`"1"`, "GET", "a")

	if _, _, err := r.Compat.Revoke(r.Ctx, res, oldID, "usr_t"); err != nil {
		t.Fatal(err)
	}
	ends(t, "a revoked key", old, "revoked", "connection string")
	ends(t, "a revoked key's subscriber", sub, "revoked")
	next.want("+PONG", "PING")
	compattest.Has(t, "signing in again", dial(t, r.addr).do("AUTH", r.pass), "-WRONGPASS")
}

// TestRevokeWhileBusy: a pipeline that is running ends too.
func TestRevokeWhileBusy(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	go func() {
		for {
			if _, err := io.WriteString(c, encode("INCR", "n")); err != nil {
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if _, _, err := r.Compat.Revoke(r.Ctx, r.Resource(id), r.StoredKey(id).ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, took := c.closed(); took > 2*time.Second {
		t.Errorf("closed after %s", took)
	}
	r.Until("the connection to be gone", func() bool { return r.clients() == 0 })
}

// TestTurnedOff is case 9.
func TestTurnedOff(t *testing.T) {
	r := newRig(t, nil)
	c, sub := r.in(), r.in()
	sub.want(`*["subscribe" "__keyevent@0__:set" :1]`, "SUBSCRIBE", "__keyevent@0__:set")
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", nil)})
	for _, x := range []*raw{c, sub} {
		if last, took := x.closed(); took > time.Second || !strings.HasPrefix(last, "-ERR ") || !strings.Contains(last, "connection string") {
			t.Errorf("turned off: closed after %s with %q", took, last)
		}
	}
	r.Until("nobody listens", func() bool {
		x, err := net.Dial("tcp", r.addr)
		if err == nil {
			_ = x.Close()
		}
		return err != nil
	})
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	r.Until("a new listener", func() bool { return r.Listening(r.env, domain.KindKV) != r.addr })
	r.addr = r.Listening(r.env, domain.KindKV)
	c = r.in() // the key is the same
	r.Set(compat.SetKV.Key, false)
	ends(t, "turned off by an admin", c, "kild config set kv.compat.enabled true")
}

// TestStoreDown is case 10: the store's failures are answers, the connection
// and the listener stay, and it works again when the store does.
func TestStoreDown(t *testing.T) {
	r := newRig(t, nil)
	r.SetProject(kvs.SetInstance.Key, compattest.Remote)
	env := r.Env("other", map[string]*domain.Resource{"res_r": compattest.Res(domain.KindKV, "far", compattest.On(nil))})
	r.addr, r.pass = r.Addr(env, domain.KindKV), r.StoredKey("res_r").Plain()
	c, sub := r.in(), r.in()
	c.want("+OK", "SET", "a", "1")
	sub.want(`*["subscribe" "__keyevent@0__:set" :1]`, "SUBSCRIBE", "__keyevent@0__:set")
	c.want("+OK", "SET", "a", "1")
	if got := sub.reply(); got != `*["message" "__keyevent@0__:set" "a"]` { // its feed is open
		t.Fatal(got)
	}
	r.Down.Store(true)
	for _, args := range [][]string{{"GET", "a"}, {"SET", "a", "2"}, {"INCR", "a"}, {"DEL", "a", "b"}, {"SCAN", "0"}, {"APPEND", "a", "1"}, {"SUBSCRIBE", "__keyevent@0__:del"}, {"INFO"}} {
		compattest.Has(t, args[0]+" with the store down", c.do(args...), "-ERR the store of far is unreachable", "Settings › Components")
	}
	c.want("+PONG", "PING")
	compattest.Has(t, "a new connection", r.in().do("GET", "a"), "-ERR the store of far is unreachable")
	r.Down.Store(false)
	c.want(`"1"`, "GET", "a")
	c.want("+OK", "SET", "a", "2")
	if got := sub.reply(); got != `*["message" "__keyevent@0__:set" "a"]` {
		t.Errorf("the open subscriber: %s", got)
	}

	// The settings cannot be read for a moment: no reason to close anything, nor to call a key wrong.
	r.Fail(errors.New("disk I/O error"))
	time.Sleep(150 * time.Millisecond) // three sweeps
	c.want("+PONG", "PING")
	compattest.Has(t, "signing in", dial(t, r.addr).do("AUTH", r.pass), "-ERR Kild could not read", "Retry")
	r.Fail(nil)
	c.want(`"2"`, "GET", "a")
}

// TestAnotherEnvironmentsKey is case 15.
func TestAnotherEnvironmentsKey(t *testing.T) {
	r := newRig(t, nil)
	r.Env("preview", map[string]*domain.Resource{"res_p": compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	c := dial(t, r.addr)
	compattest.Has(t, "a preview's key", c.do("AUTH", r.StoredKey("res_p").Plain()), "-WRONGPASS this key belongs to another environment")
	c.want("-"+noAuth, "GET", "a")
	c.want("+OK", "AUTH", r.pass)
}

// TestRate: a key over its rate is slowed down, then refused, and the free commands stay free.
func TestRate(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	r.mu.Lock()
	n := 0
	r.allow = func(string) time.Duration {
		if n++; n == 1 {
			return 50 * time.Millisecond
		}
		return 0
	}
	r.mu.Unlock()
	start := time.Now()
	c.want("+OK", "SET", "a", "1")
	if took := time.Since(start); took < 50*time.Millisecond {
		t.Errorf("not slowed down: %s", took)
	}
	r.mu.Lock()
	r.allow = func(string) time.Duration { return 2 * time.Second }
	r.mu.Unlock()
	c.want("-ERR rate limited, retry after 2000 ms (setting dataapi.rate)", "GET", "a")
	c.want("+PONG", "PING")
}

// proxyHeader is a PROXY protocol v2 header with a client's address and extra bytes after it.
func proxyHeader(client string, tlv int) string {
	h := []byte(netx.ProxySignature)
	a := netip.MustParseAddr(client)
	fam, body := byte(0x11), slices.Concat(a.AsSlice(), []byte{10, 0, 0, 1, 1, 2, 3, 4})
	if a.Is6() {
		fam, body = 0x21, slices.Concat(a.AsSlice(), make([]byte, 16), []byte{1, 2, 3, 4})
	}
	body = append(body, make([]byte, tlv)...)
	h = append(h, 0x21, fam)
	h = binary.BigEndian.AppendUint16(h, uint16(len(body)))
	return string(append(h, body...))
}

// TestFromOutside: the public listener trusts only the PROXY v2 header for the
// client's address, and drops a connection without one.
func TestFromOutside(t *testing.T) {
	r := newRig(t, compattest.On(map[string]any{"public": true, "addresses": []string{"203.0.113.0/24", "2001:db8::/32"}}))
	public, stop, err := r.s.Public()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	for _, x := range []struct {
		client string
		tlv    int
		ok     bool
	}{{"203.0.113.9", 0, true}, {"2001:db8::7", 0, true}, {"203.0.113.9", 9000, true}, {"198.51.100.1", 0, false}} {
		c := dial(t, public)
		c.send(proxyHeader(x.client, x.tlv) + encode("AUTH", r.pass))
		got := c.reply()
		if x.ok && got != "+OK" {
			t.Errorf("%s: %s", x.client, got)
		}
		if !x.ok {
			compattest.Has(t, x.client, got, "-WRONGPASS the address 198.51.100.1 is not allowed", "allowed addresses")
			continue
		}
		compattest.Has(t, "the client's address", c.do("CLIENT", "INFO"), "addr="+x.client)
	}
	for what, in := range map[string]string{
		"no header":       encode("AUTH", "default", r.pass),
		"version 1":       "PROXY TCP4 203.0.113.9 10.0.0.1 1 2\r\n" + encode("PING"),
		"a unix address":  netx.ProxySignature + "\x21\x31\x00\x04abcd" + encode("PING"),
		"a short address": netx.ProxySignature + "\x21\x11\x00\x02ab" + encode("PING"),
		"another version": netx.ProxySignature + "\x11\x11\x00\x00" + encode("PING"),
	} {
		c := dial(t, public)
		c.send(in)
		if last, _ := c.closed(); last != "" {
			t.Errorf("%s: answered %q", what, last)
		}
	}
	local := dial(t, public) // the router's own check
	local.send(netx.ProxySignature + "\x20\x00\x00\x00" + encode("PING"))
	if got := local.reply(); got != "+PONG" {
		t.Error(got)
	}

	r.Set(SetMaxPendingAddress.Key, 1) // one address never takes every place
	var last string
	for range 2 {
		s := dial(t, public)
		s.send(proxyHeader("2001:db8::7", 0) + encode("PING"))
		last = s.reply()
	}
	compattest.Has(t, "a second stranger of one address", last, "-ERR max number of clients reached", "kv.compat.max_pending_per_address")
	r.Set(SetMaxPendingAddress.Key, 50)

	c := dial(t, public)
	c.send(proxyHeader("203.0.113.9", 0) + encode("AUTH", r.pass))
	c.reply()
	inside := r.in()
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", compattest.On(map[string]any{"public": true, "addresses": []string{"198.51.100.1"}}))})
	ends(t, "an address no longer allowed", c, "203.0.113.9 is not allowed")
	c = dial(t, public)
	c.send(proxyHeader("198.51.100.1", 0) + encode("AUTH", r.pass))
	c.reply()
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	ends(t, "no longer public", c, "only reachable inside its environment")
	inside.want("+PONG", "PING")
}

// TestNothingLeaks: clients and subscribers that vanish leave no goroutine, count or watch behind.
func TestNothingLeaks(t *testing.T) {
	r := newRig(t, nil)
	r.in().want("+OK", "SET", "a", "1")
	r.Set(kvs.SetWatchMax.Key, 20)
	before := runtime.NumGoroutine()
	for range 3 {
		var open []*raw
		for i := range 40 {
			c := r.in()
			if i%2 == 0 {
				c.want(`*["psubscribe" "__key*" :1]`, "PSUBSCRIBE", "__key*") // the 21st would fail if a slot leaked
			}
			open = append(open, c)
		}
		for _, c := range open {
			_ = c.Close()
		}
		r.Until("the connections and goroutines to be gone", func() bool { return r.clients() == 1 && runtime.NumGoroutine() <= before })
	}
}
