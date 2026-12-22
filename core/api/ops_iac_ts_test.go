package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/iac/ts"
)

func TestProjectFileTypes(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	h.client().fails(http.StatusUnauthorized, "", "GET", ts.TypesPath, nil)
	owner := h.setupOwner()
	shop, other := owner.project("shop"), owner.project("other")
	types := func(c *client, project string) (in ts.Input) {
		t.Helper()
		c.ok("GET", ts.TypesPath+"?format=json&project="+project, nil, &in)
		return in
	}

	in := types(owner, "")
	if in.Version == "" || len(in.Kinds) != len(domain.ResourceKinds) || len(in.Components) != 0 || len(in.Templates) == 0 {
		t.Fatalf("%q, %d kinds, %d components, %d templates", in.Version, len(in.Kinds), len(in.Components), len(in.Templates))
	}
	if strings.Contains(string(in.Kinds["service"]), `"x-`) {
		t.Error("the form's hints are in the schemas")
	}

	// A project lists what it may use; the network is not something a binding names.
	in = types(owner, shop.Project.ID)
	has := func(in ts.Input, component string) string {
		if i := slices.IndexFunc(in.Components, func(c ts.Component) bool { return c.Component == component }); i >= 0 {
			return in.Components[i].ID
		}
		return ""
	}
	docker := has(in, "c/fake")
	if docker == "" || has(in, "v/fake") == "" || has(in, "net/fake") != "" {
		t.Fatalf("%+v", in.Components)
	}
	if err := h.st.PutComponentGrant(context.Background(), &domain.ComponentGrant{InstanceID: docker, SubjectKind: domain.GrantProject, SubjectID: other.Project.ID}); err != nil {
		t.Fatal(err)
	}
	if has(types(owner, shop.Project.ID), "c/fake") != "" || has(types(owner, other.Project.ID), "c/fake") == "" {
		t.Error("a component limited to one project is listed by the grants")
	}

	// The file is what the CLI makes from the data; a stranger's project does not exist.
	res := owner.do("GET", ts.TypesPath+"?project="+shop.Project.ID, nil, nil)
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	head, ok := ts.ReadHeader(body)
	if !ok || head.Edited || head.Types != types(owner, shop.Project.ID).Hash() || head.Project != shop.Project.ID || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("%+v %v %q", head, ok, res.Header.Get("Content-Type"))
	}
	member := h.user(owner, "bob@example.com", "user")
	member.fails(http.StatusNotFound, "", "GET", ts.TypesPath+"?project="+shop.Project.ID, nil)
	member.fails(http.StatusUnprocessableEntity, "", "GET", ts.TypesPath+"?format=xml", nil)
	if a, b := types(member, "").Hash(), types(owner, "").Hash(); a != b {
		t.Error("two people get different types")
	}
	if raw, _ := json.Marshal(in); len(raw) > 1<<20 {
		t.Errorf("%d bytes", len(raw))
	}
}
