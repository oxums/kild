package api_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

type listView struct {
	ID, Name string
	Revision int
	Default  bool
	Uses     []struct{ Kind, Name string }
	Hidden   int
}

type listsView struct {
	Set   bool
	Items []listView
}

func (v listsView) list(t *testing.T, id string) listView {
	t.Helper()
	i := slices.IndexFunc(v.Items, func(l listView) bool { return l.ID == id })
	if i < 0 {
		t.Fatalf("no list %s in %+v", id, v.Items)
	}
	return v.Items[i]
}

// lists reads the build lists that count somewhere.
func (c *client) lists(query string) (v listsView) {
	c.h.t.Helper()
	c.ok("GET", "/v1/build-lists?uses=true&"+query, nil, &v)
	return v
}

func (c *client) makeList(scope, scopeID, name string) (l listView) {
	c.h.t.Helper()
	c.ok("POST", "/v1/build-lists", map[string]any{"scope": scope, "scopeId": scopeID, "name": name, "pool": []string{"server"}}, &l)
	return l
}

func (c *client) useList(scope, id, list string) {
	c.h.t.Helper()
	c.ok("PUT", "/v1/config/"+scope+"/build.list?id="+id, map[string]any{"value": list}, nil)
}

// mayNot expects that the caller is told no more than that they may not.
func (c *client) mayNot(method, path string, body any) {
	c.h.t.Helper()
	var p problem
	if res := c.do(method, path, body, &p); res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusNotFound || strings.Contains(p.Title+p.Detail, "Secret") {
		c.h.t.Errorf("%s %s: %d %+v", method, path, res.StatusCode, p)
	}
}

