// Package kit is what every dns/* component shares: the Provider interface a
// provider package implements, the ConnectRPC handler that turns it into the
// kild.dns.v1 contract (validation, TTL raising, notes), the registry n/caddy
// builds DNS-01 solvers from, and the HTTP helper that turns provider
// answers into errors that say what happened, why and the fix.
package kit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

// Provider is one DNS provider's API. Zone names come without a trailing
// dot; record names are relative to the zone, as in the contract.
type Provider interface {
	Caps() *dnsv1.Capabilities
	Zones(ctx context.Context) ([]*dnsv1.Zone, error)
	Records(ctx context.Context, zone string) ([]*dnsv1.Record, error)
	// Set makes the zone hold exactly recs for each (name, type) among them.
	Set(ctx context.Context, zone string, recs []*dnsv1.Record) error
	// Delete removes the records matching recs (Matches) and returns them.
	Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error)
}

// New builds a provider from an instance config.
type New func(raw json.RawMessage) (Provider, error)

var (
	regMu    sync.RWMutex
	registry = map[string]New{}
)

// Register makes a provider buildable by component id (n/caddy's DNS-01
// solver builds one from the config the core sends in TlsPolicy).
func Register(id string, n New) {
	regMu.Lock()
	defer regMu.Unlock()
	registry[id] = n
}

// Build makes the provider of component id from its config.
func Build(id string, raw json.RawMessage) (Provider, error) {
	regMu.RLock()
	n := registry[id]
	regMu.RUnlock()
	if n == nil {
		return nil, fmt.Errorf("no DNS provider %q in this build: update Kild, or pick another provider for the zone", id)
	}
	return n(raw)
}

// Spec describes a provider component.
type Spec struct {
	ID, DisplayName, Description, Icon string
	Schema                             []byte
	New                                New
	// Fake: the config carries sim.Chaos under "chaos", applied on every Configure.
	Fake bool
}

// Plugin is the sdk.Factory of a provider component.
func Plugin(s Spec) sdk.Factory {
	Register(s.ID, s.New)
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		h := &Handler{}
		chaos := sim.NewChaotic(env)
		pl := &sdk.Plugin{
			Info: sdk.Info{ID: s.ID, Kind: "dns", Version: "0.1.0", DisplayName: s.DisplayName, Icon: s.Icon, Description: s.Description,
				Contracts: map[string][]string{"dns": {"1.0"}}, InstanceSchema: s.Schema, ConfigVersion: 1, LiveReload: true},
			Configure: func(_ context.Context, raw json.RawMessage) error {
				p, err := s.New(raw)
				if err != nil {
					return err
				}
				h.Set(p)
				if s.Fake {
					c, _ := sdk.Decode[struct {
						Chaos sim.Chaos `json:"chaos"`
					}](raw)
					chaos.Apply(c.Chaos)
				}
				return nil
			},
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(dnsv1connect.NewDNSServiceHandler(h, opts...))
			},
			Test: func(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
				p, err := s.New(raw)
				if err != nil {
					return &componentv1.TestConfigResponse{Message: err.Error()}
				}
				ok, msg, _ := Check(ctx, p)
				return &componentv1.TestConfigResponse{Ok: ok, Message: msg}
			},
		}
		pl.CheckOnConfigure = !s.Fake // a token the provider refuses is an error at start
		if s.Fake {
			pl.Health, pl.Close = chaos.Health, chaos.Stop
		}
		return pl, nil
	}
}

// Check asks the provider for its zones: the Test button and Validate.
func Check(ctx context.Context, p Provider) (bool, string, []*dnsv1.Zone) {
	zones, err := p.Zones(ctx)
	if err != nil {
		return false, err.Error(), nil
	}
	if len(zones) == 0 {
		return false, "the credentials work but reach no zone: give the token access to the zone (" + p.Caps().GetPermissions() + "), or add the zone at the provider first", nil
	}
	names := make([]string, 0, len(zones))
	for _, z := range zones {
		names = append(names, z.Name)
	}
	sort.Strings(names)
	shown := names
	if len(shown) > 8 {
		shown = append(shown[:8:8], fmt.Sprintf("and %d more", len(names)-8))
	}
	word := "zones"
	if len(names) == 1 {
		word = "zone"
	}
	return true, fmt.Sprintf("Connected: %d %s (%s).", len(names), word, strings.Join(shown, ", ")), zones
}

// Handler serves kild.dns.v1 over the current provider.
type Handler struct {
	dnsv1connect.UnimplementedDNSServiceHandler
	mu sync.RWMutex
	p  Provider
}

// Set swaps the provider (each Configure).
func (h *Handler) Set(p Provider) {
	h.mu.Lock()
	h.p = p
	h.mu.Unlock()
}

func (h *Handler) prov() (Provider, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.p == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the provider is not configured yet: save its settings in Settings › Components"))
	}
	return h.p, nil
}

func (h *Handler) GetCapabilities(context.Context, *connect.Request[dnsv1.GetCapabilitiesRequest]) (*connect.Response[dnsv1.GetCapabilitiesResponse], error) {
	p, err := h.prov()
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dnsv1.GetCapabilitiesResponse{Capabilities: p.Caps()}), nil
}

