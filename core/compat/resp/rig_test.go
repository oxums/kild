package resp

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
)

const id = "res_kv"

type rig struct {
	*compattest.Rig
	s    *Server
	env  string
	addr string
	pass string

	mu    sync.Mutex
	allow func(key string) time.Duration
}

// newRig is a running front with the store "cache"; more goes into its config.
func newRig(t testing.TB, cfg map[string]any) *rig {
	t.Helper()
	r := &rig{Rig: compattest.New(t)}
	r.s = New(r.Compat, r.KV, r.Cfg, slog.New(slog.DiscardHandler), "test", func(key, _ string) (time.Duration, int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.allow == nil {
			return 0, 0
		}
		return r.allow(key), 0
	})
	r.Serve[domain.KindKV] = r.s.ServePrivate
	r.Start()
	if cfg == nil {
		cfg = compattest.On(nil)
	}
	r.env = r.Env("production", map[string]*domain.Resource{id: compattest.Res(domain.KindKV, "cache", cfg)})
	r.addr, r.pass = r.Addr(r.env, domain.KindKV), r.StoredKey(id).Plain()
	return r
}

// client is go-redis with no retries, so an error shows, and time enough for a slow disk.
func (r *rig) client(proto int) *redis.Client {
	c := redis.NewClient(&redis.Options{Addr: r.addr, Password: r.pass, Protocol: proto, MaxRetries: -1, ReadTimeout: 30 * time.Second})
	r.T.Cleanup(func() { _ = c.Close() })
	return c
}

// raw is a connection the test drives byte by byte.
type raw struct {
	t testing.TB
	net.Conn
	r *bufio.Reader
}

func dial(t testing.TB, addr string) *raw {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return &raw{t, c, bufio.NewReader(c)}
}

// in is a connection signed in with the store's key.
func (r *rig) in() *raw {
	r.T.Helper()
	c := dial(r.T, r.addr)
	c.want("+OK", "AUTH", r.pass)
	return c
}

func encode(args ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return b.String()
}

func (c *raw) send(s string) {
	c.t.Helper()
	if _, err := io.WriteString(c, s); err != nil {
		c.t.Fatal(err)
	}
}

// do sends a command and returns its answer as text: +OK, -ERR why, :1,
// "bulk", nil, *[a b], %[k v] and >[push].
func (c *raw) do(args ...string) string {
	c.t.Helper()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second)) // per command: a test may take longer in all
	c.send(encode(args...))
	return c.reply()
}

func (c *raw) want(want string, args ...string) {
	c.t.Helper()
	if got := c.do(args...); got != want && (args[0] != "TTL" || !secondsLess(got, want)) {
		c.t.Errorf("%s: %s, want %s", strings.Join(args, " "), got, want)
	}
}

func (c *raw) reply() string {
	c.t.Helper()
	s, err := c.read()
	if err != nil {
		c.t.Fatalf("reading an answer: %v", err)
	}
	return s
}

func (c *raw) read() (string, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	line = strings.TrimSuffix(line, "\r\n")
	switch line[0] {
	case '$':
		n, _ := strconv.Atoi(line[1:])
		if n < 0 {
			return "nil", nil
		}
		b := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, b); err != nil {
			return "", err
		}
		return strconv.Quote(string(b[:n])), nil
	case '_':
		return "nil", nil
	case '*', '>', '%', '~':
		n, _ := strconv.Atoi(line[1:])
		if n < 0 {
			return "nil", nil
		}
		if line[0] == '%' {
			n *= 2
		}
		parts := make([]string, n)
		for i := range parts {
			if parts[i], err = c.read(); err != nil {
				return "", err
			}
		}
		return line[:1] + "[" + strings.Join(parts, " ") + "]", nil
	}
	return line, nil
}

// closed reads to the end of the connection and returns the last answer
// before it and how long that took.
func (c *raw) closed() (last string, took time.Duration) {
	c.t.Helper()
	start := time.Now()
	for {
		s, err := c.read()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				c.t.Fatalf("the connection stayed open (last answer %q)", last)
			}
			return last, time.Since(start)
		}
		last = s
	}
}

// refused is how often an unsupported command was tried.
func (r *rig) refused(name string) int64 {
	_, _, list := r.Compat.Traffic(id)
	for _, x := range list {
		if x.Name == name {
			return x.Count
		}
	}
	return 0
}

func (r *rig) clients() int { _, n, _ := r.Compat.Traffic(id); return n }
