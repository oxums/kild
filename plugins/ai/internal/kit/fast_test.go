package kit

import (
	"errors"
	"strings"
	"testing"
)

// TryFast never makes a request fail that would have passed at standard speed,
// asks a model without a fast tier once only, and does not repeat what cannot
// pass either way.
func TestTryFast(t *testing.T) {
	refuse := func(status int) error { return &Error{Status: status, Msg: "no"} }
	for name, tc := range map[string]struct {
		fast, standard error
		want           string // the tiers asked, over two requests
		fails          bool
	}{
		"answered fast":           {nil, nil, "f f", false},
		"no fast tier":            {refuse(400), nil, "fs s", false},
		"no access":               {refuse(403), nil, "fs s", false},
		"over the fast limit":     {refuse(429), nil, "fs fs", false},
		"overloaded":              {refuse(529), nil, "fs fs", false},
		"the request is wrong":    {refuse(400), refuse(400), "fs fs", true},
		"wrong key":               {refuse(401), nil, "f f", true},
		"unreachable, or stopped": {&Error{Msg: "refused"}, nil, "f f", true},
		"not the provider's":      {errors.New("x"), nil, "f f", true},
	} {
		t.Run(name, func(t *testing.T) {
			var f Fast
			var asked []string
			for range 2 {
				tiers := ""
				_, err := TryFast(&f, true, "https://api", "key", "m", func(fast bool) (int, error) {
					if fast {
						tiers += "f"
						return 0, tc.fast
					}
					tiers += "s"
					return 0, tc.standard
				})
				if (err != nil) != tc.fails {
					t.Fatalf("err %v", err)
				}
				asked = append(asked, tiers)
			}
			if got := strings.Join(asked, " "); got != tc.want {
				t.Fatalf("asked %q, want %q", got, tc.want)
			}
		})
	}
	var f Fast
	ask := func(fast bool) (bool, error) {
		if fast {
			return true, refuse(400)
		}
		return false, nil
	}
	_, _ = TryFast(&f, true, "https://api", "key", "a", ask)
	for _, other := range [][3]string{{"https://api", "key", "b"}, {"https://api", "mine", "a"}, {"https://gateway", "key", "a"}} {
		tried := false
		_, _ = TryFast(&f, true, other[0], other[1], other[2], func(fast bool) (bool, error) { tried = tried || fast; return ask(fast) })
		if !tried {
			t.Errorf("%v was taken for the refused one", other)
		}
	}
}
