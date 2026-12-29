package sshgw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/terminal"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// sftpFS serves SFTP (and so scp, which uses SFTP since OpenSSH 9) from a
// file browser target. Writes and deletes are audited like the browser's.
type sftpFS struct {
	ctx      context.Context
	t        *filebrowser.Target
	readOnly bool
	maxWrite int64
	maxBuf   int64 // out-of-order write data held while waiting for a gap
	audit    func(action string, meta map[string]any)
}

func (f *sftpFS) handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: f, FilePut: f, FileCmd: f, FileList: f}
}

// ---- reading ----

// Fileread opens a reader; reads at the next offset continue one stream,
// any other offset starts a new one.
func (f *sftpFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	fi, err := f.t.Stat(r.Context(), r.Filepath)
	if err != nil {
		return nil, sftpErr(err)
	}
	if fi.IsDir {
		return nil, fmt.Errorf("%s is a directory", r.Filepath)
	}
	return &reader{f: f, path: r.Filepath}, nil
}

type reader struct {
	f    *sftpFS
	path string
	mu   sync.Mutex
	rc   io.ReadCloser
	pos  int64
}

func (rd *reader) ReadAt(p []byte, off int64) (int, error) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if rd.rc == nil || off != rd.pos {
		if rd.rc != nil {
			_ = rd.rc.Close()
		}
		_, rc, err := rd.f.t.Open(rd.f.ctx, rd.path, off, 0)
		if err != nil {
			rd.rc = nil
			return 0, sftpErr(err)
		}
		rd.rc, rd.pos = rc, off
	}
	n, err := io.ReadFull(rd.rc, p)
	rd.pos += int64(n)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

func (rd *reader) Close() error {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if rd.rc != nil {
		return rd.rc.Close()
	}
	return nil
}

// ---- writing ----

func (f *sftpFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if f.readOnly {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	flags := r.Pflags()
	var offset int64
	if flags.Append {
		if fi, err := f.t.Stat(r.Context(), r.Filepath); err == nil {
			offset = int64(fi.Size) //nolint:gosec // sizes fit
		}
	}
	pr, pw := io.Pipe()
	w := &writer{pw: pw, pos: offset, held: map[int64][]byte{}, maxBuf: f.maxBuf, done: make(chan struct{})}
	go func() {
		info, err := f.t.Write(f.ctx, r.Filepath, pr, filebrowser.WriteOptions{Offset: offset, Exclusive: flags.Excl, Max: f.maxWrite})
		_ = pr.CloseWithError(err)
		w.err = err
		if err == nil && offset == 0 {
			f.audit("files.upload", map[string]any{"path": r.Filepath, "bytes": info.GetSize(), "source": "sftp"})
		}
		close(w.done)
	}()
	return w, nil
}

// writer turns SFTP's pipelined WriteAt calls (possibly out of order) into
// one sequential stream, holding early chunks until the gap before them fills.
type writer struct {
	mu     sync.Mutex
	pw     *io.PipeWriter
	pos    int64
	held   map[int64][]byte
	heldN  int64
	maxBuf int64
	done   chan struct{}
	err    error
}

func (w *writer) WriteAt(p []byte, off int64) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case off < w.pos:
		return 0, fmt.Errorf("rewriting bytes already written (offset %d, written %d) is not supported", off, w.pos)
	case off > w.pos:
		if w.heldN+int64(len(p)) > w.maxBuf {
			return 0, errors.New("too many out-of-order writes: use a client that writes in order (OpenSSH sftp, scp)")
		}
		w.held[off] = append([]byte(nil), p...)
		w.heldN += int64(len(p))
		return len(p), nil
	}
	if _, err := w.pw.Write(p); err != nil {
		return 0, err
	}
	w.pos += int64(len(p))
	for {
		next, ok := w.held[w.pos]
		if !ok {
			return len(p), nil
		}
		delete(w.held, w.pos)
		w.heldN -= int64(len(next))
		if _, err := w.pw.Write(next); err != nil {
			return 0, err
		}
		w.pos += int64(len(next))
	}
}

// TransferError comes before Close when the channel or the connection broke under an open upload,
// which must not pass for a whole file then.
func (w *writer) TransferError(err error) { _ = w.pw.CloseWithError(err) }

func (w *writer) Close() error {
	w.mu.Lock()
	gap := len(w.held) > 0
	w.mu.Unlock()
	if gap {
		_ = w.pw.CloseWithError(errors.New("the upload ended with a gap"))
	} else {
		_ = w.pw.Close()
	}
	<-w.done
	return sftpErr(w.err)
}

// ---- commands ----

