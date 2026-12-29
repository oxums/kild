package dir

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sync/semaphore"

	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
	"github.com/lu2000luk/kild/plugins/volume/tree"
)

// A volume on its way to another machine (D356): Export at the source, Import
// at the target. What the stream is and what the sums prove is in package
// tree; here is what happens to the volume around it.
//
// The order is what makes it safe. An import first writes "arriving" to
// meta.json and waits until that is on the disk, then touches the files, then
// syncs them, compares the sums, and only then takes "arriving" away. Whatever
// stops in between leaves a volume that nothing mounts and no fence opens.

// Files next to a volume's data that travel with it or belong to the copy.
const (
	initFile  = "init.json"  // c/container: whether the image's files were put into the volume
	idsFile   = "ids.json"   // c/container: the owner ids of the files, see WriteIDs
	indexFile = "export.idx" // what the last pass of an export sent; the next first pass replaces it
)

// TransferConfig are the settings of Export and Import; 0 is the default.
type TransferConfig struct {
	TransferChunkKiB    int     `json:"transferChunkKiB"`
	ImportMaxFiles      int64   `json:"importMaxFiles"`
	TransferWaitSeconds float64 `json:"transferWaitSeconds"`
}

// TransferProps are their properties in an instance schema.
const TransferProps = `"transferChunkKiB": {"type": "integer", "default": 256, "minimum": 16, "maximum": 2048, "title": "Copy message size",
      "description": "How much of a volume goes into one message when it is copied to another machine. Larger is a little faster on a fast network and uses more memory.", "x-ui": {"group": "Moving to another machine", "order": 20, "unit": "KiB", "advanced": true}},
    "importMaxFiles": {"type": "integer", "default": 100000000, "minimum": 1000, "maximum": 10000000000, "title": "Most files in a moved volume",
      "description": "A copy from another machine with more files and folders than this is refused, so that a broken one cannot use up the disk's inodes.", "x-ui": {"group": "Moving to another machine", "order": 21, "advanced": true}},
    "transferWaitSeconds": {"type": "number", "default": 30, "minimum": 1, "maximum": 3600, "title": "Wait for a running copy",
      "description": "A copy, or a deletion, waits this long for another copy of the same volume to end before it gives up.", "x-ui": {"group": "Moving to another machine", "order": 22, "unit": "s", "advanced": true}}`

func (c TransferConfig) chunk() int {
	if c.TransferChunkKiB <= 0 {
		return 256 << 10
	}
	return c.TransferChunkKiB << 10
}

func (c TransferConfig) maxFiles() int64 {
	if c.ImportMaxFiles <= 0 {
		return 100_000_000
	}
	return c.ImportMaxFiles
}

func (c TransferConfig) wait() time.Duration {
	if c.TransferWaitSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.TransferWaitSeconds * float64(time.Second))
}

// Transfer is Export and Import for a driver that keeps the files of a volume
// in <root>/<id>/data (v/dir and the drivers of package cow).
type Transfer struct {
	Log *slog.Logger
	// State is the driver's settings and root, or why it has none yet.
	State func() (TransferConfig, string, error)
	// Mu is the driver's lock. It is held while meta.json is read and written,
	// never while files are copied.
	Mu       *sync.Mutex
	Validate func(*volumev1.VolumeSpec) error
	// Create makes an empty volume with m as its meta.json. Mu is held.
	Create func(ctx context.Context, m *Meta) error
	// Grow gives the volume at least size bytes and sets m.SizeBytes. Mu is held.
	Grow func(ctx context.Context, m *Meta, size uint64) error
	// Free is how many bytes may still be written; false when unknown.
	Free func(ctx context.Context) (int64, bool)
	// Changed is told that a volume's files are others now. Mu is held.
	Changed func(id string)
	// Fault breaks imports on purpose (v/fake). It is asked with FaultCut when
	// one begins and with FaultSum when a complete one is compared. nil: never.
	Fault func(what string) bool

	mu    sync.Mutex
	locks map[string]*volumeLock
}

// What Transfer.Fault is asked for.
const (
	FaultCut = "cut" // stop half way
	FaultSum = "sum" // the sums differ
)

// volumeLock keeps Import, Export and Delete of one volume apart: several
// exports, or one of the others.
type volumeLock struct {
	sem   *semaphore.Weighted
	users int
}

