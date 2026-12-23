package index

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// client is the guarded client for addresses others chose (outbound): every
// connection, redirects included, is checked after DNS and may not reach a
// private address unless outbound.allowed_hosts says so.
func client(cfg *config.Resolver) *http.Client {
	c := outbound.Client(cfg)
	c.Timeout = 0 // the caller's context: a package may take minutes
	c.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if n := setRedirects.Get(cfg, config.Instance); len(via) > n {
			return fmt.Errorf("more than %d redirects (component.index.max_redirects)", n)
		}
		if r.URL.Scheme != "https" || r.URL.User != nil {
			return fmt.Errorf("it redirects to %s, which is not a plain https address", r.URL.Redacted())
		}
		return nil
	}
	return c
}

// open reads location: an https address or a file.
func (s *Service) open(ctx context.Context, location string) (io.ReadCloser, error) {
	if !strings.HasPrefix(location, "https://") {
		return os.Open(location)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity") // nothing is unpacked before its checksum was compared
	req.Header.Set("User-Agent", "kild")
	res, err := s.o.Client(s.o.Config).Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return res.Body, nil
}

// read is open for a small file: never more than limit bytes, whatever the server says or sends.
func (s *Service) read(ctx context.Context, location string, limit int64, setting string) ([]byte, error) {
	r, err := s.open(ctx, location)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("it is larger than %d bytes%s", limit, setting)
	}
	return b, err
}

// download writes the package p to dst, trying each place until one delivers
// exactly the bytes the index lists. The size is the signed one: a server that sends more is cut off.
func (s *Service) download(ctx context.Context, places []string, p *Package, dst string, progress func(done int64)) error {
	limit := setDownloadTimeout.Get(s.o.Config, config.Instance)
	var errs []error
	for _, place := range places {
		// Each address gets the whole time: a slow one must not use up the others'.
		one, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("it took longer than %s (component.index.download_timeout)", limit))
		err := s.downloadFrom(one, place, p, dst, progress)
		cancel()
		if err == nil || ctx.Err() != nil || errors.Is(err, errDisk) {
			return errors.Join(err, ctx.Err())
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return errors.New("the index lists no address for it, and it is in no folder")
	}
	return errors.Join(errs...)
}

func (s *Service) downloadFrom(ctx context.Context, place string, p *Package, dst string, progress func(int64)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := setStall.Get(s.o.Config, config.Instance)
	watchdog := time.AfterFunc(stall, func() {
		cancel(fmt.Errorf("nothing arrived for %s (component.index.stall_timeout)", stall))
	})
	defer watchdog.Stop()
	fail := func(err error) error {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		return fmt.Errorf("%s: %w", place, err)
	}
	r, err := s.open(ctx, place)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: there is no such file", place)
	}
	if err != nil {
		return fail(err)
	}
	defer func() { _ = r.Close() }()
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %w", errDisk, err)
	}
	h := sha256.New()
	var done int64
	progress(0)
	_, err = io.Copy(writerFunc(func(b []byte) error {
		watchdog.Reset(stall)
		if _, err := f.Write(b); err != nil {
			return fmt.Errorf("%w: %w", errDisk, err)
		}
		_, _ = h.Write(b)
		done += int64(len(b))
		progress(done)
		return nil
	}), io.LimitReader(r, p.Size+1))
	if e := f.Close(); e != nil && err == nil {
		err = fmt.Errorf("%w: %w", errDisk, e)
	}
	if errors.Is(err, errDisk) {
		return err
	}
	if err == nil {
		err = ctx.Err() // a request that was given up can end like one that is complete
	}
	if err != nil {
		return fail(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != p.SHA256 {
		size := ""
		if done != p.Size {
			size = fmt.Sprintf(" (the index says %d bytes, it sent %d or more)", p.Size, done)
		}
		return fmt.Errorf("%s: %w: the index lists sha256 %s and the file has %s%s", place, errChecksum, p.SHA256, got, size)
	}
	return nil
}

var (
	errChecksum = errors.New("this is not the package the index lists")
	errDisk     = errors.New("the file could not be written")
)

type writerFunc func([]byte) error

func (f writerFunc) Write(b []byte) (int, error) {
	if err := f(b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// places are where a package may be, nearest first: kept here, the index's own folder, the mirror, the publisher.
func (s *Service) places(src source, p *Package) []string {
	file := p.SHA256 + component.PackageExt
	var out []string
	local := []string{filepath.Join(s.dir, "kept", file)}
	if src.folder() {
		local = append(local, filepath.Join(src.Location, "packages", file))
	}
	mirror := setMirror.Get(s.o.Config, config.Instance)
	if mirror != "" && httpsURL(mirror) == "" {
		local = append(local, filepath.Join(mirror, file))
	}
	for _, f := range local {
		if _, err := os.Stat(f); err == nil {
			out = append(out, f)
		}
	}
	if httpsURL(mirror) != "" {
		out = append(out, strings.TrimRight(mirror, "/")+"/"+file)
	}
	for _, u := range p.URLs {
		if u = httpsURL(u); u != "" {
			out = append(out, u)
		}
	}
	return out
}

func fullHash(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func shortHash(b []byte) string { return fullHash(b)[:16] }

// writeFile replaces path whole or not at all.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}
