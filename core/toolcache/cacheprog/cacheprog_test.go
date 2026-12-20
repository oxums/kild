package cacheprog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// gateway is a stand-in for /v1/cache/go/: GET and PUT with the output id
// header. A GET for slow waits until release is closed.
type gateway struct {
	mu      sync.Mutex
	blobs   map[string][2]string // action → output, body
	slow    string
	release chan struct{}
	puts    int
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	a := strings.TrimPrefix(r.URL.Path, "/v1/cache/go/")
	switch r.Method {
	case http.MethodGet:
		if a == g.slow {
			<-g.release
		}
		g.mu.Lock()
		b, ok := g.blobs[a]
		g.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set(OutputHeader, b[0])
		_, _ = io.WriteString(w, b[1])
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.blobs[a] = [2]string{r.Header.Get(OutputHeader), string(body)}
		g.puts++
		g.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}
}

// session runs a Prog on pipes: send writes request lines, next reads a response.
type session struct {
	t    *testing.T
	in   *io.PipeWriter
	out  chan Response
	done chan error
}

func start(t *testing.T, p *Prog) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, out: make(chan Response, 16), done: make(chan error, 1)}
	go func() {
		err := p.Run(context.Background(), inR, outW)
		_ = outW.Close()
		s.done <- err
	}()
	go func() {
		dec := json.NewDecoder(outR)
		for {
			var r Response
			if dec.Decode(&r) != nil {
				close(s.out)
				return
			}
			s.out <- r
		}
	}()
	if r := s.next(); r.ID != 0 || strings.Join(r.KnownCommands, ",") != "get,put,close" {
		t.Fatalf("the first response must announce the commands: %+v", r)
	}
	return s
}

func (s *session) send(v ...any) {
	s.t.Helper()
	for _, x := range v {
		raw, _ := json.Marshal(x)
		if _, err := s.in.Write(append(raw, '\n')); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *session) next() Response {
	s.t.Helper()
	select {
	case r, ok := <-s.out:
		if !ok {
			s.t.Fatal("the helper stopped answering")
		}
		return r
	case <-time.After(10 * time.Second):
		s.t.Fatal("no response in 10 s")
	}
	return Response{}
}

func (s *session) end() error {
	s.t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(10 * time.Second):
		s.t.Fatal("Run did not return")
	}
	return nil
}

func id(n byte) []byte { return bytes.Repeat([]byte{n}, 32) }

