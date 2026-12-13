package sshgw

import (
	"io"
	"testing"
)

func TestWriterReorders(t *testing.T) {
	pr, pw := io.Pipe()
	w := &writer{pw: pw, held: map[int64][]byte{}, maxBuf: 8, done: make(chan struct{})}
	got := make(chan string)
	go func() {
		b, _ := io.ReadAll(pr)
		close(w.done)
		got <- string(b)
	}()
	for _, c := range []struct {
		off int64
		s   string
	}{{6, "gh"}, {3, "def"}, {0, "abc"}, {8, "ij"}} {
		if _, err := w.WriteAt([]byte(c.s), c.off); err != nil {
			t.Fatal(c, err)
		}
	}
	if _, err := w.WriteAt([]byte("x"), 2); err == nil {
		t.Fatal("rewrite accepted")
	}
	if _, err := w.WriteAt([]byte("123456789"), 20); err == nil {
		t.Fatal("held more than maxBuf")
	}
	go func() { _ = w.Close() }()
	if s := <-got; s != "abcdefghij" {
		t.Fatalf("got %q", s)
	}
}
