// Package filebrowser is the file manager for a service's running
// filesystem and for volumes (D26, docs/17-adopted-features.md "File
// browser"). It finds the target (a replica through the container backend,
// or a volume through its driver, attached or not), applies the limits, and
// speaks kild.files.v1 to the component. The HTTP side is core/api/ops_fs.go;
// SFTP on the SSH gateway uses the same Target.
package filebrowser

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/terminal"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

var (
	envScopes = config.In(config.ScopeInstance, config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment)

	SetEnabled = config.NewBool("files.enabled", true,
		config.Desc("File browser", "Allow browsing services' and volumes' files in the dashboard, `kild files` and SFTP. Off: nobody can list or download files in this scope."), envScopes)
	SetReadOnly = config.NewBool("files.read_only", false,
		config.Desc("Read-only file browsing", "Allow listing and downloading but no uploads, edits, renames or deletes (e.g. for production)."), envScopes)
	SetMaxUpload = config.NewInt("files.max_upload_bytes", 1<<30,
		config.Desc("Largest upload", "Biggest file one upload may write. The dashboard sends big files in chunks (ui.files.upload_chunk_bytes); this caps the whole file."),
		config.UnitOf("bytes"), config.Range(1<<10, 1<<40), envScopes, config.ClientVisible())
	SetMaxEdit = config.NewInt("files.max_edit_bytes", 2<<20,
		config.Desc("Largest editable file", "Text files up to this size open in the editor; bigger ones are download-only."),
		config.UnitOf("bytes"), config.Range(1<<10, 64<<20), config.ClientVisible())
	SetMaxPreview = config.NewInt("files.max_preview_bytes", 20<<20,
		config.Desc("Largest preview", "Images, audio, video and PDFs up to this size are previewed in the dashboard."),
		config.UnitOf("bytes"), config.Range(1<<10, 1<<30), config.ClientVisible())
	SetListLimit = config.NewInt("files.list_limit", 5000,
		config.Desc("Entries per folder", "A folder listing stops after this many entries (sorted by name) and says it was cut short."), config.Range(10, 1_000_000))
	SetArchiveMaxBytes = config.NewInt("files.archive.max_bytes", 2<<30,
		config.Desc("Largest folder download", "A folder downloaded as .tar.gz stops after this many bytes of content; the archive then ends with KILD-TRUNCATED.txt saying so."),
		config.UnitOf("bytes"), config.Range(1<<20, 1<<42), envScopes)
	SetArchiveMaxFiles = config.NewInt("files.archive.max_files", 100_000,
		config.Desc("Most files in a folder download", "A folder download stops after this many files."), config.Range(1, 10_000_000))
)

// Target is what a file call works on.
type Target struct {
	Kind       string // service, volume
	ID         string // the workload handle, or the driver's volume id
	BackendID  string // component instance
	ResourceID string
	Name       string // display name
	Replica    *terminal.Replica
	Replicas   []terminal.Replica
	Mounts     []Mount // services: volumes and file mounts, for badges
	Database   bool    // a database's files: writing them while it runs corrupts it
	Ephemeral  bool    // services: what is written outside a mount is lost on the next deploy

	files func(context.Context, *connect.Request[filesv1.FilesRequest]) (*connect.Response[filesv1.FilesResponse], error)
	read  func(context.Context, *connect.Request[filesv1.ReadFileRequest]) (*connect.ServerStreamForClient[filesv1.ReadFileResponse], error)
	write func(context.Context) *connect.ClientStreamForClient[filesv1.WriteFileRequest, filesv1.WriteFileResponse]
}

// Mount is a persistent path inside a service.
type Mount struct {
	Path     string `json:"path"`
	Kind     string `json:"kind" doc:"volume or file"`
	Name     string `json:"name"`
	VolumeID string `json:"volumeId,omitempty" doc:"The volume resource's id."`
}

// Browser resolves targets.
type Browser struct {
	Store     store.Store
	Engine    *deploy.Engine
	Workloads *terminal.Workloads
}

func problem(status int, code, title, detail string) *terminal.Problem {
	return &terminal.Problem{Code: code, Title: title, Detail: detail, Status: status}
}

