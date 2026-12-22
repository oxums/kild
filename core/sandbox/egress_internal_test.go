package sandbox

import (
	"slices"
	"testing"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
)

// A sandbox's own allow-list and its project's: only what both allow is reachable.
func TestNarrow(t *testing.T) {
	path := &networkv1.EgressPath{Id: "exit"}
	open := &networkv1.EgressPolicy{Path: path}
	project := func(domains []string, cidrs ...string) *networkv1.EgressPolicy {
		return &networkv1.EgressPolicy{Allowlist: true, AllowDomains: domains, AllowCidrs: cidrs}
	}
	for name, c := range map[string]struct {
		p              *networkv1.EgressPolicy
		own            []string
		domains, cidrs []string
	}{
		"an open project":        {open, []string{"github.com", "192.0.2.0/24"}, []string{"github.com"}, []string{"192.0.2.0/24"}},
		"no policy":              {nil, []string{"github.com"}, []string{"github.com"}, nil},
		"the project is wider":   {project([]string{"*.github.com"}), []string{"api.github.com", "npmjs.org"}, []string{"api.github.com"}, nil},
		"the project is tighter": {project([]string{"api.github.com", "stripe.com"}), []string{"*.github.com"}, []string{"api.github.com"}, nil},
		"ranges":                 {project(nil, "192.0.2.7"), []string{"192.0.2.0/24"}, nil, []string{"192.0.2.7/32"}},
		"nothing in common":      {project([]string{"stripe.com"}), []string{"github.com"}, nil, nil},
		"an empty own list":      {open, []string{}, nil, nil},
	} {
		got, err := narrow(c.p, c.own)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !got.Allowlist || !slices.Equal(got.AllowDomains, c.domains) || !slices.Equal(got.AllowCidrs, c.cidrs) {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got, _ := narrow(open, []string{"github.com"}); got.GetPath().GetId() != "exit" {
		t.Error("the project's way out is lost")
	}
}
