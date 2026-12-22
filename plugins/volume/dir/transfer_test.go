package dir

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/gen/kild/volume/v1/volumev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// machine is one node with v/dir.
type machine struct {
	volumev1connect.VolumeServiceClient
	t    *testing.T
	root string
}

func newMachine(t *testing.T, o Options, root string, cfg map[string]any) *machine {
	t.Helper()
	o.ID = ID
	p, err := NewWith(o)(&sdk.Env{InstanceID: "v1", StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]any{"root": root, "minFreeGiB": 0, "usageCacheSeconds": 0, "transferWaitSeconds": 0.3}
	for k, v := range cfg {
		all[k] = v
	}
	raw, _ := json.Marshal(all)
	if err := p.Configure(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &machine{VolumeServiceClient: volumev1connect.NewVolumeServiceClient(srv.Client(), srv.URL), t: t, root: root}
}

func (m *machine) create(id string) *volumev1.Volume {
	m.t.Helper()
	res, err := m.Create(m.t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id, SizeBytes: 1 << 20, Labels: map[string]string{"a": "b"}}}))
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Msg.Volume
}

func (m *machine) get(id string) *volumev1.Volume {
	m.t.Helper()
	res, err := m.Get(m.t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: id}))
	if err != nil {
		m.t.Fatal(err)
	}
	return res.Msg.Volume
}

func (m *machine) attach(id string, fence uint64, reopen bool) error {
	_, err := m.Attach(m.t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: id, WorkloadId: "w", TakeOver: true, Fence: fence, Reopen: reopen}))
	return err
}

func (m *machine) detach(id string, fence uint64) error {
	_, err := m.Detach(m.t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: id, Fence: fence}))
	return err
}

func (m *machine) delete(id string) error {
	_, err := m.Delete(m.t.Context(), connect.NewRequest(&volumev1.DeleteRequest{VolumeId: id}))
	return err
}

func (m *machine) write(id, name, content string) {
	m.t.Helper()
	p := filepath.Join(DataPath(m.root, id), filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

// read is a file's content, "" when it is not there.
func (m *machine) read(id, name string) string {
	b, _ := os.ReadFile(filepath.Join(DataPath(m.root, id), filepath.FromSlash(name)))
	return string(b)
}

// stream is what an export sent.
type stream struct {
	started int64
	data    [][]byte
	sum     *volumev1.TreeSum
}

func (m *machine) export(ctx context.Context, id string, since int64) (*stream, error) {
	out, err := m.Export(ctx, connect.NewRequest(&volumev1.ExportRequest{VolumeId: id, ChangedSinceMs: since}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = out.Close() }()
	s := &stream{}
	for n := 0; out.Receive(); n++ {
		msg := out.Msg()
		if (n == 0) != (msg.StartedAtMs > 0) || s.sum != nil {
			return nil, fmt.Errorf("message %d is out of order: %v", n, msg)
		}
		if n == 0 {
			s.started = msg.StartedAtMs
		}
		if len(msg.Data) > 0 {
			s.data = append(s.data, bytes.Clone(msg.Data))
		}
		s.sum = msg.Sum
	}
	return s, out.Err()
}

func (m *machine) imports(ctx context.Context, id string, fence uint64, s *stream, complete bool) error {
	in := m.Import(ctx)
	_ = in.Send(startMsg(id, fence)) // what went wrong comes with the answer
	for _, d := range s.data {
		_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: d}})
	}
	_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_End{End: &volumev1.ImportEnd{Complete: complete, Sum: s.sum}}})
	res, err := in.CloseAndReceive()
	if err == nil && s.sum != nil && res.Msg.Sum.Digest != s.sum.Digest {
		return fmt.Errorf("the import answered the sum %v, sent was %v", res.Msg.Sum, s.sum)
	}
	return err
}

func startMsg(id string, fence uint64) *volumev1.ImportRequest {
	return &volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Start{Start: &volumev1.ImportStart{
		Spec: &volumev1.VolumeSpec{VolumeId: id, SizeBytes: 5 << 20, Labels: map[string]string{"moved": "yes"}}, Fence: fence}}}
}

