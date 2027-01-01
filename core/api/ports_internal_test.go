package api

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/templates"
)

// tunnelComps has one n/cf, whose wildcard is *.example.com.
type tunnelComps struct{ deploy.Components }

func (tunnelComps) Instances(context.Context, string) ([]*domain.ComponentInstance, error) {
	return []*domain.ComponentInstance{{ID: "cf1", Component: "n/cf", Name: "Cloudflare", Enabled: true, Config: json.RawMessage(`{"wildcard":"*.example.com"}`)}}, nil
}

// A template's TCP port gets a name of the router, not of the tunnel new names go
// through, and the plan says it when that name leads into a tunnel all the same.
func TestPlanPortHosts(t *testing.T) {
	cfg := config.NewResolver(config.NewMemStore(), nil)
	st, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "k.db"), Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	dns := map[string]string{"tcp.example.com": "104.21.3.4", "udp.example.com": "104.21.3.4", "game.example.com": "104.21.3.4", "tcp.direct.example.org": "203.0.113.7", "own.example.com": "203.0.113.7", "orange.example.org": "104.21.3.4"}
	asked := map[string]int{}
	s := &Server{cfg: cfg, deploy: deploy.New(deploy.Options{Store: st, Config: cfg, Components: tunnelComps{}, LookupHost: func(_ context.Context, h string) ([]string, error) {
		if asked[h]++; dns[h] == "" {
			return nil, errors.New("i/o timeout")
		}
		return []string{dns[h]}, nil
	}})}
	chain := config.Chain{{Scope: config.ScopeInstance}}
	set := func(key string, v any) {
		if err := cfg.Set(chain[0], key, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	set("net.publish.via", "cf1")
	for _, c := range []struct {
		name, base, tcpHost, kind, host string
		note                            []string // in the plan's note; none: no note
	}{
		{"the router has a base of its own", "direct.example.org", "", "tcp", "tcp.direct.example.org", nil},
		{"the router's base is the tunnel's too", "example.com", "", "tcp", "tcp.example.com", []string{"tcp.example.com", "Cloudflare (n/cf)", "websites only", "Make an HTTP address", "ui.forms.domains.tcp_host"}},
		{"udp", "example.com", "", "udp", "udp.example.com", []string{"UDP port", "ui.forms.domains.tcp_host"}},
		{"a host for all ports", "example.com", "203.0.113.7", "tcp", "203.0.113.7", nil},
		{"a host for all ports in the tunnel", "direct.example.org", "game.example.com", "tcp", "game.example.com", []string{"game.example.com"}},
		{"a record of its own beside the tunnel's wildcard", "example.com", "own.example.com", "tcp", "own.example.com", nil},
		{"proxied without a tunnel of Kild's", "example.com", "orange.example.org", "tcp", "orange.example.org", []string{"Cloudflare's proxy", "websites only"}},
		{"DNS does not answer: the tunnel's wildcard counts", "example.com", "new.example.com", "tcp", "new.example.com", []string{"Cloudflare (n/cf)"}},
		{"only names of browsers", "kild.localhost", "", "tcp", "tcp.kild.localhost", nil},
		{"no base", "", "", "tcp", "", nil},
	} {
		set("ui.forms.domains.base", c.base)
		set("ui.forms.domains.tcp_host", c.tcpHost)
		p := &templates.Plan{Resources: []templates.Resource{{Name: "Game", Domains: []templates.PlanDomain{{Kind: "http", Port: 80}, {Kind: c.kind, Port: 25565}, {Kind: c.kind, Port: 25575}}}}}
		if err := s.planDomains(p, chain); err != nil {
			t.Fatal(err)
		}
		d := p.Resources[0].Domains
		if d[1].Host != c.host || (d[1].Pending != "") != (c.host == "") || !strings.HasSuffix(d[0].Host, ".example.com") {
			t.Errorf("%s: %+v", c.name, d)
		}
		if len(p.Notes) != min(len(c.note), 1) {
			t.Errorf("%s: notes %q", c.name, p.Notes)
			continue
		}
		for _, x := range c.note {
			if !strings.Contains(p.Notes[0], x) {
				t.Errorf("%s: no %q in %q", c.name, x, p.Notes[0])
			}
		}
		if c.kind == "udp" && strings.Contains(p.Notes[0], "HTTP address") {
			t.Errorf("a UDP port has no HTTP address: %q", p.Notes[0])
		}
	}
	if asked["new.example.com"] != 1 {
		t.Errorf("one plan looked a name up %d times", asked["new.example.com"])
	}
}

func probesFor(t *testing.T, settings map[string]any) *portProbes {
	t.Helper()
	cfg := config.NewResolver(config.NewMemStore(), nil)
	for k, v := range settings {
		if err := cfg.Set(config.Ref{Scope: config.ScopeInstance}, k, v, "test"); err != nil {
			t.Fatal(k, err)
		}
	}
	return newPortProbes(&Server{cfg: cfg})
}

// Nobody takes the checks away from the others: a person has one request at a time, which goes on when
// they leave, and a check that finds no room gives up without a word about the port.
func TestChecksInTurn(t *testing.T) {
	x := probesFor(t, map[string]any{"net.ports.via.check_at_once": 1, "net.ports.via.probe_open": 1000})
	began := make(chan string, 3)
	start := func(ctx context.Context, who, what string, until chan struct{}) chan error {
		ended := make(chan error, 1)
		go func() {
			got, err := inTurn(ctx, x, who, func() string {
				began <- what
				<-until
				return what
			})
			if err == nil && got != what {
				err = errors.New("the answer is " + got)
			}
			ended <- err
		}()
		return ended
	}
	first, others := make(chan struct{}), make(chan struct{})
	close(others)
	ctx, leave := context.WithCancel(t.Context())
	left := start(ctx, "ada", "ada's first", first)
	if got := <-began; got != "ada's first" {
		t.Fatal(got)
	}
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Errorf("she left: %v", err)
	}
	second := start(t.Context(), "ada", "ada's second", others)
	if err := <-start(t.Context(), "bob", "bob's", others); err != nil {
		t.Error(err)
	}
	if got := <-began; got != "bob's" {
		t.Errorf("%s began while her first one goes on", got)
	}
	select {
	case err := <-second:
		t.Errorf("her second one did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(first)
	if err := <-second; err != nil {
		t.Error(err)
	}

	x.room("berlin") <- struct{}{}
	k := probeKey{"berlin", "tcp", 25565}
	if v := x.try(k); v.state != portNotChecked || !strings.Contains(v.why, "did not begin") {
		t.Errorf("no room: %+v", v)
	}
	if _, ok := x.known(k, time.Hour); ok {
		t.Error("a check that did not begin is remembered as one")
	}
}
