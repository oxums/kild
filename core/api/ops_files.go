package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

// File mounts (D24, D46): single files mounted into a service at any path,
// their content typed or uploaded, taken from a variable, or a shared file
// of the environment, never a host path. They are part of the environment
// document, so they are staged, diffed, rolled back and copied like
// everything else: a ResourcePatch's `files` replaces a service's list, the
// change op `files` edits the environment's shared files.

var (
	setServiceFiles = config.NewInt("limits.service.files", 64,
		config.Desc("File mounts per service", "How many single files one service can have mounted."),
		config.Range(1, 1024), config.In(config.ScopeInstance, config.ScopeProject))
	setFileInline = config.NewInt("ui.files.inline_max_bytes", 256<<10,
		config.Desc("File content in the canvas view", "Text files up to this size come with the environment view and its live events when an app asks for the view with contents. The dashboard loads a text when its editor opens."),
		config.UnitOf("bytes"), config.Range(0, 64<<20), config.IsAdvanced())
	setFileDir = config.NewString("ui.files.default_dir", "/config",
		config.Desc("Folder for new files", "Where a new file mount's path starts in the canvas (you can change each path)."),
		config.In(config.ScopeInstance, config.ScopeProject), config.IsAdvanced())
)

// viewLimits are the limits the canvas checks before staging.
func (s *Server) viewLimits(e *domain.Environment) ViewLimits {
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}}
	return ViewLimits{ServiceVolumes: s.serviceVolumeLimit(e), ServiceFiles: setServiceFiles.Get(s.cfg, chain),
		FileMaxBytes: deploy.SetFileMaxBytes.Get(s.cfg, chain), FileDefaultDir: setFileDir.Get(s.cfg, chain)}
}

// FileMountInput is one file of a service in a ResourcePatch's `files`.
type FileMountInput struct {
	ID       string  `json:"id,omitempty" doc:"An existing file's id to keep or edit it; empty adds a file."`
	Path     string  `json:"path" doc:"Absolute path inside the service; unique in the service, not under /proc, /sys or /dev, not inside a volume's mount path."`
	Content  *string `json:"content,omitempty" doc:"Text, or base64 with encoding base64. Omit to keep an existing file's content."`
	Encoding string  `json:"encoding,omitempty" enum:",base64" doc:"base64: an uploaded (possibly binary) file, never templated."`
	Sealed   bool    `json:"sealed,omitempty" doc:"Encrypt the content at rest and never return it (a secret file such as a private key)."`
	Variable string  `json:"variable,omitempty" doc:"Take the content from this variable of the service instead."`
	Shared   string  `json:"shared,omitempty" doc:"Mount this shared file of the environment instead."`
	Template *bool   `json:"template,omitempty" doc:"Fill ${{ … }} references (default on for text)."`
	Mode     string  `json:"mode,omitempty" pattern:"^0?[0-7]{3,4}$" doc:"Permission bits in octal, default 0444."`
	// P2b live reload (ops_files_reload.go).
	OnChange      string `json:"onChange,omitempty" enum:",redeploy,signal,command" doc:"When the content changes: redeploy (default), or rewrite the file in the running service and send a signal or run a command. Falls back to redeploy where the backend cannot rewrite files."`
	ReloadSignal  string `json:"reloadSignal,omitempty" doc:"onChange signal: SIGHUP (default), SIGUSR1, SIGUSR2…"`
	ReloadCommand string `json:"reloadCommand,omitempty" doc:"onChange command: run with /bin/sh -c in each replica, e.g. nginx -s reload."`
}

