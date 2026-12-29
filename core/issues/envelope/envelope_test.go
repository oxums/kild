package envelope

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

var lim = Limits{Exceptions: 10, Frames: 100, Breadcrumbs: 30, Tags: 20}

// recorded is a request as an SDK sent it (testdata/record).
func recorded(t *testing.T, name string) (*http.Request, []byte) {
	t.Helper()
	head, err := os.ReadFile(filepath.Join("testdata", "recorded", name+".http"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join("testdata", "recorded", name+".body"))
	if err != nil {
		t.Fatal(err)
	}
	line, rest, _ := strings.Cut(strings.ReplaceAll(string(head), "\r\n", "\n"), "\n")
	r, err := http.NewRequest(http.MethodPost, "http://kild"+strings.TrimPrefix(line, "POST "), nil)
	if err != nil {
		t.Fatal(err)
	}
	for sc := bufio.NewScanner(strings.NewReader(rest)); sc.Scan(); {
		if k, v, ok := strings.Cut(sc.Text(), ":"); ok {
			r.Header.Set(k, strings.TrimSpace(v))
		}
	}
	return r, body
}

func open(t *testing.T, enc string, body []byte) ([]byte, error) {
	t.Helper()
	r, done, err := Unpack(enc, bytes.NewReader(body), 10<<20)
	if err != nil {
		return nil, err
	}
	defer done()
	return io.ReadAll(r)
}

// TestRecordedEnvelopes reads what the current releases of the SDKs send.
func TestRecordedEnvelopes(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		file, platform, typ, value, fn string
		line                           int
		inner                          string // of the innermost error, when there are several
	}{
		{"browser-1", "javascript", "TypeError", "Cannot read properties of undefined (reading 'amount')", "document.title.String.name", 1, ""},
		{"node-2", "node", "TypeError", "Cannot read properties of undefined (reading 'name')", "findUser", 4, ""},
		{"python-1", "python", "ValueError", "cart 7 has no total", "price", 11, "KeyError"},
		{"python-br-1", "python", "ValueError", "cart 7 has no total", "price", 11, "KeyError"},
		{"go-1", "go", "*fmt.wrapError", "cart 7: cart has no total", "main", 22, "*errors.errorString"},
		{"go-2", "go", "runtime.errorString", "runtime error: invalid memory address or nil pointer dereference", "crash", 15, ""},
		{"php-1", "php", "RuntimeException", "cart 7 has no total", "Cart::total", 6, "LogicException"},
		{"ruby-1", "ruby", "NoMethodError", "undefined method `sum' for nil (NoMethodError)\n\n    prices.sum\n          ^^^^", "total", 6, ""},
		{"java-1", "java", "IllegalStateException", "cart 7 has no total", "total", 10, "NumberFormatException"},
	} {
		t.Run(c.file, func(t *testing.T) {
			r, body := recorded(t, c.file)
			if k := Key(r); k != key {
				t.Fatalf("its key: %q", k)
			}
			b, err := open(t, r.Header.Get("Content-Encoding"), body)
			if err != nil {
				t.Fatal(err)
			}
			env, err := Read(b, 1<<20)
			if err != nil || env.Event == nil || Clock(env.SentAt).IsZero() {
				t.Fatalf("%+v %v", env, err)
			}
			e, err := Parse(env.Event, lim)
			if err != nil {
				t.Fatal(err)
			}
			last := e.Exceptions[len(e.Exceptions)-1]
			f := last.Frames[len(last.Frames)-1]
			if string(e.Platform) != c.platform || string(last.Type) != c.typ || string(last.Value) != c.value || string(f.Function) != c.fn || int(f.Line) != c.line || e.Time.IsZero() || max(len(e.ID), len(env.ID)) != 32 || e.SDK.Version == "" {
				t.Fatalf("%+v", e)
			}
			if c.inner != "" && string(e.Exceptions[0].Type) != c.inner {
				t.Fatalf("the innermost one is not first: %+v", e.Exceptions)
			}
			if c.file == "browser-1" && (len(e.Breadcrumbs) != 3 || e.Breadcrumbs[1].Category != "ui.click" || e.Breadcrumbs[0].Data["method"] != "GET" || !strings.Contains(e.UserAgent, "Chrome")) {
				t.Fatalf("what happened before: %+v", e)
			}
		})
	}
	r, body := recorded(t, "node-1") // a session, which is no error
	if env, err := Read(body, 1<<20); err != nil || env.Event != nil || env.Others != 1 || r.Header.Get("Content-Length") != "" {
		t.Fatalf("%+v %v", env, err)
	}
}

