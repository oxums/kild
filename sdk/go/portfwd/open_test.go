package portfwd

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

type never struct{}

func (never) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// The clean-up runs beside the return when the dial's time is up. It used to
// read the returned stream, which was nil by then, and that ended the server.
func TestOpenOutOfTime(t *testing.T) {
	c := containerv1connect.NewContainerServiceClient(&http.Client{Transport: never{}}, "http://workload")
	for i := range 3000 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i%50)*time.Microsecond)
		if st, _, err := Open(ctx, c, "h", 80); err == nil || st != nil {
			t.Fatal("connected to nothing")
		}
		cancel()
	}
}
