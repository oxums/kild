// Package cacheprog is `kild cacheprog`: a GOCACHEPROG helper (Go 1.24+)
// that keeps the Go build cache in a local directory in front of Kild's
// tool cache gateway (/v1/cache/go/). The go command starts it and speaks
// JSON over stdin and stdout (https://pkg.go.dev/cmd/go/internal/cacheprog):
// the helper first announces the commands it knows (get, put, close); each
// request is one JSON object per line, a put with a body is followed by a
// line holding the body as a base64 JSON string; responses carry the
// request's ID and may come in any order.
//
// A get is answered from the directory, else from the gateway (then kept
// locally); a put is written locally first and answered at once, then
// uploaded in the background. The gateway is optional: when it cannot be
// reached, or answers an error, the helper goes on with the directory alone
// for the rest of the run. Files appear under their final names only whole
// (written to a temporary name, then renamed).
package cacheprog

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Request is one message from the go command.
type Request struct {
	ID       int64
	Command  string
	ActionID []byte `json:",omitempty"`
	OutputID []byte `json:",omitempty"`
	BodySize int64  `json:",omitempty"`
}

// Response is one message to the go command.
type Response struct {
	ID            int64
	Err           string     `json:",omitempty"`
	KnownCommands []string   `json:",omitempty"`
	Miss          bool       `json:",omitempty"`
	OutputID      []byte     `json:",omitempty"`
	Size          int64      `json:",omitempty"`
	Time          *time.Time `json:",omitempty"`
	DiskPath      string     `json:",omitempty"`
}

// OutputHeader is the gateway's header for the output id (toolcache.OutputHeader).
const OutputHeader = "X-Kild-Output-Id"

// Prog is one run of the helper.
type Prog struct {
	Dir     string        // the local cache directory
	URL     string        // the gateway's Go cache URL (…/v1/cache/go); "": local only
	Token   string        // the tool cache token
	HTTP    *http.Client  // nil: a client with a 30 s timeout
	Log     io.Writer     // diagnostics (the go command passes them to the user)
	Wait    time.Duration // how long close waits for uploads still running
	Uploads int           // uploads at once (0: 4)

	out      *json.Encoder
	outMu    sync.Mutex
	remoteUp atomic.Bool
	warned   atomic.Bool
	pending  sync.WaitGroup
	slots    chan struct{}
	work     sync.WaitGroup
}

// Run serves the protocol until close, or until in ends. A stream that ends
// in the middle of a request (the go command was killed) leaves no partial
// file behind and returns an error after the work in flight finished.
func (p *Prog) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	dir, err := filepath.Abs(p.Dir) // DiskPath must be absolute (also on Windows)
	if err != nil {
		return err
	}
	p.Dir = dir
	for _, d := range []string{"a", "o"} {
		if err := os.MkdirAll(filepath.Join(p.Dir, d), 0o750); err != nil {
			return fmt.Errorf("create the cache directory %s: %w. Set KILD_CACHEPROG_DIR to a writable directory", p.Dir, err)
		}
	}
	if p.HTTP == nil {
		p.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if p.Log == nil {
		p.Log = io.Discard
	}
	if p.Uploads <= 0 {
		p.Uploads = 4
	}
	p.slots = make(chan struct{}, p.Uploads)
	p.remoteUp.Store(p.URL != "")
	bw := bufio.NewWriter(out)
	p.out = json.NewEncoder(bw)
	flush := func(r Response) {
		p.outMu.Lock()
		defer p.outMu.Unlock()
		_ = p.out.Encode(r) // one line per response
		_ = bw.Flush()
	}
	flush(Response{ID: 0, KnownCommands: []string{"get", "put", "close"}})

	dec := json.NewDecoder(bufio.NewReader(in))
	finish := func() {
		p.work.Wait()
		p.waitUploads()
	}
	for {
		var req Request
		if err := dec.Decode(&req); err != nil {
			finish()
			if errors.Is(err, io.EOF) {
				return nil // the go command closed stdin without close: nothing was cut
			}
			return fmt.Errorf("read a request from the go command: %w", err)
		}
		var body []byte
		if req.Command == "put" && req.BodySize > 0 {
			if err := dec.Decode(&body); err != nil { // a base64 JSON string
				finish()
				return fmt.Errorf("read the body of put %d: %w (the go command stopped mid-request; nothing was stored)", req.ID, err)
			}
			if int64(len(body)) != req.BodySize {
				flush(Response{ID: req.ID, Err: fmt.Sprintf("the body is %d bytes, the request said %d", len(body), req.BodySize)})
				continue
			}
		}
		switch req.Command {
		case "close":
			finish()
			flush(Response{ID: req.ID})
			return nil
		case "get", "put":
			p.work.Add(1)
			go func() {
				defer p.work.Done()
				var r Response
				if req.Command == "get" {
					r = p.get(ctx, req)
				} else {
					r = p.put(ctx, req, body)
				}
				r.ID = req.ID
				flush(r)
			}()
		default:
			flush(Response{ID: req.ID, Err: "unknown command " + strconv.Quote(req.Command)})
		}
	}
}

func (p *Prog) waitUploads() {
	done := make(chan struct{})
	go func() { p.pending.Wait(); close(done) }()
	wait := p.Wait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	select {
	case <-done:
	case <-time.After(wait):
		_, _ = fmt.Fprintf(p.Log, "kild cacheprog: stopped waiting for uploads to the Kild cache after %s; they are kept locally\n", wait)
	}
}

