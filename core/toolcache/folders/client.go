package folders

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrRefused: the archive is larger than the store takes (toolcache.blob.max_bytes).
var ErrRefused = errors.New("the archive is too large")

// Path is where the archives of a tool are below its address at the gateway. No
// tool's own keys begin like this.
const Path = "_folders/"

// SecretRef marks the build secrets that set up a tool's remote cache (SecretMount.ref).
// Their values are new for every build, so no layer may depend on them.
const SecretRef = "toolcache"

// KeyHeader says which archive an answer is: the exact one or an older one.
const KeyHeader = "X-Kild-Cache-Key"

// MixedHeader says that the folder has what is the project's own in it: the archive is
// not for other projects, nor theirs for it.
const MixedHeader = "X-Kild-Cache-Mixed"

// OlderHeader asks for the newest archive of the group when the exact one is missing.
const OlderHeader = "X-Kild-Cache-Older"

// Client gets and stores archives at the gateway. Every failure is a miss for the
// caller: a cache never fails a build.
type Client struct {
	Base  string // up to and with /v1/cache/
	Token string
	HTTP  *http.Client // nil: http.DefaultClient
	Mixed bool         // MixedHeader
}

// Found is an archive the gateway has.
type Found struct {
	Exact bool
	Made  time.Time
	Size  int64
}

func (c Client) do(ctx context.Context, method, tool, group, key string, body io.Reader, size int64, older bool) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Base, "/")+"/"+url.PathEscape(tool)+"/"+Path+group+"/"+key, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if older {
		r.Header.Set(OlderHeader, "1")
	}
	if c.Mixed {
		r.Header.Set(MixedHeader, "1")
	}
	if body != nil {
		r.ContentLength = size
	}
	h := c.HTTP
	if h == nil {
		h = http.DefaultClient
	}
	res, err := h.Do(r)
	if err != nil {
		if u, ok := err.(*url.Error); ok { //nolint:errorlint // http.Client returns it bare
			err = u.Err // without the address, which can have a login in it
		}
		return nil, err
	}
	return res, nil
}

func answer(res *http.Response, key string) (*Found, error) {
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, nil
	case res.StatusCode >= 300:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		if res.StatusCode == http.StatusRequestEntityTooLarge {
			return nil, fmt.Errorf("%w: %s", ErrRefused, strings.TrimSpace(string(b)))
		}
		return nil, fmt.Errorf("the tool cache answered %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	f := &Found{Exact: res.Header.Get(KeyHeader) == key, Size: res.ContentLength}
	f.Made, _ = http.ParseTime(res.Header.Get("Last-Modified"))
	return f, nil
}

// Stat says whether the exact archive is there. nil: it is not.
func (c Client) Stat(ctx context.Context, tool, group, key string) (*Found, error) {
	res, err := c.do(ctx, http.MethodHead, tool, group, key, nil, 0, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	return answer(res, key)
}

// Get writes the exact archive to w, or else the newest of the group. nil: there is
// none. most is how many bytes it may have.
func (c Client) Get(ctx context.Context, tool, group, key string, w io.Writer, most uint64) (*Found, error) {
	res, err := c.do(ctx, http.MethodGet, tool, group, key, nil, 0, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	f, err := answer(res, key)
	if f == nil || err != nil {
		return nil, err
	}
	if f.Size < 0 {
		return nil, errors.New("the tool cache did not say how large the archive is: something between it and this machine takes the Content-Length away, often a proxy that compresses")
	}
	if uint64(f.Size) > most {
		return nil, ErrTooBig
	}
	if n, err := io.Copy(w, res.Body); err != nil {
		return nil, fmt.Errorf("the archive arrived cut short: %w", err)
	} else if n != f.Size {
		return nil, errors.New("the archive arrived cut short")
	}
	return f, nil
}

// Put stores an archive.
func (c Client) Put(ctx context.Context, tool, group, key string, body io.Reader, size int64) error {
	res, err := c.do(ctx, http.MethodPut, tool, group, key, body, size, false)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if f, err := answer(res, key); err != nil {
		return fmt.Errorf("it was not stored: %w", err)
	} else if f == nil {
		return errors.New("it was not stored: the tool cache answered 404")
	}
	return nil
}
