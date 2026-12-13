package conformance

import (
	"fmt"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
)

func buildcacheClient(t *T) buildcachev1connect.BuildCacheServiceClient {
	c := t.Conn()
	return buildcachev1connect.NewBuildCacheServiceClient(c.HTTPClient, c.BaseURL)
}

// buildcacheScope is a fresh workspace scope, purged after the scenario.
func buildcacheScope(t *T) *buildcachev1.Scope {
	s := &buildcachev1.Scope{WorkspaceId: "conf-ws-" + randID(), ProjectId: "p1", ServiceId: "web", Branch: "feature-x", DefaultBranch: "main", Architecture: "amd64"}
	t.Cleanup(func() {
		_, _ = buildcacheClient(t).Purge(t.Context(), connect.NewRequest(&buildcachev1.PurgeRequest{Scope: &buildcachev1.Scope{WorkspaceId: s.WorkspaceId}}))
	})
	return s
}

func buildcacheResolve(t *T, s *buildcachev1.Scope) *buildcachev1.CacheDescriptors {
	res, err := buildcacheClient(t).Resolve(t.Context(), connect.NewRequest(&buildcachev1.ResolveRequest{Scope: s}))
	t.Must(err, "Resolve")
	// Credentials go in secret_attrs (env-only): attrs end up on buildctl's command line, where ps shows them.
	for _, r := range append(res.Msg.Descriptors.GetImports(), res.Msg.Descriptors.GetExports()...) {
		for k := range r.GetAttrs() {
			if credentialAttrs[k] {
				t.Errorf("%s cache ref carries %q in attrs; credentials belong in secret_attrs, which builders never put on a command line", r.GetType(), k)
			}
		}
	}
	return res.Msg.Descriptors
}

// credentialAttrs are cache attrs that are secrets (BuildKit's names).
var credentialAttrs = map[string]bool{"password": true, "token": true, "access_key_id": true, "secret_access_key": true, "session_token": true}

func buildcacheUsage(t *T, s *buildcachev1.Scope) *buildcachev1.UsageResponse {
	res, err := buildcacheClient(t).Usage(t.Context(), connect.NewRequest(&buildcachev1.UsageRequest{Scope: s}))
	t.Must(err, "Usage")
	return res.Msg
}

// buildcacheNone reports a component that stores nothing (bc/none).
func buildcacheNone(t *T) bool {
	res, err := buildcacheClient(t).GetCapabilities(t.Context(), connect.NewRequest(&buildcachev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities.GetNone()
}

func init() {
	Register("buildcache",
		Scenario{Name: "capabilities", Description: "GetCapabilities answers", Run: func(t *T) {
			res, err := buildcacheClient(t).GetCapabilities(t.Context(), connect.NewRequest(&buildcachev1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if res.Msg.Capabilities == nil {
				t.Errorf("no capabilities")
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts a full scope and rejects one without a workspace, by JSON pointer", Run: func(t *T) {
			c := buildcacheClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&buildcachev1.ValidateRequest{Scope: buildcacheScope(t)}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid scope rejected at %q: %s", e.Path, e.Message)
			}
			res, err = c.Validate(t.Context(), connect.NewRequest(&buildcachev1.ValidateRequest{Scope: &buildcachev1.Scope{ProjectId: "p1"}}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 {
				t.Fatalf("a scope without a workspace was accepted")
			}
			if errs[0].Path != "/workspaceId" {
				t.Errorf("error path %q should be /workspaceId", errs[0].Path)
			}
		}},
		Scenario{Name: "resolve", Description: "Resolve returns imports, an export and a namespace; workspaces never share a namespace", Run: func(t *T) {
			a := buildcacheScope(t)
			d := buildcacheResolve(t, a)
			if buildcacheNone(t) {
				if !d.Disabled || len(d.Imports) > 0 || len(d.Exports) > 0 {
					t.Errorf("a component that stores nothing must resolve disabled descriptors without imports or exports: %v", d)
				}
				return
			}
			if len(d.Imports) == 0 || len(d.Exports) == 0 || d.MountNamespace == "" {
				t.Fatalf("incomplete descriptors: %v", d)
			}
			b := buildcacheScope(t)
			b.ProjectId, b.ServiceId, b.Branch = a.ProjectId, a.ServiceId, a.Branch
			if other := buildcacheResolve(t, b); other.MountNamespace == d.MountNamespace {
				t.Errorf("two workspaces share the namespace %q", d.MountNamespace)
			}
		}},
		Scenario{Name: "usage-prune-purge", Description: "a resolved scope shows usage; Prune to one byte and Purge free it", Run: func(t *T) {
			c := buildcacheClient(t)
			s := buildcacheScope(t)
			buildcacheResolve(t, s)
			buildcacheResolve(t, s)
			ws := &buildcachev1.Scope{WorkspaceId: s.WorkspaceId}
			if buildcacheNone(t) {
				if u := buildcacheUsage(t, ws); u.Bytes != 0 || u.Entries != 0 {
					t.Errorf("a component that stores nothing reports usage %v", u)
				}
				_, err := c.Purge(t.Context(), connect.NewRequest(&buildcachev1.PurgeRequest{Scope: ws}))
				t.Must(err, "Purge")
				return
			}
			if u := buildcacheUsage(t, ws); u.Entries == 0 {
				t.Fatalf("no usage after two Resolve calls: %v", u)
			}
			_, err := c.Prune(t.Context(), connect.NewRequest(&buildcachev1.PruneRequest{Scope: ws, MaxBytes: 1}))
			t.Must(err, "Prune")
			if u := buildcacheUsage(t, ws); u.Bytes > 1 {
				t.Errorf("usage is %d bytes after pruning to 1", u.Bytes)
			}
			buildcacheResolve(t, s)
			_, err = c.Purge(t.Context(), connect.NewRequest(&buildcachev1.PurgeRequest{Scope: ws}))
			t.Must(err, "Purge")
			if u := buildcacheUsage(t, ws); u.Bytes != 0 || u.Entries != 0 {
				t.Errorf("usage after Purge: %v", u)
			}
		}},
		Scenario{Name: "fallback", Description: "imports follow the fallback chain: branch, fallback branches, default branch", Run: func(t *T) {
			if buildcacheNone(t) {
				t.Skipf("stores nothing")
			}
			s := buildcacheScope(t)
			s.FallbackBranches = []string{"release"}
			d := buildcacheResolve(t, s)
			if len(d.Imports) < 3 {
				t.Fatalf("want at least branch, fallback and default branch imports, got %d", len(d.Imports))
			}
			seen := map[string]bool{}
			for _, im := range d.Imports {
				k := fmt.Sprint(im.Type, im.Attrs)
				if seen[k] {
					t.Errorf("import %s listed twice", k)
				}
				seen[k] = true
			}
		}},
		Scenario{Name: "survive-restart", Description: "cache usage is still there after the component restarts", Run: func(t *T) {
			s := buildcacheScope(t)
			buildcacheResolve(t, s)
			ws := &buildcachev1.Scope{WorkspaceId: s.WorkspaceId}
			before := buildcacheUsage(t, ws)
			t.Restart()
			if after := buildcacheUsage(t, ws); after.Bytes != before.Bytes || after.Entries != before.Entries {
				t.Errorf("usage changed across a restart: %v → %v", before, after)
			}
		}},
	)
}