func TestCacheprogProtocol(t *testing.T) {
	t.Run("overlapping requests answer out of order", func(t *testing.T) {
		g := &gateway{blobs: map[string][2]string{}, release: make(chan struct{})}
		out := hex.EncodeToString(id(9))
		g.blobs[hex.EncodeToString(id(1))] = [2]string{out, "from the gateway"}
		g.slow = hex.EncodeToString(id(1))
		srv := httptest.NewServer(g)
		defer srv.Close()
		p := &Prog{Dir: t.TempDir(), URL: srv.URL + "/v1/cache/go", Token: "tok"}
		s := start(t, p)
		s.send(Request{ID: 1, Command: "get", ActionID: id(1)}, Request{ID: 2, Command: "get", ActionID: id(2)})
		if r := s.next(); r.ID != 2 || !r.Miss {
			t.Fatalf("the quick miss should come first: %+v", r)
		}
		close(g.release)
		r := s.next()
		if r.ID != 1 || r.Miss || !filepath.IsAbs(r.DiskPath) || hex.EncodeToString(r.OutputID) != out || r.Size != 16 {
			t.Fatalf("a remote hit: %+v", r)
		}
		if b, _ := os.ReadFile(r.DiskPath); string(b) != "from the gateway" {
			t.Errorf("the file at DiskPath holds %q", b)
		}
		body := []byte("compiled")
		s.send(Request{ID: 3, Command: "put", ActionID: id(3), OutputID: id(4), BodySize: int64(len(body))}, base64.StdEncoding.EncodeToString(body))
		s.send(Request{ID: 4, Command: "put", ActionID: id(5), OutputID: id(6)}) // an empty body: no body line follows
		got := map[int64]Response{}
		for range 2 {
			r := s.next()
			got[r.ID] = r
		}
		if r := got[3]; r.Err != "" || !filepath.IsAbs(r.DiskPath) {
			t.Errorf("put: %+v", r)
		}
		if r := got[4]; r.Err != "" {
			t.Errorf("an empty put: %+v", r)
		}
		s.send(Request{ID: 5, Command: "get", ActionID: id(3)})
		if r := s.next(); r.ID != 5 || r.Miss || r.Size != int64(len(body)) {
			t.Errorf("a get after a put is a local hit: %+v", r)
		}
		s.send(Request{ID: 6, Command: "close"})
		if r := s.next(); r.ID != 6 {
			t.Errorf("close: %+v", r)
		}
		if err := s.end(); err != nil {
			t.Fatal(err)
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if b := g.blobs[hex.EncodeToString(id(3))]; b[1] != "compiled" || b[0] != hex.EncodeToString(id(4)) {
			t.Errorf("close waits for uploads: the gateway has %+v", b)
		}
	})

	t.Run("stdin closes mid-put", func(t *testing.T) {
		dir := t.TempDir()
		s := start(t, &Prog{Dir: dir})
		s.send(Request{ID: 1, Command: "put", ActionID: id(1), OutputID: id(2), BodySize: 100})
		_, _ = io.WriteString(s.in, `"Y29tcGlsZWQgYnV0IGN1`)
		_ = s.in.Close()
		if err := s.end(); err == nil || !strings.Contains(err.Error(), "nothing was stored") {
			t.Errorf("Run: %v, want an error saying nothing was stored", err)
		}
		for _, d := range []string{"a", "o"} {
			if list, _ := os.ReadDir(filepath.Join(dir, d)); len(list) != 0 {
				t.Errorf("%s/ holds %d files after a cut put", d, len(list))
			}
		}
	})

	t.Run("a relative directory gives absolute disk paths", func(t *testing.T) {
		t.Chdir(t.TempDir())
		s := start(t, &Prog{Dir: filepath.Join("rel", "cache")})
		s.send(Request{ID: 1, Command: "put", ActionID: id(1), OutputID: id(2), BodySize: 1}, base64.StdEncoding.EncodeToString([]byte("x")))
		if r := s.next(); !filepath.IsAbs(r.DiskPath) || r.Err != "" {
			t.Errorf("DiskPath %q must be absolute (with its drive on Windows): %+v", r.DiskPath, r)
		}
		s.send(Request{ID: 2, Command: "close"})
		s.next()
		if err := s.end(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("gateway unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close() // nothing listens there now
		var log bytes.Buffer
		var logMu sync.Mutex
		p := &Prog{Dir: t.TempDir(), URL: url + "/v1/cache/go", Token: "tok", Log: lockedWriter{&logMu, &log}, HTTP: &http.Client{Timeout: 2 * time.Second}}
		s := start(t, p)
		for i := range 3 {
			s.send(Request{ID: int64(i + 1), Command: "get", ActionID: id(byte(i + 1))})
			if r := s.next(); !r.Miss || r.Err != "" {
				t.Fatalf("an unreachable gateway is a miss, never an error: %+v", r)
			}
		}
		s.send(Request{ID: 9, Command: "put", ActionID: id(7), OutputID: id(8), BodySize: 1}, base64.StdEncoding.EncodeToString([]byte("y")))
		if r := s.next(); r.Err != "" {
			t.Fatalf("a put still works locally: %+v", r)
		}
		s.send(Request{ID: 10, Command: "close"})
		s.next()
		if err := s.end(); err != nil {
			t.Fatal(err)
		}
		logMu.Lock()
		defer logMu.Unlock()
		if n := strings.Count(log.String(), "not usable"); n != 1 {
			t.Errorf("say once that the gateway is not usable, said %d times: %q", n, log.String())
		}
	})

	t.Run("an unknown command", func(t *testing.T) {
		s := start(t, &Prog{Dir: t.TempDir()})
		s.send(Request{ID: 1, Command: "frobnicate"})
		if r := s.next(); r.ID != 1 || !strings.Contains(r.Err, "unknown command") {
			t.Errorf("%+v", r)
		}
		s.send(Request{ID: 2, Command: "close"})
		s.next()
		if err := s.end(); err != nil {
			t.Fatal(fmt.Errorf("close: %w", err))
		}
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
