package fneditor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lu2000luk/kild/core/config"
)

// States of the VS Code build on this server.
const (
	StateMissing     = "missing"     // not downloaded yet
	StateDownloading = "downloading" // downloading or unpacking now
	StateReady       = "ready"
	StateFailed      = "failed" // the last try failed: Error says why and what to do
)

// Status is where the VS Code build stands.
type Status struct {
	State   string `json:"state" enum:"missing,downloading,ready,failed"`
	URL     string `json:"url" doc:"functions.editor.vscode.url"`
	Version string `json:"version,omitempty" doc:"The VS Code version, once unpacked."`
	Done    int64  `json:"doneBytes" doc:"Downloaded so far."`
	Total   int64  `json:"totalBytes,omitempty" doc:"The download's size, when the server said."`
	Error   string `json:"error,omitempty" doc:"Why the last try failed, and how to fix it."`
	Key     string `json:"key,omitempty" doc:"The build's folder under /editor/vscode/ (changes with the URL and checksum)."`
}

// Cache downloads, checks and unpacks the VS Code build once, and says where it is.
type Cache struct {
	Dir    string // the cache folder, e.g. <data>/editor
	Config *config.Resolver
	HTTP   *http.Client // nil: a default client
	Log    *slog.Logger

	mu      sync.Mutex
	running string // key being fetched
	failed  map[string]string
	done    atomic.Int64
	total   atomic.Int64
}

// key names one (url, integrity) pair: a new pin is a new folder.
func key(url, integrity string) string {
	h := sha256.Sum256([]byte(url + "\x00" + integrity))
	return hex.EncodeToString(h[:6])
}

func (c *Cache) pin() (string, string, string) {
	u, in := strings.TrimSpace(SetURL.Get(c.Config, config.Instance)), strings.TrimSpace(SetIntegrity.Get(c.Config, config.Instance))
	return u, in, key(u, in)
}

// Path is the unpacked build of key, when it is there.
func (c *Cache) Path(k string) (string, bool) {
	if k == "" || strings.ContainsAny(k, `/\.`) {
		return "", false
	}
	dir := filepath.Join(c.Dir, "vscode", k)
	_, err := os.Stat(filepath.Join(dir, ".ok"))
	return dir, err == nil
}

// Status reports the pinned build's state.
func (c *Cache) Status() Status {
	u, _, k := c.pin()
	st := Status{State: StateMissing, URL: u, Key: k}
	if dir, ok := c.Path(k); ok {
		st.State = StateReady
		if b, err := os.ReadFile(filepath.Join(dir, ".ok")); err == nil {
			st.Version = strings.TrimSpace(string(b))
		}
		return st
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.running == k:
		st.State, st.Done, st.Total = StateDownloading, c.done.Load(), c.total.Load()
	case c.failed[k] != "":
		st.State, st.Error = StateFailed, c.failed[k]
	}
	return st
}

// Ensure starts fetching the pinned build in the background unless it is
// there or on its way, and returns the status. A failed build is retried.
func (c *Cache) Ensure() Status {
	st := c.Status()
	if st.State == StateReady || st.State == StateDownloading {
		return st
	}
	u, in, k := c.pin()
	c.mu.Lock()
	if c.running != "" {
		c.mu.Unlock()
		return c.Status()
	}
	c.running = k
	delete(c.failed, k)
	c.done.Store(0)
	c.total.Store(0)
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), SetTimeout.Get(c.Config, config.Instance))
		defer cancel()
		err := c.fetch(ctx, u, in, k)
		// A build pinned while this one ran was turned away by the running check: start it now.
		defer func() {
			if _, _, now := c.pin(); now != k {
				c.Ensure()
			}
		}()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.running = ""
		if err != nil {
			if c.failed == nil {
				c.failed = map[string]string{}
			}
			c.failed[k] = err.Error()
			if c.Log != nil {
				c.Log.Warn("function editor: VS Code download failed", "url", u, "err", err)
			}
		}
	}()
	return c.Status()
}

