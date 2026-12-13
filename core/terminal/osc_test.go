package terminal

import "testing"

func TestOSCFilter(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain \x1b[31mred\x1b[0m", "plain \x1b[31mred\x1b[0m"},
		{"a\x1b]52;c;aGVsbG8=\x07b", "ab"},
		{"a\x1b]8;;https://evil\x1b\\link\x1b]8;;\x1b\\b", "alinkb"},
		{"title\x1b]0;my shell\x07", "title\x1b]0;my shell\x07"},
		{"\x1b]7;file://host/dir\x07", "\x1b]7;file://host/dir\x07"},
		{"\x1b]520;x\x07", "\x1b]520;x\x07"}, // 520 is not 52
		{"\x1b\x1b]52;c;x\x07z", "\x1bz"},
	}
	for _, c := range cases {
		var f oscFilter
		if got := string(f.Write([]byte(c.in))); got != c.want {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
		// byte by byte gives the same result
		f = oscFilter{}
		var got []byte
		for i := range len(c.in) {
			got = append(got, f.Write([]byte{c.in[i]})...)
		}
		if string(got) != c.want {
			t.Errorf("%q split: got %q, want %q", c.in, got, c.want)
		}
	}
}
