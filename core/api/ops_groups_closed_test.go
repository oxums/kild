package api_test

import (
	"slices"
	"sync"
	"testing"
)

type closedGroup struct {
	ID, Title string
	Folded    bool
	Members   []string
}

// closedShop is a project with Api where the group is going to be and Web away from it, and a second
// environment whose copies lie at the same places and are only staged.
func closedShop(t *testing.T) (h *harness, owner *client, prod, staging string) {
	t.Helper()
	h = newHarness(t)
	h.fakes()
	owner = h.setupOwner()
	prod = owner.project("shop").Environment.ID
	api, _ := owner.stageService(prod, "Api")
	web, _ := owner.stageService(prod, "Web")
	owner.ok("PUT", "/v1/environments/"+prod+"/positions", map[string]any{"positions": map[string]any{api: map[string]any{"x": 100, "y": 100}, web: map[string]any{"x": 2000, "y": 100}}}, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var dup dupResult
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "staging"}, &dup)
	return h, owner, prod, dup.Environment.ID
}

func (c *client) group(env, id string) closedGroup {
	c.h.t.Helper()
	var l struct{ Items []closedGroup }
	c.ok("GET", "/v1/environments/"+env+"/groups", nil, &l)
	for _, g := range l.Items {
		if g.ID == id {
			return g
		}
	}
	c.h.t.Fatalf("no group %s in %+v", id, l.Items)
	return closedGroup{}
}

func holds(t *testing.T, when string, g closedGroup, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !g.Folded || !slices.Equal(g.Members, want) {
		t.Fatalf("%s: %+v, want it closed with %v", when, g, want)
	}
}

// A group is closed in every environment, and who closes it sees one: the cards of the others go in with it,
// stay in whatever is done from here, and leave when they are gone.
func TestClosedGroupHoldsEveryEnvironment(t *testing.T) {
	_, owner, prod, staging := closedShop(t)
	p, s := resourcesOf(owner, prod), resourcesOf(owner, staging)
	box := map[string]any{"x": 50, "y": 50, "w": 500, "h": 400}
	var g, other closedGroup
	owner.ok("POST", "/v1/environments/"+prod+"/groups", box, &g)
	at := func(env string) string { return "/v1/environments/" + env + "/groups/" + g.ID }

	owner.ok("PATCH", at(prod), map[string]any{"folded": true, "members": []string{p["Api"]}}, nil)
	holds(t, "closed in production", owner.group(staging, g.ID), p["Api"], s["Api"])

	// Put over the closed one, a second group has nothing in it: those cards are in the first.
	owner.ok("POST", "/v1/environments/"+prod+"/groups", box, &other)
	owner.ok("PATCH", "/v1/environments/"+prod+"/groups/"+other.ID, map[string]any{"folded": true, "members": []string{}}, nil)
	holds(t, "closed over a closed one", owner.group(prod, other.ID))

	// A card goes in from each side, by someone who does not know of the other's.
	owner.ok("PATCH", at(staging), map[string]any{"members": []string{s["Api"], s["Web"]}}, nil)
	owner.ok("PATCH", at(prod), map[string]any{"members": []string{p["Api"], p["Web"]}}, nil)
	holds(t, "one put in from each side", owner.group(prod, g.ID), p["Api"], p["Web"], s["Api"], s["Web"])
	owner.ok("PATCH", at(staging), map[string]any{"members": []string{s["Api"]}}, nil) // undone there
	holds(t, "taken out again", owner.group(prod, g.ID), p["Api"], p["Web"], s["Api"])

	// Copies lie where the hidden originals do, so they are in it too, and not for ever.
	var third, fourth dupResult
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "three", "mode": "apply"}, &third)
	c := resourcesOf(owner, third.Environment.ID)
	holds(t, "copied", owner.group(third.Environment.ID, g.ID), p["Api"], p["Web"], s["Api"], c["Api"], c["Web"])
	owner.ok("DELETE", "/v1/environments/"+third.Environment.ID+"?confirm=three", nil, nil)
	owner.ok("POST", "/v1/environments/"+prod+"/duplicate", map[string]any{"name": "four"}, &fourth)
	d := resourcesOf(owner, fourth.Environment.ID)
	holds(t, "copied after a copy was deleted", owner.group(prod, g.ID), p["Api"], p["Web"], s["Api"], d["Api"], d["Web"])

	owner.ok("PATCH", at(prod), map[string]any{"title": "Backend", "folded": false}, nil)
	if g := owner.group(prod, g.ID); g.Folded || len(g.Members) != 0 || g.Title != "Backend" {
		t.Fatalf("opened: %+v", g)
	}
}

