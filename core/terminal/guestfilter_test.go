package terminal

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestGuestFilter(t *testing.T) {
	for _, c := range []struct{ name, in, live, replay string }{
		{"text", "héllo ✳ ©\r\n", "héllo ✳ ©\r\n", "héllo ✳ ©\r\n"},
		{"colours and cursor", "\x1b[1;31mred\x1b[0m\x1b[2;5H\x1b[?1049h\x1b(B\x1b7", "\x1b[1;31mred\x1b[0m\x1b[2;5H\x1b[?1049h\x1b(B\x1b7", "\x1b[1;31mred\x1b[0m\x1b[2;5H\x1b[?1049h\x1b(B\x1b7"},
		{"title", "\x1b]0;me\x07a", "\x1b]0;me\x07a", "\x1b]0;me\x07a"},
		{"title ended by ST", "\x1b]2;me\x1b\\a", "\x1b]2;me\x07a", "\x1b]2;me\x07a"},
		{"clipboard", "a\x1b]52;c;cm0gLXJm\x07b", "ab", "ab"},
		{"link", "\x1b]8;;https://evil\x1b\\x\x1b]8;;\x1b\\", "x", "x"},
		{"iterm", "\x1b]1337;File=x\x07b", "b", "b"},
		{"notification", "\x1b]9;hi\x07\x1b]777;notify;a;b\x07b", "b", "b"},
		{"DECRQSS", "a\x1bP$q\"p\x1b\\b", "ab", "ab"},
		{"APC and PM", "a\x1b_Gx\x1b\\\x1b^y\x1b\\b", "ab", "ab"},
		{"title report", "\x1b]2;rm -rf ~\x07\x1b[21tx", "\x1b]2;rm -rf ~\x07x", "\x1b]2;rm -rf ~\x07x"},
		{"C1 in UTF-8", "a\u009d52;c;eA==\x07b\u009b21tc", "abc", "abc"},
		{"bare C1", "a\x9d52;c;eA==\x07b\x9b21tc", "abc", "abc"},
		{"C1 behind a broken byte", "\xc2\xc2\x9d52;c;eA==\x07b", "\xc2b", "\xc2b"},
		{"device attributes", "\x1b[ca\x1b[>cb\x1b[6nc\x1b[?6nd", "\x1b[ca\x1b[>cb\x1b[6nc\x1b[?6nd", "abcd"},
		{"other questions", "\x1b[>qa\x1b[?ub\x1b[?25$pc\x1bZd\x05e\x1b]11;?\x07f", "\x1b[>qa\x1b[?ub\x1b[?25$pc\x1bZd\x05e\x1b]11;?\x07f", "abcdef"},
		{"cursor shape and restore", "\x1b[2 q\x1b[u", "\x1b[2 q\x1b[u", "\x1b[2 q\x1b[u"},
		{"a sequence hidden in a string", "\x1b]52;c;\x1b[21tx", "x", "x"},
		{"hidden behind a charset", "\x1b(\x1b]52;c;eA==\x07b\x1b(\x1bP$q\x1b\\c", "bc", "bc"},
		{"hidden behind a control", "\x1b\n]52;c;eA==\x07b\x1b\x7f]52;c;eA==\x07c\x1b(\x00\x1b[21td", "\nbc\x00d", "\nbc\x00d"},
		{"hidden behind a letter", "\x1bé]52;x", "é]52;x", "é]52;x"},
		{"leaves UTF-8", "\x1b%@a\x1b F", "a", "a"},
		{"questions in disguise", "\x1b]4;1;?;2;#fff\x07a\x1b[1$wb\x1b[2;2$uc\x1b[\x7f?ud\x1b[1;1;1;1;1;1*ye", "\x1b]4;1;?;2;#fff\x07a\x1b[1$wb\x1b[2;2$uc\x1b[?ud\x1b[1;1;1;1;1;1*ye", "abcde"},
		{"what vim and htop send", "\x1b[?1049h\x1b[?2004h\x1b[>4;2m\x1b[?1006;1000h\x1b[38:2::1:2:3mx\x1b[1;24r\x1b[!p\x1b)0\x1b#8\x1b[?25l", "\x1b[?1049h\x1b[?2004h\x1b[>4;2m\x1b[?1006;1000h\x1b[38:2::1:2:3mx\x1b[1;24r\x1b[!p\x1b)0\x1b#8\x1b[?25l", "\x1b[?1049h\x1b[?2004h\x1b[>4;2m\x1b[?1006;1000h\x1b[38:2::1:2:3mx\x1b[1;24r\x1b[!p\x1b)0\x1b#8\x1b[?25l"},
		{"cancelled", "\x1b]52;c;abc\x18b", "b", "b"},
	} {
		for size := 1; size <= len(c.in); size++ { // split anywhere
			f := &guestFilter{}
			var out strings.Builder
			for i := 0; i < len(c.in); i += size {
				out.Write(f.Write([]byte(c.in[i:min(i+size, len(c.in))])))
			}
			if out.String() != c.live {
				t.Fatalf("%s in chunks of %d: %q, want %q", c.name, size, out.String(), c.live)
			}
		}
		if got := string(replayFilter([]byte(c.in))); got != c.replay {
			t.Errorf("%s replayed: %q, want %q", c.name, got, c.replay)
		}
	}
	if got := string(replayFilter([]byte("\x9d\x9cok\x1b]0;cut"))); got != "ok" {
		t.Errorf("cut in the middle of a character: %q", got)
	}
	if out := (&guestFilter{}).Write([]byte("\x1b]0;" + strings.Repeat("x", 10_000) + "\x07b")); string(out) != "b" {
		t.Errorf("an endless title: %d bytes", len(out))
	}
}