// Find resolves the target for a resource of doc in env (replica < 0: any).
func (b *Browser) Find(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string, replica int) (*Target, error) {
	res := doc.Resources[resID]
	if res == nil {
		return nil, problem(404, "not_found", "No such resource", resID+" is not in this environment.")
	}
	if res.Kind == domain.KindVolume {
		return b.volume(ctx, env, doc, resID, res)
	}
	if res.Kind == domain.KindVM {
		return nil, problem(409, "unsupported", "No file browser for virtual machines",
			"Kild does not reach into a machine's disk. Copy files over SSH (scp, sftp) with one of the machine's own keys, or use its console.")
	}
	wl, err := b.Workloads.Find(ctx, env.ID, res, resID, replica)
	if err != nil {
		return nil, err
	}
	if !wl.Caps.GetFiles() {
		return nil, problem(409, "unsupported", "No file access on this backend",
			fmt.Sprintf("The container backend %s does not offer file access (no files capability). Update the component, or use the Shell tab.", wl.BackendID))
	}
	t := &Target{Kind: "service", ID: wl.Replica.Handle, BackendID: wl.BackendID, ResourceID: resID, Name: res.Name, Replica: &wl.Replica,
		Replicas: wl.Replicas, Ephemeral: true, Database: res.Kind == domain.KindDatabase,
		files: wl.Backend.Files, read: wl.Backend.ReadFile, write: wl.Backend.WriteFile}
	for _, m := range wl.Snapshot.Volumes {
		t.Mounts = append(t.Mounts, Mount{Path: m.MountPath, Kind: "volume", Name: m.Name, VolumeID: m.VolumeID})
	}
	for _, f := range res.Files {
		t.Mounts = append(t.Mounts, Mount{Path: f.Path, Kind: "file", Name: path.Base(f.Path)})
	}
	return t, nil
}

func (b *Browser) volume(ctx context.Context, env *domain.Environment, doc *domain.Document, resID string, res *domain.Resource) (*Target, error) {
	driver := ""
	serving, err := b.Store.ServingDeployments(ctx, env.ID)
	if err != nil {
		return nil, err
	}
	for _, d := range serving { // a service using it knows which driver holds it
		snap := deploy.ReadSnapshot(d)
		for _, m := range snap.Volumes {
			if m.VolumeID == resID && snap.Bindings[deploy.KindVolume] != "" {
				driver = snap.Bindings[deploy.KindVolume]
			}
		}
	}
	if driver == "" {
		if driver, err = b.Engine.DefaultVolumeDriver(ctx, env, doc); err != nil {
			return nil, err
		}
	}
	if driver == "" {
		return nil, problem(409, "backend", "No volume driver", "No volume driver is configured for this environment. Add one in Settings → Components.")
	}
	v, err := b.Engine.Components().Volume(driver)
	if err != nil {
		return nil, problem(503, "backend", "Volume driver unreachable", err.Error())
	}
	caps, err := v.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	if err != nil {
		return nil, problem(503, "backend", "Volume driver unreachable", fmt.Sprintf("%s did not answer: %v. Check it in Settings → Components.", driver, err))
	}
	if !caps.Msg.Capabilities.GetFiles() {
		return nil, problem(409, "unsupported", "No file access on this volume driver",
			fmt.Sprintf("%s does not offer file access (no files capability). Attach the volume to a running service and browse it from the service's Files tab.", driver))
	}
	id := deploy.VolumeKey(env.ID, resID)
	if _, err := v.Get(ctx, connect.NewRequest(&volumev1.GetRequest{VolumeId: id})); connect.CodeOf(err) == connect.CodeNotFound {
		return nil, problem(409, "not_created", "This volume is empty",
			"It has not been created yet: a volume is created on the first deploy of a service it is attached to. Attach it to a service and deploy.")
	}
	t := &Target{Kind: "volume", ID: id, BackendID: driver, ResourceID: resID, Name: res.Name, files: v.Files, read: v.ReadFile, write: v.WriteFile}
	for _, other := range doc.Resources {
		if other.Kind != domain.KindDatabase {
			continue
		}
		for _, va := range other.Volumes {
			if va.Volume == resID {
				t.Database = true
			}
		}
	}
	return t, nil
}

func (t *Target) do(ctx context.Context, r *filesv1.FilesRequest) (*filesv1.FilesResponse, error) {
	r.Target = t.ID
	res, err := t.files(ctx, connect.NewRequest(r))
	if err != nil {
		return nil, Err(err)
	}
	return res.Msg, nil
}

// List lists a directory.
func (t *Target) List(ctx context.Context, p string, limit int) (*filesv1.FilesResponse, error) {
	return t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_List{List: &filesv1.ListOp{Path: p, Limit: uint32(max(limit, 0))}}}) //nolint:gosec // bounded by config
}

