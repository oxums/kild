package bk

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A helper is a pinned upstream release a builder downloads the first time it
// needs it (docs/04: "Helper binaries a component needs are downloaded when an
// admin enables the component, pinned by digest"). The checksums are the
// sha256 digests GitHub publishes for each release asset; a download that does
// not match is refused.
type helper struct {
	Name    string
	Version string
	Files   []string          // binaries kept from the archive (by base name)
	Extra   []string          // kept too, but an installation without them is complete
	Asset   map[string]string // GOARCH → release asset path under the mirror
	SHA256  map[string]string // GOARCH → sha256 of the asset
}

// Pinned per Kild release, for reproducible builds.
var (
	helperBuildKit = helper{
		Name: "buildkit", Version: "v0.35.2",
		Files: []string{"buildkitd", "buildctl", "buildkit-runc"},
		Extra: emulatorFiles(),
		Asset: map[string]string{
			"amd64":   "moby/buildkit/releases/download/v0.35.2/buildkit-v0.35.2.linux-amd64.tar.gz",
			"arm64":   "moby/buildkit/releases/download/v0.35.2/buildkit-v0.35.2.linux-arm64.tar.gz",
			"riscv64": "moby/buildkit/releases/download/v0.35.2/buildkit-v0.35.2.linux-riscv64.tar.gz",
		},
		SHA256: map[string]string{
			"amd64":   "4c4f173e211d644cc02b04f6af5701d570888edcc28509e2b2835fa1cff49b67",
			"arm64":   "57def7822b3159b49843bcce41adde80f5622d0f28352acd5779a082b6ab9eb1",
			"riscv64": "20802f230543de0e6c810a516d30a093d03dec07ba725b2eee86a367ce010a19",
		},
	}
	helperRailpack = helper{
		Name: "railpack", Version: "v0.46.1",
		Files: []string{"railpack"},
		Asset: map[string]string{
			"amd64": "railwayapp/railpack/releases/download/v0.46.1/railpack-v0.46.1-x86_64-unknown-linux-musl.tar.gz",
			"arm64": "railwayapp/railpack/releases/download/v0.46.1/railpack-v0.46.1-arm64-unknown-linux-musl.tar.gz",
		},
		SHA256: map[string]string{
			"amd64": "3430e5a918f53b8a55aa3a9ee7f8265c1438947ecc587bc7491397cf1d372a60",
			"arm64": "caec7d54b001862d87df480fe6b1d27991bc91910c16dfbc4cb4e65179d355ba",
		},
	}
	helperRootlessKit = helper{
		Name: "rootlesskit", Version: "v3.4.0",
		Files: []string{"rootlesskit"},
		Asset: map[string]string{
			"amd64":   "rootless-containers/rootlesskit/releases/download/v3.4.0/rootlesskit-x86_64.tar.gz",
			"arm64":   "rootless-containers/rootlesskit/releases/download/v3.4.0/rootlesskit-aarch64.tar.gz",
			"riscv64": "rootless-containers/rootlesskit/releases/download/v3.4.0/rootlesskit-riscv64.tar.gz",
		},
		SHA256: map[string]string{
			"amd64":   "1a0a0f65c557f0a4af408e2843b9d6ffbef7a14b31b97e8a0d1c42a8339a736a",
			"arm64":   "024c5ec14d5f90d1db5afc0498c0bad6aa7fa66d5a5b02d30608f6b01e448e4a",
			"riscv64": "95787d328baedc95ddb63ad5c11eadc01c7bcfc785b2694fbff601f6ce599a94",
		},
	}
)

// RailpackVersion is the pinned Railpack CLI; the frontend image matches it.
const RailpackVersion = "v0.46.1"

// RailpackFrontend is the BuildKit frontend image for RailpackVersion, by digest.
const RailpackFrontend = "ghcr.io/railwayapp/railpack-frontend:v0.46.1@sha256:b496b103f716c43992c61bb525411f505942136811c336b30329421a038a59ef"

// ensureHelper returns the directory holding h's binaries, downloading and
// verifying them on first use. Safe to call from several processes at once:
// each downloads into its own temp directory and the first rename wins.
func ensureHelper(ctx context.Context, c *Config, dir string, h helper) (string, error) {
	final := filepath.Join(dir, h.Name+"@"+h.Version)
	if filesThere(final, h.Files) {
		return final, nil
	}
	tmp, err := fetchHelper(ctx, c, dir, h)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }() // leftovers of a lost race
	if err := os.Rename(tmp, final); err != nil {
		if filesThere(final, h.Files) { // another process won the race
			return final, nil
		}
		_ = os.RemoveAll(final) // a broken earlier install
		if err := os.Rename(tmp, final); err != nil {
			return "", fmt.Errorf("install %s into %s: %w", h.Name, final, err)
		}
	}
	return final, nil
}

