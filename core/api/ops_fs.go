package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/filebrowser"
	"github.com/lu2000luk/kild/core/terminal"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// FileEntry is one file or directory.
type FileEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
	Mode       uint32 `json:"mode" doc:"Permission bits (0o755 is 493)."`
	ModeText   string `json:"modeText" doc:"Like ls -l: drwxr-xr-x."`
	ModifiedMs int64  `json:"modifiedMs"`
	UID        uint32 `json:"uid"`
	GID        uint32 `json:"gid"`
	IsDir      bool   `json:"isDir"`
	IsLink     bool   `json:"isLink"`
	LinkTarget string `json:"linkTarget,omitempty"`
	Special    bool   `json:"special" doc:"A device, socket, pipe or a /proc, /sys, /dev path: listed, never opened."`
	Persistent bool   `json:"persistent" doc:"Inside a volume or a file mount: survives a redeploy. Always true for a volume."`
	Mount      string `json:"mount,omitempty" doc:"volume or file when this path is where one is mounted."`
	Sealed     bool   `json:"sealed,omitempty" doc:"A file mount holding a sealed secret: reading it needs the editor role."`
}

// FileTargetView describes what is being browsed and the limits.
type FileTargetView struct {
	Kind       string              `json:"kind" doc:"service or volume."`
	ResourceID string              `json:"resourceId"`
	Name       string              `json:"name"`
	Replica    *int                `json:"replica,omitempty"`
	Replicas   []terminal.Replica  `json:"replicas,omitempty"`
	Mounts     []filebrowser.Mount `json:"mounts,omitempty"`
	Database   bool                `json:"database" doc:"These are a database's files: writing them while it runs corrupts it."`
	Ephemeral  bool                `json:"ephemeral" doc:"What is written outside a mount is lost on the next deploy."`
	ReadOnly   bool                `json:"readOnly" doc:"Writes are off here (files.read_only, or no editor role)."`
	MaxUpload  int                 `json:"maxUploadBytes"`
	MaxEdit    int                 `json:"maxEditBytes"`
	MaxPreview int                 `json:"maxPreviewBytes"`
}

// FileListing is a directory listing.
type FileListing struct {
	Path      string         `json:"path"`
	Entries   []FileEntry    `json:"entries"`
	Truncated bool           `json:"truncated" doc:"The folder has more entries than files.list_limit."`
	Target    FileTargetView `json:"target"`
}

type fsTarget struct {
	t     *filebrowser.Target
	env   *domain.Environment
	pr    *domain.Project
	res   *domain.Resource
	chain config.Chain
	write bool // the caller may write here
}

// fsFind authorises the caller and resolves the target. Reading needs
// deploy, writing needs edit (docs/17 "read and write are separate").
func (s *Server) fsFind(ctx context.Context, p *auth.Principal, id string, replica int, write bool) (*fsTarget, error) {
	if isSandboxID(id) { // a sandbox's files (ops_sandbox.go, D90)
		return s.sandboxFS(ctx, p, id, write)
	}
	act := authz.Deploy
	if write {
		act = authz.Edit
	}
	e, pr, head, res, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, err
	}
	chain := accessChain(e, pr)
	if !filebrowser.SetEnabled.Get(s.cfg, chain) {
		return nil, problem(http.StatusForbidden, "files_disabled", "The file browser is off here",
			"files.enabled is off for this environment. An admin can turn it on in Settings → Config.")
	}
	ro := filebrowser.SetReadOnly.Get(s.cfg, chain)
	if write && ro {
		return nil, problem(http.StatusForbidden, "read_only", "Files are read-only here",
			"files.read_only is on for this environment: you can browse and download, not change files. An admin can turn it off in Settings → Config.")
	}
	t, err := s.access.files.Find(ctx, e, head.Document, id, replica)
	if err != nil {
		return nil, err
	}
	canWrite := write
	if !write && !ro {
		canWrite, _ = s.Authz.Can(ctx, p, authz.Edit, authz.EnvResource(e, pr))
	}
	return &fsTarget{t: t, env: e, pr: pr, res: res, chain: chain, write: canWrite}, nil
}

