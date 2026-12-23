package component

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// lateTransport hears of a cancellation later than the body ends, as net/http
// does now and then. ended is how the component would see the stream end.
type lateTransport struct{ ended chan error }

func (l lateTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_, err := io.Copy(io.Discard, r.Body)
	l.ended <- err
	return nil, errors.New("no answer")
}

// TestCancelledStreamIsNotWhole: half an upload never reaches a component as a finished one.
func TestCancelledStreamIsNotWhole(t *testing.T) {
	late := lateTransport{make(chan error, 1)}
	for name, hc := range map[string]connect.HTTPClient{
		"a component of this process": &http.Client{Transport: &countingTransport{p: &proc{idle: make(chan struct{}, 1)}, next: late}},
		"one behind an agent":         Whole(&http.Client{Transport: late}),
	} {
		for _, cancelled := range []bool{true, false} {
			ctx, cancel := context.WithCancel(t.Context())
			s := storagev1connect.NewStorageServiceClient(hc, "http://component").PutObject(ctx)
			if err := s.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: []byte("half of")}}); err != nil {
				t.Fatal(err)
			}
			if cancelled {
				cancel()
			}
			_, _ = s.CloseAndReceive()
			if err := <-late.ended; cancelled != errors.Is(err, context.Canceled) || !cancelled && err != nil {
				t.Errorf("%s, cancelled %v: the stream ended with %v", name, cancelled, err)
			}
			cancel()
		}
	}
}