// FileView is a mounted file as the canvas shows it.
type FileView struct {
	ID            string  `json:"id"`
	Path          string  `json:"path"`
	Name          string  `json:"name" doc:"The file name (the path's last element)."`
	Source        string  `json:"source" enum:"text,upload,variable,shared"`
	Variable      string  `json:"variable,omitempty"`
	Shared        string  `json:"shared,omitempty"`
	Template      bool    `json:"template"`
	Sealed        bool    `json:"sealed"`
	Binary        bool    `json:"binary"`
	Mode          string  `json:"mode" doc:"Octal, e.g. 0444."`
	SizeBytes     int64   `json:"sizeBytes" doc:"The stored content's size (a variable's: unknown until deploy, 0; a secret's: 0, not revealed)."`
	Content       *string `json:"content,omitempty" doc:"Text content when small enough (ui.files.inline_max_bytes) and not sealed or binary; else fetch get-file-content."`
	Digest        string  `json:"digest,omitempty" doc:"sha256: and the hash of its text in hex, for a text file that is not sealed: the same digest is the same text."`
	OnChange      string  `json:"onChange" enum:"redeploy,signal,command" doc:"What a content change does (P2b live reload)."`
	ReloadSignal  string  `json:"reloadSignal,omitempty"`
	ReloadCommand string  `json:"reloadCommand,omitempty"`
}

// SharedFileInput creates or edits a shared file (change op files).
type SharedFileInput struct {
	Content  *string `json:"content,omitempty" doc:"Text, or base64 with encoding base64. Omit to keep the content."`
	Encoding string  `json:"encoding,omitempty" enum:",base64"`
	Sealed   bool    `json:"sealed,omitempty"`
	Template *bool   `json:"template,omitempty"`
}

// SharedFileView is a shared file with the services that mount it.
type SharedFileView struct {
	Name      string   `json:"name"`
	Template  bool     `json:"template"`
	Sealed    bool     `json:"sealed"`
	Binary    bool     `json:"binary"`
	SizeBytes int64    `json:"sizeBytes"`
	Content   *string  `json:"content,omitempty"`
	Digest    string   `json:"digest,omitempty" doc:"sha256: and the hash of its text in hex, for a text file that is not sealed."`
	MountedBy []string `json:"mountedBy" doc:"Resource ids that mount it, sorted."`
}

var sharedFileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

func parseMode(s string) (uint32, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil || n > 0o7777 {
		return 0, fmt.Errorf("%w: mode %q must be octal permission bits such as 0444 or 0640", store.ErrInvalid, s)
	}
	return uint32(n), nil
}

func modeString(m uint32) string {
	if m == 0 {
		m = 0o444
	}
	return fmt.Sprintf("%04o", m)
}

func contentSize(content, enc string) int64 {
	if enc == "base64" {
		return int64(base64.StdEncoding.DecodedLen(len(content)) - strings.Count(content[max(0, len(content)-2):], "="))
	}
	return int64(len(content))
}

// checkContent validates typed or uploaded content.
func checkContent(where, content, enc string, maxBytes int) error {
	if enc == "base64" {
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return fmt.Errorf("%w: %s: the uploaded content is not valid base64 (%v)", store.ErrInvalid, where, err)
		}
		if len(b) > maxBytes {
			return problem(http.StatusRequestEntityTooLarge, "file_too_large", "File too large", fmt.Sprintf("%s is %d bytes; files can be at most %d bytes (limits.file.max_bytes).", where, len(b), maxBytes))
		}
		return nil
	}
	if !utf8.ValidString(content) {
		return fmt.Errorf("%w: %s: text content must be UTF-8; upload binary files with encoding base64", store.ErrInvalid, where)
	}
	if len(content) > maxBytes {
		return problem(http.StatusRequestEntityTooLarge, "file_too_large", "File too large", fmt.Sprintf("%s is %d bytes; files can be at most %d bytes (limits.file.max_bytes).", where, len(content), maxBytes))
	}
	return nil
}

