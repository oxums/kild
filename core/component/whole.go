package component

import (
	"context"
	"io"
	"net/http"

	"connectrpc.com/connect"
)

// Whole makes a stream to a component end like a finished one only when it is
// finished. A cancelled call ends its request's body the same way (connect-go
// closes it, and net/http sends that as the end of the stream), sometimes
// before the component hears of the cancellation: it would then keep half an
// upload, in place of the file or object that was there.
func Whole(hc connect.HTTPClient) connect.HTTPClient { return wholeClient{hc} }

type wholeClient struct{ hc connect.HTTPClient }

func (c wholeClient) Do(r *http.Request) (*http.Response, error) { return c.hc.Do(whole(r)) }

func whole(r *http.Request) *http.Request {
	if r.Body == nil || r.ContentLength >= 0 { // it says its length, so half of it is noticed
		return r
	}
	r = r.WithContext(r.Context()) // a copy: the request is the caller's
	r.Body = wholeBody{r.Body, r.Context()}
	return r
}

type wholeBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b wholeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF && b.ctx.Err() != nil { //nolint:errorlint // a Reader's end is io.EOF itself
		err = b.ctx.Err()
	}
	return n, err
}
