package functions

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A function's redirect is for its caller: Kild would fetch the target from
// this server, where addresses are open that the function must not reach.
func TestProcessRedirect(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("Kild followed the function's redirect")
	}))
	defer inside.Close()
	fn := httptest.NewServer(http.RedirectHandler(inside.URL+"/latest/meta-data", http.StatusFound))
	defer fn.Close()
	resp, err := processClient().Get(fn.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), inside.URL) {
		t.Errorf("got %d to %q, want the function's own 302", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestReadLimited(t *testing.T) {
	if _, err := readLimited(io.MultiReader(strings.NewReader("half"), brokenReader{}), 10); err == nil || !strings.Contains(err.Error(), "cut off after 4 bytes") {
		t.Errorf("a cut answer: %v", err)
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