func systemPath(p string) bool {
	for _, s := range []string{"/proc", "/sys", "/dev"} {
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// fileMountPath cleans the path of a mounted file and refuses one that cannot
// work. paths holds those of the service's other files.
func fileMountPath(in string, paths map[string]bool, volumes []domain.VolumeAttachment) (string, error) {
	p := strings.TrimSpace(in)
	switch {
	case !strings.HasPrefix(p, "/"):
		return "", fmt.Errorf("%w: file path %q must be absolute (start with /)", store.ErrInvalid, in)
	case slices.Contains(strings.Split(p, "/"), ".."):
		return "", fmt.Errorf("%w: file path %q can't contain \"..\"; write the path it leads to", store.ErrInvalid, in)
	case strings.HasSuffix(p, "/"):
		return "", fmt.Errorf("%w: file path %q ends with /: give the file's name too, e.g. %snginx.conf", store.ErrInvalid, in, p)
	}
	if p = path.Clean(p); p == "/" || systemPath(p) {
		return "", fmt.Errorf("%w: %s belongs to the runtime; mount the file somewhere else (not /, /proc, /sys or /dev)", store.ErrInvalid, p)
	}
	if paths[p] {
		return "", problem(http.StatusConflict, "mount_path_taken", "Path taken", fmt.Sprintf("Two files are mounted at %s in this service.", p))
	}
	paths[p] = true
	for _, v := range volumes {
		if p == v.MountPath || strings.HasPrefix(p, v.MountPath+"/") {
			return "", problem(http.StatusConflict, "file_in_volume", "Inside a volume", fmt.Sprintf("%s is inside the volume mounted at %s. Write the file into the volume instead, or mount it elsewhere.", p, v.MountPath))
		}
	}
	return p, nil
}

func (s *Server) fileLimits(e *domain.Environment) (files, maxBytes int) {
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}}
	return setServiceFiles.Get(s.cfg, chain), deploy.SetFileMaxBytes.Get(s.cfg, chain)
}

func filesUnsupported(k domain.ResourceKind) error {
	return problem(http.StatusUnprocessableEntity, "files_unsupported", "Files can't be mounted here", fmt.Sprintf("A %s has no process to mount files into.", k))
}

func tooManyFiles(limit int) error {
	return problem(http.StatusUnprocessableEntity, "file_limit", "Too many files", fmt.Sprintf("A service can mount %d files (limits.service.files).", limit))
}

// checkFileMounts is prepareFiles for a whole resource of doc, whose secret
// contents are encrypted already: their size is checked where they come in (iacFill).
func (s *Server) checkFileMounts(e *domain.Environment, doc *domain.Document, r *domain.Resource) error {
	if len(r.Files) == 0 {
		return nil
	}
	if !deployable(r.Kind) {
		return filesUnsupported(r.Kind)
	}
	limit, maxBytes := s.fileLimits(e)
	if len(r.Files) > limit {
		return tooManyFiles(limit)
	}
	paths := map[string]bool{}
	for i := range r.Files {
		f := &r.Files[i]
		var err error
		if f.Path, err = fileMountPath(f.Path, paths, r.Volumes); err != nil {
			return err
		}
		sources := 0
		for _, set := range []bool{f.Content != "" || f.Sealed, f.Variable != "", f.Shared != ""} {
			if set {
				sources++
			}
		}
		if sources > 1 { // none is an empty file
			return fmt.Errorf("%w: %s needs exactly one source: content, a variable, or a shared file", store.ErrInvalid, f.Path)
		}
		switch {
		case f.Variable != "":
			if err := vars.ValidateName(f.Variable); err != nil && !strings.HasPrefix(f.Variable, "KILD_") && !strings.HasPrefix(f.Variable, "RAILWAY_") {
				return err
			}
		case f.Shared != "":
			if _, ok := doc.SharedFiles[f.Shared]; !ok {
				return fmt.Errorf("%w: %s: this environment has no shared file %q; make one first in the dashboard: Files › Mount a file › Shared", store.ErrInvalid, f.Path, f.Shared)
			}
		case !f.Sealed:
			if err := checkContent(f.Path, f.Content, f.Encoding, maxBytes); err != nil {
				return err
			}
		}
	}
	return nil
}