// must copies id from m to dst and fails the test when that fails.
func (m *machine) copyTo(dst *machine, id string, since int64, fence uint64, complete bool) *stream {
	m.t.Helper()
	s, err := m.export(m.t.Context(), id, since)
	if err != nil {
		m.t.Fatal("export:", err)
	}
	if err := dst.imports(m.t.Context(), id, fence, s, complete); err != nil {
		m.t.Fatal("import:", err)
	}
	return s
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, what string, err error, code connect.Code) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Fatalf("%s: got %v, want %v", what, err, code)
	}
}

func TestFenceRefusesWhatIsOlder(t *testing.T) {
	root := t.TempDir()
	m := newMachine(t, Options{}, root, nil)
	m.create("v")
	ok(t, m.attach("v", 0, false))
	ok(t, m.attach("v", 5, false))
	ok(t, m.attach("v", 5, false)) // the same call again
	if v := m.get("v"); v.Fence != 5 || v.Closed || v.Arriving {
		t.Fatalf("after attaching with 5: %v", v)
	}
	refused(t, "attach with a lower fence", m.attach("v", 4, true), connect.CodeFailedPrecondition)
	refused(t, "attach without a fence", m.attach("v", 0, false), connect.CodeFailedPrecondition)
	refused(t, "detach with a lower fence", m.detach("v", 4), connect.CodeFailedPrecondition)

	// A number counts even when the lease is not given: another workload has it.
	_, err := m.Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: "v", WorkloadId: "other", Fence: 6}))
	refused(t, "attach what another workload has", err, connect.CodeFailedPrecondition)
	refused(t, "attach with the number before", m.attach("v", 5, false), connect.CodeFailedPrecondition)

	ok(t, m.detach("v", 6)) // closes it, whoever holds it
	ok(t, m.detach("v", 6)) // the same call again
	if v := m.get("v"); v.Fence != 6 || !v.Closed || v.Arriving || v.Lease != nil {
		t.Fatalf("after detaching with 6: %v", v)
	}
	m = newMachine(t, Options{}, root, nil) // everything is on the disk
	if v := m.get("v"); v.Fence != 6 || !v.Closed {
		t.Fatalf("after a restart: %v", v)
	}
	refused(t, "attach a closed volume", m.attach("v", 7, false), connect.CodeFailedPrecondition)
	refused(t, "reopen with the same number", m.attach("v", 6, true), connect.CodeFailedPrecondition)
	refused(t, "reopen with a lower number", m.attach("v", 5, true), connect.CodeFailedPrecondition)
	if v := m.create("v"); !v.Closed || v.SizeBytes != 1<<20 {
		t.Fatalf("Create opened or changed a closed volume: %v", v)
	}
	ok(t, m.attach("v", 7, true))
	if v := m.get("v"); v.Closed || v.Fence != 7 || v.Lease == nil {
		t.Fatalf("after reopening: %v", v)
	}
	l, err := m.List(t.Context(), connect.NewRequest(&volumev1.ListRequest{}))
	if err != nil || len(l.Msg.Volumes) != 1 || l.Msg.Volumes[0].Fence != 7 {
		t.Fatalf("List: %v, %v", l, err)
	}
}

func TestWithoutAFenceNothingChanges(t *testing.T) {
	m := newMachine(t, Options{}, t.TempDir(), nil)
	m.create("v")
	ok(t, m.attach("v", 0, true))
	_, err := m.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: "v", WorkloadId: "w"}))
	ok(t, err)
	ok(t, m.attach("v", 0, false))
	raw, err := os.ReadFile(filepath.Join(m.root, "v", "meta.json"))
	ok(t, err)
	for _, k := range []string{"fence", "closed", "arriving"} {
		if strings.Contains(string(raw), k) {
			t.Errorf("meta.json has %q although no fence was ever given:\n%s", k, raw)
		}
	}
}

