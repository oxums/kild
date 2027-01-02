package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/autoupdate"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	scanner "github.com/lu2000luk/kild/core/scan"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// A stranger's pull request names the images that its code starts from. This
// server asks for them after the build, and again in every round of the base image
// watch. Neither leads into its own network, and no registry hears a login for it.
func TestImagesOfAFork(t *testing.T) {
	h := newHarness(t)
	h.fakes()
	var mu sync.Mutex
	asked, logins := map[string]int{}, map[string]int{}
	serve := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			asked[name]++
			if r.Header.Get("Authorization") == "" {
				w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			logins[name]++
			w.Header().Set("Docker-Content-Digest", builtHere)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	inside := strings.TrimPrefix(serve("inside"), "http://") + "/team/app:1"
	set(t, h, "registry.mirror.upstreams", []any{map[string]any{"name": "listed.test", "url": serve("listed"), "enabled": true}})
	set(t, h, "registry.mirror.logins", `{"auths":{"listed.test":{"username":"me","password":"hunter2"}}}`)
	reg, err := registry.Open(registry.Options{Dir: filepath.Join(h.dir, "registry"), Config: h.cfg})
	if err != nil {
		t.Fatal(err)
	}
	h.api.SetRegistry(reg)
	owner := h.setupOwner()
	p := previewProject(t, h, owner)
	h.webhook("pull_request", pr(8, "opened", "f0f0000000000000000000000000000000000001", true))
	var list previewList
	eventually(t, "the fork's preview", func() bool {
		owner.ok("GET", "/v1/projects/"+p.Project.ID+"/previews", nil, &list)
		return len(list.Previews) == 1
	})

	// What the registries were asked, and how often with a login, by the scan and by the watch of one image.
	type heard struct{ asked, logins int }
	look := func(env, name, ref string) (scan, watch heard) {
		t.Helper()
		web := resourcesOf(owner, env)["Web"]
		count := func(f func()) heard {
			mu.Lock()
			clear(asked)
			clear(logins)
			mu.Unlock()
			f()
			mu.Lock()
			defer mu.Unlock()
			return heard{asked[name], logins[name]}
		}
		scan = count(func() {
			deploy.ResultObserver(t.Context(), &domain.Deployment{ID: "dep_1", ResourceID: web, EnvironmentID: env}, &deploy.Snapshot{ProjectID: p.Project.ID}, "",
				&builderv1.BuildResult{BaseImages: []*builderv1.BaseImage{{Ref: ref}}})
		})
		// Whatever the scan got, there is something to watch: a name can lead elsewhere than it did after the build.
		raw, _ := json.Marshal([]autoupdate.BaseImage{{Ref: ref, Digest: builtHere}})
		if err := h.st.PutRecord(t.Context(), &store.Record{Kind: scanner.KindBase, ID: env + "/" + web, Scope: "environment", ScopeID: env, Data: raw}); err != nil {
			t.Fatal(err)
		}
		watch = count(func() { owner.ok("POST", "/v1/resources/"+web+"/image-update/check", nil, nil) })
		return scan, watch
	}
	fork := list.Previews[0].EnvironmentID
	if scan, watch := look(fork, "inside", inside); scan != (heard{}) || watch != (heard{}) {
		t.Errorf("a fork led this server to one inside: the scan %+v, the watch %+v", scan, watch)
	}
	if scan, watch := look(fork, "listed", "listed.test/team/app:1"); scan.asked == 0 || watch.asked == 0 || scan.logins+watch.logins != 0 {
		t.Errorf("a registry the admin listed, for a fork: the scan %+v, the watch %+v", scan, watch)
	}
	// The project's own code may: its registry is often inside, and needs its login.
	if scan, watch := look(p.Environment.ID, "inside", inside); scan.asked == 0 || watch.asked == 0 {
		t.Errorf("the project's own image inside: the scan %+v, the watch %+v", scan, watch)
	}
	if scan, watch := look(p.Environment.ID, "listed", "listed.test/team/app:1"); scan.logins == 0 || watch.logins == 0 {
		t.Errorf("the project's own image: the scan %+v, the watch %+v", scan, watch)
	}
}