// fetchHelper downloads and verifies h into a new directory in dir, which the
// caller moves or removes.
func fetchHelper(ctx context.Context, c *Config, dir string, h helper) (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("%s %s only runs on Linux, and this is %s/%s. Run builds on a Linux host, or point buildkitAddress at a BuildKit daemon reachable from here", h.Name, h.Version, runtime.GOOS, runtime.GOARCH)
	}
	asset, sum := h.Asset[runtime.GOARCH], h.SHA256[runtime.GOARCH]
	if asset == "" {
		return "", noBuild(h, runtime.GOARCH, filepath.Join(dir, h.Name+"@"+h.Version))
	}
	url := strings.TrimRight(c.HelperMirror, "/") + "/" + asset
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create the helper directory %s: %w. Check that the user running kild can write to it, or set workDir", dir, err)
	}
	tmp, err := os.MkdirTemp(dir, ".dl-"+h.Name+"-")
	if err != nil {
		return "", fmt.Errorf("create a download directory in %s: %w", dir, diskHint(err))
	}
	if err := download(ctx, c, url, sum, tmp, h); err != nil {
		_ = os.RemoveAll(tmp)
		return "", err
	}
	return tmp, nil
}

// noBuild says that h is not published for arch, and what to do instead.
func noBuild(h helper, arch, dir string) error {
	have := slices.Sorted(maps.Keys(h.Asset))
	instead := "Point buildkitAddress at a BuildKit daemon on a machine that has one"
	if h.Name == helperRailpack.Name {
		instead = "Add a Dockerfile to the repository and set the builder to Dockerfile, or build with GitHub Actions"
	}
	return fmt.Errorf("%s %s is published for linux/%s, not linux/%s. %s, or put your own build of it into %s", h.Name, h.Version, strings.Join(have, " and linux/"), arch, instead, dir)
}

func filesThere(dir string, files []string) bool {
	for _, f := range files {
		if st, err := os.Stat(filepath.Join(dir, f)); err != nil || st.Mode()&0o111 == 0 {
			return false
		}
	}
	return true
}

func download(ctx context.Context, c *Config, url, sum, dst string, h helper) error {
	manual := fmt.Sprintf("To install it by hand: download %s, check that its sha256 is %s, and extract %s into %s@%s next to %s",
		url, sum, strings.Join(h.Files, ", "), h.Name, h.Version, dst)
	ctx, cancel := context.WithTimeout(ctx, c.downloadTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("helper URL %s: %w. Check helperMirror", url, err)
	}
	req.Header.Set("User-Agent", "kild")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not download %s %s from %s: %w. This host needs HTTPS access to that address (or set helperMirror to a reachable mirror). %s", h.Name, h.Version, url, err, manual)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s %s from %s answered %s. If helperMirror is set, check that it mirrors GitHub release paths. %s", h.Name, h.Version, url, res.Status, manual)
	}
	hash := sha256.New()
	gz, err := gzip.NewReader(io.TeeReader(res.Body, hash))
	if err != nil {
		return fmt.Errorf("%s from %s is not a gzip archive: %w. %s", h.Name, url, err, manual)
	}
	tr := tar.NewReader(gz)
	want := map[string]bool{}
	for _, f := range slices.Concat(h.Files, h.Extra) {
		want[f] = true
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading %s from %s: %w. %s", h.Name, url, err, manual)
		}
		name := path.Base(hdr.Name)
		if hdr.Typeflag != tar.TypeReg || !want[name] {
			continue
		}
		f, err := os.OpenFile(filepath.Join(dst, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return fmt.Errorf("write %s: %w", name, diskHint(err))
		}
		_, err = io.Copy(f, tr) //nolint:gosec // the archive is verified by sha256 below before anything is used
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("write %s: %w", name, diskHint(err))
		}
		delete(want, name)
	}
	_, _ = io.Copy(io.Discard, res.Body) // hash the whole asset, trailing padding included
	if got := hex.EncodeToString(hash.Sum(nil)); got != sum {
		return fmt.Errorf("%s %s from %s has sha256 %s, but this Kild release pins %s. The download was corrupted or tampered with; nothing was installed. Retry, or check helperMirror", h.Name, h.Version, url, got, sum)
	}
	if len(want) > 0 {
		missing := make([]string, 0, len(want))
		for f := range want {
			missing = append(missing, f)
		}
		return fmt.Errorf("%s %s from %s does not contain %s. %s", h.Name, h.Version, url, strings.Join(missing, ", "), manual)
	}
	return nil
}

// diskHint adds the fix to a full-disk error.
func diskHint(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w (the disk is full: free space, prune build caches, or set workDir to a larger disk)", err)
	}
	return err
}

func (c *Config) downloadTimeout() time.Duration {
	return time.Duration(max(10, c.DownloadTimeoutSeconds)) * time.Second
}

// Railpack returns the pinned railpack binary, downloading it on first use.
func Railpack(ctx context.Context, c *Config, stateDir string) (string, error) {
	dir, err := ensureHelper(ctx, c, filepath.Join(c.workDir(stateDir), "helpers"), helperRailpack)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "railpack"), nil
}