func TestAVolumeMovesAndComesBack(t *testing.T) {
	a, b := newMachine(t, Options{}, t.TempDir(), nil), newMachine(t, Options{}, t.TempDir(), nil)
	a.create("v")
	ok(t, a.attach("v", 1, false))
	big := strings.Repeat("0123456789", 100_000)
	a.write("v", "db/big", big)
	a.write("v", "db/log", "one")
	a.write("v", "old", "x")
	ok(t, os.WriteFile(filepath.Join(a.root, "v", "init.json"), []byte(`{"state":"done"}`), 0o600))
	old := time.Now().Add(-time.Hour)
	ok(t, os.Chtimes(filepath.Join(DataPath(a.root, "v"), "db", "big"), old, old)) // on Windows the time decides what is sent again

	first := a.copyTo(b, "v", 0, 1, false)
	if v := b.get("v"); !v.Closed || !v.Arriving || v.Fence != 1 || v.SizeBytes != 5<<20 || v.Labels["moved"] != "yes" {
		t.Fatalf("after the first pass: %v", v)
	}
	refused(t, "attach what is arriving", b.attach("v", 100, true), connect.CodeFailedPrecondition)

	a.write("v", "db/log", "one, two")
	ok(t, os.Remove(filepath.Join(DataPath(a.root, "v"), "old")))
	ok(t, a.detach("v", 1))
	a.copyTo(b, "v", first.started, 1, true)
	if v := b.get("v"); !v.Closed || v.Arriving {
		t.Fatalf("after the last pass: %v", v)
	}
	ok(t, b.attach("v", 2, true))
	if b.read("v", "db/big") != big || b.read("v", "db/log") != "one, two" || b.read("v", "old") != "" {
		t.Error("the files differ")
	}
	if got, _ := os.ReadFile(filepath.Join(b.root, "v", "init.json")); string(got) != `{"state":"done"}` {
		t.Errorf("init.json did not come along: %q", got)
	}
	refused(t, "the old machine attaches again", a.attach("v", 1, true), connect.CodeFailedPrecondition)

	// Back again, over the old copy.
	b.write("v", "db/log", "three")
	ok(t, b.detach("v", 3))
	ok(t, WriteIDs(filepath.Join(a.root, "v"), 1_000_000))
	b.copyTo(a, "v", 0, 3, true)
	if id, err := readIDs(filepath.Join(a.root, "v")); id != 0 || err != nil {
		t.Errorf("ids.json of the old copy is still there: %d, %v", id, err)
	}
	ok(t, a.attach("v", 4, true))
	if a.read("v", "db/log") != "three" || a.read("v", "db/big") != big {
		t.Error("the files differ after coming back")
	}
	ok(t, b.delete("v"))
}

func TestHalfAnImportStaysClosed(t *testing.T) {
	a, root := newMachine(t, Options{}, t.TempDir(), map[string]any{"transferChunkKiB": 16}), t.TempDir()
	a.create("v")
	a.write("v", "f", strings.Repeat("x", 200_000))
	s, err := a.export(t.Context(), "v", 0)
	ok(t, err)
	if len(s.data) < 10 {
		t.Fatalf("%d messages, want small ones", len(s.data))
	}
	b := newMachine(t, Options{}, root, nil)
	closed := func(what string) {
		t.Helper()
		b = newMachine(t, Options{}, root, nil)
		if v := b.get("v"); !v.Closed || !v.Arriving {
			t.Fatalf("%s: %v", what, v)
		}
		for _, f := range []uint64{0, 1, 2, 1000} {
			refused(t, what+": attach", b.attach("v", f, true), connect.CodeFailedPrecondition)
		}
		refused(t, what+": export of half a copy", func() error { _, err := b.export(t.Context(), "v", 0); return err }(), connect.CodeFailedPrecondition)
	}

	in := b.Import(t.Context())
	_ = in.Send(startMsg("v", 1))
	_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: s.data[0]}})
	_, err = in.CloseAndReceive()
	refused(t, "a stream without an end", err, connect.CodeAborted)
	closed("a stream without an end")

	refused(t, "half of the data", b.imports(t.Context(), "v", 1, &stream{data: s.data[:3], sum: s.sum}, true), connect.CodeAborted)
	closed("half of the data")

	refused(t, "no sum", b.imports(t.Context(), "v", 1, &stream{data: s.data}, true), connect.CodeInvalidArgument)
	closed("no sum")

	wrong := &volumev1.TreeSum{Digest: strings.Repeat("0", 64), Files: s.sum.Files, Bytes: s.sum.Bytes}
	refused(t, "a wrong sum", b.imports(t.Context(), "v", 1, &stream{data: s.data, sum: wrong}, true), connect.CodeDataLoss)
	closed("a wrong sum")

	ok(t, b.imports(t.Context(), "v", 1, s, false))
	closed("complete was not said")

	ctx, cancel := context.WithCancel(t.Context())
	in = b.Import(ctx)
	_ = in.Send(startMsg("v", 1))
	_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: s.data[0]}})
	cancel()
	_, _ = in.CloseAndReceive()
	time.Sleep(200 * time.Millisecond) // the cancelled one lets go
	closed("the core went away")

	// An arriving volume can be thrown away, and a whole import still works.
	ok(t, b.delete("v"))
	ok(t, b.imports(t.Context(), "v", 1, s, true))
	ok(t, b.attach("v", 2, true))
}

