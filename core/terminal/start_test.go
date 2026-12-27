package terminal

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
)

type away struct{}

func (away) Do(*http.Request) (*http.Response, error) {
	return nil, connect.NewError(connect.CodeUnavailable, errors.New("node berlin-1 has been unreachable since 14:02 UTC"))
}

// A terminal on a machine that cannot be reached says so, not "EOF".
func TestStartSaysWhy(t *testing.T) {
	wl := &Workload{Backend: containerv1connect.NewContainerServiceClient(away{}, "http://node", connect.WithGRPC())}
	for _, shells := range [][][]string{{{"sh"}}, {{"bash"}, {"sh"}}} { // with and without the check before
		_, _, _, err := OpenShell(t.Context(), wl, shells, true, 80, 24, nil, time.Second)
		if err == nil || !strings.Contains(err.Error(), "unreachable since") {
			t.Errorf("%v: %v", shells, err)
		}
	}
	if _, err := runSh(t.Context(), wl, time.Second, detectScript); err == nil || !strings.Contains(err.Error(), "unreachable since") {
		t.Errorf("finding the shells: %v", err)
	}
}
