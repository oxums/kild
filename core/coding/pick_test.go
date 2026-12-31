package coding

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

func TestSplitRepo(t *testing.T) {
	for in, want := range map[string][2]string{
		"acme/web":                     {"", "acme/web"},
		" acme/web.git ":               {"", "acme/web"},
		"group/sub/lib":                {"", "group/sub/lib"},
		"github.com/acme/web":          {"github.com", "acme/web"},
		"https://GitHub.com/acme/web/": {"github.com", "acme/web"},
		"https://user:secret@github.com/acme/web.git":     {"github.com", "acme/web"},
		"https://github.com/acme/web/tree/main/src?x=1#L": {"github.com", "acme/web/tree/main/src"},
		"https://github.com/acme/web/pull/7":              {"github.com", "acme/web/pull/7"},
		"https://gitlab.com/group/sub/src":                {"gitlab.com", "group/sub/src"},
		"https://gitlab.com/group/sub/lib/-/tree/main":    {"gitlab.com", "group/sub/lib"},
		"http://git.local:3000/acme/web/src/branch/main":  {"git.local", "acme/web/src/branch/main"},
		"git@github.com:acme/web.git":                     {"github.com", "acme/web"},
		"ssh://git@git.local:2222/acme/web.git":           {"git.local", "acme/web"},
	} {
		if h, p := splitRepo(in); h != want[0] || p != want[1] {
			t.Errorf("%q is %q on %q, want %q on %q", in, p, h, want[1], want[0])
		}
	}
}

// host is a source provider that knows its own repositories and refuses the addresses of others.
type host struct {
	sourcev1connect.SourceServiceClient
	name, repo string
}

func (h host) GetCapabilities(context.Context, *connect.Request[sourcev1.GetCapabilitiesRequest]) (*connect.Response[sourcev1.GetCapabilitiesResponse], error) {
	return connect.NewResponse(&sourcev1.GetCapabilitiesResponse{Capabilities: &sourcev1.Capabilities{ProposeChanges: true}}), nil
}

func (h host) Validate(_ context.Context, r *connect.Request[sourcev1.ValidateRequest]) (*connect.Response[sourcev1.ValidateResponse], error) {
	code := ""
	if on, path := splitRepo(r.Msg.Repository); on != "" && on != h.name {
		code = "format"
	} else if path != h.repo {
		code = "not_found"
	}
	d := &componentv1.Diagnostics{}
	if code != "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Code: code, Message: h.name + " says " + code})
	}
	return connect.NewResponse(&sourcev1.ValidateResponse{Diagnostics: d}), nil
}

type hosts map[string]host

func (h hosts) Source(id string) (sourcev1connect.SourceServiceClient, error) {
	if h[id].name == "" {
		return nil, errors.New("not serving")
	}
	return h[id], nil
}

func (h hosts) Instances(context.Context, string) (out []*domain.ComponentInstance, _ error) {
	for _, id := range slices.Sorted(maps.Keys(h)) {
		out = append(out, &domain.ComponentInstance{ID: id, Enabled: true, IsDefault: id == "hub"})
	}
	return out, nil
}

func TestPick(t *testing.T) {
	all := hosts{"hub": {name: "github.com", repo: "acme/web"}, "lab": {name: "gitlab.com", repo: "group/sub/lib"}}
	stopped := maps.Clone(all)
	stopped["lab"] = host{}
	anyone := func(string) error { return nil }
	notHub := func(id string) error {
		if id == "hub" {
			return errors.New("not shared")
		}
		return nil
	}
	for _, c := range []struct {
		on             hosts
		may            func(string) error
		from, in, want string
	}{
		{all, anyone, "", "acme/web", "hub acme/web"},
		{all, anyone, "", "group/sub/lib", "lab group/sub/lib"},
		{all, anyone, "", "no/body", "hub no/body"}, // the default one says why when it clones
		{all, anyone, "", "https://gitlab.com/group/sub/lib/-/tree/x", "lab group/sub/lib"},
		{all, anyone, "", "https://gitlab.com/group/sub/lib", "lab group/sub/lib"},
		{all, anyone, "", "https://github.com/acme/web/pulls", "hub acme/web"},
		{all, anyone, "", "https://github.com/acme/web/tree/main/a%20b?x=1", "hub acme/web"},
		{all, anyone, "", "git@github.com:acme/web.git", "hub acme/web"},
		{all, anyone, "", "https://gitlab.com/no/body", "gitlab.com says not_found"},
		{all, anyone, "", "https://codeberg.org/acme/web", "Connect it in Settings"},
		{all, anyone, "", "web", "owner/name"},
		{all, anyone, "", "https://github.com/acme", "owner/name"},
		{all, anyone, "lab", "acme/web", "lab acme/web"},
		{all, anyone, "lab", "https://github.com/acme/web", "opens pull requests on github.com"},
		{all, notHub, "", "acme/web", "lab acme/web"},                   // never says that the other one has it
		{all, notHub, "", "https://github.com/acme/web", "not shared"},  // the same for one that is there
		{all, notHub, "", "https://github.com/acme/none", "not shared"}, // and one that is not
		{all, notHub, "hub", "acme/web", "not shared"},
		{stopped, anyone, "", "https://gitlab.com/group/sub/lib", "lab does not run. Start it"},
		{stopped, anyone, "lab", "https://gitlab.com/group/sub/lib", "lab is not running"},
	} {
		s := &Service{Config: config.NewResolver(nil, nil), Sources: c.on}
		id, repo, err := s.Pick(t.Context(), Env{}, c.from, c.in, c.may)
		got := id + " " + repo
		if err != nil {
			got = err.Error()
		}
		if got != c.want && (err == nil || !strings.Contains(got, c.want)) {
			t.Errorf("%q from %q: %s, want %s", c.in, c.from, got, c.want)
		}
	}
}