const whole = math.MaxInt32

// Lock waits until nothing else copies or deletes volume id. alone: nor
// exports it. It must be taken before Mu.
func (t *Transfer) Lock(ctx context.Context, id string, alone bool) (unlock func(), err error) {
	c, _, err := t.State()
	if err != nil {
		return nil, err
	}
	n := int64(1)
	if alone {
		n = whole
	}
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*volumeLock{}
	}
	l := t.locks[id]
	if l == nil {
		l = &volumeLock{sem: semaphore.NewWeighted(whole)}
		t.locks[id] = l
	}
	l.users++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(t.locks, id)
		}
	}
	wctx, cancel := context.WithTimeout(ctx, c.wait())
	defer cancel()
	if err := l.sem.Acquire(wctx, n); err != nil {
		leave()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf(
			"volume %s is being copied right now, and that did not end within %s (transferWaitSeconds). Try again when the copy is done, or cancel it: kild volumes move <volume> --cancel", id, c.wait()))
	}
	return func() { l.sem.Release(n); leave() }, nil
}

// load reads a volume; callers hold Mu.
func (t *Transfer) load(root, id string) (*Meta, error) {
	if !ValidID(id) {
		return nil, badID(id)
	}
	m, err := ReadMeta(root, id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no volume %q", id))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return m, nil
}

// ---- export ----

// Export sends a volume's files. It runs while the volume is in use, and of a
// closed one. Half a copy is not exported: at the other end it would look whole.
func (t *Transfer) Export(ctx context.Context, req *connect.Request[volumev1.ExportRequest], stream *connect.ServerStream[volumev1.ExportResponse]) error {
	c, root, err := t.State()
	if err != nil {
		return err
	}
	id := req.Msg.VolumeId
	unlock, err := t.Lock(ctx, id, false)
	if err != nil {
		return err
	}
	defer unlock()
	started := time.Now().UnixMilli()
	t.Mu.Lock()
	m, err := t.load(root, id)
	t.Mu.Unlock()
	if err != nil {
		return err
	}
	if m.Arriving {
		return m.ClosedErr()
	}
	dir := filepath.Join(root, id)
	o := tree.ExportOptions{StartedMs: started, SinceMs: req.Msg.ChangedSinceMs, Index: filepath.Join(dir, indexFile), Closed: m.Closed, Log: t.Log.With("volume", id)}
	if o.IDBase, err = readIDs(dir); err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if o.Extra, err = os.ReadFile(filepath.Join(dir, initFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return connect.NewError(connect.CodeInternal, err)
	}
	if err := stream.Send(&volumev1.ExportResponse{StartedAtMs: started}); err != nil {
		return err
	}
	w := &chunkWriter{size: c.chunk(), send: func(b []byte) error { return stream.Send(&volumev1.ExportResponse{Data: b}) }}
	sum, err := tree.Export(ctx, w, DataPath(root, id), o)
	if err == nil {
		err = w.flush()
	}
	if err != nil {
		t.Log.Warn("sending a volume to another machine failed", "volume", id, "err", err)
		return coded(err)
	}
	return stream.Send(&volumev1.ExportResponse{Sum: sumProto(sum)})
}

// chunkWriter gathers what is written into messages of one size.
type chunkWriter struct {
	size int
	buf  []byte
	send func([]byte) error
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		k := min(len(p), w.size-len(w.buf))
		w.buf, p = append(w.buf, p[:k]...), p[k:]
		if len(w.buf) == w.size {
			if err := w.flush(); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

func (w *chunkWriter) flush() error {
	if len(w.buf) == 0 {
		return nil
	}
	err := w.send(w.buf)
	w.buf = w.buf[:0]
	return err
}

func sumProto(s tree.Sum) *volumev1.TreeSum {
	return &volumev1.TreeSum{Digest: s.Digest, Files: s.Files, Bytes: s.Bytes}
}

func coded(err error) error {
	var c *connect.Error
	if errors.As(err, &c) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return connect.NewError(connect.CodeInternal, err)
}

// ---- import ----

// Import makes a volume hold what an Export sent.
func (t *Transfer) Import(ctx context.Context, stream *connect.ClientStream[volumev1.ImportRequest]) (*connect.Response[volumev1.ImportResponse], error) {
	c, root, err := t.State()
	if err != nil {
		return nil, err
	}
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("an import begins with a start message, and none came"))
	}
	start := stream.Msg().GetStart()
	if start == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("an import begins with a start message that names the volume; something else came first"))
	}
	if err := t.Validate(start.GetSpec()); err != nil {
		return nil, err
	}
	id := start.Spec.VolumeId
	unlock, err := t.Lock(ctx, id, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := t.begin(ctx, root, start); err != nil {
		return nil, err
	}
	// Until the first start gives them to a user namespace the files belong to
	// this machine's own users, root's setuid programs too: nobody else gets in.
	if err := os.Chmod(filepath.Join(root, id), 0o700); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	sum, err := t.receive(ctx, c, root, start, stream)
	t.Mu.Lock()
	t.Changed(id)
	t.Mu.Unlock()
	if err != nil {
		t.Log.Warn("a copy from another machine did not arrive whole; the volume stays closed", "volume", id, "err", err)
		return nil, coded(err)
	}
	return connect.NewResponse(&volumev1.ImportResponse{Sum: sumProto(sum)}), nil
}

// begin makes the volume, or marks the closed one that is there, as arriving.
// Nothing about its files has changed when it fails.
func (t *Transfer) begin(ctx context.Context, root string, start *volumev1.ImportStart) error {
	spec, dir := start.Spec, filepath.Join(root, start.Spec.VolumeId)
	t.Mu.Lock()
	defer t.Mu.Unlock()
	m, err := t.load(root, spec.VolumeId)
	if connect.CodeOf(err) == connect.CodeNotFound {
		made := start.CreatedAtMs
		if made == 0 {
			made = time.Now().UnixMilli()
		}
		return t.Create(ctx, &Meta{VolumeID: spec.VolumeId, SizeBytes: spec.SizeBytes, CreatedMs: made, Labels: spec.Labels,
			Fence: start.Fence, Closed: true, Arriving: true})
	}
	switch {
	case err != nil:
		return err
	case !m.Closed:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s exists on this machine and is open, so its files may be in use: a copy never writes over them. "+
				"If the data here is not needed, delete the volume on this machine first; if it is the newer one, go on with it: kild volumes move <volume> --to <this node> --use-copy", m.VolumeID))
	case m.Group != "":
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("volume %s is in size group %s, and a volume of a group stays on its machine. Take it out of the group first (Volume, Settings)", m.VolumeID, m.Group))
	case start.Fence < m.Fence:
		return m.oldFence(start.Fence)
	}
	m.Fence, m.Arriving = start.Fence, true
	if start.CreatedAtMs > 0 {
		m.CreatedMs = min(m.CreatedMs, start.CreatedAtMs)
	}
	if spec.Labels != nil {
		m.Labels = spec.Labels
	}
	if spec.SizeBytes > m.SizeBytes {
		if err := t.Grow(ctx, m, spec.SizeBytes); err != nil {
			return err
		}
	}
	if err := WriteMeta(dir, m); err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	// From here on the files have the owners of the stream, not those of this machine.
	if err := os.Remove(filepath.Join(dir, idsFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return connect.NewError(connect.CodeInternal, err)
	}
	return nil
}