func (f *fsTarget) view(s *Server) FileTargetView {
	v := FileTargetView{Kind: f.t.Kind, ResourceID: f.t.ResourceID, Name: f.t.Name, Replicas: f.t.Replicas, Mounts: f.t.Mounts,
		Database: f.t.Database, Ephemeral: f.t.Ephemeral, ReadOnly: !f.write,
		MaxUpload: filebrowser.SetMaxUpload.Get(s.cfg, f.chain), MaxEdit: filebrowser.SetMaxEdit.Get(s.cfg, f.chain), MaxPreview: filebrowser.SetMaxPreview.Get(s.cfg, f.chain)}
	if f.t.Replica != nil {
		i := f.t.Replica.Index
		v.Replica = &i
	}
	return v
}

// entry maps a component FileInfo, marking what persists.
func (f *fsTarget) entry(dir string, fi *filesv1.FileInfo) FileEntry {
	p := path.Join(dir, fi.Name)
	if fi.Name == "/" || fi.Name == "" {
		p = dir
	}
	e := FileEntry{Name: fi.Name, Path: p, Size: fi.Size, Mode: fi.Mode, ModeText: fileModeText(fi), ModifiedMs: fi.ModifiedMs, UID: fi.Uid, GID: fi.Gid,
		IsDir: fi.IsDir, IsLink: fi.IsLink, LinkTarget: fi.LinkTarget, Special: fi.Special, Persistent: f.t.Kind == "volume"}
	for _, m := range f.t.Mounts {
		if p == m.Path {
			e.Mount, e.Persistent = m.Kind, true
		} else if m.Kind == "volume" && strings.HasPrefix(p, strings.TrimSuffix(m.Path, "/")+"/") {
			e.Persistent = true
		}
	}
	if f.t.Kind == "service" {
		for _, fm := range f.res.Files {
			if fm.Path == p && fm.Sealed {
				e.Sealed = true
			}
		}
	}
	return e
}

func fileModeText(fi *filesv1.FileInfo) string {
	b := []byte("-rwxrwxrwx")
	switch {
	case fi.IsLink:
		b[0] = 'l'
	case fi.IsDir:
		b[0] = 'd'
	case fi.Special:
		b[0] = 's'
	}
	for i := range 9 {
		if fi.Mode&(1<<(8-i)) == 0 {
			b[i+1] = '-'
		}
	}
	return string(b)
}

type fsPathIn struct {
	ID      string `path:"id" doc:"Service or volume resource id."`
	Path    string `query:"path" doc:"Absolute path inside the service's filesystem or the volume. Default /."`
	Replica int    `query:"replica" default:"-1" doc:"Replica index of a service (default: the first running one)."`
}