// prepareFiles validates a ResourcePatch's files against the draft, seals
// new secret content, and leaves the stored list on rp for mergePatchOf.
func (s *Server) prepareFiles(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, id string, rp *ResourcePatch) error {
	if rp.Files == nil {
		return nil
	}
	cur := draft.Resources[id]
	if !deployable(cur.Kind) {
		return filesUnsupported(cur.Kind)
	}
	limit, maxBytes := s.fileLimits(e)
	if len(*rp.Files) > limit {
		return tooManyFiles(limit)
	}
	old := map[string]domain.FileMount{}
	for _, f := range cur.Files {
		old[f.ID] = f
	}
	volumes := cur.Volumes
	if rp.Volumes != nil {
		volumes = nil
		for _, v := range rp.Volumes {
			volumes = append(volumes, domain.VolumeAttachment{Volume: v.Volume, MountPath: path.Clean(v.MountPath)})
		}
	}
	out := make([]domain.FileMount, 0, len(*rp.Files))
	paths := map[string]bool{}
	for _, in := range *rp.Files {
		p, err := fileMountPath(in.Path, paths, volumes)
		if err != nil {
			return err
		}
		mode, err := parseMode(in.Mode)
		if err != nil {
			return err
		}
		f := domain.FileMount{ID: in.ID, Path: p, Template: in.Template, Mode: mode}
		if f.OnChange, f.ReloadSignal, f.ReloadCommand, err = reloadOf(in, p); err != nil {
			return err
		}
		prev, had := old[in.ID]
		if in.ID != "" && !had {
			return fmt.Errorf("file %s: %w (it is not mounted in this service; leave id empty to add a file)", in.ID, store.ErrNotFound)
		}
		if f.ID == "" {
			f.ID = domain.NewID("file")
		}
		sources := 0
		for _, set := range []bool{in.Content != nil || (had && in.Variable == "" && in.Shared == "" && prev.Variable == "" && prev.Shared == ""), in.Variable != "", in.Shared != ""} {
			if set {
				sources++
			}
		}
		if sources != 1 {
			return fmt.Errorf("%w: %s needs exactly one source: content (typed or uploaded), a variable, or a shared file", store.ErrInvalid, p)
		}
		switch {
		case in.Variable != "":
			if err := vars.ValidateName(in.Variable); err != nil && !strings.HasPrefix(in.Variable, "KILD_") && !strings.HasPrefix(in.Variable, "RAILWAY_") {
				return err
			}
			f.Variable = in.Variable
		case in.Shared != "":
			if _, ok := draft.SharedFiles[in.Shared]; !ok {
				return fmt.Errorf("shared file %q: %w; create it first (change op files)", in.Shared, store.ErrNotFound)
			}
			f.Shared = in.Shared
		case in.Content != nil:
			if err := checkContent(p, *in.Content, in.Encoding, maxBytes); err != nil {
				return err
			}
			f.Content, f.Encoding, f.Sealed = *in.Content, in.Encoding, in.Sealed
			if in.Sealed {
				if f.Content, err = vars.Seal(ctx, s.st.Sealer(), tx, e.ProjectID, e.ID, id, "file:"+f.ID, *in.Content); err != nil {
					return err
				}
			}
		default: // keep the stored content
			if prev.Sealed != in.Sealed {
				return fmt.Errorf("%w: %s: to change whether the file is secret, type or upload its content again", store.ErrInvalid, p)
			}
			f.Content, f.Encoding, f.Sealed = prev.Content, prev.Encoding, prev.Sealed
		}
		out = append(out, f)
	}
	rp.files = out
	return nil
}

