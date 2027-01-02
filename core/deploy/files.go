package deploy

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"strconv"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// File mounts (D24, docs/17 "File mounts"): each deployment freezes its
// files with its variables. Text files are templates by default: their
// ${{ … }} references are filled by the variable engine exactly as a
// variable's value would be (the file is resolved as a hidden variable of
// the service), so the same names, functions and warnings apply. A file
// that is, or was built from, a secret is stored sealed on the deployment
// and opened only at Apply.

// SetFileMaxBytes caps one rendered file (also checked when it is staged).
var SetFileMaxBytes = config.NewInt("limits.file.max_bytes", 1<<20,
	config.Desc("File mount size limit", "The largest file that can be mounted into a service (after its ${{ }} references are filled)."),
	config.UnitOf("bytes"), config.Range(1, 64<<20), config.In(config.ScopeInstance, config.ScopeProject))

// SnapFile is one rendered file of a deployment.
type SnapFile struct {
	Path    string `json:"path"`
	Mode    uint32 `json:"mode"`
	Content []byte `json:"content,omitempty"` // plain files
	Sealed  string `json:"sealed,omitempty"`  // secret files, sealed for "deploy.<resource>"
	Size    int    `json:"size"`
}

// FileSource is where a file's content comes from, resolved against a document.
type FileSource struct {
	Text     string // plaintext (opened when sealed)
	Binary   bool
	Template bool
	Secret   bool
}

// FileContent returns a mount's raw content and flags, opening sealed values.
func FileContent(ctx context.Context, open vars.Opener, doc *domain.Document, resID string, f domain.FileMount) (FileSource, error) {
	content, enc, sealed, tmpl, owner, name := f.Content, f.Encoding, f.Sealed, f.Template, resID, "file:"+f.ID
	if f.Shared != "" {
		sf, ok := doc.SharedFiles[f.Shared]
		if !ok {
			return FileSource{}, fmt.Errorf("%s mounts the shared file %q, which no longer exists. Mount another file there or detach it", f.Path, f.Shared)
		}
		content, enc, sealed, tmpl, owner, name = sf.Content, sf.Encoding, sf.Sealed, sf.Template, vars.SharedOwner, "file:"+f.Shared
	}
	if sealed && open != nil {
		pt, err := open(ctx, owner, name, content)
		if err != nil {
			return FileSource{}, err
		}
		content = pt
	}
	out := FileSource{Text: content, Binary: enc == "base64", Secret: sealed}
	if out.Binary {
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return FileSource{}, fmt.Errorf("%s: uploaded content is not valid base64 (%v); upload the file again", f.Path, err)
		}
		out.Text = string(b)
	}
	out.Template = !out.Binary && (tmpl == nil || *tmpl)
	return out, nil
}

// WithFiles is doc for the question who uses something: each template file of a
// service stands beside its variables, as the hidden variable it is filled as.
// What asks a document for references sees variables only, and a token that is
// only in a file would be forgotten when it is rotated. Secret files are
// templates too and are opened, so the copy is never stored or sent.
func WithFiles(ctx context.Context, open vars.Opener, doc *domain.Document) *domain.Document {
	out := *doc
	out.Resources = maps.Clone(doc.Resources)
	for id, r := range doc.Resources {
		if r == nil || len(r.Files) == 0 {
			continue
		}
		rc := *r
		rc.Variables = map[string]domain.Variable{}
		maps.Copy(rc.Variables, r.Variables)
		for i, f := range r.Files {
			if f.Variable != "" {
				continue // the variable is there already
			}
			// One that does not open, or is gone, fails the service's own deployment with the reason.
			if src, err := FileContent(ctx, open, doc, id, f); err == nil && src.Template && vars.Parse(src.Text) != nil {
				rc.Variables["KILD_FILE_"+strconv.Itoa(i)] = domain.Variable{Value: src.Text, Scope: domain.VarRun}
			}
		}
		out.Resources[id] = &rc
	}
	return &out
}

