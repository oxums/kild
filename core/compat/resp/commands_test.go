package resp

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
)

// step is one command. want is the answer where Kild and miniredis differ,
// and why says what is right.
type step struct {
	args      string // split at spaces; ~ is an empty argument, _ a space
	want, why string
}

var script = []step{
	{args: "PING"}, {args: "PING hi"}, {args: "ping"}, {args: "ECHO hi"}, {args: "SELECT 0"},
	{args: "ECHO"}, {args: "GET"}, {args: "GET a b"},

	{args: "GET a"}, {args: "SET a 1"}, {args: "GET a"}, {args: "SET a ~"}, {args: "GET a"}, {args: "STRLEN a"}, {args: "STRLEN none"},
	{args: "SET a v1 NX"}, {args: "SET n v1 NX"}, {args: "SET none v XX"}, {args: "SET a v2 XX"}, {args: "SET a v3 GET"}, {args: "SET new v GET"},
	{args: "SET a v4 XX GET"}, {args: "SET none v XX GET"},
	{args: "SET a v5 NX GET"}, {args: "GET a"},
	{args: "SET a v NX XX", want: "-ERR syntax error", why: "Redis 7.2 t_string.c parseExtendedStringArgumentsOrReply"}, {args: "SET a v EX", want: "-ERR syntax error", why: "Redis 7.2 t_string.c parseExtendedStringArgumentsOrReply"}, {args: "SET a v BOGUS"}, {args: "SET a v EX 10 PX 10"}, {args: "SET a v EX 10 KEEPTTL", want: "-ERR syntax error", why: "Redis 7.2 t_string.c parseExtendedStringArgumentsOrReply"},
	{args: "SET a v EX x"}, {args: "SET a v EX 0", want: "-ERR invalid expire time in 'set' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"}, {args: "SET a v EX -1", want: "-ERR invalid expire time in 'set' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"}, {args: "SET a v PX 0", want: "-ERR invalid expire time in 'set' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"},
	{args: "SET a v EX 100"}, {args: "TTL a"}, {args: "SET a w KEEPTTL"}, {args: "TTL a"}, {args: "SET a w"}, {args: "TTL a"},
	{args: "SET a v PX 100000"}, {args: "TTL a"},
	{args: "SET a v EXAT 4102444800"}, {args: "EXPIRETIME a"}, {args: "PEXPIRETIME a"}, {args: "SET a v PXAT 4102444800000"}, {args: "PEXPIRETIME a"},
	{args: "SETNX a x"}, {args: "SETNX b x"}, {args: "SETEX b 100 y"}, {args: "TTL b"}, {args: "PSETEX b 100000 z"}, {args: "TTL b"}, {args: "GET b"},
	{args: "SETEX b 0 y", want: "-ERR invalid expire time in 'setex' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"}, {args: "SETEX b x y"}, {args: "PSETEX b -5 y", want: "-ERR invalid expire time in 'psetex' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"}, {args: "SETEX b 1"},
	{args: "GETSET b 1"}, {args: "TTL b"}, {args: "GETSET none1 1"}, {args: "GETDEL none1"}, {args: "GETDEL none1"},
	{args: "GETEX b"}, {args: "GETEX b EX 100"}, {args: "TTL b"}, {args: "GETEX b PERSIST"}, {args: "TTL b"}, {args: "GETEX none"}, {args: "GETEX b PX 100000"}, {args: "TTL b"},
	{args: "GETEX b EXAT 4102444800"}, {args: "EXPIRETIME b"}, {args: "GETEX b PXAT 4102444800000"}, {args: "PEXPIRETIME b"}, {args: "GETEX b BOGUS"}, {args: "GETEX b EX"}, {args: "GETEX b EX x"}, {args: "GETEX b EX 0", want: "-ERR invalid expire time in 'getex' command", why: "miniredis leaves out the quotes; Redis 7.2 expire.c, t_string.c"},
	{args: "MSET k1 v1 k2 v2 k1 v3"}, {args: "MGET k1 k2 none k1"}, {args: "MSET k1"}, {args: "MSET k1 v k2", want: "-ERR wrong number of arguments for 'mset' command", why: "miniredis words it differently; Redis 7.2 server.c addReplyErrorArity"},
	{args: "MSETNX k1 x k3 x"}, {args: "GET k3"}, {args: "MSETNX k3 x k4 y"}, {args: "MGET k3 k4"},
	{args: "APPEND app hello"}, {args: "APPEND app _world"}, {args: "GET app"},

	{args: "INCR c"}, {args: "INCRBY c 41"}, {args: "DECR c"}, {args: "DECRBY c 11"}, {args: "GET c"}, {args: "DECRBY c -5"}, {args: "INCRBY c x"}, {args: "INCRBY c 1.5"},
	{args: "INCR a"}, {args: "SET f 1.5"}, {args: "INCR f"}, {args: "INCRBYFLOAT f 0.1"}, {args: "INCRBYFLOAT f -1.6"}, {args: "INCRBYFLOAT f 5.0e3"}, {args: "INCRBYFLOAT f x"}, {args: "INCRBYFLOAT a 1"},
	{args: "SET f 10.50"}, {args: "INCRBYFLOAT f 0.1"}, {args: "SET f 3.0e3"}, {args: "INCRBYFLOAT f 200"},
	{args: "SET max 9223372036854775807"}, {args: "INCR max"}, {args: "GET max"}, {args: "SET min -9223372036854775808"}, {args: "DECR min"}, {args: "DECRBY c -9223372036854775808", want: "-ERR decrement would overflow", why: "miniredis wraps around; Redis 7.2 t_string.c decrbyCommand"},
	{args: "SET sp _1"}, {args: "INCR sp"},

	{args: "EXISTS a b none a"}, {args: "DEL none"}, {args: "DEL k1 k2 k1 none"}, {args: "UNLINK k3 k4"}, {args: "EXISTS k1"},
	{args: "SET e 1"}, {args: "TTL e"}, {args: "PTTL e"}, {args: "EXPIRETIME e"}, {args: "PEXPIRETIME e"}, {args: "TTL none"}, {args: "PTTL none"}, {args: "EXPIRETIME none"},
	{args: "EXPIRE e 100 XX"}, {args: "EXPIRE e 100 GT"}, {args: "EXPIRE e 100 NX"}, {args: "EXPIRE e 50 NX"}, {args: "EXPIRE e 50 GT"}, {args: "EXPIRE e 200 GT"}, {args: "EXPIRE e 300 LT"}, {args: "EXPIRE e 100 LT"}, {args: "TTL e"},
	{args: "EXPIRE e 100 NX XX"}, {args: "EXPIRE e 100 GT LT"}, {args: "EXPIRE e 100 BOGUS"}, {args: "EXPIRE e x"}, {args: "EXPIRE none 100"},
	{args: "PERSIST e"}, {args: "PERSIST e"}, {args: "PERSIST none"}, {args: "EXPIRE e 100 LT"}, {args: "TTL e"}, {args: "PEXPIRE e 200000"}, {args: "TTL e"},
	{args: "EXPIREAT e 4102444800"}, {args: "EXPIRETIME e"}, {args: "PEXPIREAT e 4102444801000"}, {args: "PEXPIRETIME e"},
	{args: "EXPIRE e 0"}, {args: "EXISTS e"}, {args: "SET e 1"}, {args: "EXPIREAT e 1"}, {args: "GET e"}, {args: "SET e 1"}, {args: "PEXPIRE e -1"}, {args: "GET e"},
	{args: "TYPE a"}, {args: "TYPE none"},
	{args: "RENAME a a2"}, {args: "EXISTS a a2"}, {args: "PEXPIRETIME a2"}, {args: "RENAME none x"}, {args: "RENAMENX a2 b"}, {args: "RENAMENX a2 a"}, {args: "RENAMENX none b"}, {args: "RENAME a b"}, {args: "GET b"}, {args: "RENAME b b"},

	{args: "FLUSHALL"}, {args: "DBSIZE"}, {args: "RANDOMKEY"}, {args: "KEYS *"}, {args: "SCAN 0"}, {args: "SET user:1 x"}, {args: "RANDOMKEY"}, {args: "DBSIZE"},
	{args: "KEYS user:*"}, {args: "KEYS u?er:[0-9]"}, {args: "KEYS [^u]*"}, {args: "KEYS user:\\*"}, {args: "KEYS nothing*"},
	{args: "SCAN 0 MATCH user:* COUNT 100"}, {args: "SCAN 0 MATCH x*"}, {args: "SCAN 0 TYPE string"}, {args: "SCAN 0 TYPE list"}, {args: "SCAN 0 COUNT 0"}, {args: "SCAN 0 COUNT x"}, {args: "SCAN 0 MATCH"}, {args: "SCAN x"},
	{args: "FLUSHDB ASYNC"}, {args: "EXISTS user:1"}, {args: "FLUSHDB BOGUS"}, {args: "FLUSHALL SYNC", want: "+OK", why: "miniredis lacks SYNC, which Redis has since 6.2"},
	{args: "CLIENT SETNAME web"}, {args: "CLIENT GETNAME"},
}