// sharedFilesPatches stages shared file edits; a removed one is unmounted
// from every service of the draft in the same change.
func (s *Server) sharedFilesPatches(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, in map[string]*SharedFileInput) ([]domain.Patch, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: files needs at least one shared file", store.ErrInvalid)
	}
	maxBytes := deploy.SetFileMaxBytes.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}})
	edits := map[string]any{}
	removed := map[string]bool{}
	for name, v := range in {
		if !sharedFileName.MatchString(name) {
			return nil, fmt.Errorf("%w: shared file name %q: use letters, digits, '.', '_' and '-' (up to 100), e.g. nginx.conf", store.ErrInvalid, name)
		}
		if v == nil {
			if _, ok := draft.SharedFiles[name]; !ok {
				return nil, fmt.Errorf("shared file %q: %w", name, store.ErrNotFound)
			}
			edits[name], removed[name] = nil, true
			continue
		}
		prev, had := draft.SharedFiles[name]
		sf := domain.SharedFile{Template: v.Template, Encoding: v.Encoding, Sealed: v.Sealed}
		switch {
		case v.Content != nil:
			if err := checkContent(name, *v.Content, v.Encoding, maxBytes); err != nil {
				return nil, err
			}
			sf.Content = *v.Content
			if v.Sealed {
				var err error
				if sf.Content, err = vars.Seal(ctx, s.st.Sealer(), tx, e.ProjectID, e.ID, vars.SharedOwner, "file:"+name, *v.Content); err != nil {
					return nil, err
				}
			}
		case had && prev.Sealed == v.Sealed:
			sf.Content, sf.Encoding = prev.Content, prev.Encoding
		case had:
			return nil, fmt.Errorf("%w: %s: to change whether the file is secret, type or upload its content again", store.ErrInvalid, name)
		default:
			return nil, fmt.Errorf("%w: new shared file %s needs content", store.ErrInvalid, name)
		}
		edits[name] = sf
	}
	out := []domain.Patch{{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"sharedFiles": edits})}}
	for _, rid := range sortedKeys(draft.Resources) {
		r := draft.Resources[rid]
		if r == nil {
			continue
		}
		kept := make([]domain.FileMount, 0, len(r.Files))
		for _, f := range r.Files {
			if !removed[f.Shared] {
				kept = append(kept, f)
			}
		}
		if len(kept) != len(r.Files) {
			var v any = kept
			if len(kept) == 0 {
				v = nil
			}
			out = append(out, domain.Patch{ResourceID: rid, Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"files": v})})
		}
	}
	return out, nil
}

func (s *Server) inlineMax() int64 { return int64(setFileInline.Get(s.cfg, config.Instance)) }

// fileViews lists a resource's files for the canvas.
func fileViews(doc *domain.Document, r *domain.Resource, inline int64) []FileView {
	out := make([]FileView, 0, len(r.Files))
	for _, f := range r.Files {
		v := FileView{ID: f.ID, Path: f.Path, Name: path.Base(f.Path), Variable: f.Variable, Shared: f.Shared, Mode: modeString(f.Mode),
			OnChange: or(f.OnChange, "redeploy"), ReloadSignal: f.ReloadSignal, ReloadCommand: f.ReloadCommand}
		content, enc, sealed, tmpl := f.Content, f.Encoding, f.Sealed, f.Template
		switch {
		case f.Variable != "":
			v.Source = "variable"
		case f.Shared != "":
			v.Source = "shared"
			sf := doc.SharedFiles[f.Shared]
			content, enc, sealed, tmpl = sf.Content, sf.Encoding, sf.Sealed, sf.Template
		case f.Encoding == "base64":
			v.Source = "upload"
		default:
			v.Source = "text"
		}
		v.Binary, v.Sealed = enc == "base64", sealed
		v.Template = !v.Binary && f.Variable == "" && (tmpl == nil || *tmpl)
		if f.Variable == "" {
			v.SizeBytes = contentSize(content, enc)
			if sealed {
				v.SizeBytes = 0 // ciphertext size says nothing useful
			}
		}
		if f.Variable == "" && !sealed && !v.Binary {
			v.Digest = digestOf([]byte(content))
			if int64(len(content)) <= inline {
				c := content
				v.Content = &c
			}
		}
		out = append(out, v)
	}
	return out
}

