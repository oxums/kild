package wit

import (
	"strings"
	"testing"
)

const head = "\x00asm\x0d\x00\x01\x00"

func sect(id byte, body string) string {
	return string([]byte{id, byte(len(body)&0x7f | 0x80), byte(len(body) >> 7)}) + body
}

func entry(name, rest string) string { return "\x00" + string(rune(len(name))) + name + rest }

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