func TestAnOpenVolumeIsNeverWrittenOver(t *testing.T) {
	a, b := newMachine(t, Options{}, t.TempDir(), nil), newMachine(t, Options{}, t.TempDir(), nil)
	a.create("v")
	a.write("v", "f", "from a")
	b.create("v")
	b.write("v", "mine", "keep")
	s, err := a.export(t.Context(), "v", 0)
	ok(t, err)
	before, _ := os.ReadFile(filepath.Join(b.root, "v", "meta.json"))
	refused(t, "import into an open volume", b.imports(t.Context(), "v", 9, s, true), connect.CodeFailedPrecondition)
	after, _ := os.ReadFile(filepath.Join(b.root, "v", "meta.json"))
	if b.read("v", "mine") != "keep" || b.read("v", "f") != "" || !bytes.Equal(before, after) {
		t.Error("the refused import changed the volume")
	}
	ok(t, b.detach("v", 5))
	refused(t, "import with a lower fence than the volume's", b.imports(t.Context(), "v", 4, s, true), connect.CodeFailedPrecondition)
	if b.read("v", "mine") != "keep" || b.get("v").Arriving {
		t.Error("the refused import changed the volume")
	}
}

func TestOtherCallsDuringAnImport(t *testing.T) {
	a, b := newMachine(t, Options{}, t.TempDir(), nil), newMachine(t, Options{}, t.TempDir(), nil)
	a.create("v")
	a.write("v", "f", "data")
	s, err := a.export(t.Context(), "v", 0)
	ok(t, err)
	begin := func(fence uint64) (finish func() error) {
		in := b.Import(t.Context())
		ok(t, in.Send(startMsg("v", fence)))
		for i := 0; ; i++ { // until the driver has begun
			if g, err := b.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "v"})); err == nil && g.Msg.Volume.Arriving && g.Msg.Volume.Fence == fence {
				break
			}
			if i > 500 {
				t.Fatal("the import does not begin")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return func() error {
			for _, d := range s.data {
				_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: d}})
			}
			_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_End{End: &volumev1.ImportEnd{Complete: true, Sum: s.sum}}})
			_, err := in.CloseAndReceive()
			return err
		}
	}

	finish := begin(3)
	if v := b.create("v"); !v.Closed || !v.Arriving {
		t.Errorf("Create during an import: %v", v)
	}
	refused(t, "attach during an import", b.attach("v", 10, true), connect.CodeFailedPrecondition)
	refused(t, "delete during an import", b.delete("v"), connect.CodeUnavailable)
	refused(t, "a second import", b.imports(t.Context(), "v", 3, s, true), connect.CodeUnavailable)
	ok(t, finish())
	ok(t, b.attach("v", 4, true))

	// A newer decision while the files arrive: the copy is not used.
	ok(t, b.detach("v", 5))
	finish = begin(6)
	ok(t, b.detach("v", 7))
	refused(t, "an import that a newer decision overtook", finish(), connect.CodeFailedPrecondition)
	if v := b.get("v"); !v.Arriving || v.Fence != 7 {
		t.Errorf("after it: %v", v)
	}
}

