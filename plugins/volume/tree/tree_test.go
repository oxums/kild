package tree

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
)

var quiet = slog.New(slog.DiscardHandler)

// later is a start time that makes files written just now count as settled.
func later() int64 { return time.Now().Add(time.Minute).UnixMilli() }

func write(t *testing.T, dir, path, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(dir, path string) bool {
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(path)))
	return err == nil
}

func export(t *testing.T, dir string, o ExportOptions) (*bytes.Buffer, Sum) {
	t.Helper()
	if o.Index == "" {
		o.Index = filepath.Join(t.TempDir(), "index")
	}
	o.Log = quiet
	var buf bytes.Buffer
	sum, err := Export(t.Context(), &buf, dir, o)
	if err != nil {
		t.Fatal("export:", err)
	}
	return &buf, sum
}

func importInto(ctx context.Context, dir string, r io.Reader) (Sum, error) {
	sum, _, err := Import(ctx, r, dir, ImportOptions{MaxFiles: 1e6, Log: quiet})
	return sum, err
}

func mustImport(t *testing.T, dir string, r io.Reader, want Sum) {
	t.Helper()
	got, err := importInto(t.Context(), dir, r)
	if err != nil {
		t.Fatal("import:", err)
	}
	if got != want {
		t.Fatalf("sums differ: source %+v, target %+v", want, got)
	}
}

func wantCode(t *testing.T, err error, code connect.Code) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Fatalf("got %v, want %v", err, code)
	}
}

