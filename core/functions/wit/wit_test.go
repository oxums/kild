package wit

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
)

const head = "\x00asm\x0d\x00\x01\x00"

func sect(id byte, body string) string {
	return string([]byte{id, byte(len(body)&0x7f | 0x80), byte(len(body) >> 7)}) + body
}

func entry(name, rest string) string { return "\x00" + string(rune(len(name))) + name + rest }

// The components in the repository, built by wasm-component-ld and wit-component.
func TestRealComponents(t *testing.T) {
	for file, want := range map[string][2][]string{
		"../starter/wasm/starter.wasm":                   {{"wasi:http/types@0.2.12", "wasi:io/streams@0.2.12", "wasi:cli/environment@0.2.12"}, {"wasi:http/incoming-handler@0.2.12"}},
		"../../../tools/f-wasm/tests/guests/probe.wasm":  {{"wasi:config/store@0.2.0-rc.1", "wasi:sockets/tcp@0.2.12", "wasi:http/outgoing-handler@0.2.12"}, {"wasi:http/incoming-handler@0.2.12"}},
		"../../../tools/f-wasm/tests/guests/events.wasm": {nil, {"wasi:http/incoming-handler@0.2.12", "kild:function/schedule@0.1.0", "kild:function/queue@0.1.0"}},
		"../../../tools/f-wasm/tests/guests/wasi03.wasm": {nil, {"wasi:http/handler@0.3.2"}},
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Read(bytes.NewReader(b), 1000)
		if err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		for _, w := range want[0] {
			if !slices.Contains(c.Imports, w) {
				t.Errorf("%s imports %v, want %s among them", file, c.Imports, w)
			}
		}
		if slices.Sort(c.Exports); !slices.Equal(c.Exports, sorted(want[1])) {
			t.Errorf("%s exports %v, want %v", file, c.Exports, want[1])
		}
	}
}

func sorted(s []string) []string { s = slices.Clone(s); slices.Sort(s); return s }

func TestNamesAndKinds(t *testing.T) {
	imports := "\x07" + // seven imports
		entry("a:b/c@1.0.0", "\x05\x00") + // an instance
		entry("t", "\x03\x00\x01") + entry("r", "\x03\x01") + // a type and a resource: nothing is asked for
		"\x02\x09a:b/d@0.2\x01\x01\x03.12" + "\x05\x02" + // a name with a version suffix
		entry("m", "\x00\x11\x00") + entry("v", "\x02\x01\x7f") + entry("f", "\x01\x03")
	exports := "\x02" + entry("run", "\x01\x00\x00") + entry("x", "\x00\x11\x00\x01\x05\x00")
	in := head + sect(0, "\x04name") + sect(10, imports) + sect(4, head+sect(10, "\x01"+entry("inner", "\x01\x00"))) + sect(11, exports) + sect(10, "\x01"+entry("late", "\x01\x00"))
	c, err := Read(strings.NewReader(in), 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a:b/c@1.0.0", "a:b/d@0.2.12", "m", "v", "f", "late"}; !slices.Equal(c.Imports, want) {
		t.Errorf("imports %q, want %q", c.Imports, want)
	}
	if want := []string{"run", "x"}; !slices.Equal(c.Exports, want) {
		t.Errorf("exports %q, want %q", c.Exports, want)
	}
}

func TestHostile(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"empty":                {"", "first 8 bytes"},
		"a core module":        {"\x00asm\x01\x00\x00\x00", "core WebAssembly module"},
		"another version":      {"\x00asm\x0e\x00\x01\x00", "version 13"},
		"size without an end":  {head + "\x01\xff\xff\xff\xff\xff\x01", "32 bits"},
		"size past the end":    {head + "\x01\xff\xff\xff\xff\x0f", "ends after 0"},
		"a huge import list":   {head + "\x0a\xff\xff\xff\xff\x0f", "over the"},
		"a count of 4 billion": {head + sect(10, "\xff\xff\xff\xff\x0f"), "damaged"},
		"a name past the end":  {head + sect(10, "\x01\x00\x7fabc"), "does not fit"},
		"a name too long":      {head + sect(10, "\x01\x00\x80\x08"+strings.Repeat("a", 1024)+"\x01\x00"), "does not fit"},
		"a terminal escape":    {head + sect(10, "\x01"+entry("a\x1b[2J", "\x01\x00")), "printable"},
		"a text direction":     {head + sect(10, "\x01"+"\x00\x04a\u202e"+"\x01\x00"), "printable"},
		"not UTF-8":            {head + sect(10, "\x01\x00\x02\xff\xfe\x01\x00"), "printable"},
		"bytes left over":      {head + sect(10, "\x01"+entry("a", "\x01\x00")+"zz"), "left over"},
		"too many":             {head + sect(10, "\x03"+entry("a", "\x01\x00")+entry("b", "\x01\x00")+entry("c", "\x01\x00")), "more than 2"},
		"an unknown kind":      {head + sect(10, "\x01"+entry("a", "\x09\x00")), "unknown kind"},
	} {
		_, err := Read(strings.NewReader(c.in), 2)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, c.want)
		}
	}
}

func FuzzRead(f *testing.F) {
	f.Add([]byte(head + sect(10, "\x01"+entry("a:b/c@1.0.0", "\x05\x00"))))
	f.Add([]byte(head + sect(11, "\x01"+entry("run", "\x01\x00\x01\x01\x00"))))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := Read(bytes.NewReader(b), 100)
		if err == nil && (len(c.Imports) > 100 || len(c.Exports) > 100) {
			t.Fatal("over the limit")
		}
	})
}