// fetch downloads u, checks it against integrity and unpacks it as k.
func (c *Cache) fetch(ctx context.Context, u, integrity, k string) error {
	if integrity == "" { // the checksum published with the build (the vscode-web workflow writes <archive>.sri)
		var b bytes.Buffer
		if err := c.download(ctx, u+".sri", &b, 1024); err != nil {
			return fmt.Errorf("no checksum to verify the VS Code download with: functions.editor.vscode.integrity is empty and %s.sri could not be read (%v). "+
				"Set functions.editor.vscode.integrity to the build's sha512-… hash, or publish the .sri file next to the archive", u, err)
		}
		integrity = strings.TrimSpace(b.String())
		c.done.Store(0)
		c.total.Store(0)
	}
	want, err := parseSRI(integrity)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(c.Dir, "vscode"), 0o755); err != nil {
		return fmt.Errorf("could not create %s (%v): check the data directory's permissions and free space", c.Dir, err)
	}
	if old, _ := filepath.Glob(filepath.Join(c.Dir, "vscode", "download-*.tgz")); len(old) > 0 { // left by a run that was killed
		for _, f := range old {
			_ = os.Remove(f)
		}
	}
	tmp, err := os.CreateTemp(filepath.Join(c.Dir, "vscode"), "download-*.tgz")
	if err != nil {
		return fmt.Errorf("could not write to %s (%v): free some disk space (the editor needs about 200 MB) or fix the folder's permissions", c.Dir, err)
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	maxBytes := int64(SetMaxBytes.Get(c.Config, config.Instance))
	if err := c.download(ctx, u, io.MultiWriter(tmp, want.h), maxBytes); err != nil {
		return err
	}
	if err := want.check(); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	final := filepath.Join(c.Dir, "vscode", k)
	work := final + ".unpacking"
	_ = os.RemoveAll(work) // a half-finished earlier run
	root := strings.Trim(strings.TrimSpace(SetRoot.Get(c.Config, config.Instance)), "/")
	if err := unpack(tmp, work, root, int64(SetMaxUnpacked.Get(c.Config, config.Instance))); err != nil {
		_ = os.RemoveAll(work)
		return err
	}
	if _, err := os.Stat(filepath.Join(work, "out", "vs", "workbench", "workbench.web.main.js")); err != nil && !ESM(work) {
		_ = os.RemoveAll(work)
		return fmt.Errorf("the download is not a VS Code for the Web build: %s/out/vs/workbench/ has neither workbench.web.main.internal.js (VS Code 1.94 and later) nor workbench.web.main.js. "+
			"Check functions.editor.vscode.url and functions.editor.vscode.root (the folder in the archive that holds out/)", root)
	}
	if err := os.WriteFile(filepath.Join(work, ".ok"), []byte(buildVersion(work)), 0o644); err != nil {
		_ = os.RemoveAll(work)
		return err
	}
	_ = os.RemoveAll(final)
	return os.Rename(work, final)
}

// ESM reports a build that loads as ES modules (VS Code 1.94 and later), not with the AMD loader.
func ESM(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "out", "vs", "workbench", "workbench.web.main.internal.js"))
	return err == nil
}