// Stat describes a path (following symlinks).
func (t *Target) Stat(ctx context.Context, p string) (*filesv1.FileInfo, error) {
	res, err := t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_Stat{Stat: &filesv1.StatOp{Path: p}}})
	if err != nil {
		return nil, err
	}
	return res.Info, nil
}

// Mkdir makes a directory.
func (t *Target) Mkdir(ctx context.Context, p string, parents bool) (*filesv1.FileInfo, error) {
	res, err := t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_Mkdir{Mkdir: &filesv1.MkdirOp{Path: p, Parents: parents}}})
	if err != nil {
		return nil, err
	}
	return res.Info, nil
}

// Rename moves a path.
func (t *Target) Rename(ctx context.Context, from, to string, overwrite bool) (*filesv1.FileInfo, error) {
	res, err := t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_Rename{Rename: &filesv1.RenameOp{From: from, To: to, Overwrite: overwrite}}})
	if err != nil {
		return nil, err
	}
	return res.Info, nil
}

// Remove deletes a path.
func (t *Target) Remove(ctx context.Context, p string, recursive bool) error {
	_, err := t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_Remove{Remove: &filesv1.RemoveOp{Path: p, Recursive: recursive}}})
	return err
}

// Chmod changes permission bits.
func (t *Target) Chmod(ctx context.Context, p string, mode uint32) (*filesv1.FileInfo, error) {
	res, err := t.do(ctx, &filesv1.FilesRequest{Op: &filesv1.FilesRequest_Chmod{Chmod: &filesv1.ChmodOp{Path: p, Mode: mode}}})
	if err != nil {
		return nil, err
	}
	return res.Info, nil
}

// Open streams a file from offset (length 0: to the end). The info comes
// first; the reader yields the content.
func (t *Target) Open(ctx context.Context, p string, offset, length int64) (*filesv1.FileInfo, io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	s, err := t.read(ctx, connect.NewRequest(&filesv1.ReadFileRequest{Target: t.ID, Path: p, Offset: offset, Length: length}))
	if err != nil {
		cancel()
		return nil, nil, Err(err)
	}
	if !s.Receive() {
		err := s.Err()
		cancel()
		if err == nil {
			err = errors.New("the component sent nothing")
		}
		return nil, nil, Err(err)
	}
	first := s.Msg()
	return first.Info, &streamReader{s: s, buf: first.Data, cancel: cancel}, nil
}

type streamReader struct {
	s      *connect.ServerStreamForClient[filesv1.ReadFileResponse]
	buf    []byte
	cancel context.CancelFunc
}

func (r *streamReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if !r.s.Receive() {
			if err := r.s.Err(); err != nil {
				return 0, Err(err)
			}
			return 0, io.EOF
		}
		r.buf = r.s.Msg().Data
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *streamReader) Close() error {
	r.cancel()
	return r.s.Close()
}

// WriteOptions say how Write treats an existing file.
type WriteOptions struct {
	Offset    int64 // > 0: write over the file from here (a later chunk); 0: replace it
	Exclusive bool  // fail when the file exists
	Mode      uint32
	Max       int64 // refuse more than this many bytes in total (offset included)
}

// sendErr keeps the component's answer: a Send that hits io.EOF means the
// component already replied, and CloseAndReceive holds why (connect-go docs).
func sendErr(send, closeErr error) error {
	if closeErr != nil && errors.Is(send, io.EOF) {
		return closeErr
	}
	return errors.Join(send, closeErr)
}

// ErrTooLarge is returned when a write passes WriteOptions.Max.
var ErrTooLarge = errors.New("too large")

// Write writes r to p. When r breaks off or is too large the call is left without ending the request, not even
// after cancel: the end can overtake the reset, and the component would take what it has for the whole file.
func (t *Target) Write(ctx context.Context, p string, r io.Reader, o WriteOptions) (*filesv1.FileInfo, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := t.write(ctx)
	if err := s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{
		Target: t.ID, Path: p, Mode: o.Mode, Exclusive: o.Exclusive, Truncate: o.Offset == 0, Offset: o.Offset}}}); err != nil {
		_, rerr := s.CloseAndReceive()
		return nil, Err(sendErr(err, rerr))
	}
	buf := make([]byte, 64<<10)
	total := o.Offset
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if o.Max > 0 && total > o.Max {
				return nil, ErrTooLarge
			}
			if err := s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: append([]byte(nil), buf[:n]...)}}); err != nil {
				_, cerr := s.CloseAndReceive()
				return nil, Err(sendErr(err, cerr))
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	res, err := s.CloseAndReceive()
	if err != nil {
		return nil, Err(err)
	}
	return res.Msg.Info, nil
}