type entry struct {
	Output string `json:"output"` // hex
	Size   int64  `json:"size"`
	Time   int64  `json:"time"` // unix ms
}

func validID(b []byte) bool { return len(b) > 0 && len(b) <= 64 }

func (p *Prog) actionPath(a []byte) string { return filepath.Join(p.Dir, "a", hex.EncodeToString(a)) }
func (p *Prog) outputPath(o string) string { return filepath.Join(p.Dir, "o", o) }

// writeFile writes data under name whole: a temporary file, then a rename.
func writeFile(name string, data io.Reader) (int64, error) {
	tmp, err := os.CreateTemp(filepath.Dir(name), ".tmp-*")
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(tmp, data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		if _, serr := os.Stat(name); serr == nil && errors.Is(err, fs.ErrPermission) {
			return n, nil // Windows: another put of the same id renamed first and it is open; the content is the same
		}
		return 0, err
	}
	return n, nil
}

func (p *Prog) local(a []byte) (Response, bool) {
	raw, err := os.ReadFile(p.actionPath(a))
	if err != nil {
		return Response{}, false
	}
	var e entry
	if json.Unmarshal(raw, &e) != nil {
		return Response{}, false
	}
	out, err := hex.DecodeString(e.Output)
	if err != nil || len(out) == 0 {
		return Response{}, false
	}
	path := p.outputPath(e.Output)
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != e.Size {
		return Response{}, false
	}
	t := time.UnixMilli(e.Time)
	return Response{OutputID: out, Size: e.Size, Time: &t, DiskPath: path}, true
}

func (p *Prog) remember(a []byte, output string, size int64) error {
	raw, _ := json.Marshal(entry{Output: output, Size: size, Time: time.Now().UnixMilli()})
	_, err := writeFile(p.actionPath(a), strings.NewReader(string(raw)))
	return err
}

func (p *Prog) get(ctx context.Context, req Request) Response {
	if !validID(req.ActionID) {
		return Response{Err: "get without an action id"}
	}
	if r, ok := p.local(req.ActionID); ok {
		return r
	}
	if !p.remoteUp.Load() {
		return Response{Miss: true}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL+"/"+hex.EncodeToString(req.ActionID), nil)
	if err != nil {
		return Response{Miss: true}
	}
	hreq.Header.Set("Authorization", "Bearer "+p.Token)
	res, err := p.HTTP.Do(hreq)
	if err != nil {
		p.down(err.Error())
		return Response{Miss: true}
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16)); _ = res.Body.Close() }()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return Response{Miss: true}
	case res.StatusCode != http.StatusOK:
		p.down(res.Status)
		return Response{Miss: true}
	}
	output := strings.ToLower(res.Header.Get(OutputHeader))
	if _, err := hex.DecodeString(output); err != nil || output == "" {
		return Response{Miss: true}
	}
	n, err := writeFile(p.outputPath(output), res.Body)
	if err != nil || res.ContentLength >= 0 && n != res.ContentLength {
		_ = os.Remove(p.outputPath(output))
		return Response{Miss: true} // a cut download is a miss, never a wrong file
	}
	if err := p.remember(req.ActionID, output, n); err != nil {
		return Response{Miss: true}
	}
	r, ok := p.local(req.ActionID)
	if !ok {
		return Response{Miss: true}
	}
	return r
}

func (p *Prog) put(ctx context.Context, req Request, body []byte) Response {
	if !validID(req.ActionID) || !validID(req.OutputID) {
		return Response{Err: "put without an action id or output id"}
	}
	output := hex.EncodeToString(req.OutputID)
	path := p.outputPath(output)
	if _, err := writeFile(path, strings.NewReader(string(body))); err != nil {
		return Response{Err: "store the output: " + err.Error()}
	}
	if err := p.remember(req.ActionID, output, int64(len(body))); err != nil {
		return Response{Err: "store the entry: " + err.Error()}
	}
	if p.remoteUp.Load() {
		p.pending.Add(1)
		go func() {
			defer p.pending.Done()
			p.slots <- struct{}{}
			defer func() { <-p.slots }()
			p.upload(context.WithoutCancel(ctx), req.ActionID, output, path, int64(len(body)))
		}()
	}
	return Response{DiskPath: path}
}

func (p *Prog) upload(ctx context.Context, a []byte, output, path string, size int64) {
	if !p.remoteUp.Load() {
		return
	}
	f, err := os.Open(path) //nolint:gosec // under the cache directory
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.URL+"/"+hex.EncodeToString(a), f)
	if err != nil {
		return
	}
	req.ContentLength = size
	if size == 0 {
		req.Body = http.NoBody
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set(OutputHeader, output)
	res, err := p.HTTP.Do(req)
	if err != nil {
		p.down(err.Error())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	_ = res.Body.Close()
	switch {
	case res.StatusCode < 300, res.StatusCode == http.StatusRequestEntityTooLarge, res.StatusCode == http.StatusInsufficientStorage:
		// stored, or not cacheable (too large, quota): the local copy serves this machine
	default:
		p.down(res.Status)
	}
}

// down stops using the gateway for this run, saying why once.
func (p *Prog) down(why string) {
	p.remoteUp.Store(false)
	if !p.warned.Swap(true) {
		_, _ = fmt.Fprintf(p.Log, "kild cacheprog: the Kild cache at %s is not usable (%s); using the local cache only for this build\n", p.URL, why)
	}
}