func sharedFileViews(doc *domain.Document, inline int64) []SharedFileView {
	out := []SharedFileView{}
	for _, name := range sortedKeys(doc.SharedFiles) {
		sf := doc.SharedFiles[name]
		v := SharedFileView{Name: name, Sealed: sf.Sealed, Binary: sf.Encoding == "base64", MountedBy: []string{}}
		v.Template = !v.Binary && (sf.Template == nil || *sf.Template)
		if !sf.Sealed {
			v.SizeBytes = contentSize(sf.Content, sf.Encoding)
			if !v.Binary {
				v.Digest = digestOf([]byte(sf.Content))
				if int64(len(sf.Content)) <= inline {
					c := sf.Content
					v.Content = &c
				}
			}
		}
		for _, rid := range sortedKeys(doc.Resources) {
			if r := doc.Resources[rid]; r != nil && slices.ContainsFunc(r.Files, func(f domain.FileMount) bool { return f.Shared == name }) {
				v.MountedBy = append(v.MountedBy, rid)
			}
		}
		out = append(out, v)
	}
	return out
}

// ---- endpoints ----

// draftOr returns your draft of the environment when it has resource id
// (and headOnly is false), else head.
func (s *Server) draftOr(ctx context.Context, p *auth.Principal, envID string, head *domain.Document, id string, headOnly bool) *domain.Document {
	if !headOnly {
		if cs, err := myDraft(ctx, s.st, p, envID); err == nil && cs != nil {
			if draft, _, err := s.st.DraftDocument(ctx, cs.ID); err == nil && draft.Resources[id] != nil {
				return draft
			}
		}
	}
	return head
}

type fileOut struct {
	ContentType        string `header:"Content-Type"`
	ContentDisposition string `header:"Content-Disposition"`
	CacheControl       string `header:"Cache-Control"`
	Body               []byte
}

func (s *Server) registerRuntime() {
	tags := []string{"Files"}
	type listIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Head bool   `query:"head" doc:"List the deployed revision, not your draft."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-resource-files", Method: http.MethodGet, Path: "/v1/resources/{id}/files", Tags: tags,
		Summary: "List a service's file mounts", Description: "The same entries as the environment view's resources[].files (content inlined up to ui.files.inline_max_bytes, secrets never). Uses your draft unless head=true."},
		func(ctx context.Context, in *listIn) (*struct{ Body []FileView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, head, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := s.draftOr(ctx, p, e.ID, head.Document, in.ID, in.Head)
			r := doc.Resources[in.ID]
			if r == nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w", in.ID, store.ErrNotFound))
			}
			out := fileViews(doc, r, s.inlineMax())
			if out == nil {
				out = []FileView{}
			}
			return &struct{ Body []FileView }{out}, nil
		})
	type fileIn struct {
		ID       string `path:"id" doc:"Resource id."`
		File     string `path:"file" doc:"File id."`
		Rendered bool   `query:"rendered" doc:"With ${{ }} references filled as a deployment would get them now (secrets masked)."`
		Head     bool   `query:"head" doc:"Read the deployed revision, not your draft."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-file-content", Method: http.MethodGet, Path: "/v1/resources/{id}/files/{file}/content", Tags: tags,
		Summary: "Download a mounted file",
		Description: "The file's content as stored (or rendered=true: as a deployment would mount it now). Uses your draft unless head=true. " +
			"A sealed (secret) file is decrypted only for members who may edit the environment; rendered output masks secret values."},
		func(ctx context.Context, in *fileIn) (*fileOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, head, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc := s.draftOr(ctx, p, e.ID, head.Document, in.ID, in.Head)
			r := doc.Resources[in.ID]
			if r == nil {
				return nil, s.fail(fmt.Errorf("resource %s: %w", in.ID, store.ErrNotFound))
			}
			i := slices.IndexFunc(r.Files, func(f domain.FileMount) bool { return f.ID == in.File })
			if i < 0 {
				return nil, s.fail(fmt.Errorf("file %s: %w", in.File, store.ErrNotFound))
			}
			f := r.Files[i]
			var body []byte
			if in.Rendered || f.Variable != "" {
				body, err = s.renderPreview(ctx, pr, e, doc, in.ID, i)
			} else {
				var open vars.Opener
				if f.Sealed || (f.Shared != "" && doc.SharedFiles[f.Shared].Sealed) {
					if _, _, err := s.Authz.Env(ctx, p, authz.Edit, e.ID); err != nil {
						return nil, s.fail(err)
					}
					open = vars.NewOpener(s.st.Sealer(), s.st, e.ID)
				}
				var src deploy.FileSource
				if src, err = deploy.FileContent(ctx, open, doc, in.ID, f); err == nil {
					body = []byte(src.Text)
				}
			}
			if err != nil {
				return nil, s.fail(fmt.Errorf("%w: %v", store.ErrInvalid, err))
			}
			ct := mime.TypeByExtension(path.Ext(f.Path))
			if ct == "" {
				ct = "application/octet-stream"
				if utf8.Valid(body) {
					ct = "text/plain; charset=utf-8"
				}
			}
			return &fileOut{ContentType: ct, CacheControl: "no-store",
				ContentDisposition: mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(f.Path)}), Body: body}, nil
		})

	s.registerCron()
	s.registerSleep()
	s.registerPause()
	s.registerVMs()
}

