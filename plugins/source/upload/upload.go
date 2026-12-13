// Package upload is g/upload: sources uploaded as .tar.gz archives, from the
// dashboard or `kild up`. Each upload name ("project/service") is a
// repository and each upload a commit, named by the archive's sha256, so
// watch paths, skipped builds and redeploys work as for git. The core proxies
// `PUT /upload/{name}` to this component (source.v1 Capabilities.uploads).
//
// A build reads an upload through IssueCloneCredentials: clone_url is a
// file:// URL of the archive on this node, and the builder checks it against
// the digest "sha256:<commit>".
package upload

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lu2000luk/kild/sdk/go/schema"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "g/upload"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Dir             string `json:"dir"`
	MaxUploadMB     int    `json:"maxUploadMB"`
	MaxFiles        int    `json:"maxFiles"`
	KeepUploads     int    `json:"keepUploads"`
	TokenTTLSeconds int    `json:"tokenTTLSeconds"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Uploaded sources",
  "properties": {
    "dir": {"type": "string", "default": "", "title": "Upload directory",
      "description": "Where uploaded archives are kept. Empty: the component's state directory. Builders on this node read them from here.", "x-ui": {"group": "Storage", "order": 1}},
    "maxUploadMB": {"type": "integer", "default": 512, "minimum": 1, "maximum": 1048576, "title": "Largest upload",
      "description": "Compressed size limit of one upload.", "x-ui": {"group": "Limits", "order": 10, "unit": "MB"}},
    "maxFiles": {"type": "integer", "default": 100000, "minimum": 1, "maximum": 10000000, "title": "Most files", "x-ui": {"group": "Limits", "order": 11}},
    "keepUploads": {"type": "integer", "default": 10, "minimum": 1, "maximum": 10000, "title": "Uploads kept per source",
      "description": "Older uploads are deleted; a deployment keeps its built image, so rollback does not need them.", "x-ui": {"group": "Limits", "order": 12}},
    "tokenTTLSeconds": {"type": "integer", "default": 3600, "minimum": 60, "maximum": 86400, "title": "Read grant lifetime",
      "x-ui": {"group": "Limits", "order": 13, "unit": "s", "advanced": true}}
  }
}`)

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	u := &uploads{env: env}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "source", Version: "0.1.0", DisplayName: "Upload", Icon: "upload",
			Description:    "Deploy a folder or a .tar.gz without a git forge: from the dashboard or `kild up`.",
			DocsURL:        "docs/07-build-and-source.md#source-providers-g",
			Contracts:      map[string][]string{"source": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			raw, err := withDefaults(instanceSchema, raw)
			if err != nil {
				return err
			}
			cfg, err := sdk.Decode[Config](raw)
			if err != nil {
				return err
			}
			dir := cfg.Dir
			if dir == "" {
				if env.StateDir == "" {
					return errors.New("dir is empty and the host gave this component no state directory: set dir")
				}
				dir = filepath.Join(env.StateDir, "uploads")
			}
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create the upload directory %s: %w. Check its permissions or choose another dir", dir, err)
			}
			u.mu.Lock()
			u.cfg, u.dir = cfg, dir
			u.mu.Unlock()
			return nil
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(sourcev1connect.NewSourceServiceHandler(u, opts...))
			mux.HandleFunc("PUT /upload/{name...}", u.put)
		},
	}, nil
}

type uploads struct {
	sourcev1connect.UnimplementedSourceServiceHandler
	env *sdk.Env
	mu  sync.Mutex
	cfg Config
	dir string
}

