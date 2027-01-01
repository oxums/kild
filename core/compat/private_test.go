package compat_test

import (
	"errors"
	"net"
	"net/netip"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/lu2000luk/kild/core/compat"
	"github.com/lu2000luk/kild/core/compat/internal/compattest"
	"github.com/lu2000luk/kild/core/domain"
)

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

// counted fronts accept nothing and count how many listeners are open.
func counted(r *compattest.Rig) map[domain.ResourceKind]*atomic.Int32 {
	open := map[domain.ResourceKind]*atomic.Int32{}
	for _, k := range []domain.ResourceKind{kv, queue} {
		n := &atomic.Int32{}
		open[k] = n
		r.Serve[k] = func(ln net.Listener, _ string) {
			n.Add(1)
			defer n.Add(-1)
			_, _ = ln.Accept()
		}
	}
	return open
}

// TestListenersFollowTheDocument: a listener opens with the first connection
// string of its kind and closes with the last, also when the environment goes.
func TestListenersFollowTheDocument(t *testing.T) {
	r := compattest.New(t)
	open := counted(r)
	if err := r.Compat.Load(r.Ctx); err != nil {
		t.Fatal(err)
	}
	env := r.Env("production", map[string]*domain.Resource{"res_kv": compattest.Res(kv, "cache", nil)})
	step := func(what string, wantKV, wantQ int32) {
		t.Helper()
		r.Compat.ReconcileAll(r.Ctx)
		r.Until(what, func() bool { return open[kv].Load() == wantKV && open[queue].Load() == wantQ })
	}
	step("nothing turned on", 0, 0)
	r.Apply(env, map[string]*domain.Resource{"res_kv": compattest.Res(kv, "cache", compattest.On(nil))})
	step("the Redis listener", 1, 0)
	want := []compat.NodeService{{Aliases: []string{"kv-cache"}, Port: 6379, TargetPort: 7691}}
	if got := r.Exposed(env); !reflect.DeepEqual(got, want) {
		t.Errorf("exposed %+v, want %+v", got, want)
	}
	r.Apply(env, map[string]*domain.Resource{"res_q": compattest.Res(queue, "jobs", compattest.On(nil))})
	step("both listeners", 1, 1)
	if got := r.Exposed(env); len(got) != 2 || !reflect.DeepEqual(got[1], compat.NodeService{Aliases: []string{"kild-queue", "queue"}, Port: 80, TargetPort: 7692}) {
		t.Errorf("exposed %+v", got)
	}
	r.Apply(env, map[string]*domain.Resource{"res_svc": {Kind: domain.KindService, Name: "queue"}})
	step("still both", 1, 1)
	if got := r.Exposed(env); len(got) != 2 || !reflect.DeepEqual(got[1].Aliases, []string{"kild-queue"}) {
		t.Errorf("a service has the name queue, exposed %+v", got)
	}

	r.Fail(errors.New("disk I/O error"))
	step("a failed read closes nothing", 1, 1)
	r.Fail(nil)

	r.Set(compat.SetQueue.Key, false)
	step("SQS turned off by an admin", 1, 0)
	r.Set(compat.SetQueue.Key, true)
	step("and on again", 1, 1)
	r.DropEnv(env)
	step("the environment is gone", 0, 0)
	if got := r.Exposed(env); len(got) != 0 {
		t.Errorf("still exposed: %+v", got)
	}
}
