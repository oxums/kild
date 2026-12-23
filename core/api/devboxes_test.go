package api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/coding"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	cfake "github.com/lu2000luk/kild/plugins/container/fake"
)

type devboxView struct {
	ID, State, Message, SandboxID, OwnerID, Network string
}

// waitDevbox waits until a dev box leaves the states that are still moving.
func (c *client) waitDevbox(id string) devboxView {
	c.h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var v struct{ Devbox devboxView }
		c.ok("GET", "/v1/devboxes/"+id, nil, &v)
		switch v.Devbox.State {
		case "creating", "setting_up", "starting", "stopping":
		default:
			return v.Devbox
		}
		if time.Now().After(deadline) {
			c.h.t.Fatalf("dev box %s still %s", id, v.Devbox.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDevboxRoutes calls every dev box route (D212, D291-D294): create, list
// with quotas, get with its log, stop, start, rebuild, delete (confirmed),
// prebuild settings, run and get, and the git credential endpoint. A dev
// box is its owner's: others in the project see it but neither open its
// sandbox nor start it; a project admin may stop it. Attaching to the
// environment's network needs deploy rights there (TestAttachNeedsGrant, edge case 12).
func TestDevboxRoutes(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("devboxes")
	base := "/v1/projects/" + p.Project.ID + "/devboxes"

	var b devboxView
	owner.ok("POST", base, map[string]any{"repository": "acme/web", "branch": "main", "name": "web main"}, &b)
	if b.State != "creating" || b.SandboxID == "" || b.Network != "isolated" {
		t.Fatalf("create: %+v", b)
	}
	var list struct {
		Items  []devboxView
		Limits struct {
			Enabled            bool
			Running, Total     int
			MaxRunning         int
			IdleTimeoutMs      int64
			DiskMax, DiskBytes int64
		}
	}
	owner.ok("GET", base+"?owner=me", nil, &list)
	if len(list.Items) != 1 || !list.Limits.Enabled || list.Limits.Total != 1 || list.Limits.MaxRunning != 2 || list.Limits.IdleTimeoutMs != 30*60_000 || list.Limits.DiskBytes == 0 {
		t.Fatalf("list: %+v", list)
	}
	b = owner.waitDevbox(b.ID)
	var view struct {
		Devbox devboxView
		Log    []string
		Owner  bool
	}
	owner.ok("GET", "/v1/devboxes/"+b.ID, nil, &view)
	if !view.Owner || len(view.Log) == 0 {
		t.Fatalf("get: %+v", view)
	}
	owner.ok("GET", "/v1/sandboxes/"+b.SandboxID, nil, nil)

	// Someone else in the project.
	dev := h.user(owner, "dev@example.com", "user")
	var devUser struct{ User struct{ ID string } }
	dev.ok("GET", "/v1/session", nil, &devUser)
	if err := h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID,
		UserID: devUser.User.ID, Role: string(domain.ProjectEditor)}); err != nil {
		t.Fatal(err)
	}
	var other struct{ Owner bool }
	dev.ok("GET", "/v1/devboxes/"+b.ID, nil, &other)
	if other.Owner {
		t.Fatal("not the owner")
	}
	if pb := dev.fails(http.StatusForbidden, "devbox_owner_only", "GET", "/v1/sandboxes/"+b.SandboxID, nil); !strings.Contains(pb.Detail, "only its owner") {
		t.Fatalf("detail %q", pb.Detail)
	}
	dev.fails(http.StatusForbidden, "devbox_owner_only", "POST", "/v1/sandboxes/"+b.SandboxID+"/exec", map[string]any{"command": "cat /workspaces/.kild/token"})
	dev.fails(http.StatusForbidden, "not_owner", "POST", "/v1/devboxes/"+b.ID+"/start", nil)
	dev.fails(http.StatusForbidden, "not_owner", "POST", "/v1/devboxes/"+b.ID+"/stop", nil)
	dev.fails(http.StatusForbidden, "not_owner", "DELETE", "/v1/devboxes/"+b.ID+"?confirm=true", nil)

	// TestAttachNeedsGrant: on a protected environment only its roles deploy, so an editor cannot attach.
	owner.ok("PATCH", "/v1/environments/"+p.Environment.ID, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"owner"}}}, nil)
	if pb := dev.fails(http.StatusForbidden, "attach_needs_deploy", "POST", base, map[string]any{"repository": "acme/web", "attach": true}); !strings.Contains(pb.Detail, "grant") {
		t.Fatalf("detail %q", pb.Detail)
	}
	dev.fails(http.StatusForbidden, "forbidden", "POST", base, map[string]any{"repository": "acme/web"})
	owner.ok("PATCH", "/v1/environments/"+p.Environment.ID, map[string]any{"protection": map[string]any{"roles": []string{"owner"}, "users": []string{devUser.User.ID}}}, nil)
	var mine devboxView
	dev.ok("POST", base, map[string]any{"repository": "acme/web", "attach": true}, &mine)
	if mine.Network != "private" {
		t.Fatalf("with the grant: %+v", mine)
	}
	var attached devboxView
	owner.ok("POST", base, map[string]any{"repository": "acme/web", "attach": true}, &attached)
	if attached.Network != "private" {
		t.Fatalf("attached: %+v", attached)
	}
	// A project admin stops someone's dev box.
	owner.waitDevbox(mine.ID)
	var stopped devboxView
	owner.ok("POST", "/v1/devboxes/"+mine.ID+"/stop", nil, &stopped)
	if stopped.State != "stopped" {
		t.Fatalf("admin stop: %+v", stopped)
	}

	// The owner's own operations.
	owner.ok("POST", "/v1/devboxes/"+b.ID+"/stop", nil, &b)
	if b.State != "stopped" {
		t.Fatalf("stop: %+v", b)
	}
	owner.ok("POST", "/v1/devboxes/"+b.ID+"/start", nil, &b)
	owner.waitDevbox(b.ID)
	owner.ok("POST", "/v1/devboxes/"+b.ID+"/rebuild", nil, &b)
	if b.State != "creating" {
		t.Fatalf("rebuild: %+v", b)
	}
	owner.waitDevbox(b.ID)
	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/devboxes/"+b.ID, nil)
	owner.ok("DELETE", "/v1/devboxes/"+b.ID+"?confirm=true", nil, nil)
	owner.fails(http.StatusNotFound, "not_found", "GET", "/v1/devboxes/"+b.ID, nil)
	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/devboxes/"+attached.ID+"?force=true", nil)
	owner.ok("DELETE", "/v1/devboxes/"+attached.ID+"?confirm=true&force=true", nil, nil)
	owner.fails(http.StatusNotFound, "not_found", "GET", "/v1/devboxes/"+attached.ID, nil)

	// Prebuilds.
	var pbs struct {
		Settings struct {
			EnvironmentID string
			Targets       []struct{ Repository, Branch string }
		}
		Items []struct{ ID string }
	}
	owner.ok("GET", base+"/prebuilds", nil, &pbs)
	if len(pbs.Settings.Targets) != 0 || pbs.Items == nil {
		t.Fatalf("prebuilds: %+v", pbs)
	}
	owner.ok("PUT", base+"/prebuilds", map[string]any{"targets": []map[string]any{{"repository": "acme/web", "branch": "main"}}}, &pbs.Settings)
	if pbs.Settings.EnvironmentID != p.Environment.ID || len(pbs.Settings.Targets) != 1 {
		t.Fatalf("set prebuilds: %+v", pbs.Settings)
	}
	owner.fails(http.StatusUnprocessableEntity, "invalid", "PUT", base+"/prebuilds", map[string]any{"targets": []map[string]any{{"repository": "nope", "branch": "main"}}})
	var run struct{ ID, State string }
	owner.ok("POST", base+"/prebuilds/run", map[string]any{"repository": "acme/web", "branch": "main"}, &run)
	if run.ID == "" {
		t.Fatalf("run: %+v", run)
	}
	owner.ok("GET", "/v1/devbox-prebuilds/"+run.ID, nil, nil)

	// The git helper's endpoint takes a dev box token, never a session.
	res, body := owner.raw("POST", "/v1/devbox-git/credential", strings.NewReader("protocol=https\nhost=github.com\n"))
	if res.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), "bad_devbox_token") {
		t.Fatalf("credential: %d %s", res.StatusCode, body)
	}
}

