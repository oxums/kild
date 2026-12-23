package wasm

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

const (
	artifactDir  = "artifacts/sha256"
	artifactType = "application/wasm"
	// artifactGrace is how long a component stays that no function uses: an
	// upload and the deployment that needs it are two calls.
	artifactGrace = time.Hour
)

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// artifacts holds components by digest, in the one directory the runner
// process may write to. It is opened as a Root so that a process someone broke
// into cannot lead Kild out of it with a link.
type artifacts struct {
	dir  string
	root *os.Root
	mu   sync.Mutex // sweep and put against has
}

func openArtifacts(dir string) (*artifacts, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if err := root.MkdirAll(artifactDir, 0o700); err != nil {
		_ = root.Close()
		return nil, err
	}
	a := &artifacts{dir: dir, root: root}
	for _, e := range a.list() {
		if strings.HasPrefix(e.Name(), "put-") { // an upload the last run did not finish
			_ = root.Remove(path.Join(artifactDir, e.Name()))
		}
	}
	return a, nil
}

func fileOf(digest string) string {
	return path.Join(artifactDir, strings.TrimPrefix(digest, "sha256:"))
}

func (a *artifacts) path(digest string) string {
	return filepath.Join(a.dir, filepath.FromSlash(fileOf(digest)))
}

func (a *artifacts) list() []fs.DirEntry {
	es, _ := fs.ReadDir(a.root.FS(), artifactDir)
	return es
}

// has reports whether the component is here, and keeps it for another grace.
func (a *artifacts) has(art *functionv1.Artifact) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.keep(art)
}

// keep is has for callers that hold a.mu.
func (a *artifacts) keep(art *functionv1.Artifact) bool {
	st, err := a.root.Lstat(fileOf(art.Digest))
	if err != nil || !st.Mode().IsRegular() || uint64(st.Size()) != art.Size { //nolint:gosec // sizes are not negative
		return false
	}
	now := time.Now()
	return a.root.Chtimes(fileOf(art.Digest), now, now) == nil
}

// checkArtifact says what is wrong with the description of a function's component: the field and why.
func checkArtifact(art *functionv1.Artifact, maxBytes uint64) (field, code string, err error) {
	if art.GetMediaType() == compiledType {
		return "/artifact/mediaType", "invalid", errors.New("this is compiled code, not a component: upload the .wasm file it was compiled from")
	}
	return checkFile(art, maxBytes)
}

// checkFile is checkArtifact for compiled code too.
func checkFile(art *functionv1.Artifact, maxBytes uint64) (field, code string, err error) {
	switch {
	case art == nil:
		return "/artifact", "required", errors.New("the function has no component: upload its .wasm file")
	case !digestRe.MatchString(art.Digest):
		return "/artifact/digest", "invalid", fmt.Errorf("%q is not a digest: it must be sha256: and 64 lowercase hex digits", art.Digest)
	case art.Size == 0:
		return "/artifact/size", "invalid", errors.New("the component is empty: build it again and upload the .wasm file")
	case art.Size > maxBytes:
		return "/artifact/size", "too_large", fmt.Errorf("the component has %d bytes, over this runner's limit of %d: build it for size (strip debug information), or raise maxArtifactBytes in the runner's settings", art.Size, maxBytes)
	case art.MediaType != artifactType && art.MediaType != compiledType:
		return "/artifact/mediaType", "invalid", fmt.Errorf("the component's media type is %q and must be %s: upload a .wasm file", art.MediaType, artifactType)
	}
	return "", "", nil
}

// errUpload is an upload's own fault, not this server's.
type errUpload struct{ error }

// put stores what next returns, until io.EOF, if it is art. Uploading the same
// component twice, or twice at once, is fine.
func (a *artifacts) put(art *functionv1.Artifact, next func() ([]byte, error)) error {
	if a.has(art) {
		return nil
	}
	tmp := path.Join(artifactDir, "put-"+rand.Text())
	f, err := a.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return a.failed(err)
	}
	defer func() {
		_ = f.Close()
		_ = a.root.Remove(tmp) // gone already when all went well
	}()
	sum, size := sha256.New(), uint64(0)
	for {
		chunk, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if size += uint64(len(chunk)); size > art.Size {
			return errUpload{fmt.Errorf("the upload is larger than the %d bytes it announced: nothing was kept; upload the component again", art.Size)}
		}
		_, _ = sum.Write(chunk)
		if _, err := f.Write(chunk); err != nil {
			return a.failed(err)
		}
	}
	if size != art.Size {
		return errUpload{fmt.Errorf("the upload ended after %d of %d bytes: nothing was kept; upload the component again", size, art.Size)}
	}
	if got := "sha256:" + hex.EncodeToString(sum.Sum(nil)); got != art.Digest {
		return errUpload{fmt.Errorf("the uploaded bytes hash to %s, not %s: they changed on the way, nothing was kept; upload the component again", got, art.Digest)}
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return a.failed(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keep(art) { // another upload of it was quicker; on Windows, replacing a file locks out who opens it
		return nil
	}
	if err := a.root.Rename(tmp, fileOf(art.Digest)); err != nil {
		return a.failed(err)
	}
	return nil
}

func (a *artifacts) failed(err error) error {
	return fmt.Errorf("the component could not be stored in %s: %w. Check that the disk has room and that Kild's user may write there, then deploy again", a.dir, err)
}

// intact reports whether the file still has the bytes its name says.
func (a *artifacts) intact(digest string) bool {
	f, err := a.root.Open(fileOf(digest))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	_, err = io.Copy(sum, f)
	return err == nil && "sha256:"+hex.EncodeToString(sum.Sum(nil)) == digest
}

func (a *artifacts) drop(digest string) { _ = a.root.Remove(fileOf(digest)) }

// sweep removes the components no digest in used names, once they are old.
func (a *artifacts) sweep(used map[string]bool, grace time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.list() {
		st, err := e.Info()
		if err == nil && !used["sha256:"+e.Name()] && time.Since(st.ModTime()) > grace {
			_ = a.root.Remove(path.Join(artifactDir, e.Name()))
		}
	}
}