// fill makes a tree with everything this system can make (more on Linux, see
// fillLinux).
func fill(t *testing.T, dir string) {
	write(t, dir, "empty", "")
	write(t, dir, "a/b/c.txt", "hello")
	write(t, dir, "a.b", "sorts before a/ by its bytes, after it in the stream")
	write(t, dir, "big.bin", strings.Repeat("0123456789abcdef", 200_000)) // over 3 MiB
	write(t, dir, strings.Repeat("long-name-", 15)+"/"+strings.Repeat("x", 200), "long")
	write(t, dir, "sp ace/übung 日本.txt", "names")
	if err := os.MkdirAll(filepath.Join(dir, "a", "empty-folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "a.b"), time.Time{}, time.Date(1999, 1, 2, 3, 4, 5, 123456700, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../etc/passwd", filepath.Join(dir, "a", "link")); err != nil {
		t.Log("no symlinks here:", err)
	}
	fillMore(t, dir)
}

func TestCopyKeepsEverything(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	fill(t, src)
	// The target is not empty: names to delete, and names of another type.
	write(t, dst, "gone/deep/file", "x")
	write(t, dst, "zz-gone", "x")
	write(t, dst, "a", "a file where a folder goes")
	write(t, dst, "big.bin/folder", "a folder where a file goes")

	data, sum := export(t, src, ExportOptions{Extra: []byte("notes")})
	stream := bytes.Clone(data.Bytes())
	got, extra, err := Import(t.Context(), data, dst, ImportOptions{MaxFiles: 1000, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if got != sum {
		t.Fatalf("sums differ: source %+v, target %+v", sum, got)
	}
	if string(extra) != "notes" {
		t.Errorf("extra %q", extra)
	}
	if exists(dst, "gone") || exists(dst, "zz-gone") {
		t.Error("names the source does not have are still there")
	}
	if read(t, dst, "big.bin") != read(t, src, "big.bin") || read(t, dst, "a/b/c.txt") != "hello" {
		t.Error("contents differ")
	}
	checkMore(t, dst)

	// An export of the target is the same stream, and importing it again changes nothing.
	again, sum2 := export(t, dst, ExportOptions{Extra: []byte("notes")})
	if sum2 != sum || !bytes.Equal(again.Bytes(), stream) {
		t.Errorf("an export of the copy differs: %+v, want %+v", sum2, sum)
	}
	mustImport(t, dst, again, sum)

	// Any tar can read it.
	files := 0
	for tr := tar.NewReader(bytes.NewReader(stream)); ; files++ {
		if _, err := tr.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if uint64(files) != sum.Files+1 {
		t.Errorf("%d entries in the archive, the sum says %d and the volume's folder", files, sum.Files)
	}
}

func TestSumSeesEveryDifference(t *testing.T) {
	base := t.TempDir()
	write(t, base, "a", "one")
	write(t, base, "b", "two")
	old := time.Unix(1_600_000_000, 0)
	for _, n := range []string{"a", "b"} {
		if err := os.Chtimes(filepath.Join(base, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	_, sum := export(t, base, ExportOptions{})
	for name, change := range map[string]func(dir string) error{
		"content of the same size and time": func(dir string) error {
			if err := os.WriteFile(filepath.Join(dir, "a"), []byte("eno"), 0o644); err != nil {
				return err
			}
			return os.Chtimes(filepath.Join(dir, "a"), old, old)
		},
		"time":       func(dir string) error { return os.Chtimes(filepath.Join(dir, "a"), old, old.Add(time.Microsecond)) },
		"name":       func(dir string) error { return os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "c")) },
		"permission": func(dir string) error { return os.Chmod(filepath.Join(dir, "a"), 0o444) },
		"new folder": func(dir string) error { return os.Mkdir(filepath.Join(dir, "d"), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			data, _ := export(t, base, ExportOptions{})
			mustImport(t, dir, data, sum)
			if err := change(dir); err != nil {
				t.Fatal(err)
			}
			if _, got := export(t, dir, ExportOptions{}); got.Digest == sum.Digest {
				t.Error("the sum is the same")
			}
			if name == "permission" { // so that Windows can delete it
				_ = os.Chmod(filepath.Join(dir, "a"), 0o644)
			}
		})
	}
}

func TestSecondPassSendsOnlyWhatChanged(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	index := filepath.Join(t.TempDir(), "index")
	big := strings.Repeat("unchanged ", 100_000)
	write(t, src, "same/big", big)
	write(t, src, "changed", "before")
	write(t, src, "deleted", "x")
	write(t, src, "moved/file", strings.Repeat("moved ", 100))
	first := later()
	data, sum := export(t, src, ExportOptions{StartedMs: first, Index: index})
	mustImport(t, dst, data, sum)

	write(t, src, "changed", "after!")
	write(t, src, "new", "new")
	if err := os.Remove(filepath.Join(src, "deleted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "moved"), filepath.Join(src, "renamed")); err != nil {
		t.Fatal(err)
	}
	data, sum = export(t, src, ExportOptions{StartedMs: first + 1, SinceMs: first, Index: index, Closed: true})
	if data.Len() > len(big)/2 {
		t.Errorf("the second pass sent %d bytes: unchanged files too", data.Len())
	}
	copyOf := bytes.Clone(data.Bytes())
	mustImport(t, dst, data, sum)
	if read(t, dst, "changed") != "after!" || read(t, dst, "renamed/file") != read(t, src, "renamed/file") || read(t, dst, "same/big") != big {
		t.Error("contents differ")
	}
	if exists(dst, "deleted") || exists(dst, "moved") {
		t.Error("deleted names are still there")
	}

	t.Run("a target without the first pass refuses it", func(t *testing.T) {
		_, err := importInto(t.Context(), t.TempDir(), bytes.NewReader(copyOf))
		wantCode(t, err, connect.CodeDataLoss)
	})
	t.Run("an index of another pass is not used", func(t *testing.T) {
		data, sum := export(t, src, ExportOptions{StartedMs: first + 1, SinceMs: first - 1, Index: index, Closed: true})
		if data.Len() < len(big) {
			t.Error("not everything was sent")
		}
		mustImport(t, t.TempDir(), data, sum)
	})
	t.Run("a damaged index only makes it send more", func(t *testing.T) {
		b, err := os.ReadFile(index)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{0, 5, len(indexMagic) + 3, len(b) - 3} {
			if err := os.WriteFile(index, b[:n], 0o600); err != nil {
				t.Fatal(err)
			}
			data, sum := export(t, src, ExportOptions{StartedMs: first + 1, SinceMs: first, Index: index, Closed: true})
			mustImport(t, dst, data, sum)
		}
	})
}

func TestFilesWrittenJustBeforeAPassAreSentAgain(t *testing.T) {
	src := t.TempDir()
	index := filepath.Join(t.TempDir(), "index")
	write(t, src, "racy", strings.Repeat("x", 100_000))
	now := time.Now().UnixMilli()
	export(t, src, ExportOptions{StartedMs: now, Index: index})
	if data, _ := export(t, src, ExportOptions{StartedMs: now + 1, SinceMs: now, Index: index}); data.Len() < 100_000 {
		t.Error("a file whose time is too new to be trusted was not sent again")
	}
}

// hook runs do once, when at bytes went through it.
type hook struct {
	bytes.Buffer
	at int
	do func()
}

func (h *hook) Write(p []byte) (int, error) {
	n, err := h.Buffer.Write(p)
	if h.do != nil && h.Len() >= h.at {
		h.do()
		h.do = nil
	}
	return n, err
}

func TestFileChangesWhileItIsRead(t *testing.T) {
	const size = 4 << 20
	for name, change := range map[string]func(p string) error{
		"grows":   func(p string) error { return os.Truncate(p, size+12345) },
		"shrinks": func(p string) error { return os.Truncate(p, 1000) },
	} {
		for _, closed := range []bool{false, true} {
			t.Run(name+" closed="+strconv.FormatBool(closed), func(t *testing.T) {
				src := t.TempDir()
				write(t, src, "f", strings.Repeat("y", size))
				write(t, src, "g", "after it")
				h := &hook{at: 1 << 20, do: func() {
					if err := change(filepath.Join(src, "f")); err != nil {
						t.Error(err)
					}
				}}
				sum, err := Export(t.Context(), h, src, ExportOptions{Index: filepath.Join(t.TempDir(), "i"), Closed: closed, Log: quiet})
				if closed {
					wantCode(t, err, connect.CodeFailedPrecondition)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				dst := t.TempDir()
				mustImport(t, dst, &h.Buffer, sum)
				if len(read(t, dst, "f")) != size || read(t, dst, "g") != "after it" {
					t.Error("the copy is not cut or filled up to the size the file had")
				}
			})
		}
	}
}

func TestExportWhileTheTreeIsBusy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows locks files that are being deleted, which volumes never see")
	}
	src := t.TempDir()
	for i := range 50 {
		write(t, src, "d"+strconv.Itoa(i%5)+"/f"+strconv.Itoa(i), strings.Repeat("z", 10_000))
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Go(func() {
			for i := w; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := filepath.Join(src, "d"+strconv.Itoa(i%5), "f"+strconv.Itoa(i%50))
				switch i % 6 {
				case 0:
					_ = os.Remove(p)
				case 1:
					_ = os.RemoveAll(p)
					_ = os.Mkdir(p, 0o755)
				case 2:
					_ = os.RemoveAll(p)
					_ = os.Symlink("/etc", p)
				case 3:
					_ = os.Rename(filepath.Dir(p), filepath.Dir(p)+"x")
					_ = os.Rename(filepath.Dir(p)+"x", filepath.Dir(p))
				default:
					_ = os.WriteFile(p, bytes.Repeat([]byte{'w'}, i%30_000), 0o644)
				}
			}
		})
	}
	dst := t.TempDir()
	for range 20 {
		data, sum := export(t, src, ExportOptions{})
		mustImport(t, dst, data, sum)
	}
	close(stop)
	wg.Wait()
	data, sum := export(t, src, ExportOptions{Closed: true})
	mustImport(t, dst, data, sum)
}

// cut ends like a broken connection does: without an error.
func TestAStreamThatStopsIsNotTakenForAWholeOne(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a", "1")
	write(t, src, "b/c", "2")
	data, sum := export(t, src, ExportOptions{})
	for n := 0; n < data.Len(); n += 512 {
		dst := t.TempDir()
		write(t, dst, "zz-old", "x")
		if _, err := importInto(t.Context(), dst, bytes.NewReader(data.Bytes()[:n])); err == nil {
			t.Fatalf("%d of %d bytes were accepted", n, data.Len())
		}
		if !exists(dst, "zz-old") {
			t.Fatalf("%d of %d bytes: a name at the end was deleted without having seen the end of the list", n, data.Len())
		}
	}
	mustImport(t, t.TempDir(), bytes.NewReader(data.Bytes()), sum)
	_, err := importInto(t.Context(), t.TempDir(), bytes.NewReader(append(bytes.Clone(data.Bytes()), 1)))
	wantCode(t, err, connect.CodeInvalidArgument)
}

type item struct {
	h    tar.Header
	data string
}

func archive(t *testing.T, items ...item) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, it := range items {
		it.h.Size = int64(len(it.data))
		if it.h.Mode == 0 && it.h.Typeflag != tar.TypeXGlobalHeader {
			it.h.Mode = 0o755
		}
		if u := os.Getuid(); u > 0 && it.h.Uid == 0 && it.h.Typeflag != tar.TypeXGlobalHeader {
			it.h.Uid, it.h.Gid = u, os.Getgid() // or a test without root stops at the owner, before what it is about
		}
		if it.h.Format == 0 {
			it.h.Format = tar.FormatPAX
		}
		if err := w.WriteHeader(&it.h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, it.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func pieceList(p ...int64) string {
	var b []byte
	for _, n := range p {
		b = binary.BigEndian.AppendUint64(b, uint64(n))
	}
	return string(b)
}

func TestHostileArchives(t *testing.T) {
	top := item{h: tar.Header{Typeflag: tar.TypeDir, Name: "./"}}
	dir := func(name string) item { return item{h: tar.Header{Typeflag: tar.TypeDir, Name: name + "/"}} }
	file := func(name, data string) item {
		return item{h: tar.Header{Typeflag: tar.TypeReg, Name: name}, data: data}
	}
	link := func(kind byte, name, to string) item {
		return item{h: tar.Header{Typeflag: kind, Name: name, Linkname: to}}
	}
	with := func(it item, recs map[string]string) item { it.h.PAXRecords = recs; return it }

	for name, items := range map[string][]item{
		"nothing":                     {},
		"no folder first":             {file("a", "x")},
		"absolute name":               {top, file("/outside", "x")},
		"dot dot":                     {top, file("../outside", "x")},
		"dot dot inside":              {top, dir("a"), file("a/../../outside", "x")},
		"dot":                         {top, file("./a", "x")},
		"empty part":                  {top, dir("a"), file("a//b", "x")},
		"the volume twice":            {top, top},
		"through a link":              {top, link(tar.TypeSymlink, "a", ".."), file("a/outside", "x")},
		"link replaced by a folder":   {top, link(tar.TypeSymlink, "a", ".."), dir("a"), file("a/outside", "x")},
		"no parent":                   {top, file("a/b", "x")},
		"parent is a file":            {top, file("a", "x"), file("a/b", "x")},
		"parent already left":         {top, dir("a"), file("b", ""), file("a/c", "x")},
		"twice":                       {top, file("a", "x"), file("a", "y")},
		"wrong order":                 {top, file("b", "x"), file("a", "y")},
		"hard link out":               {top, link(tar.TypeLink, "a", "../outside")},
		"hard link to absolute":       {top, link(tar.TypeLink, "a", "/etc/passwd")},
		"hard link through a link":    {top, link(tar.TypeSymlink, "a", ".."), link(tar.TypeLink, "b", "a/outside")},
		"hard link to a later name":   {top, link(tar.TypeLink, "a", "b"), file("b", "x")},
		"hard link to nothing":        {top, link(tar.TypeLink, "b", "a")},
		"hard link to a folder":       {top, dir("a"), link(tar.TypeLink, "b", "a")},
		"block device":                {top, {h: tar.Header{Typeflag: tar.TypeBlock, Name: "a", Devmajor: 8}}},
		"character device":            {top, {h: tar.Header{Typeflag: tar.TypeChar, Name: "a", Devmajor: 1, Devminor: 1}}},
		"contiguous file":             {top, {h: tar.Header{Typeflag: tar.TypeCont, Name: "a"}}},
		"global header":               {{h: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"a": "b"}}}, top},
		"machine attribute":           {top, with(file("a", "x"), map[string]string{"SCHILY.xattr.security.selinux": "x"})},
		"negative size":               {top, with(file("a", ""), map[string]string{recKept: "1", recSize: "-1"})},
		"kept without a size":         {top, with(file("a", ""), map[string]string{recKept: "1"})},
		"kept with data":              {top, with(file("a", "x"), map[string]string{recKept: "1", recSize: "1"})},
		"kept folder":                 {top, with(dir("a"), map[string]string{recKept: "1", recSize: "1"})},
		"size without pieces":         {top, with(file("a", "x"), map[string]string{recSize: "100"})},
		"too many pieces":             {top, with(file("a", "x"), map[string]string{recSize: "100", recSparse: "99999999"})},
		"negative pieces":             {top, with(file("a", "x"), map[string]string{recSize: "100", recSparse: "-1"})},
		"list of pieces is cut":       {top, with(file("a", "x"), map[string]string{recSize: "100", recSparse: "1"})},
		"piece past the end":          {top, with(file("a", pieceList(99, 2)+"xy"), map[string]string{recSize: "100", recSparse: "1"})},
		"piece at a negative place":   {top, with(file("a", pieceList(-1, 1)+"x"), map[string]string{recSize: "100", recSparse: "1"})},
		"piece of huge length":        {top, with(file("a", pieceList(1, math.MaxInt64)+"x"), map[string]string{recSize: strconv.Itoa(math.MaxInt64), recSparse: "1"})},
		"pieces over each other":      {top, with(file("a", pieceList(0, 2, 1, 1)+"xyz"), map[string]string{recSize: "100", recSparse: "2"})},
		"more data than pieces":       {top, with(file("a", pieceList(0, 1)+"xyz"), map[string]string{recSize: "100", recSparse: "1"})},
		"notes on a file":             {top, with(file("a", "x"), map[string]string{recExtra: "x"})},
		"notes too large":             {with(top, map[string]string{recExtra: strings.Repeat("x", maxExtra+1)})},
		"owner that means unchanged":  {top, {h: tar.Header{Typeflag: tar.TypeReg, Name: "a", Uid: math.MaxUint32}}},
		"permissions with other bits": {top, {h: tar.Header{Typeflag: tar.TypeReg, Name: "a", Mode: 0o100644}}},
	} {
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			write(t, outer, "outside", "safe")
			vol := filepath.Join(outer, "vol")
			write(t, vol, "old", "x")
			if _, err := importInto(t.Context(), vol, archive(t, items...)); err == nil {
				t.Fatal("it was accepted")
			} else {
				t.Log(err)
			}
			names, _ := os.ReadDir(outer)
			if len(names) != 2 || read(t, outer, "outside") != "safe" {
				t.Fatal("something outside the volume changed")
			}
		})
	}

	t.Run("GNU sparse bomb", func(t *testing.T) {
		// 1 TiB of holes in a few bytes, as GNU tar writes it (PAX 1.0).
		data := "1\n1099511627775\n1\n"
		data += strings.Repeat("\x00", 512-len(data)) + "x"
		a := rawPax(t, "a", data, map[string]string{"GNU.sparse.major": "1", "GNU.sparse.minor": "0", "GNU.sparse.name": "a", "GNU.sparse.realsize": "1099511627776"})
		_, err := importInto(t.Context(), t.TempDir(), a)
		wantCode(t, err, connect.CodeInvalidArgument)
	})
	t.Run("headers without an end", func(t *testing.T) {
		one := rawPax(t, "", "", map[string]string{"comment": strings.Repeat("x", 100_000)}).Bytes()
		in := &endless{head: archive(t, top).Bytes()[:512], block: one}
		_, err := importInto(t.Context(), t.TempDir(), in)
		wantCode(t, err, connect.CodeInvalidArgument)
		if in.n > 64<<20 {
			t.Errorf("read %d bytes before giving up", in.n)
		}
	})
	t.Run("too many files", func(t *testing.T) {
		_, _, err := Import(t.Context(), archive(t, top, file("a", ""), file("b", ""), file("c", "")), t.TempDir(), ImportOptions{MaxFiles: 3, Log: quiet})
		wantCode(t, err, connect.CodeResourceExhausted)
	})
	t.Run("folders too deep", func(t *testing.T) {
		if testing.Short() || runtime.GOOS == "windows" {
			t.Skip("thousands of nested folders cannot be removed again here")
		}
		items := []item{top}
		for i := 1; i <= maxDepth+1; i++ {
			items = append(items, dir(strings.TrimSuffix(strings.Repeat("d/", i), "/")))
		}
		_, err := importInto(t.Context(), t.TempDir(), archive(t, items...))
		wantCode(t, err, connect.CodeInvalidArgument)
	})
}

// endless repeats block after head, for ever.
type endless struct {
	head, block []byte
	at          int
	n           int64
}

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, e.head)
	e.head = e.head[n:]
	if n == 0 {
		n = copy(p, e.block[e.at:])
		e.at = (e.at + n) % len(e.block)
	}
	e.n += int64(n)
	return n, nil
}

