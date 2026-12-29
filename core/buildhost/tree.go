package buildhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/helpers"
)

// tree is a running builder with everything it started.
type tree struct {
	Client *http.Client // of the builder

	hello chan struct{}             // closed when it says that it listens
	done  chan struct{}             // closed when all of it is over
	end   func(time.Duration) error // tells it to end, and ends it after that time
	last  lines                     // what it wrote to stderr
}

func (t *tree) over() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (t *tree) End(limit time.Duration) error { return t.end(limit) }

// said is what a tree that failed wrote last.
func (t *tree) said() string {
	t.last.mu.Lock()
	defer t.last.mu.Unlock()
	if len(t.last.kept) == 0 {
		return ""
	}
	return ": " + strings.Join(t.last.kept, "\n")
}

// start starts the builder of a place and waits until it listens.
func (h *Host) start(ctx context.Context, p *place, component string) error {
	token := rand.Text()
	t, err := h.o.tree(p, component, token)
	if err != nil {
		return err
	}
	p.tree, p.component = t, component
	limit := h.o.Start()
	select {
	case <-t.hello:
		return nil
	case <-t.done:
		err = errors.New("the builder ended before it answered" + t.said())
	case <-time.After(limit):
		err = fmt.Errorf("the builder did not answer within %s (agent.builds.start_timeout)%s", limit, t.said())
	case <-ctx.Done():
		err = ctx.Err()
	}
	h.end(p)
	return err
}

// client asks the builder of a place. Its socket is in a folder of its own, so
// whoever answers there has to be the place's user (uid): a link to somebody
// else's socket gets nothing from this process, which may be root.
func (h *Host) client(p *place, token string, uid int) *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{Transport: bearer{"Bearer " + token, &http.Transport{Protocols: &protocols, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, "unix", socketOf(p))
		if err != nil {
			return nil, err
		}
		if got, ok := h.o.Peer(c); !ok || got != uid {
			_ = c.Close()
			return nil, fmt.Errorf("somebody else than the builder answers at %s", socketOf(p))
		}
		return c, nil
	}}}}
}

func socketOf(p *place) string { return filepath.Join(p.dir, "b.sock") }

type bearer struct {
	auth string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", b.auth)
	return b.next.RoundTrip(r)
}

// lines takes what a program writes, line by line. It keeps the last few.
type lines struct {
	each func(string) // may be nil

	mu   sync.Mutex
	part []byte
	kept []string
}

const (
	maxLine  = 2 << 10
	maxLines = 6
)

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for rest := b; len(rest) > 0; {
		line, after, ended := bytes.Cut(rest, []byte("\n"))
		l.part = append(l.part, line[:min(len(line), maxLine-len(l.part))]...)
		if rest = after; !ended {
			break
		}
		text := strings.ToValidUTF8(strings.TrimSpace(string(l.part)), "")
		l.part = l.part[:0]
		if text == "" {
			continue
		}
		if l.kept = append(l.kept, text); len(l.kept) > maxLines {
			l.kept = l.kept[1:]
		}
		if l.each != nil {
			l.each(text)
		}
	}
	return len(b), nil
}

// Free is how many bytes are free for a build at path, 0 when nobody knows.
func Free(path string) uint64 {
	for ; ; path = filepath.Dir(path) { // the folder may not be there yet
		if n, err := helpers.FreeSpace(path); err == nil || path == filepath.Dir(path) {
			return n
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0
		}
	}
}