func (s step) split() []string {
	out := strings.Fields(s.args)
	for i, a := range out {
		if a == "~" {
			a = ""
		}
		out[i] = strings.ReplaceAll(a, "_", " ")
	}
	return out
}

// TestSameAsRedis runs one script against Kild and miniredis, in both protocol versions.
func TestSameAsRedis(t *testing.T) {
	for _, proto := range []string{"2", "3"} {
		t.Run("RESP"+proto, func(t *testing.T) {
			r := newRig(t, nil)
			r.Set(SetFlush.Key, true)
			m := miniredis.RunT(t)
			m.RequireAuth(r.pass)
			m.SetTime(time.Now()) // it counts EXAT from its own clock
			kild, mini := dial(t, r.addr), dial(t, m.Addr())
			for _, c := range []*raw{kild, mini} {
				if got := c.do("HELLO", proto, "AUTH", "default", r.pass); strings.HasPrefix(got, "-") {
					t.Fatal(got)
				}
			}
			for _, s := range script {
				got, want := kild.do(s.split()...), mini.do(s.split()...)
				if s.why != "" {
					if got == want {
						t.Errorf("%s: miniredis agrees now (%s), drop the exception", s.args, got)
					}
					want = s.want
				}
				if got != want && (s.split()[0] != "TTL" || !secondsLess(got, want)) {
					t.Errorf("%s: %s, want %s", s.args, got, want)
				}
			}
		})
	}
}

