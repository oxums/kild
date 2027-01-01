package assistant

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func TestReadText(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&sb, "line %d", i)
		if i%100 == 0 {
			sb.WriteString(" ERROR boom")
		}
		sb.WriteByte('\n')
	}
	text := sb.String()
	lim := readLimits{lines: 50, chars: 100_000, matches: 3, lineChars: 2000, context: 20}
	two := 1

	out, isErr := readText("app.log", text, readArgs{}, lim)
	if isErr || !strings.Contains(out, "lines 1–50 of 1000") || !strings.Contains(out, "read on with start_line 51") || strings.Contains(out, "line 51\n") {
		t.Fatalf("default read:\n%s", out)
	}
	out, _ = readText("app.log", text, readArgs{StartLine: 990, EndLine: 5000}, lim)
	if !strings.Contains(out, "lines 990–1000 of 1000") || strings.Contains(out, "more lines") {
		t.Fatalf("tail read:\n%s", out)
	}
	out, _ = readText("app.log", text, readArgs{Regex: `ERROR`, Context: &two}, lim)
	if !strings.Contains(out, "10 matching lines") || !strings.Contains(out, "   100\tline 100 ERROR boom") || !strings.Contains(out, "    99\tline 99") ||
		!strings.Contains(out, "--\n") || !strings.Contains(out, "7 more matches not shown") || !strings.Contains(out, "start_line 301") {
		t.Fatalf("regex:\n%s", out)
	}
	out, _ = readText("app.log", text, readArgs{Search: "error", StartLine: 450, EndLine: 650, Context: &two}, lim)
	if !strings.Contains(out, "2 matching lines") || !strings.Contains(out, "in lines 450–650") || !strings.Contains(out, "line 600 ERROR") {
		t.Fatalf("search in range:\n%s", out)
	}
	if out, isErr := readText("app.log", text, readArgs{Regex: `(?<=x)`}, lim); !isErr || !strings.Contains(out, "RE2") {
		t.Fatalf("bad regex: %v %s", isErr, out)
	}
	if out, _ := readText("app.log", text, readArgs{Search: "nothing here"}, lim); !strings.Contains(out, "No line") {
		t.Fatalf("no match: %s", out)
	}
	if out, isErr := readText("app.log", text, readArgs{StartLine: 2000}, lim); !isErr || !strings.Contains(out, "past its end") {
		t.Fatalf("past end: %s", out)
	}
	small := readLimits{lines: 400, chars: 200, matches: 50, lineChars: 5, context: 2}
	out, _ = readText("app.log", text, readArgs{}, small)
	if !strings.Contains(out, "line  … (line cut at 5 characters)") || !strings.Contains(out, "more lines: read on with start_line") {
		t.Fatalf("caps:\n%s", out)
	}
}

func TestUploadQuotaAndPrivacy(t *testing.T) {
	ctx := store.WithActor(t.Context(), "usr_a")
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := config.NewResolver(st.ConfigStore(), nil)
	s := New(&Service{Store: st, Config: cfg})
	a, err := s.Upload(ctx, "usr_a", "../../etc/notes.txt", []byte("hello\n"))
	if err != nil || a.Name != "notes.txt" || a.Kind != KindText {
		t.Fatalf("upload: %+v %v", a, err)
	}
	if _, _, err := s.AttachmentContent(ctx, "usr_b", a.ID); err == nil {
		t.Fatal("another user read the attachment")
	}
	_, data, err := s.AttachmentContent(ctx, "usr_a", a.ID)
	if err != nil || string(data) != "hello\n" {
		t.Fatalf("content %q %v", data, err)
	}
	if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, SetAttachMaxBytes.Key, 1024, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Upload(ctx, "usr_a", "big.txt", bytes.Repeat([]byte("x"), 2000)); err == nil || !strings.Contains(err.Error(), "assistant.attachments.max_bytes") {
		t.Fatalf("too large: %v", err)
	}
	if err := s.DeleteAttachment(ctx, "usr_a", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Attachment(ctx, "usr_a", a.ID); err == nil {
		t.Fatal("deleted attachment still there")
	}
}