// A hand-over: the guest is told who, can neither type nor come back, and the
// new owner reads a clean replay from the start.
func TestHandOver(t *testing.T) {
	var ended []string
	type key struct{}
	ana := context.WithValue(t.Context(), key{}, "Ana's")
	s := &Session{ID: "sh_1", Owner: "guest:1", notify: make(chan struct{}), done: make(chan struct{}),
		hooks: &GuestHooks{Changed: func() {}, Ended: func(ctx context.Context, why, by string, _ int32) {
			ended = append(ended, fmt.Sprint(why, " ", by, " ", ctx.Value(key{})))
		},
			Describe: func(why, by string) (string, string) { return by + " took over", why }}}
	a, err := s.attach("guest:1")
	if err != nil {
		t.Fatal(err)
	}
	s.buf, s.end = []byte("hi\x1b[6n"), 900
	if !s.HandOver(ana, "usr_ana", "Ana") {
		t.Fatal("refused")
	}
	if k := <-a.kick; k.reason != "claimed" || k.by != "Ana" || k.title != "Ana took over" {
		t.Errorf("kicked with %+v", k)
	}
	if s.holds(a) {
		t.Error("the guest may still type")
	}
	if _, err := s.attach("guest:1"); err == nil {
		t.Error("the guest came back")
	}
	if _, _, _, _, ok := s.readFor(a, 0, 100); ok {
		t.Error("a guest who is behind reads on")
	}
	if b, end, cut, _ := s.Read(0, 100); string(b) != "hi" || end != 2 || cut {
		t.Errorf("replay %q %d %v", b, end, cut)
	}
	if _, err := s.attach("usr_ana"); err != nil {
		t.Error(err)
	}
	if s.HandOver(t.Context(), "usr_bob", "Bob") || len(ended) != 1 || ended[0] != "claimed Ana Ana's" {
		t.Errorf("twice, or reported as %v", ended)
	}
	s.timeUp() // the old limit no longer counts
	if s.EndGuest(t.Context(), "revoked", "Bo") {
		t.Error("the guest's end reached the owner's shell")
	}
	if s.reasonSet() {
		t.Error("the guest's limit ended the owner's shell")
	}
}
