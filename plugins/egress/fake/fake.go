// Package fake is e/fake: an egress component that hands out paths without
// touching any machine. Its l3 paths name an endpoint on the configured
// public address, so net/fake's Probe reports that address and the core's
// "Check address" passes, as it would with a real gateway.
package fake

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect"

	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
	"github.com/lu2000luk/kild/gen/kild/egress/v1/egressv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/plugins/internal/state"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "e/fake"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Kind          string    `json:"kind"`
	PublicAddress string    `json:"publicAddress"`
	ProxyPort     int       `json:"proxyPort"`
	Chaos         sim.Chaos `json:"chaos"`
}

var instanceSchema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake egress",
  "properties": {
    "kind": {"type": "string", "enum": ["l3", "l7"], "default": "l3", "title": "Path kind",
      "description": "l3 pretends to be a WireGuard gateway (like e/gateway); l7 a proxy (like e/ts).", "x-ui": {"group": "Simulation", "order": 1}},
    "publicAddress": {"type": "string", "default": "198.51.100.77", "title": "Public address",
      "description": "The address the outside sees. net/fake's Probe reports it for l3 paths.", "x-ui": {"group": "Simulation", "order": 2}},
    "proxyPort": {"type": "integer", "default": 15001, "minimum": 1, "maximum": 65535, "title": "Proxy port (l7)",
      "x-ui": {"group": "Simulation", "order": 3, "advanced": true}}
  }
}`)

type persisted struct {
	Projects map[string]string `json:"projects"`        // project, or project@node → private key
	Nodes    []string          `json:"nodes,omitempty"` // in the order they were first seen: each has the next address
}

type egress struct {
	egressv1connect.UnimplementedEgressServiceHandler
	env   *sdk.Env
	cfg   sdk.Config[Config]
	chaos *sim.Chaotic
	file  state.File

	mu sync.Mutex
	st persisted
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	e := &egress{env: env, chaos: sim.NewChaotic(env), file: state.New(env.StateDir, "egress.json"), st: persisted{Projects: map[string]string{}}}
	if err := e.file.Load(&e.st); err != nil {
		return nil, err
	}
	if e.st.Projects == nil {
		e.st.Projects = map[string]string{}
	}
	return &sdk.Plugin{
		Info: sdk.Info{
			ID: ID, Kind: "egress", Version: "0.1.0", DisplayName: "Fake egress", Icon: "shield-check",
			Description:    "Hands out egress paths without touching any machine. For dev mode, UI work and tests.",
			Contracts:      map[string][]string{"egress": {"1.0"}},
			InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true,
			Provides: []string{"egress.l3", "egress.l7", "egress.stable-ip"},
		},
		Configure: func(_ context.Context, raw json.RawMessage) error {
			c, err := e.cfg.Set(raw)
			if err == nil {
				e.chaos.Apply(c.Chaos)
			}
			return err
		},
		Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
			mux.Handle(egressv1connect.NewEgressServiceHandler(e, opts...))
		},
		Health: e.chaos.Health,
		Close:  e.chaos.Stop,
	}, nil
}

func (e *egress) GetCapabilities(context.Context, *connect.Request[egressv1.GetCapabilitiesRequest]) (*connect.Response[egressv1.GetCapabilitiesResponse], error) {
	kind := egressv1.PathKind_PATH_KIND_L3
	if e.cfg.Get().Kind == "l7" {
		kind = egressv1.PathKind_PATH_KIND_L7
	}
	return connect.NewResponse(&egressv1.GetCapabilitiesResponse{Capabilities: &egressv1.Capabilities{
		Kinds: []egressv1.PathKind{kind}, StableIp: true}}), nil
}

// path shows the node in its id and, for l3, its address. Callers hold e.mu.
func (e *egress) path(node, key string) *networkv1.EgressPath {
	c, id, n := e.cfg.Get(), "fake-"+e.env.InstanceID, 2
	if node != "" {
		id += "-" + node
		n = 3 + slices.Index(e.st.Nodes, node)
	}
	if c.Kind == "l7" {
		return &networkv1.EgressPath{Id: id, RedirectTcpPort: uint32(c.ProxyPort)}
	}
	return &networkv1.EgressPath{Id: id, Wireguard: &networkv1.WireGuardPath{
		PrivateKey: key, Address: fmt.Sprintf("10.73.%d.%d/32", n/256, n%256), PeerPublicKey: base64.StdEncoding.EncodeToString(make([]byte, 32)),
		Endpoint: net.JoinHostPort(c.PublicAddress, "51820"), KeepaliveSeconds: 25}}
}

func (e *egress) Ensure(_ context.Context, req *connect.Request[egressv1.EnsureRequest]) (*connect.Response[egressv1.EnsureResponse], error) {
	p, node := req.Msg.ProjectId, req.Msg.NodeId
	if p == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/projectId: required"))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if node != "" {
		p += "@" + node
		if !slices.Contains(e.st.Nodes, node) {
			e.st.Nodes = append(e.st.Nodes, node)
		}
	}
	key, ok := e.st.Projects[p]
	if !ok {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		key = base64.StdEncoding.EncodeToString(b)
		e.st.Projects[p] = key
		if err := e.file.Save(&e.st); err != nil {
			delete(e.st.Projects, p)
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&egressv1.EnsureResponse{Path: e.path(node, key), PublicAddress: e.cfg.Get().PublicAddress}), nil
}

func (e *egress) Release(_ context.Context, req *connect.Request[egressv1.ReleaseRequest]) (*connect.Response[egressv1.ReleaseResponse], error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	maps.DeleteFunc(e.st.Projects, func(k, _ string) bool { p, _, _ := strings.Cut(k, "@"); return p == req.Msg.ProjectId })
	if err := e.file.Save(&e.st); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&egressv1.ReleaseResponse{}), nil
}

func (e *egress) GetStatus(context.Context, *connect.Request[egressv1.GetStatusRequest]) (*connect.Response[egressv1.GetStatusResponse], error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := &egressv1.GetStatusResponse{}
	for k, key := range e.st.Projects {
		p, node, _ := strings.Cut(k, "@")
		out.Paths = append(out.Paths, &egressv1.PathStatus{ProjectId: p, PathId: e.path(node, key).Id, Ready: true, PublicAddress: e.cfg.Get().PublicAddress})
	}
	slices.SortFunc(out.Paths, func(a, b *egressv1.PathStatus) int {
		return cmp.Or(cmp.Compare(a.ProjectId, b.ProjectId), cmp.Compare(a.PathId, b.PathId))
	})
	if e.cfg.Get().Kind == "l3" {
		out.SetupScript = "# e/fake has nothing to set up.\necho ok\n"
		out.SetupHelp = "A real gateway (e/gateway) shows the script to run on your VPS here."
	}
	return connect.NewResponse(out), nil
}