// rawPax writes a header with records archive/tar refuses to write. name "":
// only the records, without the entry they belong to.
func rawPax(t *testing.T, name, data string, recs map[string]string) *bytes.Buffer {
	t.Helper()
	var body strings.Builder
	for _, k := range slices.Sorted(maps.Keys(recs)) {
		rec := " " + k + "=" + recs[k] + "\n"
		n := len(rec)
		for len(strconv.Itoa(n))+len(rec) != n {
			n = len(strconv.Itoa(n)) + len(rec)
		}
		body.WriteString(strconv.Itoa(n) + rec)
	}
	// A normal file whose type is then changed to "extended header".
	raw := func(name string, kind byte, data string) []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: strings.TrimSuffix(name, "/"), Mode: 0o644, Size: int64(len(data)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, data); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		b := buf.Bytes()
		copy(b, name)
		b[156] = kind
		copy(b[148:156], "        ")
		sum := 0
		for _, c := range b[:512] {
			sum += int(c)
		}
		copy(b[148:156], strconv.FormatInt(int64(sum)+0o1000000, 8)[1:]+"\x00 ")
		return b
	}
	var out bytes.Buffer
	if name == "" {
		out.Write(raw("x", tar.TypeXHeader, body.String()))
		return &out
	}
	out.Write(raw("./", tar.TypeDir, ""))
	out.Write(raw("x", tar.TypeXHeader, body.String()))
	out.Write(raw(name, tar.TypeReg, data))
	out.Write(make([]byte, 1024))
	return &out
}