// Whatever happens at the same time, a volume that can be read or attached is whole.
func TestCallsAtTheSameTimeNeverShowHalfACopy(t *testing.T) {
	a, b := newMachine(t, Options{}, t.TempDir(), nil), newMachine(t, Options{}, t.TempDir(), map[string]any{"transferWaitSeconds": 5})
	a.create("v")
	for i := range 20 {
		a.write("v", fmt.Sprintf("d%d/f%d", i%3, i), strings.Repeat("x", 5000*i))
	}
	s, err := a.export(t.Context(), "v", 0)
	ok(t, err)
	var wg sync.WaitGroup
	var mu sync.Mutex
	fence, whole := uint64(0), 0
	next := func() uint64 { mu.Lock(); defer mu.Unlock(); fence++; return fence }
	for range 4 {
		wg.Go(func() {
			for range 25 {
				switch rand.IntN(5) {
				case 0, 1:
					_ = b.imports(t.Context(), "v", next(), s, true)
				case 2:
					f := next()
					mine := func() bool { // open since this attach: anything in between has a higher number
						g, err := b.Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: "v"}))
						return err == nil && !g.Msg.Volume.Closed && g.Msg.Volume.Fence == f
					}
					if b.attach("v", f, true) != nil {
						continue
					}
					for i := range 20 {
						if n := len(b.read("v", fmt.Sprintf("d%d/f%d", i%3, i))); n != 5000*i && mine() {
							t.Errorf("an open volume misses data: file %d has %d bytes", i, n)
						}
					}
				case 3:
					_ = b.detach("v", next())
				case 4:
					if rand.IntN(3) == 0 {
						_ = b.delete("v")
					} else if got, err := b.export(t.Context(), "v", 0); err == nil {
						if got.sum.Digest != s.sum.Digest {
							t.Errorf("an export of something that is not whole: %v, want %v", got.sum, s.sum)
						}
						mu.Lock()
						whole++
						mu.Unlock()
					}
				}
			}
		})
	}
	wg.Wait()
	t.Log("whole copies seen:", whole)
}

func TestFilesOfAClosedVolumeStayAsTheyAre(t *testing.T) {
	m := newMachine(t, Options{}, t.TempDir(), nil)
	m.create("v")
	m.write("v", "f", "x")
	upload := func(during func()) error {
		s := m.WriteFile(t.Context())
		_ = s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{Target: "v", Path: "/up", Truncate: true}}})
		_ = s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte("1")}})
		for i := 0; i < 500 && during != nil && m.read("v", "up") == ""; i++ {
			time.Sleep(10 * time.Millisecond)
		}
		if during != nil {
			during()
		}
		_ = s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte("2")}})
		_, err := s.CloseAndReceive()
		return err
	}
	ok(t, upload(nil))
	ok(t, os.Remove(filepath.Join(DataPath(m.root, "v"), "up")))
	refused(t, "an upload while the volume is closed", upload(func() { ok(t, m.detach("v", 1)) }), connect.CodeAborted)
	refused(t, "an upload to a closed volume", upload(nil), connect.CodeFailedPrecondition)
	_, err := m.Files(t.Context(), connect.NewRequest(&filesv1.FilesRequest{Target: "v", Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: "/f"}}}))
	refused(t, "removing a file of a closed volume", err, connect.CodeFailedPrecondition)
	_, err = m.Files(t.Context(), connect.NewRequest(&filesv1.FilesRequest{Target: "v", Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: "/"}}}))
	ok(t, err)
	if m.read("v", "f") != "x" {
		t.Error("the file is gone")
	}
}