func (s *Server) registerFS() {
	tags := []string{"Files"}
	huma.Register(s.api, huma.Operation{OperationID: "list-files", Method: http.MethodGet, Path: "/v1/resources/{id}/fs", Tags: tags,
		Summary: "List a folder of a service or volume",
		Description: "A running service's filesystem as its process sees it (volumes and file mounts included), or a volume's contents, attached or not. " +
			"Needs the deployer role to read and the editor role to write. Entries are sorted by name; `persistent` marks what survives a redeploy."},
		func(ctx context.Context, in *struct {
			ID      string `path:"id" doc:"Service or volume resource id."`
			Path    string `query:"path" doc:"Absolute path inside the service's filesystem or the volume. Default /."`
			Replica int    `query:"replica" default:"-1" doc:"Replica index of a service (default: the first running one)."`
			Limit   int    `query:"limit" minimum:"0" doc:"At most this many entries (capped by files.list_limit)."`
		}) (*struct{ Body FileListing }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, false)
			if err != nil {
				return nil, s.fail(err)
			}
			dir := filebrowser.Clean(in.Path)
			limit := filebrowser.SetListLimit.Get(s.cfg, f.chain)
			if in.Limit > 0 {
				limit = min(limit, in.Limit)
			}
			ls, err := f.t.List(ctx, dir, limit)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FileListing{Path: dir, Entries: make([]FileEntry, 0, len(ls.Entries)), Truncated: ls.Truncated, Target: f.view(s)}
			for _, fi := range ls.Entries {
				out.Entries = append(out.Entries, f.entry(dir, fi))
			}
			return &struct{ Body FileListing }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "stat-file", Method: http.MethodGet, Path: "/v1/resources/{id}/fs/stat", Tags: tags,
		Summary: "Describe one file or folder", Description: "Follows symlinks."},
		func(ctx context.Context, in *fsPathIn) (*struct{ Body FileEntry }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, false)
			if err != nil {
				return nil, s.fail(err)
			}
			p2 := filebrowser.Clean(in.Path)
			fi, err := f.t.Stat(ctx, p2)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body FileEntry }{f.entry(path.Dir(p2), fi)}, nil
		})

	type mkdirIn struct {
		ID      string `path:"id"`
		Replica int    `query:"replica" default:"-1"`
		Body    struct {
			Path    string `json:"path" minLength:"2" doc:"The new folder's absolute path."`
			Parents bool   `json:"parents,omitempty" doc:"Create missing parents too (mkdir -p)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "make-folder", Method: http.MethodPost, Path: "/v1/resources/{id}/fs/mkdir", Tags: tags,
		Summary: "Create a folder", DefaultStatus: http.StatusCreated},
		func(ctx context.Context, in *mkdirIn) (*struct{ Body FileEntry }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, true)
			if err != nil {
				return nil, s.fail(err)
			}
			dir := filebrowser.Clean(in.Body.Path)
			fi, err := f.t.Mkdir(ctx, dir, in.Body.Parents)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditFS(ctx, f, "files.mkdir", map[string]any{"path": dir})
			return &struct{ Body FileEntry }{f.entry(path.Dir(dir), fi)}, nil
		})

	type renameIn struct {
		ID      string `path:"id"`
		Replica int    `query:"replica" default:"-1"`
		Body    struct {
			From      string `json:"from" minLength:"2"`
			To        string `json:"to" minLength:"2"`
			Overwrite bool   `json:"overwrite,omitempty" doc:"Replace what is at to. Without it an existing target is a 409."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "rename-file", Method: http.MethodPost, Path: "/v1/resources/{id}/fs/rename", Tags: tags,
		Summary: "Rename or move a file or folder", Description: "Within the same service or volume. Moving across mounts may fail (the kernel refuses cross-device renames): download and upload instead."},
		func(ctx context.Context, in *renameIn) (*struct{ Body FileEntry }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, true)
			if err != nil {
				return nil, s.fail(err)
			}
			from, to := filebrowser.Clean(in.Body.From), filebrowser.Clean(in.Body.To)
			fi, err := f.t.Rename(ctx, from, to, in.Body.Overwrite)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditFS(ctx, f, "files.rename", map[string]any{"from": from, "to": to})
			e := FileEntry{Path: to, Name: path.Base(to)}
			if fi != nil {
				e = f.entry(path.Dir(to), fi)
			}
			return &struct{ Body FileEntry }{e}, nil
		})

	type chmodIn struct {
		ID      string `path:"id"`
		Replica int    `query:"replica" default:"-1"`
		Body    struct {
			Path string `json:"path" minLength:"2"`
			Mode uint32 `json:"mode" maximum:"4095" doc:"Permission bits, e.g. 493 for 0o755."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "chmod-file", Method: http.MethodPost, Path: "/v1/resources/{id}/fs/chmod", Tags: tags,
		Summary: "Change a file's permissions"},
		func(ctx context.Context, in *chmodIn) (*struct{ Body FileEntry }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, true)
			if err != nil {
				return nil, s.fail(err)
			}
			p2 := filebrowser.Clean(in.Body.Path)
			fi, err := f.t.Chmod(ctx, p2, in.Body.Mode)
			if err != nil {
				return nil, s.fail(err)
			}
			s.auditFS(ctx, f, "files.chmod", map[string]any{"path": p2, "mode": fmt.Sprintf("%#o", in.Body.Mode)})
			return &struct{ Body FileEntry }{f.entry(path.Dir(p2), fi)}, nil
		})

	type deleteIn struct {
		ID        string `path:"id" doc:"Service or volume resource id."`
		Path      string `query:"path" doc:"Absolute path inside the service's filesystem or the volume. Default /."`
		Replica   int    `query:"replica" default:"-1" doc:"Replica index of a service (default: the first running one)."`
		Recursive bool   `query:"recursive" doc:"Delete a folder with everything in it."`
		Confirm   bool   `query:"confirm" doc:"Required: deleting cannot be undone."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-file", Method: http.MethodDelete, Path: "/v1/resources/{id}/fs", Tags: tags,
		Summary: "Delete a file or folder", Description: "Cannot be undone. Needs confirm=true (428 without), and recursive=true for a folder that is not empty.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *deleteIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			p2 := filebrowser.Clean(in.Path)
			if p2 == "/" {
				return nil, problem(http.StatusBadRequest, "invalid", "Cannot delete the root", "Pick a file or folder inside it.")
			}
			if !in.Confirm {
				return nil, confirmRequired("Deleting "+p2, "?confirm=true")
			}
			f, err := s.fsFind(ctx, p, in.ID, in.Replica, true)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := f.t.Remove(ctx, p2, in.Recursive); err != nil {
				return nil, s.fail(err)
			}
			s.auditFS(ctx, f, "files.delete", map[string]any{"path": p2, "recursive": in.Recursive})
			return nil, nil
		})

	s.mux.HandleFunc("GET /v1/resources/{id}/fs/download", s.serveFileDownload)
	s.mux.HandleFunc("PUT /v1/resources/{id}/fs/upload", s.serveFileUpload)
	idParam := &huma.Param{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}
	pathParam := &huma.Param{Name: "path", In: "query", Required: true, Description: "Absolute path.", Schema: &huma.Schema{Type: "string"}}
	replicaParam := &huma.Param{Name: "replica", In: "query", Description: "Replica index of a service.", Schema: &huma.Schema{Type: "integer"}}
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "download-file", Method: http.MethodGet, Path: "/v1/resources/{id}/fs/download", Tags: tags,
		Summary: "Download a file, or a folder as .tar.gz",
		Description: "Streams the file. A folder streams as a gzipped tar (stops at files.archive.max_bytes / max_files and then ends with KILD-TRUNCATED.txt). " +
			"`inline=true` is for previews (no attachment header). `offset` and `length` read part of a file. Every response carries a sandboxing Content-Security-Policy. " +
			"A file mount holding a sealed secret needs the editor role.",
		Parameters: []*huma.Param{idParam, pathParam, replicaParam,
			{Name: "inline", In: "query", Schema: &huma.Schema{Type: "boolean"}},
			{Name: "offset", In: "query", Schema: &huma.Schema{Type: "integer"}},
			{Name: "length", In: "query", Schema: &huma.Schema{Type: "integer"}}},
		Responses: map[string]*huma.Response{"200": {Description: "The content", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}}}})
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "upload-file", Method: http.MethodPut, Path: "/v1/resources/{id}/fs/upload", Tags: tags,
		Summary: "Upload a file (the request body), in one go or in chunks",
		Description: "Writes the body to path (needs the editor role; files.max_upload_bytes caps the whole file). " +
			"`offset=0` (default) creates or replaces the file; without `overwrite=true` an existing file is a 409. " +
			"Big files go in chunks: send the next chunk with `offset` = the bytes written so far; a mismatch is a 409 whose Upload-Offset header says where to resume. " +
			"`expectModifiedMs` (the editor's save) refuses with 412 when the file changed since it was read. Answers the file's new entry.",
		Parameters: []*huma.Param{idParam, pathParam, replicaParam,
			{Name: "offset", In: "query", Schema: &huma.Schema{Type: "integer"}},
			{Name: "overwrite", In: "query", Schema: &huma.Schema{Type: "boolean"}},
			{Name: "expectModifiedMs", In: "query", Schema: &huma.Schema{Type: "integer"}}},
		RequestBody: &huma.RequestBody{Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
		Responses:   map[string]*huma.Response{"200": {Description: "The written file"}}})
}

