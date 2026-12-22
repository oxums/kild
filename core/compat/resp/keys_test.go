package resp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// oddKeys are what makes a key hard to store or to list.
var oddKeys = []string{
	"plain", "ünï", "\x00", "a\x00b", "\xff", "\xfe\xff", "a\xc3", "\xc3(", "\xed\xa0\x80", "\xf4\x90\x80\x80", // broken UTF-8, surrogates, past the last code point
	"\U0010ff80", "\U0010ffff", "x\U0010ff80\xff", "\xf4\x8f\xbe", "\xf4\x8f\xbe\x80\x80", "\U0010ff7f", // the escape range itself, and around it
	"/", "/a", "a//b", "../../etc/passwd", ".", "..", "a/./b", "C:\\x", "%2F", "a b", " ", "\r\n", "*", "a[b]?", "\\", "{}", "\x7f", "\ufeffbom", "\ufffd",
}

// glob escapes a key so a pattern matches only it.
func glob(k string) string {
	var b strings.Builder
	for i := range len(k) {
		if strings.IndexByte(`*?[]^-\`, k[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(k[i])
	}
	return b.String()
}

// TestBinaryKeys is case 3.
func TestBinaryKeys(t *testing.T) {
	r := newRig(t, nil)
	db := r.client(3)
	sub := db.PSubscribe(r.Ctx, "__keyevent@0__:set")
	defer func() { _ = sub.Close() }()
	if _, err := sub.Receive(r.Ctx); err != nil {
		t.Fatal(err)
	}
	events := sub.Channel()
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	for i, k := range oddKeys {
		v := fmt.Sprint(i) + string(all)
		if err := db.Set(r.Ctx, k, v, 0).Err(); err != nil {
			t.Errorf("SET %q: %v", k, err)
			continue
		}
		if m := <-events; m.Payload != k {
			t.Errorf("the event of %q names %q", k, m.Payload)
		}
		if got := db.Get(r.Ctx, k).Val(); got != v {
			t.Errorf("GET %q: %q", k, got)
		}
		if got := db.Keys(r.Ctx, glob(k)).Val(); !slices.Equal(got, []string{k}) {
			t.Errorf("KEYS %q: %q", glob(k), got)
		}
	}
	for i, k := range oddKeys { // no two keys share a place
		if got := db.Get(r.Ctx, k).Val(); got != fmt.Sprint(i)+string(all) {
			t.Errorf("%q was overwritten", k)
		}
	}
	var listed []string
	for cursor := uint64(0); ; {
		keys, next, err := db.Scan(r.Ctx, cursor, "", 7).Result()
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, keys...)
		if cursor = next; cursor == 0 {
			break
		}
	}
	want := slices.Clone(oddKeys)
	slices.Sort(want)
	slices.Sort(listed)
	if !slices.Equal(listed, want) {
		t.Errorf("SCAN lists %q, want %q", listed, want)
	}
	if n := db.Del(r.Ctx, oddKeys...).Val(); n != int64(len(oddKeys)) {
		t.Errorf("DEL removed %d of %d", n, len(oddKeys))
	}
}

func FuzzStoreKey(f *testing.F) {
	for _, k := range oddKeys {
		f.Add([]byte(k), []byte("a\xff"))
	}
	f.Fuzz(func(t *testing.T, a, b []byte) {
		s := storeKey(a)
		if !utf8.ValidString(s) {
			t.Fatalf("%q is stored as %q, not UTF-8", a, s)
		}
		if got := redisKey(s); !bytes.Equal(got, a) {
			t.Fatalf("%q came back as %q", a, got)
		}
		if storeKey(b) == s && !bytes.Equal(a, b) {
			t.Fatalf("%q and %q share the place %q", a, b, s)
		}
		// Whatever a pattern matches starts with the prefix listed for it.
		if p := listPrefix(b); globMatch(b, a) && !strings.HasPrefix(s, p) {
			t.Fatalf("pattern %q matches %q, but its prefix %q does not start %q", b, a, p, s)
		}
		if p := listPrefix([]byte(glob(string(a)) + "*")); !strings.HasPrefix(s, p) || !globMatch([]byte(glob(string(a))+"*"), append(slices.Clone(a), b...)) {
			t.Fatalf("%q* does not find %q", a, a)
		}
	})
}

// slowGlob is Redis 7.2's stringmatchlen (util.c) line by line, for short inputs.
func slowGlob(p, s []byte) bool {
	for len(p) > 0 && len(s) > 0 {
		switch p[0] {
		case '*':
			for len(p) > 1 && p[1] == '*' {
				p = p[1:]
			}
			if len(p) == 1 {
				return true
			}
			for ; len(s) > 0; s = s[1:] {
				if slowGlob(p[1:], s) {
					return true
				}
			}
			return false
		case '?':
			s = s[1:]
		case '[':
			p = p[1:]
			not := len(p) > 0 && p[0] == '^'
			if not {
				p = p[1:]
			}
			match := false
			for {
				if len(p) >= 2 && p[0] == '\\' {
					p = p[1:]
					match = match || p[0] == s[0]
				} else if len(p) == 0 {
					break
				} else if p[0] == ']' {
					break
				} else if len(p) >= 3 && p[1] == '-' {
					lo, hi := min(p[0], p[2]), max(p[0], p[2])
					p = p[2:]
					match = match || s[0] >= lo && s[0] <= hi
				} else {
					match = match || p[0] == s[0]
				}
				p = p[1:]
			}
			if match == not {
				return false
			}
			s = s[1:]
		default:
			if p[0] == '\\' && len(p) >= 2 {
				p = p[1:]
			}
			if p[0] != s[0] {
				return false
			}
			s = s[1:]
		}
		if len(p) > 0 {
			p = p[1:]
		}
		if len(s) == 0 {
			for len(p) > 0 && p[0] == '*' {
				p = p[1:]
			}
			break
		}
	}
	return len(p) == 0 && len(s) == 0
}

func FuzzGlobMatch(f *testing.F) {
	for _, x := range [][2]string{{"*", ""}, {"", ""}, {"h?llo", "hello"}, {"h[^e]llo", "hallo"}, {"h[a-c]llo", "hbllo"}, {"[z-a]", "m"}, {"a*b*c", "aXbXc"}, {"\\*", "*"}, {"[", "a"}, {"[a", "a"}, {"[^", "a"}, {"\\", "\\"}, {"[]a]", "]"}, {"a**", "a"}, {"[a-]", "-"}, {"[\\]]", "]"}} {
		f.Add([]byte(x[0]), []byte(x[1]))
	}
	f.Fuzz(func(t *testing.T, p, s []byte) {
		if len(p) > 12 || len(s) > 12 || len(s) == 0 { // Redis says * does not match an empty string; no key or channel is one
			globMatch(p, s) // must end
			return
		}
		if got, want := globMatch(p, s), slowGlob(p, s); got != want {
			t.Fatalf("pattern %q on %q: %v, Redis says %v", p, s, got, want)
		}
	})
}

// TestGlobIsFast: the pattern that takes a backtracking matcher longer than the test.
func TestGlobIsFast(t *testing.T) {
	if globMatch([]byte(strings.Repeat("a*", 1000)+"b"), bytes.Repeat([]byte("a"), 10_000)) {
		t.Error("matched")
	}
}

func FuzzReader(f *testing.F) {
	for _, s := range []string{encode("SET", "a", "b"), "PING\r\n", "*2\r\n$3\r\nGET\r\n$100\r\n" + strings.Repeat("x", 100) + "\r\nPING\r\n", "*1\r\n$-1\r\n", "SET \"a\\x41\" 'b'\r\n", "*0\r\n", "\r\n", "*3\r\n$1\r\na\r\n$1\r\nb\r\nc"} {
		f.Add([]byte(s), true)
		f.Add([]byte(s), false)
	}
	f.Fuzz(func(t *testing.T, in []byte, strict bool) {
		l := limits{args: 4, bulk: 64, command: 512, strict: strict}
		r := reader{Reader: bufio.NewReaderSize(bytes.NewReader(in), 128)}
		for {
			args, err := r.command(l)
			var big *errTooBig
			if errors.As(err, &big) {
				if strict {
					t.Fatalf("%q: a stranger's connection goes on past a limit", in)
				}
				continue
			}
			if err != nil {
				var proto errProto
				if !errors.As(err, &proto) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("%q: %v", in, err)
				}
				return
			}
			total := 0
			for _, a := range args {
				if total += len(a); len(a) > l.bulk {
					t.Fatalf("%q: an argument of %d bytes got through", in, len(a))
				}
			}
			if total > l.command {
				t.Fatalf("%q: a command of %d bytes got through", in, total)
			}
			if len(args) > 0 { // written again it reads the same
				var s []string
				for _, a := range args {
					s = append(s, string(a))
				}
				again := reader{Reader: bufio.NewReader(strings.NewReader(encode(s...)))}
				back, err := again.command(limits{bulk: 1 << 20, command: 1 << 20})
				if err != nil || !slices.EqualFunc(args, back, bytes.Equal) {
					t.Fatalf("%q came back as %q, %v", args, back, err)
				}
			}
		}
	})
}