// Archive writes dir as a .tar.gz to w, stopping at the limits with a note.
func (t *Target) Archive(ctx context.Context, dir string, w io.Writer, maxBytes int64, maxFiles int, listLimit int) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	var bytes int64
	files := 0
	stop := ""
	var walk func(rel string) error
	walk = func(rel string) error {
		ls, err := t.List(ctx, path.Join(dir, rel), listLimit)
		if err != nil {
			return err
		}
		for _, e := range ls.Entries {
			if stop != "" {
				return nil
			}
			name := path.Join(rel, e.Name)
			hdr := &tar.Header{Name: name, Mode: int64(e.Mode), ModTime: time.UnixMilli(e.ModifiedMs), Uid: int(e.Uid), Gid: int(e.Gid)}
			switch {
			case e.Special:
				continue
			case e.IsLink:
				hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.LinkTarget
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
			case e.IsDir:
				hdr.Typeflag, hdr.Name = tar.TypeDir, name+"/"
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				if err := walk(name); err != nil {
					return err
				}
			default:
				if files++; files > maxFiles {
					stop = fmt.Sprintf("stopped after %d files (files.archive.max_files)", maxFiles)
					return nil
				}
				if bytes+int64(e.Size) > maxBytes { //nolint:gosec // sizes fit
					stop = fmt.Sprintf("stopped before %s: the archive would pass %d bytes (files.archive.max_bytes)", name, maxBytes)
					return nil
				}
				info, rc, err := t.Open(ctx, path.Join(dir, name), 0, 0)
				if err != nil {
					continue // vanished or unreadable: skip it
				}
				hdr.Typeflag, hdr.Size = tar.TypeReg, int64(info.Size) //nolint:gosec // sizes fit
				if err := tw.WriteHeader(hdr); err != nil {
					_ = rc.Close()
					return err
				}
				n, err := io.CopyN(tw, rc, hdr.Size) // a file that grew is cut at its listed size
				_ = rc.Close()
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}
				for ; n < hdr.Size; n++ { // a file that shrank is padded, keeping the archive valid
					if _, err := tw.Write([]byte{0}); err != nil {
						return err
					}
				}
				bytes += hdr.Size
			}
		}
		if ls.Truncated && stop == "" {
			stop = fmt.Sprintf("%s has more entries than files.list_limit (%d); the rest were left out", path.Join(dir, rel), listLimit)
		}
		return nil
	}
	err := walk("")
	if stop != "" && err == nil {
		note := []byte("This archive is incomplete: " + stop + ".\nRaise the limit in Settings → Config, or download smaller folders.\n")
		_ = tw.WriteHeader(&tar.Header{Name: "KILD-TRUNCATED.txt", Mode: 0o644, Size: int64(len(note)), ModTime: time.Now(), Typeflag: tar.TypeReg})
		_, _ = tw.Write(note)
	}
	if cerr := tw.Close(); err == nil {
		err = cerr
	}
	if cerr := gz.Close(); err == nil {
		err = cerr
	}
	return err
}

// Err turns a component error into a Problem a person can act on.
func Err(err error) error {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return err
	}
	msg := ce.Message()
	switch ce.Code() {
	case connect.CodeNotFound:
		return problem(404, "not_found", "Not found", msg+". It may have been moved or deleted; refresh the folder.")
	case connect.CodeAlreadyExists:
		return problem(409, "exists", "Already exists", msg+". Pick another name, or overwrite it.")
	case connect.CodePermissionDenied:
		return problem(403, "denied", "Not allowed", msg)
	case connect.CodeFailedPrecondition:
		return problem(409, "precondition", "Can't do that here", msg)
	case connect.CodeInvalidArgument:
		return problem(400, "invalid", "Invalid request", msg)
	case connect.CodeResourceExhausted:
		return problem(507, "full", "Out of space", msg+". Grow the volume (volume panel → Resize) or free some space.")
	case connect.CodeUnimplemented:
		return problem(409, "unsupported", "Not supported", "The component does not offer file access: "+msg)
	case connect.CodeUnavailable:
		return problem(503, "backend", "Component unreachable", msg+". Check it in Settings → Components.")
	}
	return problem(502, "backend", "The component failed", msg)
}

// Clean normalises a request path.
func Clean(p string) string {
	if p == "" {
		return "/"
	}
	return path.Clean("/" + p)
}
