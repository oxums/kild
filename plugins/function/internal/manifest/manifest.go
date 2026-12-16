// Package manifest holds the checks every f/* runner makes on a function
// manifest (kild.function.v1), so their Validate answers agree.
package manifest

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

// Diag collects diagnostics by JSON pointer.
type Diag struct{ D *componentv1.Diagnostics }

// NewDiag is an empty Diag.
func NewDiag() *Diag { return &Diag{D: &componentv1.Diagnostics{}} }

func (d *Diag) Error(ptr, code, format string, a ...any) {
	d.D.Errors = append(d.D.Errors, &componentv1.FieldError{Path: ptr, Code: code, Message: fmt.Sprintf(format, a...)})
}

func (d *Diag) Warn(ptr, code, format string, a ...any) {
	d.D.Warnings = append(d.D.Warnings, &componentv1.FieldError{Path: ptr, Code: code, Message: fmt.Sprintf(format, a...)})
}

// Err is the first error as an INVALID_ARGUMENT connect error, nil without errors.
func (d *Diag) Err() error {
	if len(d.D.Errors) == 0 {
		return nil
	}
	e := d.D.Errors[0]
	return connect.NewError(connect.CodeInvalidArgument, errors.New(e.Path+": "+e.Message))
}

// CleanPath checks a file path: relative, slash-separated, no "..", no empty parts.
func CleanPath(p string) error {
	switch {
	case p == "":
		return errors.New("the file has no name")
	case strings.Contains(p, `\`):
		return fmt.Errorf("%q uses backslashes: use / between folders", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q is absolute: paths are relative to the function's folder", p)
	case path.Clean(p) != p || strings.HasPrefix(p, "../") || p == "..":
		return fmt.Errorf("%q is not a clean relative path (no .., ./ or double slashes)", p)
	}
	return nil
}

// Common checks what every runner needs: an id, clean unique paths, an entry
// among the files (unless needsFiles is false: f/oci) and the size limit.
func Common(m *functionv1.Manifest, needsFiles bool, maxBytes uint64) *Diag {
	d := NewDiag()
	if m == nil {
		d.Error("", "required", "no manifest")
		return d
	}
	if m.FunctionId == "" {
		d.Error("/functionId", "required", "the function needs an id (its resource id)")
	}
	seen := map[string]bool{}
	var total uint64
	for i, f := range m.Files {
		if err := CleanPath(f.Path); err != nil {
			d.Error(fmt.Sprintf("/files/%d/path", i), "invalid", "%s", err)
			continue
		}
		if seen[f.Path] {
			d.Error(fmt.Sprintf("/files/%d/path", i), "duplicate", "%s is listed twice; keep one", f.Path)
		}
		seen[f.Path] = true
		total += uint64(len(f.Content))
	}
	if maxBytes > 0 && total > maxBytes {
		d.Error("/files", "too_large", "the files add up to %d bytes, over this runner's %d-byte limit: move large assets to a bucket, or raise the runner's bundle limit in Settings → Components", total, maxBytes)
	}
	if !needsFiles {
		return d
	}
	switch {
	case len(m.Files) == 0:
		d.Error("/files", "required", "the function has no files: add one, e.g. index.ts")
	case m.Entry == "":
		d.Error("/entry", "required", "pick the entry file, the one that exports the handlers (e.g. index.ts)")
	case !seen[m.Entry]:
		d.Error("/entry", "missing", "the entry file %s is not among the function's files: rename it or pick another entry", m.Entry)
	}
	return d
}

// Env returns the manifest's environment plus the trigger token.
func Env(m *functionv1.Manifest) map[string]string {
	out := make(map[string]string, len(m.Env)+1)
	for k, v := range m.Env {
		out[k] = v
	}
	if m.TriggerToken != "" {
		out["KILD_TRIGGER_TOKEN"] = m.TriggerToken
	}
	return out
}