func packed(t *testing.T, enc string, n int) []byte {
	t.Helper()
	var b bytes.Buffer
	var w io.WriteCloser
	switch enc {
	case "gzip":
		w = gzip.NewWriter(&b)
	case "deflate":
		w = zlib.NewWriter(&b)
	case "br":
		w = brotli.NewWriterLevel(&b, 3)
	case "zstd":
		w, _ = zstd.NewWriter(&b)
	}
	zero := make([]byte, 1<<20)
	for range n >> 20 {
		if _, err := w.Write(zero); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestUnpackLimit: a few kilobytes that unpack to 200 MB cost no memory (Bugsink's CVE-2025-64508).
func TestUnpackLimit(t *testing.T) {
	for _, enc := range []string{"gzip", "deflate", "br", "zstd"} {
		bomb := packed(t, enc, 40<<20) // four times the limit; packing it is what takes the time
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		r, done, err := Unpack(enc, bytes.NewReader(bomb), 10<<20)
		if err != nil {
			t.Fatal(enc, err)
		}
		n, err := io.Copy(io.Discard, r)
		done()
		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrTooLarge) || n > 10<<20+1 {
			t.Fatalf("%s: %d bytes, %v", enc, n, err)
		}
		if took := after.TotalAlloc - before.TotalAlloc; took > 64<<20 {
			t.Fatalf("%s took %d MB for a bomb of %d bytes", enc, took>>20, len(bomb))
		}
	}
	if b, err := open(t, "", make([]byte, 10<<20)); err != nil || len(b) != 10<<20 {
		t.Fatalf("exactly the limit: %d %v", len(b), err)
	}
	if _, err := open(t, "", make([]byte, 10<<20+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("one more: %v", err)
	}
	if _, err := open(t, "br;q=1", nil); !errors.Is(err, ErrEncoding) {
		t.Fatalf("an encoding nobody knows: %v", err)
	}
	for _, enc := range []string{"gzip", "deflate", "br", "zstd"} {
		if _, err := open(t, enc, []byte("this is not packed at all")); err == nil {
			t.Fatalf("%s: garbage was read", enc)
		}
	}
}

func TestEnvelopeFraming(t *testing.T) {
	const ev = `{"message":"x"}`
	for _, c := range []struct {
		name, body, event string
		others            int
		bad               error
	}{
		{"with length", "{}\n{\"type\":\"event\",\"length\":15}\n" + ev + "\n", ev, 0, nil},
		{"with length, no last newline", "{}\n{\"type\":\"event\",\"length\":15}\n" + ev, ev, 0, nil},
		{"without length", "{}\n{\"type\":\"event\"}\n" + ev, ev, 0, nil},
		{"newlines in an item with length", "{}\n{\"type\":\"attachment\",\"length\":5}\na\n\nbc\n{\"type\":\"event\"}\n" + ev + "\n", ev, 1, nil},
		{"empty items", "{}\n{\"type\":\"session\",\"length\":0}\n\n{\"type\":\"event\"}\n" + ev, ev, 1, nil},
		{"an item that ends with the envelope", "{}\n{\"type\":\"session\"}", "", 1, nil},
		{"only a header", "{\"event_id\":\"9ec79c33ec9942ab8353589fcb2e04dc\"}\n", "", 0, nil},
		{"a second event", "{}\n{\"type\":\"event\"}\n" + ev + "\n{\"type\":\"event\"}\n{\"message\":\"y\"}\n", ev, 1, nil},
		{"longer than its length", "{}\n{\"type\":\"event\",\"length\":3}\n" + ev, "", 0, ErrBroken},
		{"shorter than its length", "{}\n{\"type\":\"event\",\"length\":999}\n" + ev, "", 0, ErrBroken},
		{"negative length", "{}\n{\"type\":\"event\",\"length\":-1}\n" + ev, "", 0, ErrBroken},
		{"huge length", "{}\n{\"type\":\"event\",\"length\":9223372036854775807}\n" + ev, "", 0, ErrBroken},
		{"no envelope", "hello", "", 0, ErrBroken},
		{"nothing", "", "", 0, ErrBroken},
		{"an item that is no object", "{}\n[1]\n", "", 0, ErrBroken},
	} {
		env, err := Read([]byte(c.body), 1000)
		if !errors.Is(err, c.bad) || (c.bad == nil) != (err == nil) {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err == nil && (string(env.Event) != c.event || env.Others != c.others) {
			t.Fatalf("%s: %q, %d others", c.name, env.Event, env.Others)
		}
	}
	if _, err := Read([]byte("{}\n{\"type\":\"event\"}\n{\"message\":\""+strings.Repeat("x", 2000)+"\"}"), 1000); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("an event over the limit: %v", err)
	}
}

// TestOddEvents: a field of another type than documented costs that field, not the event.
func TestOddEvents(t *testing.T) {
	e, err := Parse([]byte(`{"level":7,"tags":[["a","b"],["c"],5,{"x":1}],"exception":[{"type":"E","value":{"a":1},"stacktrace":{"frames":[{"lineno":"12","colno":-4,"function":["x"]},7,null]}},"no"],
		"breadcrumbs":{"values":[{"message":"one"},[],{"message":"two","data":"text","timestamp":"2026-12-20T10:00:00"}]},"request":"no","contexts":[1],"message":{"formatted":"","message":"m"},"fingerprint":"no","timestamp":"soon"}`), Limits{5, 5, 1, 5})
	if err != nil {
		t.Fatal(err)
	}
	if e.Level != "7" || len(e.Tags) != 1 || e.Exceptions[0].Type != "E" || e.Exceptions[0].Frames[0].Line != 12 || e.Exceptions[0].Frames[0].Column != 0 || len(e.Breadcrumbs) != 1 || e.Breadcrumbs[0].Message != "two" ||
		e.Breadcrumbs[0].Time.Hour() != 10 || e.Message != "m" || !e.Time.IsZero() || e.Fingerprint != nil {
		t.Fatalf("%+v", e)
	}
	for _, bad := range []string{``, `[]`, `"x"`, `{"a":`, `null`} {
		if _, err := Parse([]byte(bad), lim); !errors.Is(err, ErrBroken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// A list of a million entries: the newest few are kept, and nothing else.
	many := `{"breadcrumbs":[` + strings.Repeat(`{"message":"m"},`, 200_000) + `{"message":"last"}]}`
	if e, err = Parse([]byte(many), lim); err != nil || len(e.Breadcrumbs) != lim.Breadcrumbs || e.Breadcrumbs[lim.Breadcrumbs-1].Message != "last" {
		t.Fatalf("%d %v", len(e.Breadcrumbs), err)
	}
}

func FuzzRead(f *testing.F) {
	f.Add([]byte("{}\n{\"type\":\"event\",\"length\":2}\n{}\n"))
	f.Add([]byte("{}\n{\"type\":\"event\"}\n{\"exception\":{\"values\":[{\"stacktrace\":{\"frames\":[{}]}}]}}"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if env, err := Read(b, 1<<16); err == nil && env.Event != nil {
			_, _ = Parse(env.Event, lim)
		}
	})
}