// secondsLess allows for miniredis' clock, which stands still while a slow machine takes seconds.
func secondsLess(got, want string) bool {
	g, err1 := strconv.Atoi(strings.TrimPrefix(got, ":"))
	w, err2 := strconv.Atoi(strings.TrimPrefix(want, ":"))
	return err1 == nil && err2 == nil && g > 0 && g < w && w-g <= 10
}

// TestEveryCommandIsTested keeps the script complete when a command is added.
func TestEveryCommandIsTested(t *testing.T) {
	elsewhere := []string{"AUTH", "HELLO", "QUIT", "RESET", "COMMAND", "CONFIG", "INFO", "SUBSCRIBE", "PSUBSCRIBE", "UNSUBSCRIBE", "PUNSUBSCRIBE"}
	for _, c := range Commands() {
		if !slices.Contains(elsewhere, c.Name) && !slices.ContainsFunc(script, func(s step) bool { return strings.EqualFold(s.split()[0], c.Name) }) {
			t.Errorf("%s is not in the script", c.Name)
		}
	}
}

// TestClientCommands: what clients send on their own, and what Kild says about itself.
func TestClientCommands(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	c.want(fmt.Sprint(":", len(Commands())), "COMMAND", "COUNT")
	c.want(`*[*["get" :2 *[+readonly] :1 :1 :1] nil *["mset" :-3 *[+write] :1 :-1 :2]]`, "COMMAND", "INFO", "get", "lpush", "mset")
	c.want(`*["get" *["summary" "Reads a value" "group" "strings"]]`, "COMMAND", "DOCS", "get")
	if got := c.do("COMMAND"); strings.Count(got, "*[") < len(Commands()) {
		t.Errorf("COMMAND: %s", got)
	}
	c.want(`*["notify-keyspace-events" ""]`, "CONFIG", "GET", "notify*")
	c.want("+OK", "CONFIG", "SET", "notify-keyspace-events", "KEA")
	c.want(`*["notify-keyspace-events" "KEA"]`, "CONFIG", "GET", "notify-keyspace-events")
	c.want("*[]", "CONFIG", "GET", "maxmemory")
	compattest.Has(t, "CONFIG SET maxmemory", c.do("CONFIG", "SET", "maxmemory", "1"), "-ERR CONFIG only knows notify-keyspace-events")
	c.want("+OK", "CLIENT", "SETINFO", "LIB-NAME", "test lib")
	c.want("+OK", "CLIENT", "SETNAME", "web-1")
	compattest.Has(t, "CLIENT INFO", c.do("CLIENT", "INFO"), "name=web-1", "lib-name=test_lib", "resp=2", "addr=127.0.0.1")
	c.want("-ERR Client names cannot contain spaces, newlines or special characters.", "CLIENT", "SETNAME", "a b")
	compattest.Has(t, "CLIENT KILL", c.do("CLIENT", "KILL", "x"), "-ERR unknown subcommand 'KILL'")
	c.want("+OK", "SET", "a", "1")
	compattest.Has(t, "INFO", c.do("INFO"), "redis_version:7.2.0", "kild_version:test", "connected_clients:1", "db0:keys=1")
	if got := c.do("INFO", "clients"); strings.Contains(got, "redis_version") || !strings.Contains(got, "maxclients:1000") {
		t.Errorf("INFO clients: %s", got)
	}
	compattest.Has(t, "SELECT 1", c.do("SELECT", "1"), "-ERR DB index is out of range", "/0")
	c.want("+RESET", "RESET")
	c.want("-"+noAuth, "GET", "a")
	c.want("+OK", "AUTH", r.pass)
	c.want("+OK", "QUIT")
	if last, _ := c.closed(); last != "" {
		t.Errorf("after QUIT: %s", last)
	}
	r.Until("the connection count", func() bool { return r.clients() == 0 })
}