// RenderFiles renders a resource's files against doc: variable sources take
// the resolved value, templates are filled by the variable engine. res is
// the resource's resolved variables (Resolve on doc); in is the input it
// was resolved with, reused for templates.
func RenderFiles(ctx context.Context, in vars.Input, res *vars.Resolved, maxBytes int) ([]RenderedFile, []string, error) {
	r := in.Doc.Resources[in.ResourceID]
	if r == nil || len(r.Files) == 0 {
		return nil, nil, nil
	}
	out := make([]RenderedFile, len(r.Files))
	var tmpl *domain.Document
	hidden := map[int]string{}
	for i, f := range r.Files {
		out[i] = RenderedFile{Mount: f}
		if f.Variable != "" {
			v, ok := res.Run[f.Variable]
			if !ok {
				return nil, nil, fmt.Errorf("%s takes its content from the variable %s, which the service does not have (or is build-only). Add the variable or pick another source", f.Path, f.Variable)
			}
			out[i].Content, out[i].Secret = []byte(v), res.Secret[f.Variable]
			continue
		}
		src, err := FileContent(ctx, in.Open, in.Doc, in.ResourceID, f)
		if err != nil {
			return nil, nil, err
		}
		out[i].Content, out[i].Secret = []byte(src.Text), src.Secret
		if src.Template && vars.Parse(src.Text) != nil {
			if tmpl == nil {
				tmpl = in.Doc.Clone()
			}
			name := "KILD_FILE_" + strconv.Itoa(i) // KILD_ names are reserved, so never a user's variable
			tr := tmpl.Resources[in.ResourceID]
			if tr.Variables == nil {
				tr.Variables = map[string]domain.Variable{}
			}
			tr.Variables[name] = domain.Variable{Value: src.Text, Scope: domain.VarRun}
			hidden[i] = name
		}
	}
	var warnings []string
	if tmpl != nil {
		tin := in
		tin.Doc = tmpl
		tres, err := vars.Resolve(ctx, tin)
		if err != nil {
			return nil, nil, err
		}
		for i, name := range hidden {
			out[i].Content = []byte(tres.Run[name])
			out[i].Secret = out[i].Secret || tres.Secret[name]
		}
		for _, w := range tres.Warnings {
			if !contains(res.Warnings, w) {
				warnings = append(warnings, "file mount: "+w)
			}
		}
	}
	for _, f := range out {
		if len(f.Content) > maxBytes {
			return nil, nil, fmt.Errorf("%s is %d bytes once rendered; the limit is %d (limits.file.max_bytes). Shrink the file or raise the limit", f.Mount.Path, len(f.Content), maxBytes)
		}
	}
	return out, warnings, nil
}

// RenderedFile is a mount with its final content.
type RenderedFile struct {
	Mount   domain.FileMount
	Content []byte
	Secret  bool
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// freezeFiles renders the resource's files onto the snapshot.
func (e *Engine) freezeFiles(ctx context.Context, tx store.Tx, in vars.Input, res *vars.Resolved, projectID, envID string, snap *Snapshot) error {
	files, warnings, err := RenderFiles(ctx, in, res, SetFileMaxBytes.Get(e.cfg, e.chain(projectID, "")))
	if err != nil {
		return err
	}
	snap.Warnings = append(snap.Warnings, warnings...)
	for _, f := range files {
		sf := SnapFile{Path: f.Mount.Path, Mode: fileMode(f.Mount.Mode), Size: len(f.Content)}
		if f.Secret {
			if sf.Sealed, err = vars.Seal(ctx, e.st.Sealer(), tx, projectID, envID, "deploy."+in.ResourceID, "file:"+f.Mount.Path, string(f.Content)); err != nil {
				return err
			}
		} else {
			sf.Content = f.Content
		}
		snap.Files = append(snap.Files, sf)
	}
	return nil
}

func fileMode(m uint32) uint32 {
	if m == 0 {
		return 0o444
	}
	return m & 0o7777
}

// specFiles opens a snapshot's files for the backend.
func (e *Engine) specFiles(ctx context.Context, d *domain.Deployment, snap *Snapshot) ([]*containerv1.FileMount, error) {
	snap = e.withLiveFiles(ctx, d, snap) // files reloaded live since the deploy (sharedfiles.go)
	if len(snap.Files) == 0 {
		return nil, nil
	}
	open := vars.NewOpener(e.st.Sealer(), e.st, d.EnvironmentID)
	renew, err := e.renewer(ctx, d)
	if err != nil {
		return nil, err
	}
	out := make([]*containerv1.FileMount, 0, len(snap.Files))
	for _, f := range snap.Files {
		content := f.Content
		if f.Sealed != "" {
			pt, err := open(ctx, "deploy."+d.ResourceID, "file:"+f.Path, f.Sealed)
			if err != nil {
				return nil, err
			}
			content = []byte(pt)
		}
		if renew != nil {
			content = []byte(renew(string(content)))
		}
		out = append(out, &containerv1.FileMount{Path: f.Path, Content: content, Mode: f.Mode})
	}
	return out, nil
}
