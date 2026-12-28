package helpers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// partMeta sits next to .part and says what the bytes in it are, so a resume
// never appends to a different file.
type partMeta struct {
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

var errStalled = errors.New("stalled")

// mirrored rewrites u to <mirror>/<host>/<path>; a local directory mirror becomes a file:// URL.
func mirrored(mirror, u string) string {
	if mirror == "" {
		return u
	}
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	rest := p.Host + p.EscapedPath()
	if isURL(mirror) {
		return strings.TrimRight(mirror, "/") + "/" + rest
	}
	return "file:///" + rest // served by the file transport rooted at the mirror directory
}

func isURL(s string) bool { return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") }

func (m *Manager) mirror() string {
	if m.opts.Mirror != nil {
		if mir := m.opts.Mirror(); mir != "" {
			return mir
		}
	}
	return SetMirror.Get(m.opts.Config, config.Instance)
}

func (m *Manager) client() *http.Client {
	r, c := m.opts.Config, config.Instance
	ct := SetConnectTimeout.Get(r, c)
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	t.DialContext = (&net.Dialer{Timeout: ct, KeepAlive: 30 * time.Second}).DialContext
	t.TLSHandshakeTimeout = ct
	t.ResponseHeaderTimeout = ct
	t.DisableCompression = true // a transparently gunzipped .tar.gz would fail its checksum
	if mir := m.mirror(); mir != "" && !isURL(mir) {
		t.RegisterProtocol("file", http.NewFileTransport(http.Dir(mir)))
	}
	return &http.Client{Transport: t}
}

// download fetches a's file into <dir>/.part, resuming what an earlier run
// left, and returns its path once the sha256 matches.
func (m *Manager) download(ctx context.Context, h Helper, a Artifact, dir string) (string, error) {
	r, c := m.opts.Config, config.Instance
	cl := m.client()
	defer cl.CloseIdleConnections()
	src := mirrored(m.mirror(), a.URL)
	part := filepath.Join(dir, ".part")
	retries := SetRetries.Get(r, c)
	freshTried := false
	for attempt := 0; ; attempt++ {
		sum, resumed, err := m.fetch(ctx, cl, h, a, src, part)
		if err == nil {
			m.emit(ctx, Progress{Helper: h.Name, Version: h.Version, Phase: PhaseVerify})
			if sum == a.SHA256 {
				return part, nil
			}
			_ = os.Remove(part) // never keep bytes that failed verification
			_ = os.Remove(part + ".json")
			if resumed && !freshTried { // the kept bytes may be the bad ones: one clean try
				freshTried = true
				continue
			}
			return "", &Error{Code: CodeChecksum, Helper: h.Name,
				What: "the download of " + h.Name + " " + h.Version + " failed its checksum and was deleted",
				Why: "expected sha256 " + a.SHA256 + ", got " + sum + " from " + src +
					": a proxy or captive portal rewrote it, the mirror holds a corrupted or different file, or it was tampered with",
				Fix: "retry (kild helpers fetch " + h.Name + "); if it repeats, check helpers.mirror and your proxy, or download it by hand and compare: " +
					"curl -fLO " + a.URL + " && sha256sum " + filepath.Base(a.URL) + " (must print " + a.SHA256 + ")"}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !retryable(err) || attempt >= retries {
			return "", err
		}
		wait := backoff(attempt, SetBackoff.Get(r, c), SetBackoffMax.Get(r, c))
		var he *Error
		if errors.As(err, &he) && he.Code == CodeRateLimited && he.RetryAfter > 0 {
			if he.RetryAfter > SetRetryAfterMax.Get(r, c) {
				return "", err
			}
			wait = he.RetryAfter
		}
		m.emit(ctx, Progress{Helper: h.Name, Version: h.Version, Phase: PhaseRetry, Attempt: attempt + 1, Wait: wait, Err: err})
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
}

// backoff is "full jitter" exponential backoff: a random wait in [0, min(max, base·2^n)].
func backoff(n int, base, maxWait time.Duration) time.Duration {
	d := base << min(n, 30)
	if d <= 0 || d > maxWait {
		d = maxWait
	}
	return time.Duration(rand.Int64N(int64(d) + 1)) //nolint:gosec // jitter, not security
}

// fetch runs one HTTP attempt, appending to part when the server allows it.
// It returns the sha256 of the whole file and whether bytes were reused.
func (m *Manager) fetch(ctx context.Context, cl *http.Client, h Helper, a Artifact, src, part string) (sum string, resumed bool, err error) {
	dir := filepath.Dir(part)
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644) //nolint:gosec // path from validated manifest fields
	if err != nil {
		return "", false, fsError(h.Name, m.Dir(), "creating "+part, err)
	}
	defer func() { _ = f.Close() }()
	var meta partMeta
	if b, err := os.ReadFile(part + ".json"); err == nil { //nolint:gosec // our own directory
		_ = json.Unmarshal(b, &meta) // unreadable meta: treated as foreign, restart below
	}
	fi, err := f.Stat()
	if err != nil {
		return "", false, fsError(h.Name, m.Dir(), "reading "+part, err)
	}
	off := fi.Size()
	sha := sha256.New()
	restart := func() error {
		off = 0
		sha.Reset()
		meta = partMeta{URL: src, SHA256: a.SHA256}
		if err := f.Truncate(0); err != nil {
			return fsError(h.Name, m.Dir(), "truncating "+part, err)
		}
		return nil
	}
	// Unknown bytes, a different file, or more than expected: start over.
	if meta.SHA256 != a.SHA256 || meta.URL != src || (a.Size > 0 && off > a.Size) {
		if err := restart(); err != nil {
			return "", false, err
		}
	}
	if off > 0 {
		if _, err := io.CopyN(sha, f, off); err != nil {
			return "", false, fsError(h.Name, m.Dir(), "reading "+part, err)
		}
		if a.Size > 0 && off == a.Size { // finished before, e.g. killed during extraction
			return hex.EncodeToString(sha.Sum(nil)), true, nil
		}
	}
	if a.Size > 0 {
		if err := m.checkDisk(h, a, dir, a.Size-off); err != nil {
			return "", false, err
		}
	}

	ev := Progress{Helper: h.Name, Version: h.Version, Phase: PhaseDownload, Total: a.Size}
	for tries := 0; ; tries++ {
		resp, cancel, err := m.get(ctx, cl, h, src, off, meta)
		if err != nil {
			return "", off > 0, err
		}
		switch {
		case resp.StatusCode == http.StatusPartialContent && off > 0 && contentRangeStart(resp) == off:
			resumed = true
		case resp.StatusCode == http.StatusOK:
			if off > 0 { // the server ignored Range, or If-Range said the file changed
				if err := restart(); err != nil {
					closeResp(resp, cancel)
					return "", false, err
				}
			}
		case (resp.StatusCode == http.StatusRequestedRangeNotSatisfiable || resp.StatusCode == http.StatusPartialContent) && off > 0 && tries == 0:
			closeResp(resp, cancel) // the kept bytes do not fit the server's file
			if err := restart(); err != nil {
				return "", false, err
			}
			continue
		default:
			closeResp(resp, cancel)
			return "", off > 0, statusError(h.Name, src, resp, retryAfter(resp.Header.Get("Retry-After")))
		}
		if resp.StatusCode == http.StatusOK || meta.ETag == "" {
			meta.ETag, meta.LastModified = resp.Header.Get("ETag"), resp.Header.Get("Last-Modified")
		}
		total := a.Size
		if total == 0 && resp.ContentLength >= 0 {
			total = off + resp.ContentLength
			if err := m.checkDisk(h, a, dir, resp.ContentLength); err != nil {
				closeResp(resp, cancel)
				return "", resumed, err
			}
		}
		if mb, _ := json.Marshal(meta); len(mb) > 0 {
			if err := os.WriteFile(part+".json", mb, 0o644); err != nil { //nolint:gosec // not secret
				closeResp(resp, cancel)
				return "", resumed, fsError(h.Name, m.Dir(), "writing "+part+".json", err)
			}
		}
		ev.Total, ev.Resumed, ev.Done = total, off, off
		m.emit(ctx, ev)
		n, err := m.copyBody(ctx, h, f, sha, resp, cancel, off, total, &ev)
		closeResp(resp, cancel)
		off += n
		if err != nil {
			return "", resumed, err
		}
		if total > 0 && off != total {
			return "", resumed, &Error{Code: CodeIO, Helper: h.Name,
				What: "the download of " + h.Name + " stopped early",
				Why:  fmt.Sprintf("got %s of %s: the connection closed", humanBytes(off), humanBytes(total)),
				Fix:  "retry; the next try resumes where this one stopped"}
		}
		if err := f.Sync(); err != nil {
			return "", resumed, fsError(h.Name, m.Dir(), "writing "+part, err)
		}
		return hex.EncodeToString(sha.Sum(nil)), resumed, nil
	}
}

func closeResp(resp *http.Response, cancel context.CancelCauseFunc) {
	_ = resp.Body.Close()
	cancel(nil)
}

// get sends the request; the returned cancel aborts it and must be called.
// A stall timer cancels it when no bytes arrive for helpers.timeout.stall.
func (m *Manager) get(ctx context.Context, cl *http.Client, h Helper, src string, off int64, meta partMeta) (*http.Response, context.CancelCauseFunc, error) {
	rctx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, src, nil)
	if err != nil {
		cancel(nil)
		return nil, nil, &Error{Code: CodeBadOverride, Helper: h.Name, Err: err, What: "bad download URL " + src, Why: err.Error(), Fix: "check helpers.mirror and helpers." + h.Name + ".url"}
	}
	req.Header.Set("User-Agent", "kild-helpers")
	if off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
		if meta.ETag != "" && !strings.HasPrefix(meta.ETag, "W/") { // RFC 9110 §13.1.5: strong validators only
			req.Header.Set("If-Range", meta.ETag)
		} else if meta.LastModified != "" {
			req.Header.Set("If-Range", meta.LastModified)
		}
	}
	resp, err := cl.Do(req)
	if err != nil {
		cancel(nil)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, netError(h.Name, hostOf(src), m.Dir(), err)
	}
	return resp, cancel, nil
}

// copyBody streams resp into f at off and into sha, reporting progress.
func (m *Manager) copyBody(ctx context.Context, h Helper, f *os.File, sha hash.Hash, resp *http.Response, cancel context.CancelCauseFunc, off, total int64, ev *Progress) (int64, error) {
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return 0, fsError(h.Name, m.Dir(), "seeking", err)
	}
	stall := SetStallTimeout.Get(m.opts.Config, config.Instance)
	rctx := resp.Request.Context()
	timer := time.AfterFunc(stall, func() { cancel(errStalled) })
	defer timer.Stop()
	limit := int64(SetMaxExtract.Get(m.opts.Config, config.Instance))
	if total > 0 {
		limit = total - off
	}
	buf := make([]byte, 64<<10)
	var n int64
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			timer.Reset(stall)
			if n+int64(k) > limit {
				return n, &Error{Code: CodeTooLarge, Helper: h.Name,
					What: "the download of " + h.Name + " is larger than expected",
					Why:  fmt.Sprintf("more than %s from %s: the URL serves a different file", humanBytes(off+limit), resp.Request.URL.Host),
					Fix:  "check helpers.mirror and helpers." + h.Name + ".url; raise helpers.extract.max_bytes for a large override"}
			}
			if _, werr := f.Write(buf[:k]); werr != nil {
				return n, fsError(h.Name, m.Dir(), "writing the download", werr)
			}
			sha.Write(buf[:k])
			n += int64(k)
			ev.Done = off + n
			m.emit(ctx, *ev)
		}
		if rerr == io.EOF {
			return n, nil
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			if errors.Is(context.Cause(rctx), errStalled) {
				return n, &Error{Code: CodeTimeout, Helper: h.Name, Err: rerr,
					What: "the download of " + h.Name + " stalled",
					Why:  "no data for " + stall.String() + proxyHint(),
					Fix:  "retry (it resumes); on a slow link raise helpers.timeout.stall"}
			}
			return n, netError(h.Name, resp.Request.URL.Host, m.Dir(), rerr)
		}
	}
}

// checkDisk fails early when the download plus its extraction would not fit.
func (m *Manager) checkDisk(h Helper, a Artifact, dir string, download int64) error {
	unpacked := a.Unpacked
	if unpacked == 0 {
		unpacked = 3 * max(a.Size, download) // shortcut: guess for overrides without a pinned size; the write path still catches ENOSPC
	}
	need := uint64(max(download, 0) + unpacked + int64(SetHeadroom.Get(m.opts.Config, config.Instance))) //nolint:gosec // non-negative
	free, err := m.opts.FreeSpace(dir)
	if err != nil {
		return nil // cannot tell: try anyway
	}
	if free < need {
		return diskFullError(h.Name, m.Dir(), need, free, nil)
	}
	return nil
}

func contentRangeStart(resp *http.Response) int64 {
	cr := strings.TrimPrefix(resp.Header.Get("Content-Range"), "bytes ")
	start, _, ok := strings.Cut(cr, "-")
	if !ok {
		return -1
	}
	n, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// retryAfter parses a Retry-After header: delay-seconds or an HTTP date.
func retryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}
