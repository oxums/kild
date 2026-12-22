package egress

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// projectsOnly answers GetProject (the config chain's workspace lookup) and nothing else.
type projectsOnly struct{ store.Store }

func (projectsOnly) GetProject(_ context.Context, id string) (*domain.Project, error) {
	return &domain.Project{ID: id}, nil
}

// The project's allow-list is a hard limit: a service can narrow it, never widen it.
func TestResolveProjectAllowListIsACeiling(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	prj := config.Ref{Scope: config.ScopeProject, ID: "prj_1"}
	if err := cfg.Set(prj, SetMode.Key, "allowlist", "t"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(prj, SetAllow.Key, []any{"*.github.com", "api.stripe.com"}, "t"); err != nil {
		t.Fatal(err)
	}
	s := &Service{cfg: cfg, st: projectsOnly{}}
	svc := func(mode string, list ...string) *domain.Resource {
		spec, _ := json.Marshal(map[string]any{"config": map[string]any{"egressMode": mode, "egressAllow": list}})
		return &domain.Resource{Spec: spec}
	}
	for _, c := range []struct {
		name           string
		r              *domain.Resource
		mode           string
		allow, ignored []string
	}{
		{"open can't widen", svc("open", "evil.com"), "allowlist", []string{"*.github.com", "api.stripe.com"}, []string{"evil.com"}},
		{"inherit keeps the project's", svc("inherit"), "allowlist", []string{"*.github.com", "api.stripe.com"}, nil},
		{"allowlist narrows", svc("allowlist", "api.github.com", "evil.com"), "allowlist", []string{"api.github.com"}, []string{"evil.com"}},
	} {
		eff, err := s.Resolve("prj_1", "", c.r)
		if err != nil {
			t.Fatal(err)
		}
		if eff.Mode != c.mode || !slices.Equal(eff.Allow, c.allow) || !slices.Equal(eff.Ignored, c.ignored) {
			t.Errorf("%s: %+v, want mode %s allow %v ignored %v", c.name, eff, c.mode, c.allow, c.ignored)
		}
	}
}

// exit is an egress component that answers with the node it was asked for.
type exit struct {
	egressv1connect.UnimplementedEgressServiceHandler
	deploy.Components
	url   string
	proxy bool
	asked []string
}

func (e *exit) Conn(string) (component.Conn, error) {
	return component.Conn{HTTPClient: http.DefaultClient, BaseURL: e.url}, nil
}

func (e *exit) Ensure(_ context.Context, req *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	e.asked = append(e.asked, req.Msg.NodeId)
	p := &networkv1.EgressPath{Id: "exit"}
	if e.proxy {
		p.RedirectTcpPort = 15100
	} else {
		p.Wireguard = &networkv1.WireGuardPath{PrivateKey: "key of " + req.Msg.NodeId}
	}
	return connect.NewResponse(&egressv1.EnsureResponse{Path: p}), nil
}

// A workload gets the tunnel of the machine it runs on, also from the cache,
// and one on a node is refused a proxy that only the server's machine has.
func TestPolicyOnNode(t *testing.T) {
	e := &exit{}
	mux := http.NewServeMux()
	mux.Handle(egressv1connect.NewEgressServiceHandler(e))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e.url = srv.URL
	cfg := config.NewResolver(config.NewMemStore(), nil)
	if err := cfg.Set(config.Ref{Scope: config.ScopeProject, ID: "prj_1"}, SetInstance.Key, "cmp_exit", "t"); err != nil {
		t.Fatal(err)
	}
	s := New(cfg, projectsOnly{}, e, nil)
	server := context.Background()
	node := func(id string) context.Context { return deploy.OnNode(server, id) }
	for range 2 {
		for want, ctx := range map[string]context.Context{"key of ": server, "key of nd_a": node("nd_a"), "key of nd_b": node("nd_b")} {
			p, err := s.Policy(ctx, "prj_1", "", nil)
			if err != nil || p.GetPath().GetWireguard().GetPrivateKey() != want {
				t.Fatalf("%v %v, want %q", p, err, want)
			}
		}
	}
	if slices.Sort(e.asked); !slices.Equal(e.asked, []string{"", "nd_a", "nd_b"}) {
		t.Fatalf("asked for %q: each machine once, then from the cache", e.asked)
	}

	e.proxy = true
	s.Forget()
	if p, err := s.Policy(server, "prj_1", "", nil); err != nil || p.GetPath().GetRedirectTcpPort() != 15100 {
		t.Fatalf("%v %v", p, err)
	}
	for range 2 { // the second time from the cache
		if p, err := s.Policy(node("nd_a"), "prj_1", "", nil); p != nil || err == nil || !strings.Contains(err.Error(), "e/gateway") || !strings.Contains(err.Error(), "nd_a") {
			t.Fatalf("a node was given the server's proxy: %v %v", p, err)
		}
	}
}
