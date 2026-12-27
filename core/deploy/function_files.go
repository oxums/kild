package deploy

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// FunctionFilesDir is where a function's files are in the build context of
// the Dockerfile its runner planned (f/source, D361). They are not at the
// root, where a file of the user's called .dockerignore would mean something.
const FunctionFilesDir = "files"

type functionFile struct {
	Path     string `json:"path"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"` // base64, or text
}

// functionFiles are the files a function that builds from an inline Dockerfile carries in its spec.
func functionFiles(r *domain.Resource) []functionFile {
	if r == nil || r.Kind != domain.KindFunction {
		return nil
	}
	var sp struct {
		Function struct {
			Files []functionFile `json:"files"`
		} `json:"function"`
	}
	_ = json.Unmarshal(r.Spec, &sp) // no files then: the build says what is missing
	return sp.Function.Files
}

// inlineSource is the source of an inline Dockerfile without a repository:
// a function's files as an archive on this host, as g/upload hands over an
// upload, or an empty context. done deletes the archive; call it once the
// build ended.
func inlineSource(r *domain.Resource) (src *builderv1.Source, done func(), err error) {
	return filesSource(functionFiles(r))
}

func filesSource(files []functionFile) (src *builderv1.Source, done func(), err error) {
	if len(files) == 0 {
		return &builderv1.Source{}, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "kild-function-")
	if err != nil {
		return nil, nil, fmt.Errorf("write the function's files for the builder: %w. Free space in %s, or point TMPDIR at a larger disk", err, os.TempDir())
	}
	done = func() { _ = os.RemoveAll(dir) }
	name := filepath.Join(dir, "files.tar.gz")
	digest, err := writeFunctionFiles(name, files)
	if err != nil {
		done()
		return nil, nil, fmt.Errorf("write the function's files for the builder: %w. Free space in %s, or point TMPDIR at a larger disk", err, os.TempDir())
	}
	p := filepath.ToSlash(name)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows: file:///C:/...
	}
	u := url.URL{Scheme: "file", Path: p}
	return &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: u.String(), Digest: digest}}}, done, nil
}

// writeFunctionFiles packs files, the same ones into the same bytes, and returns the archive's digest.
func writeFunctionFiles(name string, files []functionFile) (string, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(f, hash))
	tw := tar.NewWriter(gz)
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b functionFile) int { return strings.Compare(a.Path, b.Path) })
	for _, file := range files {
		b := []byte(file.Content)
		if file.Encoding == "base64" {
			if b, err = base64.StdEncoding.DecodeString(file.Content); err != nil {
				return "", fmt.Errorf("%s is not valid base64: %w", file.Path, err)
			}
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: FunctionFilesDir + "/" + file.Path, Mode: 0o644, Size: int64(len(b))}); err != nil {
			return "", err
		}
		if _, err := tw.Write(b); err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), f.Close()
}

var startLabel = regexp.MustCompile(`(?m)^LABEL dev\.kild\.start-seconds=([0-9]{1,6})$`)

// plannedStart is how long the runner that planned this Dockerfile says its
// language takes to start at most (a JVM needs longer than Node); 0: it does not say.
func plannedStart(dockerfile string) time.Duration {
	m := startLabel.FindStringSubmatch(dockerfile)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return time.Duration(n) * time.Second
}

// listening reports whether every replica of a function that was planned by a
// runner takes connections on its port. "Running" only means that the process
// was started: the requests that woke a function would reach it before its
// server does, and a JVM needs seconds for that. Only a refused connection
// says that nobody listens yet; anything else is not this check's to judge
// (a backend whose addresses the server does not reach). It asks for up to
// one poll interval, so a fast start is seen at once.
//
// It asks a service without a health check too while that is being woken, for
// deploy.sleep.listen_wait (ran: how long it runs): the requests that woke it
// are waiting, and it may never listen there.
func (e *Engine) listening(ctx context.Context, d *domain.Deployment, snap *Snapshot, n int, ran time.Duration) bool {
	if snap.Foreign { // a listener of ours answers for it, so a connection says nothing (foreign.go)
		return true
	}
	cfg := specOf(snap.Resource).Config
	if snap.Port == 0 {
		return true
	}
	if plannedStart(cfg.DockerfileInline) == 0 {
		if cfg.HealthcheckPath != "" || cfg.HealthcheckCommand != "" || !e.isWaking(d.ID) || ran >= min(setListenWait.Get(e.cfg, e.chain(snap.ProjectID, d.EnvironmentID)), e.healthTimeout(snap)/2) { // it counts as up before that timeout ends it
			return true
		}
	}
	addrs, err := e.attachments(ctx, snap.Bindings[KindNetwork])
	if err != nil {
		return true
	}
	silent := map[string]bool{} // replicas that refused before: only an answer clears them
	for end := time.Now().Add(e.poll(snap)); ; {
		refused := false
		for i := range n {
			ip := addrs[workloadID(d.ID, i)]
			if ip == "" {
				continue
			}
			c, err := dialReplica(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(snap.Port)))
			if err == nil {
				_ = c.Close()
			}
			var no syscall.Errno
			if errors.As(err, &no) && (no == syscall.ECONNREFUSED || no == wsaeConnRefused) {
				silent[ip] = true
			} else if err == nil {
				delete(silent, ip)
			}
			refused = refused || silent[ip]
		}
		if !refused || time.Now().After(end) || !sleep(ctx, 25*time.Millisecond) {
			return !refused && ctx.Err() == nil
		}
	}
}

var dialReplica = (&net.Dialer{Timeout: time.Second}).DialContext // tests replace it

// wsaeConnRefused is Windows' "connection refused", which syscall.ECONNREFUSED is not there.
const wsaeConnRefused = syscall.Errno(10061)