// record is one upload; files maps each path to its content hash.
type record struct {
	Digest string            `json:"digest"` // hex sha256 of the archive
	At     time.Time         `json:"at"`
	Bytes  int64             `json:"bytes"`
	Files  map[string]string `json:"files"`
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}(/[a-z0-9][a-z0-9._-]{0,62}){0,3}$`)

// repoDir is where one upload name lives; names are validated first.
func (u *uploads) repoDir(name string) string { return filepath.Join(u.dir, filepath.FromSlash(name)) }

func normName(n string) string {
	return strings.Trim(strings.ToLower(strings.TrimSpace(strings.TrimPrefix(n, "upload/"))), "/")
}

func (u *uploads) history(name string) []record {
	var hs []record
	b, err := os.ReadFile(filepath.Join(u.repoDir(name), "history.json"))
	if err == nil {
		_ = json.Unmarshal(b, &hs) // a damaged index lists nothing; uploads stay on disk
	}
	return hs
}

func (u *uploads) put(w http.ResponseWriter, r *http.Request) {
	name := normName(r.PathValue("name"))
	if !nameRe.MatchString(name) {
		http.Error(w, "the upload name must be 1 to 4 lowercase path segments of letters, digits, '.', '_' or '-', such as my-project/web", http.StatusBadRequest)
		return
	}
	u.mu.Lock()
	cfg, dir := u.cfg, u.dir
	u.mu.Unlock()
	limit := int64(max(1, cfg.MaxUploadMB)) << 20
	if r.ContentLength > limit {
		http.Error(w, fmt.Sprintf("the upload is %d MB; the limit is %d MB (maxUploadMB). Leave out dependencies and build output (node_modules, .git, dist), or raise the limit", r.ContentLength>>20, cfg.MaxUploadMB), http.StatusRequestEntityTooLarge)
		return
	}
	if err := os.MkdirAll(filepath.Join(dir, ".incoming"), 0o750); err != nil {
		http.Error(w, "cannot store the upload: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	tmp, err := os.CreateTemp(filepath.Join(dir, ".incoming"), "up-")
	if err != nil {
		http.Error(w, "cannot store the upload: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone after the rename; cleans up failures
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r.Body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		http.Error(w, "the upload was interrupted: "+err.Error()+". Send it again", http.StatusBadRequest)
		return
	}
	if n > limit {
		http.Error(w, fmt.Sprintf("the upload is larger than %d MB (maxUploadMB). Leave out dependencies and build output, or raise the limit", cfg.MaxUploadMB), http.StatusRequestEntityTooLarge)
		return
	}
	files, err := index(tmp.Name(), max(1, cfg.MaxFiles))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	digest := hex.EncodeToString(h.Sum(nil))

	u.mu.Lock()
	defer u.mu.Unlock()
	rd := u.repoDir(name)
	if err := os.MkdirAll(rd, 0o750); err != nil {
		http.Error(w, "cannot store the upload: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	if err := os.Rename(tmp.Name(), filepath.Join(rd, digest+".tar.gz")); err != nil {
		http.Error(w, "cannot store the upload: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	hs := u.history(name)
	ev := &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: name, Ref: "refs/heads/upload", Commit: digest,
		Author: r.Header.Get("X-Kild-Author"), Message: firstLine(r.Header.Get("X-Kild-Message"), "Upload"), Created: len(hs) == 0}
	if len(hs) > 0 {
		ev.Before = hs[len(hs)-1].Digest
	}
	if len(hs) == 0 || hs[len(hs)-1].Digest != digest {
		hs = append(hs, record{Digest: digest, At: time.Now().UTC(), Bytes: n, Files: files})
	}
	for len(hs) > max(1, cfg.KeepUploads) {
		if hs[0].Digest != digest {
			_ = os.Remove(filepath.Join(rd, hs[0].Digest+".tar.gz")) // pruned; a stray file is only disk
		}
		hs = hs[1:]
	}
	b, _ := json.Marshal(hs)
	if err := writeAtomic(filepath.Join(rd, "history.json"), b); err != nil {
		http.Error(w, "cannot record the upload: "+err.Error(), http.StatusInsufficientStorage)
		return
	}
	u.env.Logger.Info("source uploaded", "name", name, "digest", digest, "bytes", n, "files", len(files))
	out, _ := protojson.Marshal(ev)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(out)
}

func firstLine(s, def string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if s == "" {
		return def
	}
	return s
}

// index checks that the archive is a safe .tar.gz and hashes every file.
func index(file string, maxFiles int) (map[string]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("the upload is not a .tar.gz archive (%v). Pack the folder with: tar czf source.tar.gz -C <folder> ./", err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		hd, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the archive is damaged: %v. Pack it again", err)
		}
		name := path.Clean(strings.TrimPrefix(hd.Name, "./"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("the archive has an unsafe path %q (absolute or leaving the archive)", hd.Name)
		}
		if hd.Typeflag != tar.TypeReg && hd.Typeflag != tar.TypeSymlink {
			continue
		}
		if len(files) >= maxFiles {
			return nil, fmt.Errorf("the archive has more than %d files (maxFiles). Leave out dependencies such as node_modules", maxFiles)
		}
		h := sha256.New()
		if hd.Typeflag == tar.TypeSymlink {
			h.Write([]byte("link:" + hd.Linkname))
		} else if _, err := io.Copy(h, tr); err != nil { //nolint:gosec // size bounded by the upload limit
			return nil, fmt.Errorf("the archive is damaged: %v", err)
		}
		files[name] = hex.EncodeToString(h.Sum(nil))[:16]
	}
	if len(files) == 0 {
		return nil, errors.New("the archive is empty. Pack the folder's contents: tar czf source.tar.gz -C <folder> ./")
	}
	return files, nil
}

func writeAtomic(p string, b []byte) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// names lists every upload name, sorted.
func (u *uploads) names() []string {
	var out []string
	_ = filepath.WalkDir(u.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip unreadable parts
		}
		if d.IsDir() && d.Name() == ".incoming" {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == "history.json" {
			rel, _ := filepath.Rel(u.dir, filepath.Dir(p))
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func (u *uploads) repository(name string) *sourcev1.Repository {
	hs := u.history(name)
	r := &sourcev1.Repository{Id: name, FullName: name, DefaultBranch: "upload", Private: true}
	if len(hs) > 0 {
		r.CloneUrl = fileURL(filepath.Join(u.repoDir(name), hs[len(hs)-1].Digest+".tar.gz"))
	}
	return r
}

func fileURL(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows drive paths
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// known resolves a repository name, or "" when there is no such upload.
func (u *uploads) known(repo string) string {
	name := normName(repo)
	if !nameRe.MatchString(name) || len(u.history(name)) == 0 {
		return ""
	}
	return name
}

func (u *uploads) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{Polling: true, Uploads: true}}), nil
}

func (u *uploads) Validate(_ context.Context, req *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d := &componentv1.Diagnostics{}
	if u.known(req.Msg.Repository) == "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/repository", Code: "not_found",
			Message: fmt.Sprintf("nothing has been uploaded as %q yet. Upload the source first (kild up, or the dashboard)", req.Msg.Repository)})
	}
	return connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d}), nil
}

func (u *uploads) ListRepositories(_ context.Context, req *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	res := &sourcev1.ListRepositoriesResponse{}
	for _, n := range u.names() {
		if q := strings.ToLower(req.Msg.Query); q != "" && !strings.Contains(n, q) {
			continue
		}
		if req.Msg.Limit > 0 && len(res.Repositories) >= int(req.Msg.Limit) {
			break
		}
		res.Repositories = append(res.Repositories, u.repository(n))
	}
	return connect.NewResponse(res), nil
}

func (u *uploads) ParseWebhook(context.Context, *connect.Request[sourcev1.ParseWebhookRequest]) (*connect.Response[sourcev1.ParseWebhookResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("uploads have no webhooks: each upload answers with its push event"))
}

func (u *uploads) mustKnown(repo string) (string, error) {
	if n := u.known(repo); n != "" {
		return n, nil
	}
	return "", connect.NewError(connect.CodeNotFound, fmt.Errorf("nothing has been uploaded as %q", repo))
}

func (u *uploads) ListChangedFiles(_ context.Context, req *connect.Request[sourcev1.ListChangedFilesRequest]) (*connect.Response[sourcev1.ListChangedFilesResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	name, err := u.mustKnown(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	res := &sourcev1.ListChangedFilesResponse{}
	if req.Msg.Base == req.Msg.Head {
		return connect.NewResponse(res), nil
	}
	var base, head map[string]string
	for _, r := range u.history(name) {
		switch r.Digest {
		case req.Msg.Base:
			base = r.Files
		case req.Msg.Head:
			head = r.Files
		}
	}
	if base == nil || head == nil { // pruned or unknown: everything counts as changed
		res.Truncated = true
		return connect.NewResponse(res), nil
	}
	for p, h := range head {
		if base[p] != h {
			res.Paths = append(res.Paths, p)
		}
	}
	for p := range base {
		if _, ok := head[p]; !ok {
			res.Paths = append(res.Paths, p)
		}
	}
	sort.Strings(res.Paths)
	return connect.NewResponse(res), nil
}

func (u *uploads) IssueCloneCredentials(_ context.Context, req *connect.Request[sourcev1.IssueCloneCredentialsRequest]) (*connect.Response[sourcev1.IssueCloneCredentialsResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	name, err := u.mustKnown(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	tok := make([]byte, 16)
	_, _ = rand.Read(tok)
	return connect.NewResponse(&sourcev1.IssueCloneCredentialsResponse{CloneUrl: u.repository(name).CloneUrl, Username: "upload",
		Password: hex.EncodeToString(tok), ExpiresAtMs: time.Now().Add(time.Duration(max(60, u.cfg.TokenTTLSeconds)) * time.Second).UnixMilli()}), nil
}

func (u *uploads) GetCIState(_ context.Context, req *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, err := u.mustKnown(req.Msg.Repository); err != nil {
		return nil, err
	}
	return connect.NewResponse(&sourcev1.GetCIStateResponse{State: sourcev1.CIState_CI_STATE_NONE}), nil
}

func (u *uploads) ReportStatus(_ context.Context, req *connect.Request[sourcev1.ReportStatusRequest]) (*connect.Response[sourcev1.ReportStatusResponse], error) {
	r := req.Msg
	sum := sha256.Sum256([]byte(strings.Join([]string{normName(r.Repository), r.Commit, r.Kind.String(), r.Environment}, "|")))
	return connect.NewResponse(&sourcev1.ReportStatusResponse{Id: "up_" + hex.EncodeToString(sum[:8])}), nil // nowhere to report to
}

// Poll reports uploads made since the cursor, as pushes.
func (u *uploads) Poll(_ context.Context, req *connect.Request[sourcev1.PollRequest]) (*connect.Response[sourcev1.PollResponse], error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	name, err := u.mustKnown(req.Msg.Repository)
	if err != nil {
		return nil, err
	}
	var seen string
	if len(req.Msg.Cursor) > 0 {
		seen = string(req.Msg.Cursor)
	}
	hs := u.history(name)
	res := &sourcev1.PollResponse{Cursor: []byte(hs[len(hs)-1].Digest)}
	if seen == "" {
		return connect.NewResponse(res), nil
	}
	idx := -1
	for i, r := range hs {
		if r.Digest == seen {
			idx = i
		}
	}
	if idx == len(hs)-1 {
		return connect.NewResponse(res), nil
	}
	before := seen
	if idx < 0 { // the cursor's upload was pruned: report only the newest
		idx = len(hs) - 2
	}
	for _, r := range hs[idx+1:] {
		res.Events = append(res.Events, &sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: name, Ref: "refs/heads/upload",
			Commit: r.Digest, Before: before, Message: "Upload"})
		before = r.Digest
	}
	return connect.NewResponse(res), nil
}

// withDefaults lays raw over the schema's defaults (top level), so a partial
// config never leaves a field at its zero value.
// shortcut: copied in each build plugin; move into sdk.Config.Set once the SDK applies defaults itself.
func withDefaults(schemaJSON []byte, raw json.RawMessage) (json.RawMessage, error) {
	s, err := schema.Compile(schemaJSON)
	if err != nil {
		return nil, err
	}
	m := s.Defaults()
	if m == nil {
		m = map[string]any{}
	}
	if len(raw) > 0 && string(raw) != "null" {
		var over map[string]any
		if err := json.Unmarshal(raw, &over); err != nil {
			return nil, fmt.Errorf("config is not a JSON object: %w", err)
		}
		for k, v := range over {
			m[k] = v
		}
	}
	return json.Marshal(m)
}