// TestUnsupported: unknown commands and transactions say what to do and are counted by name.
func TestUnsupported(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	compattest.Has(t, "LPUSH", c.do("LPUSH", "l", "1"), "-ERR unknown command 'LPUSH'")
	compattest.Has(t, "lpush", c.do("lpush", "l", "1"), "-ERR unknown command 'lpush'")
	for _, n := range []string{"MULTI", "EXEC", "WATCH", "DISCARD"} {
		compattest.Has(t, n, c.do(n), "-ERR transactions (MULTI, EXEC, WATCH, DISCARD) are not supported", "SET key value NX")
	}
	compattest.Has(t, "PUBLISH", c.do("PUBLISH", "a", "b"), "-ERR PUBLISH is not supported", "queue")
	compattest.Has(t, "FLUSHALL", c.do("FLUSHALL"), "-ERR FLUSHALL is turned off", "kv.compat.allow_flush")
	compattest.Has(t, "line breaks", c.do("X\r\n+OK\r\n", "1"), "-ERR unknown command 'X  +OK  '")
	c.want("+PONG", "PING")
	for n, want := range map[string]int64{"LPUSH": 2, "MULTI": 1, "EXEC": 1, "PUBLISH": 1, "FLUSHALL": 0, "PING": 0} {
		if got := r.refused(n); got != want {
			t.Errorf("%s counted %d times, want %d", n, got, want)
		}
	}

	// A client's transaction fails as a whole: nothing of it runs.
	x := r.client(3)
	if _, err := x.TxPipelined(r.Ctx, func(p redis.Pipeliner) error { p.Set(r.Ctx, "tx", "1", 0); return nil }); err == nil {
		t.Error("a transaction should fail")
	}
}

