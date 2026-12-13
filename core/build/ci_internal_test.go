package build

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

type ciSource struct {
	sourcev1connect.SourceServiceClient
	got *sourcev1.GetCIStateRequest
}

func (c *ciSource) GetCIState(_ context.Context, r *connect.Request[sourcev1.GetCIStateRequest]) (*connect.Response[sourcev1.GetCIStateResponse], error) {
	c.got = r.Msg
	return connect.NewResponse(&sourcev1.GetCIStateResponse{State: sourcev1.CIState_CI_STATE_SUCCESS}), nil
}

// D17: the service's narrowing reaches the source provider's CI query.
func TestCIJobNarrowing(t *testing.T) {
	ev, _ := protojson.Marshal(&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: "acme/web", Commit: "abc"})
	for _, c := range []struct {
		checks  string
		names   []string
		actions bool
		only    int
	}{{"", nil, false, 0}, {CIAll, []string{"x"}, false, 0}, {CIActions, nil, true, 0}, {CINamed, []string{"test", "lint"}, false, 2}} {
		src := &ciSource{}
		deployed := false
		tr := &Trigger{o: Options{Config: config.NewResolver(nil, nil),
			Source: func(string) (sourcev1connect.SourceServiceClient, error) { return src, nil },
			Deploy: func(context.Context, Target, *sourcev1.SourceEvent, string) error { deployed = true; return nil }}}
		args, _ := json.Marshal(ciArgs{eventArgs: eventArgs{Instance: "g", Event: ev, At: time.Now()}, Target: Target{CIChecks: c.checks, CICheckNames: c.names}})
		if err := tr.ciJob(context.Background(), &domain.Job{Args: args}); err != nil {
			t.Fatal(err)
		}
		if !deployed || src.got.ActionsOnly != c.actions || len(src.got.OnlyChecks) != c.only {
			t.Errorf("%q: deployed=%v request=%+v", c.checks, deployed, src.got)
		}
	}
}