// renderPreview renders file i of a resource as a deployment would now,
// with secret values masked (never decrypted for a preview).
func (s *Server) renderPreview(ctx context.Context, pr *domain.Project, e *domain.Environment, doc *domain.Document, resID string, i int) ([]byte, error) {
	platform := func(id string) map[string]string {
		if doc.Resources[id] == nil {
			return nil
		}
		out := map[string]string{}
		for _, v := range vars.PlatformVars(s.platform(pr, e, doc, id)) {
			out[v.Name] = v.Value
		}
		return out
	}
	masked := func(context.Context, string, string, string) (string, error) { return "••••••", nil }
	in := vars.Input{Doc: doc, ResourceID: resID, Platform: platform, Open: masked, RailwayAliases: deploy.RailwayAliases(s.cfg, pr.ID)}
	res, err := vars.Resolve(ctx, in)
	if err != nil {
		return nil, err
	}
	files, _, err := deploy.RenderFiles(ctx, in, res, 1<<30)
	if err != nil {
		return nil, err
	}
	f := files[i]
	if f.Secret && f.Mount.Variable != "" {
		return []byte("•••••• (secret: the value of " + f.Mount.Variable + ")"), nil
	}
	return f.Content, nil
}

// ---- cron ----

// CronView is a cron service's schedule, next firings and recent runs.
type CronView struct {
	Schedule     string           `json:"schedule"`
	Overlap      string           `json:"overlap" enum:"skip,allow,replace"`
	TimeoutMs    int64            `json:"timeoutMs" doc:"Each run is stopped after this long (cronTimeout or deploy.cron.max_runtime)."`
	DeploymentID string           `json:"deploymentId,omitempty" doc:"The scheduled deployment; empty until one is active."`
	NextRuns     []string         `json:"nextRuns" doc:"The next firings (RFC 3339, UTC)."`
	Runs         []deploy.CronRun `json:"runs" doc:"Recent runs, newest first (deploy.cron.history); live updates come as cron.run events on env.<id>."`
}

