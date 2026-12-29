package buildnodes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
)

// local calls a handler in this process, so that who reads the events of a
// builder reads those of a build on another machine the same way.
type local struct {
	h    http.Handler
	runs sync.WaitGroup
}

func newLocal(t *try) *local {
	_, h := builderv1connect.NewBuilderServiceHandler(t)
	return &local{h: h}
}

// wait returns once every call has ended, also those whose answer nobody read.
func (l *local) wait() { l.runs.Wait() }

// Do implements connect.HTTPClient.
func (l *local) Do(r *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(r.Context())
	in := r.Clone(ctx)
	in.Header.Del("Connect-Accept-Encoding") // nothing travels
	out, body := io.Pipe()
	w := &answer{header: http.Header{}, body: body, began: make(chan struct{})}
	l.runs.Go(func() {
		defer func() {
			var err error
			if p := recover(); p != nil {
				err = fmt.Errorf("a build on another machine: %v", p)
			}
			w.WriteHeader(http.StatusOK)
			_ = body.CloseWithError(err)
			if in.Body != nil {
				_ = in.Body.Close() // as every http.RoundTripper does: who writes it may still wait
			}
		}()
		l.h.ServeHTTP(w, in)
	})
	select {
	case <-w.began:
	case <-ctx.Done():
		cancel()
		_ = out.CloseWithError(context.Cause(r.Context())) // nobody reads what it still says, and it must not wait for that
		return nil, context.Cause(r.Context())
	}
	return &http.Response{StatusCode: w.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: w.sent, Body: &answerBody{out, cancel}, ContentLength: -1, Request: r}, nil
}

type answer struct {
	header, sent http.Header
	status       int
	body         *io.PipeWriter
	once         sync.Once
	began        chan struct{} // closed once status and sent are there
}

func (a *answer) Header() http.Header { return a.header }

func (a *answer) WriteHeader(status int) {
	a.once.Do(func() {
		a.status, a.sent = status, a.header.Clone()
		close(a.began)
	})
}

func (a *answer) Write(b []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(b)
}

// Flush implements http.Flusher, which connect asks for. A pipe keeps nothing back.
func (a *answer) Flush() { a.WriteHeader(http.StatusOK) }

type answerBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *answerBody) Close() error {
	b.cancel() // nobody reads on, so nobody needs the rest
	return b.PipeReader.Close()
}