// TestCounters: what depends on the exact number, checked against Redis 7.2
// (t_string.c, util.c), and concurrent writers.
func TestCounters(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	const notInt, over = "-ERR value is not an integer or out of range", "-ERR increment or decrement would overflow"
	for _, x := range []struct{ value, cmd, by, want string }{
		{"9223372036854775806", "INCRBY", "1", ":9223372036854775807"},
		{"9223372036854775807", "INCRBY", "1", over},
		{"-9223372036854775807", "INCRBY", "-2", over},
		{"-1", "INCRBY", "-9223372036854775808", over},
		{"0", "INCRBY", "9223372036854775808", notInt},
		{"0", "INCRBY", "+5", notInt},
		{"0", "INCRBY", "007", notInt},
		{"0", "INCRBY", " 1", notInt},
		{"0", "DECRBY", "-9223372036854775808", "-ERR decrement would overflow"},
		{"9223372036854775808", "INCRBY", "1", notInt},
		{"would pass the 64-bit integer range?", "INCRBY", "1", notInt},
		{"", "INCRBY", "1", notInt},
		{"0.1", "INCRBYFLOAT", "0.2", `"0.3"`},
		{"3.0e3", "INCRBYFLOAT", "200", `"3200"`},
		{"10.50", "INCRBYFLOAT", "0.1", `"10.6"`},
		{"1234567890123456", "INCRBYFLOAT", "1", `"1234567890123457"`},
		{"9007199254740993", "INCRBYFLOAT", "0", `"9007199254740993"`},
		{"-0.5", "INCRBYFLOAT", "0.5", `"0"`},
		{"1", "INCRBYFLOAT", "nan", "-ERR value is not a valid float"},
		{"1", "INCRBYFLOAT", "inf", "-ERR value is not a valid float"},
		{"1", "INCRBYFLOAT", "", "-ERR value is not a valid float"},
		{" 1", "INCRBYFLOAT", "1", "-ERR value is not a valid float"},
		{fmt.Sprint(math.MaxFloat64), "INCRBYFLOAT", fmt.Sprint(math.MaxFloat64), "-ERR increment would produce NaN or Infinity"},
	} {
		c.want("+OK", "SET", "n", x.value)
		if got := c.do(x.cmd, "n", x.by); got != x.want {
			t.Errorf("%q %s %q: %s, want %s", x.value, x.cmd, x.by, got, x.want)
		}
	}
	c.want("+OK", "SET", "n", "1", "EX", "100")
	c.want(":2", "INCR", "n")
	c.want(`"2.5"`, "INCRBYFLOAT", "n", "0.5")
	c.want(":100", "TTL", "n") // a counter keeps its expiry: rate limiters count on it
	c.want(":4", "APPEND", "n", "x")
	c.want(":100", "TTL", "n")

	db := r.client(2)
	r.Set(SetRetries.Key, 1) // writers take turns, so none has to try again
	const writers, each = 8, 40
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				for what, err := range map[string]error{
					"INCR":        db.Incr(r.Ctx, "count").Err(),
					"INCRBYFLOAT": db.IncrByFloat(r.Ctx, "float", 0.5).Err(),
					"APPEND":      db.Append(r.Ctx, "log", fmt.Sprintf("%d.%02d;", w, i)).Err(),
				} {
					if err != nil {
						t.Errorf("%s: %v", what, err)
					}
				}
			}
		})
	}
	wg.Wait()
	c.want(fmt.Sprintf("%q", fmt.Sprint(writers*each)), "GET", "count")
	c.want(fmt.Sprintf("%q", fmt.Sprint(writers*each/2)), "GET", "float")
	log := strings.Split(strings.TrimSuffix(db.Get(r.Ctx, "log").Val(), ";"), ";")
	slices.Sort(log)
	if n := len(slices.Compact(log)); n != writers*each {
		t.Errorf("%d different appends are there, want %d", n, writers*each)
	}
}

// TestAtomicity: MSETNX writes all or nothing, a lock has one holder, and
// GETDEL hands a value to one caller, with many trying at once.
func TestAtomicity(t *testing.T) {
	r := newRig(t, nil)
	db := r.client(3)
	for round := range 10 {
		lock, a, b, once := fmt.Sprint("lock", round), fmt.Sprint("a", round), fmt.Sprint("b", round), fmt.Sprint("once", round)
		if err := db.Set(r.Ctx, once, "x", 0).Err(); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		won := map[string]int{}
		var wg sync.WaitGroup
		for w := range 6 {
			wg.Go(func() {
				l, err1 := db.SetNX(r.Ctx, lock, w, time.Minute).Result()
				// Each writer brings one of two shared keys and one of its own: only one may win.
				m, err2 := db.MSetNX(r.Ctx, a, w, b, w, fmt.Sprint("own", round, w), w).Result()
				g, err3 := db.GetDel(r.Ctx, once).Result()
				if err1 != nil || err2 != nil || err3 != nil && err3 != redis.Nil {
					t.Error(err1, err2, err3)
				}
				mu.Lock()
				defer mu.Unlock()
				for k, ok := range map[string]bool{"lock": l, "msetnx": m, "getdel": g == "x"} {
					if ok {
						won[k]++
					}
				}
			})
		}
		wg.Wait()
		if won["lock"] != 1 || won["msetnx"] != 1 || won["getdel"] != 1 {
			t.Fatalf("winners %v, want one each", won)
		}
		if v := db.MGet(r.Ctx, a, b).Val(); v[0] != v[1] {
			t.Errorf("MSETNX wrote %v: half of two", v)
		}
		if n := len(db.Keys(r.Ctx, fmt.Sprint("own", round, "*")).Val()); n != 1 {
			t.Errorf("%d losers wrote their own key", n-1)
		}
	}
	// MGET sees MSET whole.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				db.MSet(r.Ctx, "x", i, "y", i)
			}
		}
	})
	for range 200 {
		if v := db.MGet(r.Ctx, "x", "y").Val(); v[0] != v[1] {
			t.Errorf("MGET saw half an MSET: %v", v)
			break
		}
	}
	close(stop)
	wg.Wait()
}