func (h *Handler) Validate(ctx context.Context, _ *connect.Request[dnsv1.ValidateRequest]) (*connect.Response[dnsv1.ValidateResponse], error) {
	p, err := h.prov()
	if err != nil {
		return connect.NewResponse(&dnsv1.ValidateResponse{Message: err.Error()}), nil
	}
	ok, msg, zones := Check(ctx, p)
	return connect.NewResponse(&dnsv1.ValidateResponse{Ok: ok, Message: msg, Zones: zones}), nil
}

func (h *Handler) ListZones(ctx context.Context, _ *connect.Request[dnsv1.ListZonesRequest]) (*connect.Response[dnsv1.ListZonesResponse], error) {
	p, err := h.prov()
	if err != nil {
		return nil, err
	}
	zones, err := p.Zones(ctx)
	if err != nil {
		return nil, err
	}
	for _, z := range zones {
		z.Name = ZoneName(z.Name)
	}
	return connect.NewResponse(&dnsv1.ListZonesResponse{Zones: zones}), nil
}

func (h *Handler) ListRecords(ctx context.Context, req *connect.Request[dnsv1.ListRecordsRequest]) (*connect.Response[dnsv1.ListRecordsResponse], error) {
	p, err := h.prov()
	if err != nil {
		return nil, err
	}
	zone, err := zoneArg(req.Msg.Zone)
	if err != nil {
		return nil, err
	}
	recs, err := p.Records(ctx, zone)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		r.Name, r.Type = strings.ToLower(r.Name), strings.ToUpper(r.Type)
	}
	return connect.NewResponse(&dnsv1.ListRecordsResponse{Records: recs}), nil
}

func (h *Handler) UpsertRecords(ctx context.Context, req *connect.Request[dnsv1.UpsertRecordsRequest]) (*connect.Response[dnsv1.UpsertRecordsResponse], error) {
	p, err := h.prov()
	if err != nil {
		return nil, err
	}
	zone, err := zoneArg(req.Msg.Zone)
	if err != nil {
		return nil, err
	}
	recs, notes, err := Prepare(p.Caps(), req.Msg.Records)
	if err != nil {
		return nil, err
	}
	if err := p.Set(ctx, zone, recs); err != nil {
		return nil, err
	}
	return connect.NewResponse(&dnsv1.UpsertRecordsResponse{Records: recs, Notes: notes}), nil
}

func (h *Handler) DeleteRecords(ctx context.Context, req *connect.Request[dnsv1.DeleteRecordsRequest]) (*connect.Response[dnsv1.DeleteRecordsResponse], error) {
	p, err := h.prov()
	if err != nil {
		return nil, err
	}
	zone, err := zoneArg(req.Msg.Zone)
	if err != nil {
		return nil, err
	}
	for _, r := range req.Msg.Records {
		if strings.TrimSpace(r.GetName()) == "" || strings.TrimSpace(r.GetType()) == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a record to delete needs a name and a type"))
		}
		r.Name, r.Type = strings.ToLower(r.Name), strings.ToUpper(r.Type)
	}
	deleted, err := p.Delete(ctx, zone, req.Msg.Records)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dnsv1.DeleteRecordsResponse{Deleted: deleted}), nil
}

func zoneArg(z string) (string, error) {
	z = ZoneName(z)
	if z == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, errors.New("no zone given"))
	}
	return z, nil
}

// ZoneName is a zone name in canonical form: lower case, no trailing dot.
func ZoneName(z string) string { return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z)), ".") }

// Prepare checks records against the provider's capabilities: names and
// types present, types it can write, TTLs raised to its minimum, proxied
// cleared where it means nothing. The notes say what changed.
func Prepare(c *dnsv1.Capabilities, in []*dnsv1.Record) ([]*dnsv1.Record, []string, error) {
	out := make([]*dnsv1.Record, 0, len(in))
	var notes []string
	for _, r := range in {
		r := &dnsv1.Record{Name: strings.ToLower(strings.TrimSpace(r.GetName())), Type: strings.ToUpper(strings.TrimSpace(r.GetType())),
			Data: r.GetData(), TtlSeconds: r.GetTtlSeconds(), Proxied: r.GetProxied()}
		if r.Name == "" || r.Type == "" || r.Data == "" {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("record %q %s needs a name, a type and data", r.Name, r.Type))
		}
		if strings.HasSuffix(r.Name, ".") {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("record name %q ends with a dot: names are relative to the zone (\"@\" for the apex)", r.Name))
		}
		if len(c.GetRecordTypes()) > 0 && !slices.Contains(c.GetRecordTypes(), r.Type) {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s cannot write %s records (it writes %s)", c.GetProvider(), r.Type, strings.Join(c.GetRecordTypes(), ", ")))
		}
		if m := c.GetMinTtlSeconds(); r.TtlSeconds != 0 && r.TtlSeconds < m {
			notes = append(notes, fmt.Sprintf("%s %s: TTL %d s raised to %s's minimum of %d s", r.Name, r.Type, r.TtlSeconds, c.GetProvider(), m))
			r.TtlSeconds = m
		}
		if r.Proxied && !c.GetProxied() {
			notes = append(notes, fmt.Sprintf("%s %s: %s has no proxy, so the record is written unproxied", r.Name, r.Type, c.GetProvider()))
			r.Proxied = false
		}
		out = append(out, r)
	}
	return out, notes, nil
}