// TestDevboxStrangers: who gets into a dev box, beyond its owner and their roles.
func TestDevboxStrangers(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	if err := h.cfg.Set(config.Ref{Scope: config.ScopeInstance}, "sshgw.listen", "127.0.0.1:0", ""); err != nil {
		t.Fatal(err)
	}
	h.api.StartSSH(context.Background())
	owner := h.setupOwner()
	p := owner.project("strangers")
	base := "/v1/projects/" + p.Project.ID + "/devboxes"
	dev := h.user(owner, "dev@example.com", "user")
	var devUser struct{ User struct{ ID string } }
	dev.ok("GET", "/v1/session", nil, &devUser)
	member := func(role domain.ProjectRole) {
		t.Helper()
		if err := h.st.PutMembership(store.WithActor(context.Background(), "system"), &domain.Membership{Scope: domain.MemberOfProject, ScopeID: p.Project.ID, UserID: devUser.User.ID, Role: string(role)}); err != nil {
			t.Fatal(err)
		}
	}
	member(domain.ProjectEditor)
	var b devboxView
	dev.ok("POST", base, map[string]any{"repository": "acme/web", "attach": true}, &b)
	b = dev.waitDevbox(b.ID)

	token := func(body map[string]any) *client {
		t.Helper()
		var tok struct{ Secret string }
		body["name"], body["expiresAt"] = "t", time.Now().Add(time.Hour).Format(time.RFC3339)
		dev.ok("POST", "/v1/me/tokens", body, &tok)
		c := h.client()
		c.hdr.Set("Authorization", "Bearer "+tok.Secret)
		return c
	}
	// A CI token carries its maker's name, and is not them.
	ci := token(map[string]any{"type": "prj", "environmentId": p.Environment.ID})
	ci.fails(http.StatusForbidden, "devbox_owner_only", "POST", "/v1/sandboxes/"+b.SandboxID+"/exec", map[string]any{"command": "id"})
	ci.fails(http.StatusForbidden, "not_owner", "POST", "/v1/devboxes/"+b.ID+"/start", nil)
	ci.fails(http.StatusForbidden, "personal_only", "POST", base, map[string]any{"repository": "acme/web"})
	var view struct{ Owner bool }
	if ci.ok("GET", "/v1/devboxes/"+b.ID, nil, &view); view.Owner {
		t.Fatal("a CI token owns a dev box")
	}

	// A read-only token of the owner looks, and gets no key.
	ro := token(map[string]any{"type": "pat", "scopes": []string{"read"}})
	for _, u := range []string{"/v1/devboxes/" + b.ID, "/v1/sandboxes/" + b.SandboxID + "/ports"} {
		_, body := ro.raw("GET", u, nil)
		if strings.Contains(string(body), "kild_token") || strings.Contains(string(body), "accessToken") {
			t.Fatalf("%s gives a read-only token the way in: %s", u, body)
		}
	}

	// SSH names the dev box, whose sandbox changes with a rebuild.
	var ssh struct{ User string }
	if dev.ok("GET", "/v1/ssh?resourceId="+b.ID, nil, &ssh); ssh.User != b.ID {
		t.Fatalf("ssh user %q", ssh.User)
	}
	owner.fails(http.StatusForbidden, "devbox_owner_only", "GET", "/v1/ssh?resourceId="+b.SandboxID, nil)
	owner.fails(http.StatusForbidden, "not_owner", "GET", "/v1/ssh?resourceId="+b.ID, nil)

	// Its metadata is what the guard goes by: nobody else writes it.
	dev.fails(http.StatusUnprocessableEntity, "invalid", "POST", "/v1/environments/"+p.Environment.ID+"/sandboxes", map[string]any{"metadata": map[string]string{"kild.devbox.owner": devUser.User.ID}})

	// Attached, and the right to deploy there is gone: a rebuild would read the variables again.
	owner.ok("PATCH", "/v1/environments/"+p.Environment.ID, map[string]any{"protected": true, "protection": map[string]any{"roles": []string{"owner"}}}, nil)
	dev.ok("GET", "/v1/devboxes/"+b.ID, nil, nil)
	for _, op := range []string{"rebuild", "start"} {
		res, body := dev.raw("POST", "/v1/devboxes/"+b.ID+"/"+op, nil)
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d %s", op, res.StatusCode, body)
		}
	}
}

