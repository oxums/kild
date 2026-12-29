package deploy

import (
	"testing"

	"github.com/lu2000luk/kild/core/domain"
)

// TestStopSignal: only a database that is not in a group stops the way its image says.
func TestStopSignal(t *testing.T) {
	for _, c := range []struct {
		r    domain.Resource
		want string
	}{
		{domain.Resource{Kind: domain.KindDatabase}, ""},
		{domain.Resource{Kind: domain.KindDatabase, HA: &domain.HAPart{}}, "SIGTERM"},
		{domain.Resource{Kind: domain.KindService}, "SIGTERM"},
	} {
		if got := stopSignal(&c.r); got != c.want {
			t.Errorf("%s, in a group %v: %q, want %q", c.r.Kind, c.r.HA != nil, got, c.want)
		}
	}
}