func TestTooManyFilesAndNoSpace(t *testing.T) {
	a := newMachine(t, Options{}, t.TempDir(), nil)
	a.create("v")
	for i := range 10 {
		a.write("v", fmt.Sprint(i), "x")
	}
	s, err := a.export(t.Context(), "v", 0)
	ok(t, err)
	few := newMachine(t, Options{}, t.TempDir(), map[string]any{"importMaxFiles": 5})
	refused(t, "more files than importMaxFiles", few.imports(t.Context(), "v", 1, s, true), connect.CodeResourceExhausted)
	if _, known := freeBytes(a.root); known {
		m := newMachine(t, Options{}, t.TempDir(), nil)
		ok(t, m.imports(t.Context(), "v", 1, s, false))
		full := newMachine(t, Options{}, m.root, map[string]any{"minFreeGiB": 1 << 20})
		refused(t, "less free than the floor", full.imports(t.Context(), "v", 1, s, true), connect.CodeResourceExhausted)
	}
}

// Two machines with the same storage (v/nfs).
func TestSharedStorage(t *testing.T) {
	root := t.TempDir()
	unlock, err := lockFile(t.Context(), filepath.Join(t.TempDir(), "l"), time.Second)
	if err != nil {
		t.Skip("no file locks here:", err)
	}
	unlock()
	o := Options{Shared: func(json.RawMessage) bool { return true }, Capabilities: func(c *volumev1.Capabilities) { c.Transfer = false }}
	a, b := newMachine(t, o, root, map[string]any{"transferWaitSeconds": 10}), newMachine(t, o, root, map[string]any{"transferWaitSeconds": 10})
	caps, err := a.GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	ok(t, err)
	if !caps.Msg.Capabilities.Shared || caps.Msg.Capabilities.Transfer {
		t.Errorf("capabilities: %v", caps.Msg.Capabilities)
	}
	_, err = a.export(t.Context(), "v", 0)
	refused(t, "a copy to the same storage", err, connect.CodeUnimplemented)

	a.create("v")
	ok(t, a.attach("v", 1, true))
	ok(t, a.detach("v", 2))
	refused(t, "deleting what the other machine will use", a.delete("v"), connect.CodeFailedPrecondition)
	ok(t, b.attach("v", 3, true))
	refused(t, "the machine that was away", a.attach("v", 2, true), connect.CodeFailedPrecondition)

	// Both change meta.json at the same time: the fence never goes back.
	var wg sync.WaitGroup
	for i, m := range []*machine{a, b} {
		wg.Go(func() {
			for n := uint64(10); n < 60; n++ {
				if m.attach("v", 2*n+uint64(i), true) == nil {
					if got, err := ReadMeta(root, "v"); err != nil || got.Fence < 2*n+uint64(i) {
						t.Errorf("fence %d was accepted, and then %v is stored (%v)", 2*n+uint64(i), got, err)
					}
				}
			}
		})
	}
	wg.Wait()
	if v := a.get("v"); v.Fence != 119 {
		t.Errorf("fence %d, want the highest given, 119", v.Fence)
	}
	ok(t, b.detach("v", 120))
	ok(t, b.attach("v", 121, true))
	_, err = b.Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: "v", WorkloadId: "w"}))
	ok(t, err)
	ok(t, b.delete("v"))
}

func TestImportNeedsAStart(t *testing.T) {
	m := newMachine(t, Options{}, t.TempDir(), nil)
	in := m.Import(t.Context())
	_, err := in.CloseAndReceive()
	refused(t, "nothing", err, connect.CodeInvalidArgument)
	in = m.Import(t.Context())
	_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: []byte("x")}})
	_, err = in.CloseAndReceive()
	refused(t, "data first", err, connect.CodeInvalidArgument)
	refused(t, "a bad id", m.imports(t.Context(), "../x", 1, &stream{}, true), connect.CodeInvalidArgument)
}

func TestChunksHaveOneSize(t *testing.T) {
	var got []int
	var all bytes.Buffer
	w := &chunkWriter{size: 10, send: func(b []byte) error { got = append(got, len(b)); all.Write(b); return nil }}
	want := strings.Repeat("abcdefg", 5)
	for _, p := range []string{want[:3], want[3:4], want[4:33], want[33:]} {
		if n, err := io.WriteString(w, p); err != nil || n != len(p) {
			t.Fatal(n, err)
		}
	}
	ok(t, w.flush())
	if all.String() != want || fmt.Sprint(got) != "[10 10 10 5]" {
		t.Errorf("%v %q", got, all.String())
	}
}
