package container

import (
	"context"
	"testing"
	"time"

	"github.com/containerd/containerd/api/services/tasks/v1"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// listStore is a containerd that calls listed right after it read its containers.
type listStore struct {
	containers.Store
	has    map[string]containers.Container
	listed func()
}

func (s *listStore) List(context.Context, ...string) (out []containers.Container, _ error) {
	for _, c := range s.has {
		out = append(out, c)
	}
	s.listed()
	return out, nil
}

func (s *listStore) Get(_ context.Context, id string) (containers.Container, error) {
	c, ok := s.has[id]
	if !ok {
		return c, errdefs.ErrNotFound
	}
	return c, nil
}

type noTasks struct{ tasks.TasksClient }

func (noTasks) Get(context.Context, *tasks.GetRequest, ...grpc.CallOption) (*tasks.GetResponse, error) {
	return nil, status.Error(codes.NotFound, "no task")
}

// A shim that did not say in time how its container is does not mean that the
// container is gone, whatever a release of containerd makes of it.
func TestSlowState(t *testing.T) {
	late := status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	over, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	for what, c := range map[string]struct {
		ctx  context.Context
		req  any
		said error
		want string // the process whose state is unknown. "": the error stays
	}{
		"a container":              {t.Context(), &tasks.GetRequest{ContainerID: "k-x"}, late, "k-x"},
		"a command in it":          {t.Context(), &tasks.GetRequest{ContainerID: "k-x", ExecID: "e-1"}, late, "e-1"},
		"one nobody waits for":     {over, &tasks.GetRequest{ContainerID: "k-x"}, late, ""},
		"one that is gone":         {t.Context(), &tasks.GetRequest{ContainerID: "k-x"}, status.Error(codes.NotFound, "no task"), ""},
		"a kill that was too slow": {t.Context(), &tasks.KillRequest{ContainerID: "k-x"}, late, ""},
	} {
		var got tasks.GetResponse
		err := slowState(c.ctx, "", c.req, &got, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return c.said })
		if got.Process.GetID() != c.want || got.Process.GetPid() != 0 || (err == nil) != (c.want != "") {
			t.Errorf("%s: %v, %v", what, &got, err)
		}
	}
}

// An apply that ends while the workloads are read shows what it made. Before,
// the list had the machine as it waited for its sandbox, and a new workload
// not at all, so that Kild could take it for deleted.
func TestListWhileApplyEnds(t *testing.T) {
	made := func(id, source string) containers.Container {
		return containers.Container{ID: id, Labels: map[string]string{labelManaged: ID, labelStart: source}}
	}
	busy := func(id string) *op {
		return &op{handle: id, spec: &containerv1.WorkloadSpec{WorkloadId: id}, state: containerv1.WorkloadState_WORKLOAD_STATE_STARTING}
	}
	b := &backend{ops: map[string]*op{"claimed": busy("claimed"), "new": busy("new"), "gone": busy("gone"), "still": busy("still")}}
	store := &listStore{has: map[string]containers.Container{"claimed": made("claimed", "2|"), "gone": made("gone", "1|"), "other": made("other", "1|")}}
	store.listed = func() {
		store.has["claimed"], store.has["new"] = made("claimed", "3|"), made("new", "1|")
		delete(store.has, "gone")
		b.mu.Lock()
		defer b.mu.Unlock()
		b.ops = map[string]*op{"still": b.ops["still"]}
	}
	var err error
	if b.client, err = containerd.New("", containerd.WithServices(containerd.WithContainerStore(store), containerd.WithTaskClient(noTasks{}))); err != nil {
		t.Fatal(err)
	}
	list, err := b.listAll(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int32{}
	for _, w := range list {
		got[w.Handle] = int32(w.GetStart().GetSource())
	}
	if len(got) != 4 || got["claimed"] != 3 || got["new"] != 1 || got["other"] != 1 || got["still"] != 0 {
		t.Fatalf("the list has %v", got)
	}
}
