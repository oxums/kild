package split

import (
	"strings"
	"testing"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

func canary(permille uint32, sticky bool) *ingressv1.Split {
	s := &ingressv1.Split{Groups: []*ingressv1.SplitGroup{{DeploymentId: "dep_old", Permille: 1000 - permille}, {DeploymentId: "dep_new", Permille: permille}},
		Header: &ingressv1.SplitHeader{Name: "X-Kild-Preview", Value: "s3cr3t-tester", DeploymentId: "dep_new"}}
	if sticky {
		s.Sticky = &ingressv1.SplitSticky{Cookie: "kild_release", MaxAgeS: 3600}
	}
	return s
}

func all(string) bool { return true }

func TestPickDistribution(t *testing.T) {
	s := canary(250, false)
	n := 0
	for roll := range 1000 {
		if Pick(s, all, "", "", roll).Group == "dep_new" {
			n++
		}
	}
	if n != 250 {
		t.Fatalf("%d of 1000 rolls to the canary, want exactly 250", n)
	}
	if c := Pick(s, func(d string) bool { return d == "dep_old" }, "", "", 999); c.Group != "dep_old" {
		t.Errorf("canary without live endpoints: %+v, want the old version", c)
	}
	if c := Pick(s, func(string) bool { return false }, "", "", 1); c.Group != "" {
		t.Errorf("nothing live: %+v, want no group", c)
	}
}

// TestStickyUnknownGroup: a cookie naming a deployment the split does not
// hold (an old release, a forged value) or a group at 0 is ignored, a group
// is drawn and the cookie is set again.
func TestStickyUnknownGroup(t *testing.T) {
	s := canary(100, true)
	for _, cookie := range []string{"dep_gone", "<script>", strings.Repeat("x", 500)} {
		c := Pick(s, all, "", cookie, 0)
		if c.Group == "" || c.Group == cookie || !c.SetCookie {
			t.Errorf("cookie %.20q: %+v, want a drawn group and the cookie set again", cookie, c)
		}
	}
	if c := Pick(s, all, "", "dep_new", 999); c.Group != "dep_new" || c.SetCookie {
		t.Errorf("a valid cookie: %+v, want kept without setting it again", c)
	}
	s0 := canary(0, true) // aborted: the canary's cookie no longer holds
	if c := Pick(s0, all, "", "dep_new", 0); c.Group != "dep_old" || !c.SetCookie {
		t.Errorf("cookie for a group at 0: %+v, want the old version, cookie set again", c)
	}
	if c := Pick(s, func(d string) bool { return d != "dep_new" }, "", "dep_new", 0); c.Group != "dep_old" {
		t.Errorf("cookie for a group with no live endpoint: %+v", c)
	}
	ck := Cookie(s, "dep_new", "api/")
	if ck.Name != "kild_release" || ck.Path != "/api" || !ck.HttpOnly || ck.MaxAge != 3600 {
		t.Errorf("cookie %+v", ck)
	}
}

// TestHeaderOverride: the tester header reaches the new version at any
// share, 0 included (a blue-green preview); a wrong value is ignored.
func TestHeaderOverride(t *testing.T) {
	for _, p := range []uint32{0, 10, 1000} {
		if c := Pick(canary(p, true), all, "s3cr3t-tester", "dep_old", 0); c.Group != "dep_new" || c.SetCookie {
			t.Errorf("at %d permille: %+v, want the new version and no cookie change", p, c)
		}
	}
	if c := Pick(canary(0, false), all, "wrong", "", 0); c.Group != "dep_old" {
		t.Errorf("a wrong header value: %+v", c)
	}
	if c := Pick(canary(0, false), func(d string) bool { return d == "dep_old" }, "s3cr3t-tester", "", 0); c.Group != "dep_old" {
		t.Errorf("header to a group with no live endpoint: %+v, want the old version", c)
	}
}

func TestValidate(t *testing.T) {
	if p := Validate(canary(250, true)); len(p) != 0 {
		t.Fatalf("a valid split: %v", p)
	}
	for _, c := range []struct {
		mut  func(*ingressv1.Split)
		path string
	}{
		{func(s *ingressv1.Split) { s.Groups[0].Permille = 10 }, "/split/groups"},
		{func(s *ingressv1.Split) { s.Groups[1].DeploymentId = "dep_old" }, "/split/groups/1/deploymentId"},
		{func(s *ingressv1.Split) { s.Groups[1].DeploymentId = "a b" }, "/split/groups/1/deploymentId"},
		{func(s *ingressv1.Split) { s.Sticky.Cookie = "a;b" }, "/split/sticky/cookie"},
		{func(s *ingressv1.Split) { s.Sticky.MaxAgeS = MaxCookieAge + 1 }, "/split/sticky/maxAgeS"},
		{func(s *ingressv1.Split) { s.Header.Value = "has space" }, "/split/header/value"},
		{func(s *ingressv1.Split) { s.Header.DeploymentId = "dep_x" }, "/split/header/deploymentId"},
		{func(s *ingressv1.Split) { s.Groups = nil }, "/split/groups"},
	} {
		s := canary(250, true)
		c.mut(s)
		found := false
		for _, p := range Validate(s) {
			found = found || p.Path == c.path
		}
		if !found {
			t.Errorf("want a problem at %s, got %v", c.path, Validate(s))
		}
	}
}

func TestGroups(t *testing.T) {
	act, drn := ingressv1.EndpointState_ENDPOINT_STATE_ACTIVE, ingressv1.EndpointState_ENDPOINT_STATE_DRAINING
	g := Groups(canary(100, false), []*ingressv1.Endpoint{
		{DeploymentId: "dep_old", State: act, Address: "a"}, {DeploymentId: "dep_old", State: drn, Address: "b"},
		{DeploymentId: "dep_new", State: drn, Address: "c"}, {DeploymentId: "dep_other", State: act, Address: "d"},
	})
	if len(g["dep_old"]) != 1 || g["dep_old"][0].Address != "a" || len(g["dep_new"]) != 1 || g["dep_new"][0].Address != "c" || g["dep_other"] != nil {
		t.Fatalf("groups %v", g)
	}
}