func (s *Server) auditFS(ctx context.Context, f *fsTarget, action string, meta map[string]any) {
	meta["environmentId"] = f.env.ID
	meta["target"] = f.t.Kind
	if f.t.Replica != nil {
		meta["replica"] = f.t.Replica.Index
	}
	s.auditAccess(ctx, action, f.t.ResourceID, f.t.Name, f.pr.ID, meta)
}

// writeErr answers an error as a problem document.
func (s *Server) writeAccessErr(w http.ResponseWriter, err error) {
	var pr *Problem
	if errors.As(s.fail(err), &pr) {
		writeProblem(w, pr.Status, pr.Code, pr.Title, pr.Detail)
		return
	}
	writeProblem(w, http.StatusInternalServerError, "internal", "Internal error", "The server hit a bug. It has been logged.")
}

func fsQueryInt(q url.Values, key string, def int64) int64 {
	if v, err := strconv.ParseInt(q.Get(key), 10, 64); err == nil {
		return v
	}
	return def
}

// fileSafeInline are the types a preview may show as themselves; everything
// else goes out as text or a download, never as a page of the dashboard.
var fileSafeInline = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/avif": true,
	"image/svg+xml": true, "application/pdf": true, "audio/mpeg": true, "audio/ogg": true, "audio/wav": true, "video/mp4": true, "video/webm": true}

