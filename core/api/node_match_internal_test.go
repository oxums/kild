package api

import (
	"fmt"
	"testing"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/nodematch"
	"github.com/oxums/kild/core/placement"
)

// lister is machines that count how often they are looked at: each time reads the server's own
// machine from a dozen files.
type lister struct {
	deploy.Machines
	looks int
}

func (l *lister) List() []placement.Node {
	l.looks++
	return []placement.Node{{ID: "nd_1", Name: "berlin"}, {ID: "nd_2", Name: "oslo"}}
}

// TestNeedsAreCheckedAtOnce: whoever may edit one environment sends this. A long list of needs does
// not make the server look at its machines once for each name in it, and too long a list is refused
// before anything is done with it.
func TestNeedsAreCheckedAtOnce(t *testing.T) {
	looks := func(entries int) (int, *Problem) {
		l := &lister{}
		s := &Server{cfg: config.NewResolver(nil, nil), fleet: &deploy.Fleet{Machines: l}}
		var n nodematch.Needs
		for range entries {
			n.Required = append(n.Required, nodematch.Need{Type: nodematch.TypeNode, Is: nodematch.Names{"nd_1", "nd_2"}})
		}
		p := s.needsProblem(n, nil, nil, "body")
		return l.looks, p
	}
	one, p := looks(1)
	if p != nil {
		t.Fatal(p)
	}
	if many, p := looks(30); p != nil || many > one {
		t.Errorf("%d looks at the machines for one need, and %d for thirty (%v)", one, many, p)
	}
	if many, p := looks(5000); p == nil || many > one {
		t.Errorf("%s: %d looks at the machines for a list that is refused", fmt.Sprint(p), many)
	}
}
