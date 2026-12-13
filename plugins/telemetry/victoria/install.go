package victoria

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// binary is one Victoria program o/victoria runs.
type binary struct {
	name    string // "victoria-logs"
	repo    string // GitHub repository under VictoriaMetrics
	exe     string // the file inside the tarball
	version string
	sha256  string // of the tarball; "" = use the pinned one
}

// pinned are the tarball checksums this Kild release trusts, copied from each
// release's <asset>_checksums.txt and re-checked by downloading them.
var pinned = map[string]string{
	"victoria-logs-linux-amd64-v1.56.0.tar.gz":     "6b6dd5d6a19ea0402d1919a5326061b17203612b6d393574c4458920d179a69f",
	"victoria-logs-linux-arm64-v1.56.0.tar.gz":     "1d710c5b883408179bc849cfa9e34438de7655ed5e9760b1171aa050f7c8eb3e",
	"victoria-metrics-linux-amd64-v1.158.0.tar.gz": "e79ed8a7f4c83d5ec11f14e701120ed79d6724a8d613b82c3bcc1505edb0c311",
	"victoria-metrics-linux-arm64-v1.158.0.tar.gz": "e3ae7b253a1b949e3e37c8eec70b97e7d767e9a09974a83b28e2ec72381729aa",
	"victoria-traces-linux-amd64-v0.13.0.tar.gz":   "789e006d076f3c8b99de7bb1d0277024a7db776db0294d1c27fcc5422d98c4bc",
	"victoria-traces-linux-arm64-v0.13.0.tar.gz":   "210bc863666865ba9a4ff0a19901318042da0c474d248fec69ca71c07b1e5f7a",
}

func (b binary) asset() string {
	return fmt.Sprintf("%s-%s-%s-%s.tar.gz", b.name, runtime.GOOS, runtime.GOARCH, b.version)
}

// platformError says why this host cannot run the release binaries ("" = it can).
func platformError() string {
	if runtime.GOOS != "linux" {
		return fmt.Sprintf("o/victoria runs VictoriaLogs and VictoriaMetrics on Linux (amd64 or arm64); this host is %s/%s. Use o/fake for development on this machine.", runtime.GOOS, runtime.GOARCH)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return fmt.Sprintf("o/victoria needs linux/amd64 or linux/arm64 (VictoriaMetrics publishes no %s build in the pinned releases); use o/fake or an external store on this host.", runtime.GOARCH)
	}
	return ""
}

// installer fetches and verifies binaries. progress is shown in health while it runs.
type installer struct {
	dir      string // binDir
	urlTmpl  string // {repo} {version} {asset}
	timeout  time.Duration
	progress atomic.Value // string
}

// path is where a binary lives once installed: one directory per version, so
// an upgrade never touches the running one and a half-finished run leaves
// only a temp file.
func (in *installer) path(b binary) string {
	return filepath.Join(in.dir, fmt.Sprintf("%s-%s-%s-%s", b.name, b.version, runtime.GOOS, runtime.GOARCH), b.exe)
}

// ensure returns the binary's path, downloading and verifying it first if needed.
func (in *installer) ensure(ctx context.Context, b binary) (string, error) {
	dst := in.path(b)
	if st, err := os.Stat(dst); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
		return dst, nil
	}
	want := b.sha256
	if want == "" {
		want = pinned[b.asset()]
	}
	if want == "" {
		return "", fmt.Errorf("%s is not pinned in this Kild release, so its checksum is unknown: set the %sSha256 setting to the sha256 listed in %s_checksums.txt of that release (or pick the default version)",
			b.asset(), strings.TrimPrefix(b.name, "victoria-"), strings.TrimSuffix(b.asset(), ".tar.gz"))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w (set binDir to a writable directory)", filepath.Dir(dst), err)
	}
	url := strings.NewReplacer("{repo}", b.repo, "{version}", b.version, "{asset}", b.asset()).Replace(in.urlTmpl)
	tmp, err := os.CreateTemp(in.dir, ".download-*")
	if err != nil {
		return "", fmt.Errorf("create a temp file in %s: %w (is the disk full or read-only?)", in.dir, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // gone after rename; cleans up a failed run
	sum, n, err := in.download(ctx, url, tmp, b.asset())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("download %s: %w. Check that this server can reach %s (proxy, firewall, offline), or set downloadURL to a mirror, or put the verified binary at %s yourself", url, err, hostOf(url), dst)
	}
	if sum != want {
		return "", fmt.Errorf("checksum mismatch for %s (%d bytes): got sha256 %s, want %s. The download was corrupted or tampered with; it was not installed. Retry, or check downloadURL", b.asset(), n, sum, want)
	}
	if err := extract(tmp.Name(), b.exe, dst); err != nil {
		return "", fmt.Errorf("unpack %s: %w", b.asset(), err)
	}
	return dst, nil
}

func hostOf(url string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://")
	if i := strings.IndexByte(s, '/'); i > 0 {
		return s[:i]
	}
	return s
}

func (in *installer) download(ctx context.Context, url string, w io.Writer, what string) (string, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, in.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "kild")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = res.Body.Close() }() // read side
	if res.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("the server answered %s", res.Status)
	}
	h := sha256.New()
	pw := &progressWriter{total: res.ContentLength, set: func(s string) { in.progress.Store("downloading " + what + " " + s) }}
	n, err := io.Copy(io.MultiWriter(w, h, pw), res.Body)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", n, fmt.Errorf("took longer than downloadTimeoutSeconds (%s) after %d bytes", in.timeout, n)
		}
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

type progressWriter struct {
	total, n int64
	last     int64
	set      func(string)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if p.n-p.last >= 1<<20 || p.n == p.total {
		p.last = p.n
		if p.total > 0 {
			p.set(fmt.Sprintf("%d%%", p.n*100/p.total))
		} else {
			p.set(fmt.Sprintf("%d MB", p.n>>20))
		}
	}
	return len(b), nil
}

// extract copies the one file named exe out of a .tar.gz to dst, through a
// temp file renamed into place, so dst exists only when complete.
func extract(archive, exe, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read side
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s is not in the archive", exe)
		}
		if err != nil {
			return err
		}
		if filepath.Base(h.Name) != exe || h.Typeflag != tar.TypeReg {
			continue
		}
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".unpack-*")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(tmp.Name()) }() // gone after rename
		if _, err := io.Copy(tmp, io.LimitReader(tr, 1<<30)); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("%w (is the disk full?)", err)
		}
		if err := tmp.Chmod(0o755); err != nil {
			_ = tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), dst)
	}
}
