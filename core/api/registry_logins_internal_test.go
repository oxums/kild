package api

import (
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/image"
)

// A cluster's login for Kild's own registry stays in its setting: without it no built image starts there.
func TestSplitOwn(t *testing.T) {
	hosts := func(raw string) []string {
		l, err := image.ParseDockerConfig(raw)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, v := range l {
			out = append(out, v.Host)
		}
		return out
	}
	const ghcr, own = `"ghcr.io":{"username":"a","password":"b"}`, `"https://Registry.example.com/v2/":{"username":"kild","password":"c"}`
	for _, c := range []struct {
		raw, own   string
		rest, kept []string
	}{
		{`{"auths":{` + ghcr + `,` + own + `}}`, "registry.example.com", []string{"ghcr.io"}, []string{"registry.example.com"}},
		{`{"auths":{` + own + `}}`, "registry.example.com:443", []string{}, []string{"registry.example.com"}},
		{`{"auths":{` + ghcr + `,` + own + `}}`, "", []string{"ghcr.io", "registry.example.com"}, []string{}},
		{`{"auths":{` + ghcr + `}}`, "registry.example.com", []string{"ghcr.io"}, []string{}},
	} {
		rest, kept, err := splitOwn(c.raw, c.own)
		if err != nil || !slices.Equal(hosts(rest), c.rest) || !slices.Equal(hosts(kept), c.kept) {
			t.Errorf("%s at %q: %q and %q, %v", c.raw, c.own, rest, kept, err)
		}
	}
}