func (s *Server) serveFileDownload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	q := r.URL.Query()
	f, err := s.fsFind(ctx, p, r.PathValue("id"), int(fsQueryInt(q, "replica", -1)), false)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	p2 := filebrowser.Clean(q.Get("path"))
	fi, err := f.t.Stat(ctx, p2)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	if f.entry(path.Dir(p2), fi).Sealed && !f.write {
		writeProblem(w, http.StatusForbidden, "sealed", "This file holds a sealed secret",
			"It is a file mount sealed in Kild; reading it needs the editor role on this environment.")
		return
	}
	inline := q.Get("inline") == "true" || q.Get("inline") == "1"
	h := w.Header()
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	name := fi.Name
	if p2 == "/" {
		name = f.t.Name
	}
	if fi.IsDir {
		h.Set("Content-Type", "application/gzip")
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name + ".tar.gz"}))
		s.auditFS(ctx, f, "files.download", map[string]any{"path": p2, "folder": true})
		if err := f.t.Archive(ctx, p2, w, int64(filebrowser.SetArchiveMaxBytes.Get(s.cfg, f.chain)), filebrowser.SetArchiveMaxFiles.Get(s.cfg, f.chain),
			filebrowser.SetListLimit.Get(s.cfg, f.chain)); err != nil {
			s.log.Warn("folder download", "path", p2, "err", err) // headers are gone: the archive just ends
		}
		return
	}
	offset, length := max(fsQueryInt(q, "offset", 0), 0), max(fsQueryInt(q, "length", 0), 0)
	if inline && int64(fi.Size) > int64(filebrowser.SetMaxPreview.Get(s.cfg, f.chain)) && length == 0 { //nolint:gosec // sizes fit
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Too big to preview",
			fmt.Sprintf("%s is %d bytes, over files.max_preview_bytes. Download it instead.", name, fi.Size))
		return
	}
	info, rc, err := f.t.Open(ctx, p2, offset, length)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	defer func() { _ = rc.Close() }()
	ctype := mime.TypeByExtension(path.Ext(name))
	if base, _, _ := strings.Cut(ctype, ";"); inline && !fileSafeInline[base] {
		ctype = "text/plain; charset=utf-8" // never render user HTML as part of the dashboard
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	h.Set("Content-Type", ctype)
	size := int64(info.Size) - offset //nolint:gosec // sizes fit
	if length > 0 && length < size {
		size = length
	}
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	h.Set("X-File-Modified-Ms", strconv.FormatInt(info.ModifiedMs, 10))
	disp := "attachment"
	if inline {
		disp = "inline"
	} else {
		s.auditFS(ctx, f, "files.download", map[string]any{"path": p2, "bytes": size})
	}
	h.Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": name}))
	if _, err := io.Copy(w, rc); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Debug("download", "path", p2, "err", err)
	}
}

