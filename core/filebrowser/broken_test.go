package filebrowser

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/terminal"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// disk takes files and tells how each of them ended.
type disk struct {
	containerv1connect.UnimplementedContainerServiceHandler
	ends chan error
}

func (d *disk) WriteFile(_ context.Context, st *connect.ClientStream[filesv1.WriteFileRequest]) (*connect.Response[filesv1.WriteFileResponse], error) {
	for st.Receive() {
	}
	d.ends <- st.Err()
	return connect.NewResponse(&filesv1.WriteFileResponse{Info: &filesv1.FileInfo{}}), st.Err()
}

// TestWriteBroken: an upload whose source breaks never looks complete to the component, which would
// put half of the file in the place of the whole one.
func TestWriteBroken(t *testing.T) {
	d := &disk{ends: make(chan error, 1)}
	_, h := containerv1connect.NewContainerServiceHandler(d)
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	f := WorkloadTarget(&terminal.Workload{Backend: containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)}, "res_db", "db")
	lost := errors.New("the connection broke")
	whole := 0
	const tries = 2000
	for range tries {
		if _, err := f.Write(t.Context(), "/data/dump.sql", io.MultiReader(strings.NewReader("half"), errReader{lost}), WriteOptions{}); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		if <-d.ends == nil {
			whole++
		}
	}
	if whole > 0 {
		t.Errorf("%d of %d broken uploads looked complete", whole, tries)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