// TestDevboxDockerfileContext: a Dockerfile next to devcontainer.json, which is where most are.
func TestDevboxDockerfileContext(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("dockerfile")
	build := func(file, dir string) error {
		_, err := h.api.DevboxBuild(store.WithActor(context.Background(), "system"), coding.DevBuild{Env: sandbox.Env{ID: p.Environment.ID, ProjectID: p.Project.ID}, Repository: "acme/web", Branch: "main",
			Dockerfile: file, Context: dir, Tag: "devbox_1", Log: func(string) {}})
		return err
	}
	for _, c := range [][2]string{{".devcontainer/Dockerfile", ".devcontainer"}, {".devcontainer/Dockerfile", "."}, {"Dockerfile", "."}} {
		if err := build(c[0], c[1]); err != nil {
			t.Errorf("%s in %s: %v", c[0], c[1], err)
		}
	}
	if err := build("docker/Dockerfile", "app"); err == nil || !strings.Contains(err.Error(), "outside its build context") {
		t.Errorf("%v", err)
	}
}

// TestGitCredentialRoutes (D306): add, replace, list without the token,
// refusals with the fix, project tokens refused, remove and 404; a dev box's
// view tells its owner whether pushes work.
func TestGitCredentialRoutes(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	owner := h.setupOwner()
	p := owner.project("gitcreds")
	type cred struct{ Host, Username, Hint, Token string }
	var list struct{ Items []cred }
	owner.ok("GET", "/v1/me/git-credentials", nil, &list)
	if list.Items == nil || len(list.Items) != 0 {
		t.Fatalf("empty list, not null: %+v", list)
	}
	const secret = "ghp_APItoken0123456789abcdefWXYZ"
	var c cred
	owner.ok("POST", "/v1/me/git-credentials", map[string]any{"host": "https://GitHub.com/acme/web.git", "username": "octo", "token": secret}, &c)
	if c.Host != "github.com" || c.Hint != "ghp_…WXYZ" || c.Token != "" {
		t.Fatalf("%+v", c)
	}
	owner.ok("POST", "/v1/me/git-credentials", map[string]any{"host": "git.example.com:8443", "token": "forgejo0123456789abcdef"}, nil)
	res := owner.do("GET", "/v1/me/git-credentials", nil, &list)
	raw, _ := io.ReadAll(res.Body)
	if len(list.Items) != 2 || strings.Contains(string(raw), "APItoken") || strings.Contains(string(raw), "kild:enc") {
		t.Fatalf("listed without tokens: %s", raw)
	}
	if pb := owner.fails(http.StatusUnprocessableEntity, "invalid_host", "POST", "/v1/me/git-credentials", map[string]any{"host": "git@github.com:acme/web", "token": "x"}); !strings.Contains(pb.Detail, "HTTPS") {
		t.Fatalf("%q", pb.Detail)
	}
	owner.fails(http.StatusUnprocessableEntity, "invalid", "POST", "/v1/me/git-credentials", map[string]any{"host": "github.com", "token": "a\nb"})

	var tok struct{ Secret string }
	owner.ok("POST", "/v1/me/tokens", map[string]any{"type": "prj", "name": "ci", "environmentId": p.Environment.ID, "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339)}, &tok)
	bot := h.client()
	bot.hdr.Set("Authorization", "Bearer "+tok.Secret)
	bot.fails(http.StatusForbidden, "personal_only", "GET", "/v1/me/git-credentials", nil)
	bot.fails(http.StatusForbidden, "personal_only", "POST", "/v1/me/git-credentials", map[string]any{"host": "github.com", "token": "x"})

	// The owner's view of a dev box says whether pushes work.
	var b devboxView
	owner.ok("POST", "/v1/projects/"+p.Project.ID+"/devboxes", map[string]any{"repository": "acme/web"}, &b)
	owner.waitDevbox(b.ID)
	var view struct {
		Git *struct{ State, Host, Message string }
	}
	owner.ok("GET", "/v1/devboxes/"+b.ID, nil, &view)
	if view.Git == nil || view.Git.State == "" {
		t.Fatalf("push state for its owner: %+v", view.Git)
	}

	owner.ok("DELETE", "/v1/me/git-credentials/GitHub.com", nil, nil)
	owner.fails(http.StatusNotFound, "not_found", "DELETE", "/v1/me/git-credentials/github.com", nil)
	owner.ok("DELETE", "/v1/me/git-credentials/git.example.com:8443", nil, nil)
	owner.ok("GET", "/v1/me/git-credentials", nil, &list)
	if len(list.Items) != 0 {
		t.Fatalf("%+v", list)
	}
}

// TestDevboxNotOnDisks: a backend that mounts disk images only (c/microvm) runs
// sandboxes and no dev boxes. The create is refused before anything is made,
// with the command for the level the setting is at; one that runs elsewhere keeps
// its sandbox.
func TestDevboxNotOnDisks(t *testing.T) {
	h := newHarness(t)
	h.as("c/disks", cfake.New, "netns", "volume.block")
	h.fakes()
	sn, err := h.host.Create(store.WithActor(t.Context(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "c/disks", Name: "vms"})
	if err != nil {
		t.Fatal(err)
	}
	owner := h.setupOwner()
	p := owner.project("vms")
	base := "/v1/projects/" + p.Project.ID + "/devboxes"
	var before devboxView
	owner.ok("POST", base, map[string]any{"repository": "acme/web"}, &before)
	before = owner.waitDevbox(before.ID)

	set := func(ref config.Ref, v string) {
		t.Helper()
		if err := h.cfg.Set(ref, "sandbox.backend", v, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		ref config.Ref
		fix string
	}{
		{config.Ref{Scope: config.ScopeInstance}, "`kild config reset sandbox.backend`"},
		{config.Ref{Scope: config.ScopeProject, ID: p.Project.ID}, "`kild config reset sandbox.backend --scope project --id " + p.Project.ID + "`"},
	} {
		set(c.ref, sn.ID)
		if pr := owner.fails(409, "backend_no_devboxes", "POST", base, map[string]any{"repository": "acme/web"}); !strings.Contains(pr.Detail, c.fix) || !strings.Contains(pr.Detail, "--scope environment --id "+p.Environment.ID) {
			t.Fatalf("%s: %+v", c.ref.Scope, pr)
		}
	}
	owner.fails(409, "backend_no_devboxes", "POST", "/v1/devboxes/"+before.ID+"/rebuild", nil)
	if now := owner.waitDevbox(before.ID); now.State != before.State || now.SandboxID != before.SandboxID {
		t.Fatalf("the dev box on the other backend changed: %+v, was %+v", now, before)
	}
	var list struct{ Items []devboxView }
	owner.ok("GET", base, nil, &list)
	if len(list.Items) != 1 {
		t.Fatalf("a refused dev box was made: %+v", list.Items)
	}
	var sb struct{ ID, Backend string }
	owner.ok("POST", "/v1/environments/"+p.Environment.ID+"/sandboxes", map[string]any{}, &sb)
	if sb.Backend != sn.ID {
		t.Fatalf("a plain sandbox does not run there: %+v", sb)
	}
	set(config.Ref{Scope: config.ScopeProject, ID: p.Project.ID}, "") // set to empty: Kild picks
	owner.ok("POST", base, map[string]any{"repository": "acme/web"}, nil)

	// It picks c/microvm where there is no gVisor (D359), which takes no dev boxes either.
	h.as("c/microvm", cfake.New, "netns", "volume.block")
	vms, err := h.host.Create(store.WithActor(t.Context(), "system"), component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: "c/microvm", Name: "microvms"})
	if err != nil {
		t.Fatal(err)
	}
	if pr := owner.fails(409, "backend_no_devboxes", "POST", base, map[string]any{"repository": "acme/web"}); !strings.Contains(pr.Detail, "no gVisor") || !strings.Contains(pr.Detail, vms.ID) {
		t.Fatalf("%+v", pr)
	}
}