// TestExpiry is case 4.
func TestExpiry(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	for ms, want := range map[string]string{"1900": ":2", "1300": ":1", "400": ":0"} { // rounded to the nearest second, as Redis does
		c.want("+OK", "SET", "a", "1", "PX", ms)
		c.want(want, "TTL", "a")
	}
	c.want("+OK", "SET", "a", "1")
	c.want(":1", "PEXPIRE", "a", "1")
	time.Sleep(20 * time.Millisecond)
	c.want("nil", "GET", "a")
	c.want(":0", "EXISTS", "a")
	c.want(":-2", "PTTL", "a")
	c.want(":0", "PERSIST", "a")
	c.want("+OK", "SET", "a", "1", "NX") // free again though no sweep ran

	const big = "9223372036854775807"
	for _, x := range [][]string{
		{"set", "SET", "a", "2", "EX", big}, {"set", "SET", "a", "2", "PX", big}, {"set", "SET", "a", "2", "EXAT", big}, {"set", "SET", "a", "2", "PXAT", "-1"},
		{"setex", "SETEX", "a", big, "2"}, {"psetex", "PSETEX", "a", big, "2"}, {"getex", "GETEX", "a", "EX", big}, {"getex", "GETEX", "a", "PX", "-5"},
		{"expire", "EXPIRE", "a", big}, {"pexpire", "PEXPIRE", "a", big}, {"expireat", "EXPIREAT", "a", big}, {"expire", "EXPIRE", "a", "-" + big},
	} {
		c.want("-ERR invalid expire time in '"+x[0]+"' command", x[1:]...)
	}
	c.want(`"1"`, "GET", "a")
	c.want(":-1", "TTL", "a")
	c.want("-ERR value is not an integer or out of range", "EXPIRE", "a", big+"0")
	c.want(":1", "PEXPIREAT", "a", big)
	c.want(":"+big, "PEXPIRETIME", "a")
	c.want(":1", "EXPIRE", "a", "-1")
	c.want("nil", "GET", "a")

	// A time that has passed: the write counts, the key is gone.
	c.want("+OK", "SET", "a", "1")
	c.want("+OK", "SET", "a", "2", "EXAT", "1")
	c.want("nil", "GET", "a")
	c.want("+OK", "SET", "a", "1")
	c.want(`"1"`, "GETEX", "a", "PXAT", "1")
	c.want("nil", "GET", "a")
}

// TestDefaultExpiry: the store's default expiry is for keys written without one, over every command.
func TestDefaultExpiry(t *testing.T) {
	cfg := compattest.On(nil)
	cfg["defaultTtl"] = 100_000
	r := newRig(t, cfg)
	c := r.in()
	for _, x := range [][]string{{"SET", "a", "1"}, {"MSET", "a", "1"}, {"INCR", "a"}, {"INCRBYFLOAT", "a", "1"}, {"APPEND", "a", "1"}, {"SETNX", "a", "1"}, {"GETSET", "a", "1"}} {
		c.do("DEL", "a")
		c.do(x...)
		c.want(":100", "TTL", "a")
	}
	c.want("+OK", "SET", "a", "1", "EX", "50")
	c.want(":2", "INCR", "a")
	c.want(":50", "TTL", "a")
	c.want(":1", "PERSIST", "a")
	c.want("+OK", "SET", "a", "2", "KEEPTTL")
	c.want(":-1", "TTL", "a")
}

