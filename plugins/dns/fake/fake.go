// Package fake is dns/fake: DNS zones kept in memory, for dev mode, UI work,
// the parity harness and the conformance suite. It never talks to a real
// DNS provider. Memory is also the in-process provider core/dns's tests drive
// (failures on demand, records changed "by hand").
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	dnsv1 "github.com/lu2000luk/kild/gen/kild/dns/v1"
	"github.com/lu2000luk/kild/gen/kild/dns/v1/dnsv1connect"
	"github.com/lu2000luk/kild/plugins/dns/internal/kit"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/sim"
)

const ID = "dns/fake"

// Config is the instance config.
type Config struct {
	Zones       string    `json:"zones"` // comma-separated
	MinTTL      uint32    `json:"minTtl"`
	ApexAlias   string    `json:"apexAlias"`
	Proxied     bool      `json:"proxied"`
	LatencyMs   int       `json:"latencyMs"`
	Chaos       sim.Chaos `json:"chaos"`
	Unreachable bool      `json:"unreachable"`
}

var schema = sim.WithChaos(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Fake DNS",
  "properties": {
    "zones": {"type": "string", "default": "example.test", "title": "Zones",
      "description": "Comma-separated zone names this fake holds, e.g. example.test, shop.test.", "x-ui": {"group": "Simulation", "order": 1}},
    "minTtl": {"type": "integer", "default": 60, "minimum": 1, "maximum": 86400, "title": "Minimum TTL",
      "description": "Lower TTLs are raised to this, as real providers do.", "x-ui": {"group": "Simulation", "order": 2, "unit": "s"}},
    "apexAlias": {"type": "string", "default": "", "enum": ["", "ALIAS", "CNAME"], "title": "Apex alias type",
      "description": "The record type that points a zone apex at a host name. Empty: none, so an apex takes A and AAAA records.", "x-ui": {"group": "Simulation", "order": 3}},
    "proxied": {"type": "boolean", "default": false, "title": "Has a proxy", "description": "Behave like Cloudflare's proxied records.", "x-ui": {"group": "Simulation", "order": 4, "widget": "switch"}},
    "latencyMs": {"type": "integer", "default": 0, "minimum": 0, "maximum": 60000, "title": "Delay per call",
      "x-ui": {"group": "Simulation", "order": 5, "unit": "ms"}},
    "unreachable": {"type": "boolean", "default": false, "title": "Unreachable",
      "description": "Answer every call as if the provider could not be reached, to watch retries and tombstones.", "x-ui": {"group": "Simulation", "order": 6, "widget": "switch"}}
  }
}`)

var (
	shared   = map[string]*Memory{} // zones survive a reconfigure within one process
	sharedMu sync.Mutex
)

func init() {
	sdk.Register(ID, kit.Plugin(kit.Spec{ID: ID, DisplayName: "Fake DNS", Icon: "globe",
		Description: "Zones kept in memory. For dev mode, UI work and tests; never talks to a real DNS provider.",
		Schema:      schema,
		New: func(raw json.RawMessage) (kit.Provider, error) {
			c, err := sdk.Decode[Config](raw)
			if err != nil {
				return nil, err
			}
			zones := splitZones(c.Zones)
			key := strings.Join(zones, ",")
			sharedMu.Lock()
			m := shared[key]
			if m == nil {
				m = NewMemory(zones...)
				shared[key] = m
			}
			sharedMu.Unlock()
			m.mu.Lock()
			m.minTTL, m.apexAlias, m.proxied, m.latency, m.down = c.MinTTL, c.ApexAlias, c.Proxied, time.Duration(c.LatencyMs)*time.Millisecond, c.Unreachable
			m.mu.Unlock()
			return m, nil
		},
		Fake: true,
	}))
}

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f, _ := sdk.Builtin(ID)
	return f(env)
}

func splitZones(s string) []string {
	if strings.TrimSpace(s) == "" {
		s = "example.test"
	}
	var out []string
	for z := range strings.SplitSeq(s, ",") {
		if z = kit.ZoneName(z); z != "" && !slices.Contains(out, z) {
			out = append(out, z)
		}
	}
	return out
}

// Handler serves kild.dns.v1 over m, as the plugin does (core/dns's tests).
func Handler(m *Memory) dnsv1connect.DNSServiceHandler {
	h := &kit.Handler{}
	h.Set(m)
	return h
}

// Memory is a provider over zones in memory.
type Memory struct {
	mu        sync.Mutex
	zones     map[string][]*dnsv1.Record
	minTTL    uint32
	apexAlias string
	proxied   bool
	latency   time.Duration
	down      bool
	// failures queued by tests: each write call takes the first one
	fail []Failure
	// Writes counts Set and Delete calls that reached the zone.
	Writes int
}

// Failure is a queued write failure: Err after applying After record groups
// (After 0: nothing applied).
type Failure struct {
	Err   error
	After int
}

// NewMemory holds the named zones, empty.
func NewMemory(zones ...string) *Memory {
	m := &Memory{zones: map[string][]*dnsv1.Record{}, minTTL: 60}
	for _, z := range zones {
		m.zones[kit.ZoneName(z)] = nil
	}
	return m
}

// Configure sets what the capabilities say (tests).
func (m *Memory) Configure(minTTL uint32, apexAlias string, proxied bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.minTTL, m.apexAlias, m.proxied = minTTL, apexAlias, proxied
}

// Down makes every call fail as unreachable until Down(false).
func (m *Memory) Down(down bool) {
	m.mu.Lock()
	m.down = down
	m.mu.Unlock()
}

// FailNext queues a failure for the next write call.
func (m *Memory) FailNext(f Failure) {
	m.mu.Lock()
	m.fail = append(m.fail, f)
	m.mu.Unlock()
}

// Put writes a record as someone outside Kild would (tests).
func (m *Memory) Put(zone string, r *dnsv1.Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := kit.ZoneName(zone)
	m.zones[z] = append(m.zones[z], clone(r))
}

// Remove deletes the records matching f as someone outside Kild would (tests).
func (m *Memory) Remove(zone string, f *dnsv1.Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	z := kit.ZoneName(zone)
	m.zones[z] = slices.DeleteFunc(m.zones[z], func(r *dnsv1.Record) bool { return kit.Matches(f, r) })
}

// Find lists the records at name and type (tests).
func (m *Memory) Find(zone, name, typ string) []*dnsv1.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*dnsv1.Record
	for _, r := range m.zones[kit.ZoneName(zone)] {
		if kit.KeyOf(r) == (kit.Key{Name: name, Type: typ}) {
			out = append(out, clone(r))
		}
	}
	return out
}

func clone(r *dnsv1.Record) *dnsv1.Record {
	return &dnsv1.Record{Name: r.Name, Type: r.Type, Data: r.Data, TtlSeconds: r.TtlSeconds, Proxied: r.Proxied}
}

func (m *Memory) Caps() *dnsv1.Capabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &dnsv1.Capabilities{Provider: "fake", RecordTypes: []string{"A", "AAAA", "CNAME", "TXT", "CAA", "ALIAS"}, ApexAliasType: m.apexAlias,
		Proxied: m.proxied, MinTtlSeconds: m.minTTL, MaxBatch: 100, ListZones: true, Permissions: "nothing: it is a fake"}
}

// enter waits the latency and checks reachability; it returns with m.mu held.
func (m *Memory) enter(ctx context.Context) error {
	m.mu.Lock()
	d := m.latency
	m.mu.Unlock()
	if d > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	m.mu.Lock()
	if m.down {
		m.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, errors.New("could not reach the fake DNS provider (it is set to unreachable): turn Unreachable off in its settings"))
	}
	return nil
}

func (m *Memory) zone(z string) ([]*dnsv1.Record, error) {
	recs, ok := m.zones[z]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the fake holds no zone %q: add it to its Zones setting", z))
	}
	return recs, nil
}

func (m *Memory) Zones(ctx context.Context) ([]*dnsv1.Zone, error) {
	if err := m.enter(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	out := make([]*dnsv1.Zone, 0, len(m.zones))
	for z := range m.zones {
		out = append(out, &dnsv1.Zone{Name: z, Id: "fake-" + z})
	}
	slices.SortFunc(out, func(a, b *dnsv1.Zone) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (m *Memory) Records(ctx context.Context, zone string) ([]*dnsv1.Record, error) {
	if err := m.enter(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	recs, err := m.zone(zone)
	if err != nil {
		return nil, err
	}
	out := make([]*dnsv1.Record, len(recs))
	for i, r := range recs {
		out[i] = clone(r)
	}
	return out, nil
}

func (m *Memory) takeFailure() *Failure {
	if len(m.fail) == 0 {
		return nil
	}
	f := m.fail[0]
	m.fail = m.fail[1:]
	return &f
}

func (m *Memory) Set(ctx context.Context, zone string, recs []*dnsv1.Record) error {
	if err := m.enter(ctx); err != nil {
		return err
	}
	defer m.mu.Unlock()
	have, err := m.zone(zone)
	if err != nil {
		return err
	}
	fail := m.takeFailure()
	keys, groups := kit.Group(recs)
	for i, k := range keys {
		if fail != nil && i >= fail.After {
			m.zones[zone] = have
			return fail.Err
		}
		have = slices.DeleteFunc(have, func(r *dnsv1.Record) bool { return kit.KeyOf(r) == k })
		for _, r := range groups[k] {
			have = append(have, clone(r))
		}
		m.Writes++
	}
	m.zones[zone] = have
	if fail != nil {
		return fail.Err
	}
	return nil
}

func (m *Memory) Delete(ctx context.Context, zone string, recs []*dnsv1.Record) ([]*dnsv1.Record, error) {
	if err := m.enter(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Unlock()
	have, err := m.zone(zone)
	if err != nil {
		return nil, err
	}
	if fail := m.takeFailure(); fail != nil && fail.After == 0 {
		return nil, fail.Err
	}
	var deleted []*dnsv1.Record
	have = slices.DeleteFunc(have, func(r *dnsv1.Record) bool {
		for _, f := range recs {
			if kit.Matches(f, r) {
				deleted = append(deleted, clone(r))
				return true
			}
		}
		return false
	})
	m.zones[zone] = have
	m.Writes++
	return deleted, nil
}
