package assistant

import (
	"archive/zip"
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

func testConfig(t *testing.T) *config.Resolver {
	t.Helper()
	st, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return config.NewResolver(st.ConfigStore(), nil)
}

func docx(t *testing.T, xml string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	_, _ = w.Write([]byte(xml))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestClassify(t *testing.T) {
	cfg := testConfig(t)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	cases := []struct {
		name string
		data []byte
		kind string
		bad  string // part of the error
	}{
		{"shot.png", png, KindImage, ""},
		{"shot.jpg", png, KindImage, ""}, // named jpg, sniffed as PNG: still an image
		{"fake.png", []byte("hello"), "", "named like an image"},
		{"doc.pdf", []byte("%PDF-1.7\n…"), KindPDF, ""},
		{"doc.pdf", []byte("nope"), "", "not a PDF"},
		{"notes.md", []byte("\xef\xbb\xbf# hi\r\nthere\r\n"), KindText, ""},
		{"Dockerfile", []byte("FROM alpine\n"), KindText, ""},
		{"data.bin", []byte{1, 2, 3}, "", "not in assistant.attachments.types"},
		{"app.js", []byte("a\x00b"), "", "not UTF-8 text"},
		{"empty.txt", nil, "", "is empty"},
		{"r.docx", docx(t, `<w:document><w:body><w:p><w:r><w:t>Hello</w:t><w:tab/><w:t>world</w:t></w:r></w:p><w:p><w:r><w:t>Two</w:t></w:r></w:p></w:body></w:document>`), KindText, ""},
		{"r.docx", []byte("not a zip"), "", "not a zip archive"},
	}
	for _, c := range cases {
		a, d, err := classify(cfg, c.name, c.data)
		if c.bad != "" {
			if err == nil || !strings.Contains(err.Error(), c.bad) {
				t.Errorf("%s: err %v, want %q", c.name, err, c.bad)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if a.Kind != c.kind {
			t.Errorf("%s: kind %s, want %s", c.name, a.Kind, c.kind)
		}
		if c.name == "notes.md" && (d.Text != "# hi\nthere\n" || a.Lines != 2 || !a.Inline) {
			t.Errorf("notes.md: text %q, lines %d, inline %v", d.Text, a.Lines, a.Inline)
		}
		if c.name == "r.docx" && d.Text != "Hello\tworld\nTwo\n" {
			t.Errorf("docx text %q", d.Text)
		}
	}
}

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
