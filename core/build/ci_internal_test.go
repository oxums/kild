package build

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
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

func (c *ciSource) ListRepositories(context.Context, *connect.Request[sourcev1.ListRepositoriesRequest]) (*connect.Response[sourcev1.ListRepositoriesResponse], error) {
	return connect.NewResponse(&sourcev1.ListRepositoriesResponse{}), nil
}

// A target that takes no deployment now (its environment goes back in time) is
// skipped with the reason. The push is not tried again, which would deploy the
// others once more each time.
func TestRefusedTarget(t *testing.T) {
	ctx := context.Background()
	master, _, _, err := secrets.LoadMasterKey(t.TempDir(), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	keys, err := secrets.New(master)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Secrets: keys})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ws := &domain.Workspace{Name: "Team"}
	proj := &domain.Project{Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "x"}}
	if err := st.CreateWorkspace(ctx, ws, ""); err != nil {
		t.Fatal(err)
	}
	if proj.WorkspaceID = ws.ID; st.CreateProject(ctx, proj) != nil {
		t.Fatal("no project")
	}
	for _, name := range []string{"production", "staging"} {
		doc := domain.NewDocument()
		doc.Resources["res_"+name] = &domain.Resource{Kind: domain.KindService, Name: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "box"}, Spec: json.RawMessage(`{"source":{"repo":"acme/web","branch":"main"}}`)}
		if err := st.CreateEnvironment(ctx, &domain.Environment{ProjectID: proj.ID, Name: name}, doc); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	tr := &Trigger{o: Options{Store: st, Config: config.NewResolver(nil, nil),
		Source: func(string) (sourcev1connect.SourceServiceClient, error) { return &ciSource{}, nil },
		Deploy: func(_ context.Context, tg Target, _ *sourcev1.SourceEvent, _ string) error {
			if asked = append(asked, tg.ResourceID); tg.ResourceID == "res_production" {
				return fmt.Errorf("%w: production goes back in time", ErrRefused)
			}
			return nil
		}}}
	ev, _ := protojson.Marshal(&sourcev1.SourceEvent{Type: sourcev1.EventType_EVENT_TYPE_PUSH, Repository: "acme/web", Ref: "refs/heads/main", Commit: "abc"})
	args, _ := json.Marshal(eventArgs{Instance: "g", Event: ev, At: time.Now()})
	if err := tr.eventJob(ctx, &domain.Job{Args: args}); err != nil || len(asked) != 2 {
		t.Fatalf("%q %v", asked, err)
	}
	args, _ = json.Marshal(ciArgs{eventArgs: eventArgs{Instance: "g", Event: ev, At: time.Now()}, Target: Target{ResourceID: "res_production"}})
	if err := tr.ciJob(ctx, &domain.Job{Args: args}); err != nil || len(asked) != 3 {
		t.Fatalf("%q %v", asked, err)
	}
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