func (f *sftpFS) Filecmd(r *sftp.Request) error {
	ctx := r.Context()
	if f.readOnly && r.Method != "Stat" {
		return sftp.ErrSSHFxPermissionDenied
	}
	switch r.Method {
	case "Setstat":
		flags := r.AttrFlags()
		attrs := r.Attributes()
		if flags.Permissions {
			if _, err := f.t.Chmod(ctx, r.Filepath, attrs.Mode&0o7777); err != nil {
				return sftpErr(err)
			}
		}
		if flags.Size && attrs.Size == 0 { // truncate (other sizes are ignored, like many servers do)
			if _, err := f.t.Write(ctx, r.Filepath, eofReader{}, filebrowser.WriteOptions{}); err != nil {
				return sftpErr(err)
			}
		}
		return nil // times and owners are not changed
	case "Rename":
		_, err := f.t.Rename(ctx, r.Filepath, r.Target, false)
		if err == nil {
			f.audit("files.rename", map[string]any{"from": r.Filepath, "to": r.Target, "source": "sftp"})
		}
		return sftpErr(err)
	case "PosixRename":
		_, err := f.t.Rename(ctx, r.Filepath, r.Target, true)
		if err == nil {
			f.audit("files.rename", map[string]any{"from": r.Filepath, "to": r.Target, "source": "sftp"})
		}
		return sftpErr(err)
	case "Rmdir", "Remove":
		err := f.t.Remove(ctx, r.Filepath, false)
		if err == nil {
			f.audit("files.delete", map[string]any{"path": r.Filepath, "source": "sftp"})
		}
		return sftpErr(err)
	case "Mkdir":
		_, err := f.t.Mkdir(ctx, r.Filepath, false)
		return sftpErr(err)
	case "Link", "Symlink":
		return sftp.ErrSSHFxOpUnsupported
	}
	return sftp.ErrSSHFxOpUnsupported
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// ---- listing ----

func (f *sftpFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	ctx := r.Context()
	switch r.Method {
	case "List":
		ls, err := f.t.List(ctx, r.Filepath, 0)
		if err != nil {
			return nil, sftpErr(err)
		}
		out := make(lister, 0, len(ls.Entries))
		for _, e := range ls.Entries {
			out = append(out, info{e})
		}
		return out, nil
	case "Stat":
		fi, err := f.t.Stat(ctx, r.Filepath)
		if err != nil {
			return nil, sftpErr(err)
		}
		fi.Name = path.Base(r.Filepath)
		return lister{info{fi}}, nil
	case "Readlink":
		dir, base := path.Split(r.Filepath)
		ls, err := f.t.List(ctx, dir, 0)
		if err != nil {
			return nil, sftpErr(err)
		}
		for _, e := range ls.Entries {
			if e.Name == base && e.IsLink {
				return lister{info{&filesv1.FileInfo{Name: e.LinkTarget}}}, nil
			}
		}
		return nil, sftp.ErrSSHFxNoSuchFile
	}
	return nil, sftp.ErrSSHFxOpUnsupported
}

type lister []os.FileInfo

func (l lister) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[off:])
	if n < len(out) {
		return n, io.EOF
	}
	return n, nil
}

// info is a FileInfo as os.FileInfo (with uid and gid for the client).
type info struct{ f *filesv1.FileInfo }

func (i info) Name() string       { return i.f.Name }
func (i info) Size() int64        { return int64(i.f.Size) } //nolint:gosec // sizes fit
func (i info) ModTime() time.Time { return time.UnixMilli(i.f.ModifiedMs) }
func (i info) IsDir() bool        { return i.f.IsDir && !i.f.IsLink }
func (i info) Sys() any           { return nil }
func (i info) Uid() uint32        { return i.f.Uid } //nolint:revive // the sftp interface's names
func (i info) Gid() uint32        { return i.f.Gid } //nolint:revive // the sftp interface's names
func (i info) Mode() fs.FileMode {
	m := fs.FileMode(i.f.Mode & 0o777)
	switch {
	case i.f.IsLink:
		m |= fs.ModeSymlink
	case i.f.IsDir:
		m |= fs.ModeDir
	case i.f.Special:
		m |= fs.ModeIrregular
	}
	return m
}

// sftpErr maps file browser problems to SFTP status codes.
func sftpErr(err error) error {
	if err == nil {
		return nil
	}
	var pr *terminal.Problem
	if errors.As(err, &pr) {
		switch pr.Code {
		case "not_found":
			return sftp.ErrSSHFxNoSuchFile
		case "denied":
			return sftp.ErrSSHFxPermissionDenied
		case "exists":
			return fmt.Errorf("%s: %w", pr.Detail, sftp.ErrSSHFxFailure)
		}
		return errors.New(pr.Title + ": " + pr.Detail)
	}
	if errors.Is(err, filebrowser.ErrTooLarge) {
		return errors.New("file too large: files.max_upload_bytes stops it")
	}
	return err
}
