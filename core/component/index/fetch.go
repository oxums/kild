package index

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		return nil, plain(location, err)
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		return nil, fmt.Errorf("%s answered %s%s", req.URL.Host, res.Status, statusHint(res.StatusCode))
	}
	return res.Body, nil
}

func statusHint(code int) string {
	switch {
	case code == http.StatusNotFound || code == http.StatusGone:
		return ": there is no such file. Check the address, it was moved or misspelled"
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return ": it does not let this server in. It must be readable without signing in"
	case code == http.StatusTooManyRequests:
		return ": it wants fewer requests. Wait a while, then check again"
	case code >= 500:
		return ": the problem is on its side. Try again later"
	}
	return ""
}

// plainError says a failed request in plain words; errors.Is still finds the cause.
type plainError struct {
	text  string
	cause error
}

func (e *plainError) Error() string { return e.text }
func (e *plainError) Unwrap() error { return e.cause }

// plain says what went wrong on the way to location, why, and where to look.
func plain(location string, err error) error {
	u, e := url.Parse(location)
	var known *plainError
	if err == nil || e != nil || u.Scheme != "https" || errors.As(err, &known) {
		return err
	}
	host := u.Hostname()
	var asked *url.Error
	if errors.As(err, &asked) { // "Get "https://…":" says nothing new
		err = asked.Err
		if to, e := url.Parse(asked.URL); e == nil && to.Hostname() != "" { // after a redirect
			host = to.Hostname()
		}
	}
	say := func(format string, a ...any) error { return &plainError{fmt.Sprintf(format, a...), err} }
	var dns *net.DNSError
	var unknown x509.UnknownAuthorityError
	var name x509.HostnameError
	var invalid x509.CertificateInvalidError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var timeout net.Error
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		return say("there is no server called %s. Check the address for a typo, and this server's DNS: getent hosts %s", host, host)
	case errors.As(err, &dns):
		return say("this server could not look up %s: its DNS does not answer. Check /etc/resolv.conf and the internet connection: getent hosts %s", host, host)
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return say("the certificate of %s has expired or is not valid yet. Check this server's clock (timedatectl); if it is right, tell the owner of %s", host, host)
	case errors.As(err, &name):
		return say("%s answered with the certificate of another name, so it may not be the right server. Check the address", host)
	case errors.As(err, &unknown), errors.As(err, &invalid), errors.As(err, &cert):
		return say("this server does not trust the certificate of %s. Install the usual authorities (apt install ca-certificates); if a proxy opens your HTTPS traffic, add its authority to the system's", host)
	case errors.As(err, &record):
		return say("%s does not speak HTTPS on this port. Check the address and its port", host)
	case errors.Is(err, syscall.ECONNREFUSED):
		return say("%s refused the connection: nothing listens there, or a firewall turns it away. Check the address and its port", host)
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return say("there is no way from this server to %s. Check its internet connection: curl -I https://%s", host, u.Host)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return say("%s did not answer in time. It is slow or down, or a firewall drops the traffic. Try from this server: curl -I https://%s", host, u.Host)
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return say("%s ended the connection before everything had arrived. Try again; if it stays, a proxy or firewall in between cuts it", host)
	}
	return err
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
	return b, plain(location, err)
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
		return fmt.Errorf("%s: %w", place, plain(place, err))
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