// receive writes the files and, when the import is complete and its sum
// right, ends the volume's arrival.
func (t *Transfer) receive(ctx context.Context, c TransferConfig, root string, start *volumev1.ImportStart, stream *connect.ClientStream[volumev1.ImportRequest]) (tree.Sum, error) {
	id := start.Spec.VolumeId
	in := &importReader{stream: stream, cut: t.Fault != nil && t.Fault(FaultCut)}
	o := tree.ImportOptions{MaxFiles: c.maxFiles(), Log: t.Log.With("volume", id), Free: func() (int64, error) {
		if free, ok := t.Free(ctx); ok {
			return free, nil
		}
		return math.MaxInt64, nil // unknown: the write itself says when it is full
	}}
	sum, extra, err := tree.Import(ctx, in, DataPath(root, id), o)
	if err != nil {
		return sum, err
	}
	want := in.end.Sum
	wrong := in.end.Complete && t.Fault != nil && t.Fault(FaultSum)
	switch {
	case want == nil && in.end.Complete:
		return sum, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the copy of volume %s is said to be complete, but the source's sum is missing: without it nobody knows whether it is", id))
	case want != nil && (want.Digest != sum.Digest || want.Files != sum.Files || want.Bytes != sum.Bytes) || wrong:
		return sum, connect.NewError(connect.CodeDataLoss, fmt.Errorf(
			"the copy of volume %s is not the same as the source: %d files with %d bytes arrived, %d with %d were sent, and the sums differ. It stays closed and is not used; the source is unharmed. "+
				"Copy it again in full. If that fails too, this machine's filesystem may not keep something the source has (times to the nanosecond, extended attributes): use the same kind on both",
			id, sum.Files, sum.Bytes, want.GetFiles(), want.GetBytes()))
	case !in.end.Complete:
		return sum, nil
	}
	return sum, t.arrived(root, start, extra)
}