func (s *Server) registerCron() {
	tags := []string{"Cron"}
	huma.Register(s.api, huma.Operation{OperationID: "get-resource-cron", Method: http.MethodGet, Path: "/v1/resources/{id}/cron", Tags: tags,
		Summary: "A cron service's schedule, next runs and history"},
		func(ctx context.Context, in *resourceIn) (*struct{ Body CronView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			cfg := specOf(r).Config
			out := CronView{Overlap: "skip", NextRuns: []string{}, Runs: []deploy.CronRun{}}
			out.Schedule, _ = cfg["cronSchedule"].(string)
			if o, _ := cfg["cronOverlap"].(string); o != "" {
				out.Overlap = o
			}
			if t := cfgNum(cfg, "cronTimeout"); t > 0 {
				out.TimeoutMs = int64(t * 1000)
			} else {
				out.TimeoutMs = deploy.CronMaxRuntime(s.cfg, pr.ID, e.ID).Milliseconds()
			}
			if strings.TrimSpace(out.Schedule) != "" {
				if next, err := deploy.NextRuns(out.Schedule, time.Now(), 5); err == nil {
					for _, t := range next {
						out.NextRuns = append(out.NextRuns, t.Format("2006-01-02T15:04:05Z"))
					}
				}
			}
			if serving, err := s.st.ServingDeployments(ctx, e.ID); err == nil && serving[in.ID] != nil {
				out.DeploymentID = serving[in.ID].ID
			}
			if out.Runs, err = s.deploy.CronHistory(ctx, pr.ID, e.ID, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body CronView }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "run-resource-cron", Method: http.MethodPost, Path: "/v1/resources/{id}/cron/run", Tags: tags,
		Summary: "Run a cron service now", DefaultStatus: http.StatusAccepted,
		Description: "Starts a manual run at once, outside the schedule and the overlap policy (like kubectl create job --from=cronjob). Follow it with cron.run events or the history."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body deploy.CronRun }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var run *deploy.CronRun
			err = s.st.Tx(ctx, func(tx store.Tx) error {
				var err error
				run, err = s.deploy.RunCronNow(ctx, tx, e.ID, in.ID)
				return err
			})
			if errors.Is(err, deploy.ErrNoCron) {
				return nil, s.fail(problem(http.StatusConflict, "no_cron", "Nothing scheduled", err.Error()))
			}
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body deploy.CronRun }{*run}, nil
		})

	type stopIn struct {
		ID  string `path:"id"`
		Run string `path:"run" doc:"The run's id (CronRun.id)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "stop-resource-cron-run", Method: http.MethodPost, Path: "/v1/resources/{id}/cron/runs/{run}/stop", Tags: tags,
		Summary: "Stop a running cron run", Description: "SIGTERM, then SIGKILL after deploy.stop.grace. The run is recorded as failed.", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *stopIn) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := s.deploy.StopCronRun(ctx, e.ID, in.ID, in.Run); err != nil {
				if errors.Is(err, deploy.ErrNoCron) {
					return nil, s.fail(problem(http.StatusConflict, "no_cron", "Nothing scheduled", err.Error()))
				}
				return nil, s.fail(err)
			}
			return &empty{}, nil
		})
}

// ---- serverless ----

func (s *Server) registerSleep() {
	tags := []string{"Deployments"}
	huma.Register(s.api, huma.Operation{OperationID: "sleep-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/sleep", Tags: tags,
		Summary:     "Put a running service to sleep now",
		Description: "Its routes move to the activator, then its replicas stop; the next request or TCP connection wakes it. Works whether or not Sleep when idle is on."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deploy.SleepResource(ctx, e.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "wake-resource", Method: http.MethodPost, Path: "/v1/resources/{id}/wake", Tags: tags,
		Summary: "Wake a sleeping service", Description: "Starts its replicas from the same deployment and answers once it serves. After deploy.sleep.wake_timeout it answers 504 still_waking, and the wake goes on."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body DeploymentView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deploy.WakeNow(ctx, e.ID, in.ID)
			if errors.Is(err, deploy.ErrStillWaking) {
				return nil, s.fail(problem(http.StatusGatewayTimeout, "still_waking", "It is still waking up", "It is "+err.Error()+". The wake goes on, and its card shows each step. Raise deploy.sleep.wake_timeout to wait longer for the answer."))
			}
			if err != nil {
				return nil, s.fail(problem(http.StatusConflict, "wake_failed", "Could not wake it", err.Error()+". Open its deploy logs for the reason."))
			}
			return &struct{ Body DeploymentView }{deploymentView(d)}, nil
		})
}