func buildVersion(dir string) string {
	var p struct {
		Version string `json:"version"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err == nil && json.Unmarshal(b, &p) == nil {
		return p.Version
	}
	return ""
}

// progress counts bytes into the status.
type progress struct {
	w io.Writer
	n *atomic.Int64
}

func (p progress) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.n.Add(int64(n))
	return n, err
}

func (c *Cache) download(ctx context.Context, raw string, w io.Writer, maxBytes int64) error {
	pu, err := url.Parse(raw)
	if err != nil || (pu.Scheme != "https" && pu.Scheme != "http" && pu.Scheme != "file") {
		return fmt.Errorf("functions.editor.vscode.url %q is not an https:// or file:// URL: set it to the VS Code for the Web archive", raw)
	}
	var body io.Reader
	if pu.Scheme == "file" {
		p := pu.Path
		if len(p) > 2 && p[0] == '/' && p[2] == ':' { // file:///C:/… on Windows
			p = p[1:]
		}
		f, err := os.Open(filepath.FromSlash(p))
		if err != nil {
			return fmt.Errorf("could not open %s (%v): copy the VS Code for the Web archive there, or fix functions.editor.vscode.url", p, err)
		}
		defer func() { _ = f.Close() }()
		if fi, err := f.Stat(); err == nil {
			c.total.Store(fi.Size())
		}
		body = f
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return err
		}
		hc := c.HTTP
		if hc == nil {
			hc = http.DefaultClient
		}
		res, err := hc.Do(req)
		if err != nil {
			return offline(pu.Host, raw, err)
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("%s answered %s for %s: the pinned version may have been moved or removed. Check functions.editor.vscode.url, or download the archive elsewhere and point the setting at it with file://", pu.Host, res.Status, raw)
		}
		c.total.Store(max(res.ContentLength, 0))
		body = res.Body
	}
	n, err := io.Copy(progress{w, &c.done}, io.LimitReader(body, maxBytes+1))
	switch {
	case err != nil && ctx.Err() != nil:
		return fmt.Errorf("the download of %s took longer than functions.editor.vscode.timeout (%s): the connection is slow; raise the timeout, or download it elsewhere and use a file:// URL", raw, SetTimeout.Get(c.Config, config.Instance))
	case err != nil:
		return offline(pu.Host, raw, err)
	case n > maxBytes:
		return fmt.Errorf("%s is larger than functions.editor.vscode.max_bytes (%d bytes): raise the limit if this is the archive you want", raw, maxBytes)
	}
	return nil
}

func offline(host, raw string, err error) error {
	var dns *net.DNSError
	why := "the connection failed"
	if errors.As(err, &dns) {
		why = "its name does not resolve: this server may have no internet access or no DNS"
	}
	return fmt.Errorf("could not download VS Code for the Web from %s (%s: %v). Allow outbound HTTPS to %s, or download %s on another machine, copy it to this server and set functions.editor.vscode.url to file:///path/to/the.tgz", host, why, err, host, raw)
}

// sri is a Subresource Integrity expectation (https://www.w3.org/TR/SRI/).
type sri struct {
	alg  string
	want []byte
	h    hash.Hash
}

func parseSRI(s string) (*sri, error) {
	alg, b64, ok := strings.Cut(strings.TrimSpace(s), "-")
	want, err := base64.StdEncoding.DecodeString(b64)
	if !ok || err != nil {
		return nil, fmt.Errorf("functions.editor.vscode.integrity %q is not a Subresource Integrity hash: set it to sha512-<base64> (npm view <package>@<version> dist.integrity) or sha256-<base64>", s)
	}
	switch alg {
	case "sha512":
		return &sri{alg, want, sha512.New()}, nil
	case "sha384":
		return &sri{alg, want, sha512.New384()}, nil
	case "sha256":
		return &sri{alg, want, sha256.New()}, nil
	}
	return nil, fmt.Errorf("functions.editor.vscode.integrity uses %q: use sha256, sha384 or sha512", alg)
}

func (s *sri) check() error {
	got := s.h.Sum(nil)
	if string(got) != string(s.want) {
		return fmt.Errorf("the download does not match functions.editor.vscode.integrity (expected %s-%s, got %s-%s): it was changed or damaged on the way, so nothing was installed. "+
			"If you changed functions.editor.vscode.url on purpose, set the integrity to the new file's", s.alg, base64.StdEncoding.EncodeToString(s.want), s.alg, base64.StdEncoding.EncodeToString(got))
	}
	return nil
}

// unpack writes the regular files of the .tgz r under root into dir, refusing
// paths that leave dir and stopping past maxBytes. Links and devices are skipped.
func unpack(r io.Reader, dir, root string, maxBytes int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("the download is not a .tgz archive (%v): check functions.editor.vscode.url", err)
	}
	tr := tar.NewReader(gz)
	prefix := root + "/"
	if root == "" {
		prefix = ""
	}
	var total int64
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the archive is damaged (%v): delete it and try again", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if !strings.HasPrefix(name+"/", prefix) || name+"/" == prefix {
			continue
		}
		rel := strings.TrimPrefix(name, prefix)
		if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) || strings.Contains(rel, `\`) || strings.Contains(rel, ":") {
			return fmt.Errorf("the archive has an unsafe path %q: refused", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			found = true
			if total += h.Size; total > maxBytes {
				return fmt.Errorf("the archive unpacks to more than functions.editor.vscode.max_unpacked_bytes (%d bytes): refused", maxBytes)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return fmt.Errorf("could not write %s (%v): free some disk space or fix the data directory's permissions", dst, err)
			}
			_, err = io.Copy(f, io.LimitReader(tr, h.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("could not write %s (%v): free some disk space", dst, err)
			}
		}
	}
	if !found {
		return fmt.Errorf("the archive has nothing under %q: set functions.editor.vscode.root to the folder that holds out/", root)
	}
	return nil
}