// TestScan is case 5.
func TestScan(t *testing.T) {
	r := newRig(t, nil)
	db := r.client(2)
	const stay = 400
	var pairs []any
	for i := range stay {
		pairs = append(pairs, fmt.Sprintf("stay:%03d", i), i)
	}
	if err := db.MSet(r.Ctx, pairs...).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(r.Ctx)
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				k := fmt.Sprintf("stay:%03d:%d", i%stay, w) // lands between the keys that stay
				db.Set(ctx, k, "x", 0)
				db.Del(ctx, k)
			}
		})
	}
	for range 5 {
		seen, cursor := map[string]bool{}, uint64(0)
		for {
			keys, next, err := db.Scan(r.Ctx, cursor, "stay:*", 37).Result()
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range keys {
				seen[k] = true
			}
			if cursor = next; cursor == 0 {
				break
			}
			if cursor > 1<<53 {
				t.Fatalf("cursor %d is not exact in JavaScript", cursor)
			}
		}
		for i := range stay {
			if k := fmt.Sprintf("stay:%03d", i); !seen[k] {
				t.Errorf("the scan missed %s", k)
			}
		}
	}
	stop()
	wg.Wait()

	c := r.in()
	compattest.Has(t, "unknown cursor", c.do("SCAN", "12345"), "-ERR invalid cursor", "SCAN 0")
	c.want("-ERR invalid cursor", "SCAN", "-1")
	r.Set(SetCursors.Key, 10)
	cursor := func() string { return strings.Split(c.do("SCAN", "0", "COUNT", "5"), `"`)[1] }
	first := cursor()
	if got := c.do("SCAN", first, "COUNT", "5"); strings.HasPrefix(got, "-") {
		t.Fatalf("a fresh cursor: %s", got)
	}
	if a, b := c.do("SCAN", first, "COUNT", "5"), c.do("SCAN", first, "COUNT", "5"); strings.SplitN(a, " ", 2)[1] != strings.SplitN(b, " ", 2)[1] {
		t.Errorf("a cursor used again (a client's retry) lists other keys: %s, %s", a, b)
	}
	for range 10 {
		cursor()
	}
	compattest.Has(t, "a forgotten cursor", c.do("SCAN", first), "-ERR invalid cursor", "kv.compat.scan_cursors")
	if got := c.do("SCAN", "0", "COUNT", "5"); strings.Count(got, "stay:") != 5 {
		t.Errorf("COUNT 5: %s", got)
	}

	r.Set(SetKeysMax.Key, 100)
	compattest.Has(t, "KEYS on a big store", c.do("KEYS", "*"), "-ERR KEYS read", "kv.compat.keys_max", "SCAN")
	c.want(`*["stay:001"]`, "KEYS", "stay:001") // the prefix is read, not the whole store
}

// TestMGetInParts: values that together may pass the memory limit are read in
// parts and answered as one array.
func TestMGetInParts(t *testing.T) {
	r := newRig(t, nil)
	r.Set(SetMaxCommand.Key, 64<<10) // less than one largest value: one key at a time
	c := r.in()
	c.want("+OK", "MSET", "a", "1", "b", "2")
	c.want(`*["1" nil "2" "1"]`, "MGET", "a", "none", "b", "a")
	c.want("+PONG", "PING")
}

// TestCursorsEndWithTheString: a store that is turned off or deleted leaves no
// scan behind, so a cursor from before is refused (edge case 5).
func TestCursorsEndWithTheString(t *testing.T) {
	r := newRig(t, nil)
	c := r.in()
	c.want("+OK", "MSET", "a", "1", "b", "2", "c", "3")
	cursor := strings.Split(c.do("SCAN", "0", "COUNT", "1"), `"`)[1]
	open := func() int { r.s.mu.Lock(); defer r.s.mu.Unlock(); return len(r.s.cursors) }
	if cursor == "0" || open() != 1 {
		t.Fatalf("cursor %s, %d open", cursor, open())
	}
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", nil)})
	r.Until("the scan to be forgotten", func() bool { return open() == 0 })
	r.Apply(r.env, map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", compattest.On(nil))})
	r.Until("the front to be back", func() bool { return r.Listening(r.env, domain.KindKV) != r.addr }) // Listening is the last address, also of a closed listener
	r.addr = r.Listening(r.env, domain.KindKV)
	compattest.Has(t, "a cursor from before", r.in().do("SCAN", cursor), "-ERR invalid cursor")
}
