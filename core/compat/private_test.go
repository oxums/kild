package compat_test

import (
	"errors"
	"net"
	"net/netip"
	"reflect"
	"strings"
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

// TestPortInUse: the error names the address and the setting, and the next
// pass recovers.
func TestPortInUse(t *testing.T) {
	r := compattest.New(t)
	open := counted(r)
	if err := r.Compat.Load(r.Ctx); err != nil {
		t.Fatal(err)
	}
	env := r.Env("production", map[string]*domain.Resource{"res_q": compattest.Res(queue, "jobs", compattest.On(nil))})
	r.Refuse(errors.New("bind: address already in use"))
	r.Compat.ReconcileAll(r.Ctx)
	compattest.Has(t, "port in use", r.Compat.Problem(env), "7692", "address already in use", "queue.compat.port", "restart Kild")
	r.Refuse(nil)
	r.Compat.ReconcileAll(r.Ctx)
	if p := r.Compat.Problem(env); p != "" {
		t.Errorf("still a problem: %s", p)
	}
	r.Until("the listener", func() bool { return open[queue].Load() == 1 })
}

func TestClash(t *testing.T) {
	svc := func(name string) *domain.Resource { return &domain.Resource{Kind: domain.KindService, Name: name} }
	for _, x := range []struct {
		what          string
		res           map[string]*domain.Resource
		host, clasher string
	}{
		{"store and service", map[string]*domain.Resource{"a": compattest.Res(kv, "cache", compattest.On(nil)), "b": svc("kv-cache")}, "kv-cache", "cache"},
		{"queue and service", map[string]*domain.Resource{"a": compattest.Res(queue, "jobs", compattest.On(nil)), "b": svc("kild-queue")}, "kild-queue", "jobs"},
		{"turned off", map[string]*domain.Resource{"a": compattest.Res(kv, "cache", nil), "b": svc("kv-cache")}, "", ""},
		{"a service called queue", map[string]*domain.Resource{"a": compattest.Res(queue, "jobs", compattest.On(nil)), "b": svc("queue")}, "", ""},
		{"other names", map[string]*domain.Resource{"a": compattest.Res(kv, "cache", compattest.On(nil)), "b": svc("web")}, "", ""},
	} {
		doc := domain.NewDocument()
		doc.Resources = x.res
		if _, host, res := compat.Clash(doc); host != x.host || res != x.clasher {
			t.Errorf("%s: %q %q, want %q %q", x.what, host, res, x.host, x.clasher)
		}
	}
}

func TestNames(t *testing.T) {
	long := strings.Repeat("x", 100)
	for _, x := range []struct {
		name string
		fifo bool
		want string
	}{
		{"jobs", false, "jobs"}, {"jobs", true, "jobs.fifo"}, {"my jobs.v2", false, "my-jobs-v2"}, {"café", false, "caf-"},
		{long, false, long[:80]}, {long, true, long[:75] + ".fifo"},
	} {
		if got := compat.QueueName(x.name, x.fifo); got != x.want {
			t.Errorf("QueueName(%q, %v) = %q, want %q", x.name, x.fifo, got, x.want)
		}
	}
	host := strings.Repeat("h", 60)
	if a, b := compat.Alias(host+"abc"), compat.Alias(host+"abd"); len(a) != 63 || a == b || compat.Alias("cache") != "kv-cache" { // one DNS label, or the network refuses every name
		t.Errorf("long private names: %q, %q", a, b)
	}
	a := compat.Account("prj_1")
	if len(a) != 12 || strings.Trim(a, "0123456789") != "" || a != compat.Account("prj_1") || a == compat.Account("prj_2") {
		t.Errorf("account %q: want 12 digits, the same for a queue", a)
	}
	res := &compat.Resource{ID: "prj_1", Name: "jobs", Config: compat.Config{FIFO: true}}
	if got := compat.QueueURL("https://k.example.com/sqs/", res); got != "https://k.example.com/sqs/"+a+"/jobs.fifo" {
		t.Error(got)
	}
	if got := compat.QueueARN("eu-west-1", res); got != "arn:aws:sqs:eu-west-1:"+a+":jobs.fifo" {
		t.Error(got)
	}
	if got := compat.RedisURL("kv-cache.internal", 6379, false, "pa/ss"); got != "redis://default:pa%2Fss@kv-cache.internal:6379/0" {
		t.Error(got)
	}
	if got := compat.RedisURL("h", 443, true, "p"); got != "rediss://default:p@h:443/0" {
		t.Error(got)
	}
	for in, want := range map[string]string{"203.0.113.7/24": "203.0.113.0/24", " 10.0.0.1 ": "10.0.0.1/32", "::1": "::1/128", "::ffff:10.0.0.1": "10.0.0.1/32", "example.com": "", "10.0.0.1/40": "", "": ""} {
		p, err := compat.ParseAddress(in)
		if want == "" && err == nil || want != "" && (err != nil || p.String() != want) {
			t.Errorf("ParseAddress(%q) = %v, %v, want %q", in, p, err, want)
		}
	}
}