// Two people close it at the same moment in two environments while a third renames it: nobody's cards are left out.
func TestGroupClosedByTwoAtOnce(t *testing.T) {
	_, owner, prod, staging := closedShop(t)
	p, s := resourcesOf(owner, prod), resourcesOf(owner, staging)
	for range 10 {
		var g closedGroup
		owner.ok("POST", "/v1/environments/"+prod+"/groups", map[string]any{"x": 5000, "y": 50, "w": 500, "h": 400}, &g) // away: only what is sent is in it
		var wg sync.WaitGroup
		for env, body := range map[string]map[string]any{
			prod:    {"folded": true, "members": []string{p["Api"]}},
			staging: {"folded": true, "members": []string{s["Api"]}},
		} {
			wg.Go(func() { owner.ok("PATCH", "/v1/environments/"+env+"/groups/"+g.ID, body, nil) })
		}
		wg.Go(func() {
			owner.ok("PATCH", "/v1/environments/"+prod+"/groups/"+g.ID, map[string]any{"title": "Backend"}, nil)
		})
		wg.Wait()
		got := owner.group(prod, g.ID)
		holds(t, "closed twice", got, p["Api"], s["Api"])
		if got.Title != "Backend" {
			t.Fatalf("the new name is lost: %+v", got)
		}
		owner.ok("DELETE", "/v1/environments/"+prod+"/groups/"+g.ID, nil, nil)
	}
}

// Closing hides cards for everybody: only who may edit the project can, and naming cards of another project
// neither reaches that project nor tells anything about it.
func TestClosingNeedsRights(t *testing.T) {
	h, owner, prod, _ := closedShop(t)
	secret := resourcesOf(owner, prod)["Api"]
	var g closedGroup
	owner.ok("POST", "/v1/environments/"+prod+"/groups", map[string]any{"x": 50, "y": 50, "w": 500, "h": 400}, &g)
	fold := map[string]any{"folded": true, "members": []string{secret}}

	eve := h.user(owner, "eve@example.com", "user")
	hers := eve.project("hers").Environment.ID
	for _, env := range []string{prod, hers} {
		if res := eve.do("PATCH", "/v1/environments/"+env+"/groups/"+g.ID, fold, nil); res.StatusCode != 404 && res.StatusCode != 403 {
			t.Fatalf("a stranger closed it through %s: %d", env, res.StatusCode)
		}
	}
	var own closedGroup
	eve.ok("POST", "/v1/environments/"+hers+"/groups", map[string]any{"x": 50, "y": 50, "w": 500, "h": 400, "folded": true, "members": []string{secret}}, &own)
	if len(own.Members) != 1 {
		t.Fatalf("her group lists more than she named: %+v", own)
	}

	vic := h.user(owner, "vic@example.com", "user")
	var me struct{ User struct{ ID string } }
	vic.ok("GET", "/v1/session", nil, &me)
	env, err := h.st.GetEnvironment(t.Context(), prod)
	if err != nil {
		t.Fatal(err)
	}
	owner.ok("PUT", "/v1/projects/"+env.ProjectID+"/members/"+me.User.ID, map[string]any{"role": "viewer"}, nil)
	vic.fails(403, "", "PATCH", "/v1/environments/"+prod+"/groups/"+g.ID, fold) // 403: the web keeps it closed for them alone
	if got := owner.group(prod, g.ID); got.Folded || len(got.Members) != 0 {
		t.Fatalf("closed by someone who may not: %+v", got)
	}
}