func TestNoSpace(t *testing.T) {
	src := t.TempDir()
	write(t, src, "a", strings.Repeat("a", 1000))
	write(t, src, "b", strings.Repeat("b", 5000))
	data, _ := export(t, src, ExportOptions{})
	free := int64(4000)
	dst := t.TempDir()
	_, _, err := Import(t.Context(), data, dst, ImportOptions{MaxFiles: 10, Log: quiet, Free: func() (int64, error) { return free, nil }})
	wantCode(t, err, connect.CodeResourceExhausted)
	if !strings.Contains(err.Error(), "/b") {
		t.Errorf("the message does not name the file: %v", err)
	}
	if exists(dst, "b") {
		t.Error("the file was started although it does not fit")
	}
}

func TestComparePathsIsTheOrderOfAWalk(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"a/x", "a/b/c", "a.b", "a-b/z", "a b", "a0/q", "b", "ab/c"} {
		write(t, dir, p, "")
	}
	var walked []string
	w := &walker{ctx: t.Context(), visit: func(_ *folder, _ string, _ fs.FileInfo, e *entry) (bool, error) {
		walked = append(walked, e.path)
		return true, nil
	}}
	if err := w.run(dir); err != nil {
		t.Fatal(err)
	}
	if !slices.IsSortedFunc(walked, comparePaths) || len(walked) != 14 {
		t.Errorf("not in order: %q", walked)
	}
}