// arrived ends an import: the files are whole and on the disk.
func (t *Transfer) arrived(root string, start *volumev1.ImportStart, extra []byte) error {
	t.Mu.Lock()
	defer t.Mu.Unlock()
	m, err := t.load(root, start.Spec.VolumeId)
	if err != nil {
		return err
	}
	if m.Fence > start.Fence || !m.Arriving {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"volume %s was moved or started again while this copy of it arrived (copy %d, last %d), so the copy is not used. If the volume should be on this machine, start the move again: kild volumes move <volume> --to <node>", m.VolumeID, start.Fence, m.Fence))
	}
	dir := filepath.Join(root, m.VolumeID)
	if len(extra) > 0 {
		err = replaceFile(filepath.Join(dir, initFile), extra)
	} else if err = os.Remove(filepath.Join(dir, initFile)); errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err == nil {
		m.Arriving = false // still closed: the core opens it with a higher fence
		err = WriteMeta(dir, m)
	}
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	t.Log.Info("a volume arrived from another machine", "volume", m.VolumeID, "fence", m.Fence)
	return nil
}

// importReader is the data of an import as a stream. It ends with io.EOF only
// after the end message.
type importReader struct {
	stream *connect.ClientStream[volumev1.ImportRequest]
	data   []byte
	end    *volumev1.ImportEnd
	cut    bool // stop in the middle of the first message
	err    error
}

func (r *importReader) Read(p []byte) (int, error) {
	for len(r.data) == 0 && r.err == nil {
		r.next()
	}
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *importReader) next() {
	if !r.stream.Receive() {
		if r.err = r.stream.Err(); r.err == nil {
			r.err = io.ErrUnexpectedEOF
		}
		return
	}
	switch m := r.stream.Msg().Msg.(type) {
	case *volumev1.ImportRequest_Data:
		r.data = m.Data
		if r.cut {
			r.data, r.err = m.Data[:len(m.Data)/2], io.ErrUnexpectedEOF
		}
	case *volumev1.ImportRequest_End:
		r.end, r.err = m.End, io.EOF
		if r.end == nil {
			r.end = &volumev1.ImportEnd{}
		}
	default:
		r.err = connect.NewError(connect.CodeInvalidArgument, errors.New("an import has one start message, then data, then one end message; something else came"))
	}
}

// ---- owner ids ----

// idsRecord is ids.json.
type idsRecord struct {
	Base uint32 `json:"base"`
}

// WriteIDs notes that the files of the volume in volumeDir belong to a user
// namespace whose ids start at base on this machine. A container backend calls
// it before it gives the files such owners. Export needs it: another machine
// has other ranges, so owners are sent as they are inside the container.
func WriteIDs(volumeDir string, base uint32) error {
	if have, err := readIDs(volumeDir); err == nil && have == base {
		return nil
	}
	data, _ := json.Marshal(idsRecord{Base: base})
	return replaceFile(filepath.Join(volumeDir, idsFile), data)
}

// readIDs is what WriteIDs noted, 0 when there is nothing: the owners are sent
// as they are then, and the target's backend shifts them.
func readIDs(volumeDir string) (uint32, error) {
	data, err := os.ReadFile(filepath.Join(volumeDir, idsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var r idsRecord
	if err := json.Unmarshal(data, &r); err != nil {
		return 0, fmt.Errorf("%s is damaged: %w. Start the volume's service once, which writes it again", filepath.Join(volumeDir, idsFile), err)
	}
	return r.Base, nil
}