// What the people of one workspace see, use, change, try out and delete of the lists of another.
func TestBuildListsOfTwoWorkspaces(t *testing.T) {
	h := buildHarness(t)
	owner := h.setupOwner()
	anna, ben := h.user(owner, "anna@example.com", "user"), h.user(owner, "ben@example.com", "user")
	shop, blog, app := anna.project("shop"), ben.project("blog"), ben.built("app")
	ben.ok("POST", app.env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	annas, bens := shop.Project.WorkspaceID, blog.Project.WorkspaceID
	if annas == bens {
		t.Fatal("they share a workspace")
	}
	const name = `Secret "A & B"`
	l := anna.makeList("workspace", annas, name)
	path := "/v1/build-lists/" + l.ID

	if got := ben.lists("workspaceId=" + bens); slices.ContainsFunc(got.Items, func(o listView) bool { return o.ID == l.ID }) {
		t.Errorf("the other workspace sees %+v", got.Items)
	}
	draft := map[string]any{"name": name, "pool": []string{"server"}, "scope": "workspace", "scopeId": annas}
	for _, q := range []string{"workspaceId=" + annas, "projectId=" + shop.Project.ID, "environmentId=" + shop.Environment.ID} {
		ben.mayNot("GET", "/v1/build-lists?uses=true&"+q, nil)
	}
	ben.mayNot("PUT", path+"?revision=1", draft)
	ben.mayNot("DELETE", path+"?confirm=true", nil)
	ben.mayNot("POST", "/v1/build-lists", draft)
	ben.mayNot("POST", "/v1/build-lists", map[string]any{"name": "For all", "everyMachine": true})
	ben.mayNot("PUT", "/v1/build-lists/default?revision=0", map[string]any{"name": "Default", "everyMachine": true})
	ben.mayNot("DELETE", "/v1/build-lists/default?confirm=true", nil)
	ben.mayNot("POST", "/v1/build-lists/preview", map[string]any{"list": draft, "workspaceId": annas})
	ben.mayNot("POST", "/v1/build-lists/preview", map[string]any{"list": draft, "workspaceId": bens, "id": l.ID})
	ben.mayNot("POST", "/v1/build-lists/preview", map[string]any{"list": draft, "serviceId": app.id, "id": l.ID})
	// Whether it has a list of this name is nothing the answer may depend on.
	ben.ok("POST", "/v1/build-lists/preview", map[string]any{"list": draft, "serviceId": app.id}, nil)

	where := func(ref string) (out struct{ ListID, SetBy string }) {
		ben.ok("POST", app.env+"/changeset/changes", map[string]any{"op": "update", "resourceId": app.id, "patch": map[string]any{"config": map[string]any{"buildList": ref}}}, nil)
		ben.ok("GET", "/v1/services/"+app.id+"/build-machine", nil, &out)
		return out
	}
	own := ben.makeList("workspace", bens, "Ours")
	if got := where("ours"); got.ListID != own.ID || got.SetBy != "service" {
		t.Errorf("a service with a list of its workspace builds by %+v", got)
	}
	for _, ref := range []string{l.ID, name} {
		ben.fails(http.StatusUnprocessableEntity, "unknown_build_list", "PUT", "/v1/config/workspace/build.list?id="+bens, map[string]any{"value": ref})
		if got := where(ref); got.ListID != "default" || got.SetBy == "service" {
			t.Errorf("a service that names %s builds by %+v", ref, got)
		}
	}

	// A viewer of the workspace sees its lists and changes none.
	owner.ok("PUT", "/v1/workspaces/"+annas+"/members/"+memberID(t, owner, "ben@example.com"), map[string]any{"role": "viewer"}, nil)
	ben.lists("workspaceId="+annas).list(t, l.ID)
	ben.mayNot("PUT", path+"?revision=1", map[string]any{"name": "Mine", "everyMachine": true})
	ben.mayNot("DELETE", path+"?confirm=true", nil)
	if now := anna.lists("workspaceId="+annas).list(t, l.ID); now.Revision != 1 || now.Name != name {
		t.Errorf("it is now %+v", now)
	}

	// Who uses a list of the whole instance: others learn how many, and no names.
	all := owner.makeList("instance", "", "For everybody")
	anna.useList("project", shop.Project.ID, all.ID)
	eve := h.user(owner, "eve@example.com", "user")
	evil := eve.project("games")
	if got := eve.lists("projectId="+evil.Project.ID).list(t, all.ID); len(got.Uses) != 0 || got.Hidden != 1 {
		t.Errorf("somebody else sees %+v", got)
	}
	if got := anna.lists("projectId="+shop.Project.ID).list(t, all.ID); len(got.Uses) != 1 || got.Hidden != 0 || !got.Default {
		t.Errorf("she sees %+v", got)
	}
}

// A token sees no more lists than what it is for, and an administrator's as much as they do.
func TestBuildListsWithATokenOnly(t *testing.T) {
	h := nodeHarness(t)
	owner := h.setupOwner()
	shop, blog := owner.project("shop"), owner.project("blog")
	l := owner.makeList("instance", "", "Secret")
	owner.useList("project", blog.Project.ID, l.ID)
	token := func(body map[string]any) *client {
		var tok struct{ Secret string }
		body["name"], body["expiresAt"] = "ci", time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		owner.ok("POST", "/v1/me/tokens", body, &tok)
		return h.bearer(tok.Secret)
	}
	ci := token(map[string]any{"type": "prj", "environmentId": shop.Environment.ID})
	for _, q := range []string{"", "environmentId=" + blog.Environment.ID, "projectId=" + blog.Project.ID, "workspaceId=" + blog.Project.WorkspaceID} {
		ci.mayNot("GET", "/v1/build-lists?uses=true&"+q, nil)
	}
	ci.mayNot("POST", "/v1/build-lists/preview", map[string]any{"list": map[string]any{"name": "x", "everyMachine": true}})
	ci.mayNot("PUT", "/v1/build-lists/"+l.ID+"?revision=1", map[string]any{"name": "x", "everyMachine": true})
	if got := ci.lists("environmentId="+shop.Environment.ID).list(t, l.ID); len(got.Uses) != 0 || got.Hidden != 1 {
		t.Errorf("it may pick a list for its environment, and sees %+v", got)
	}
	token(map[string]any{"type": "pat", "scopes": []string{"deploy"}}).mayNot("GET", "/v1/build-lists", nil)
	if got := token(map[string]any{"type": "pat", "scopes": []string{"read"}}).lists("").list(t, l.ID); len(got.Uses) != 1 || got.Hidden != 0 {
		t.Errorf("the command line of an administrator sees %+v", got)
	}
}

// keeps is a database that deletes no record while it is stuck.
type keeps struct {
	*sqlite.Store
	stuck atomic.Bool
}

type keepsTx struct{ auditedTx }

type auditedTx interface {
	store.Tx
	audit.Store
}

func (keepsTx) DeleteRecord(context.Context, string, string) error {
	return errors.New("the disk is full")
}

func (k *keeps) Tx(ctx context.Context, f func(store.Tx) error) error {
	return k.Store.Tx(ctx, func(tx store.Tx) error {
		if k.stuck.Load() {
			tx = keepsTx{tx.(auditedTx)}
		}
		return f(tx)
	})
}

// A list goes, and what named it is as if it never had: nothing else is touched, not
// what names another list with the same name. What failed halfway can be repeated.
func TestDeleteBuildList(t *testing.T) {
	db := &keeps{}
	h := nodeHarness(t, func(o *api.Options) { db.Store = o.Store.(*sqlite.Store); o.Store = db })
	owner := h.setupOwner()
	anna := h.user(owner, "anna@example.com", "user")
	shop := anna.project("shop")
	ws := shop.Project.WorkspaceID
	const name = `Fast "A & B"`
	all, own := owner.makeList("instance", "", name), anna.makeList("workspace", ws, name)
	owner.useList("instance", "", name)
	anna.useList("workspace", ws, name)
	anna.useList("project", shop.Project.ID, name)
	anna.useList("environment", shop.Environment.ID, own.ID)
	path := "/v1/build-lists/" + own.ID
	if q := anna.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", path, nil); !strings.Contains(q.Detail, "shop") || strings.Contains(q.Detail, "more") {
		t.Errorf("it asks %q", q.Detail)
	}

	db.stuck.Store(true)
	if res := anna.do("DELETE", path+"?confirm=true", nil, nil); res.StatusCode < 500 {
		t.Fatal(res.Status)
	}
	db.stuck.Store(false)
	anna.lists("workspaceId="+ws).list(t, own.ID)
	anna.ok("DELETE", path+"?confirm=true", nil, nil)
	anna.fails(http.StatusNotFound, "", "DELETE", path+"?confirm=true", nil)

	for _, q := range []string{"workspaceId=" + ws, "projectId=" + shop.Project.ID, "environmentId=" + shop.Environment.ID} {
		if got := anna.lists(q); got.Set || !got.list(t, all.ID).Default || len(got.Items) != 2 {
			t.Errorf("%s: %+v", q, got)
		}
	}
	if got := owner.lists(""); !got.Set {
		t.Error("the instance lost its choice to somebody who only has a workspace")
	}
	if n := len(owner.audited("action=setting.reset&limit=10")); n != 3 {
		t.Errorf("%d settings were written down as reset", n)
	}

	// The list Default cannot go. What was changed in it does.
	var d listView
	owner.ok("PUT", "/v1/build-lists/default?revision=0", map[string]any{"name": "Default", "pool": []string{"server"}}, &d)
	owner.fails(http.StatusConflict, "list_changed", "PUT", "/v1/build-lists/default?revision=0", map[string]any{"name": "Default", "everyMachine": true})
	owner.ok("DELETE", "/v1/build-lists/default?confirm=true", nil, nil)
	owner.fails(http.StatusConflict, "list_changed", "PUT", "/v1/build-lists/default?revision="+strconv.Itoa(d.Revision), map[string]any{"name": "Default", "everyMachine": true})
	if got := owner.lists("").list(t, "default"); got.Revision != 0 {
		t.Errorf("%+v", got)
	}
}