func TestHeadersKeepLargeNumbers(t *testing.T) {
	want := entry{path: "f\xff\xfe", kind: kindFile, mode: 0o6751, uid: 4_000_000_000, gid: 3_000_000, size: 9 << 30, mtime: time.Unix(-5, 7),
		xattrs: []xattr{{"user.%=\xff", "a\x00b\n"}, {"user.empty", ""}}}
	var buf bytes.Buffer
	x := &exporter{tw: tar.NewWriter(&buf)}
	if err := x.header(&want, want.size, nil); err != nil {
		t.Fatal(err)
	}
	h, err := tar.NewReader(&buf).Next()
	if err != nil {
		t.Fatal(err)
	}
	got, err := parse(h)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.appendTo(nil), want.appendTo(nil)) || got.data != want.size {
		t.Errorf("got %+v, want %+v", got.entry, want)
	}
}

func TestOwnersAreThoseInsideTheContainer(t *testing.T) {
	const base = 1_000_000
	for id, want := range map[uint32]uint32{0: 0, 999: 999, base - 1: base - 1, base: 0, base + 999: 999, base + 65535: 65535, base + 65536: base + 65536} {
		if got := plainID(id, base); got != want {
			t.Errorf("%d became %d, want %d", id, got, want)
		}
	}
}