func (s *Server) serveFileUpload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principalFrom(ctx)
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	q := r.URL.Query()
	p2 := filebrowser.Clean(q.Get("path"))
	if p2 == "/" || q.Get("path") == "" {
		writeProblem(w, http.StatusBadRequest, "invalid", "No file path", "Pass ?path= with the file's absolute path, e.g. /app/config.json.")
		return
	}
	f, err := s.fsFind(ctx, p, r.PathValue("id"), int(fsQueryInt(q, "replica", -1)), true)
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	offset := max(fsQueryInt(q, "offset", 0), 0)
	overwrite := q.Get("overwrite") == "true" || q.Get("overwrite") == "1"
	expect := fsQueryInt(q, "expectModifiedMs", 0)
	maxBytes := int64(filebrowser.SetMaxUpload.Get(s.cfg, f.chain))
	if r.ContentLength > 0 && offset+r.ContentLength > maxBytes {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "File too large",
			fmt.Sprintf("The upload would be %d bytes; files.max_upload_bytes allows %d here. An admin can raise it in Settings → Config.", offset+r.ContentLength, maxBytes))
		return
	}
	if offset > 0 || expect > 0 {
		cur, err := f.t.Stat(ctx, p2)
		switch {
		case err != nil && offset > 0:
			w.Header().Set("Upload-Offset", "0")
			writeProblem(w, http.StatusConflict, "offset_mismatch", "Upload has to start over", "The partial file is gone. Upload it again from the start.")
			return
		case err == nil && offset > 0 && int64(cur.Size) != offset: //nolint:gosec // sizes fit
			w.Header().Set("Upload-Offset", strconv.FormatUint(cur.Size, 10))
			writeProblem(w, http.StatusConflict, "offset_mismatch", "Resume from another offset",
				fmt.Sprintf("The file has %d bytes, not %d. Continue the upload from the Upload-Offset header.", cur.Size, offset))
			return
		case err == nil && expect > 0 && cur.ModifiedMs != expect:
			w.Header().Set("X-File-Modified-Ms", strconv.FormatInt(cur.ModifiedMs, 10))
			writeProblem(w, http.StatusPreconditionFailed, "changed", "The file changed since you opened it",
				"Something else wrote it after you loaded it. Reload it to see the new content (your edits stay in the editor), or save again to overwrite.")
			return
		}
	}
	info, err := f.t.Write(ctx, p2, r.Body, filebrowser.WriteOptions{Offset: offset, Exclusive: offset == 0 && !overwrite && expect == 0, Max: maxBytes})
	if errors.Is(err, filebrowser.ErrTooLarge) {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "File too large",
			fmt.Sprintf("The upload passed files.max_upload_bytes (%d bytes) and was stopped; the file is incomplete. An admin can raise the limit.", maxBytes))
		return
	}
	if err != nil {
		var se *terminal.Problem
		if errors.As(err, &se) && se.Code == "exists" {
			writeProblem(w, http.StatusConflict, "exists", "File already exists", p2+" exists. Upload again with overwrite=true to replace it.")
			return
		}
		if errors.Is(err, fs.ErrClosed) || errors.Is(err, context.Canceled) {
			return
		}
		s.writeAccessErr(w, err)
		return
	}
	if offset == 0 {
		action := "files.upload"
		if expect > 0 {
			action = "files.edit"
		}
		s.auditFS(ctx, f, action, map[string]any{"path": p2, "bytes": info.GetSize()})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(f.entry(path.Dir(p2), info))
}
