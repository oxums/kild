package parity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// P2b automatic updates (core/autoupdate, docs/17-adopted-features.md).

type tagUpdate struct {
	Image, Mode, Track, Status, Current, Latest, Target, ChangesetID, Error string
	Skipped                                                                 []string
}

// tagRegistry serves the fake registry plus GET /v2/<repo>/tags/list.
func tagRegistry(t *testing.T, f *fakeRegistry) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repo, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/tags/list")
		if !ok {
			f.serve(w, r)
			return
		}
		f.mu.Lock()
		tags := []string{}
		for k := range f.manifests {
			if tag, ok := strings.CutPrefix(k, repo+":"); ok {
				tags = append(tags, tag)
			}
		}
		f.mu.Unlock()
		sort.Strings(tags)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// A minor track in stage mode: the newest 1.x is staged as a changeset,
// applying it changes the service's image and deploys it.
func TestUpdatesTagTrackStageApply(t *testing.T) {
	c := item(t, "updates.tag-track")
	f := newFakeRegistry(t)
	for _, tag := range []string{"1.0.0", "1.0.1", "1.1.0", "2.0.0", "1.1.0-alpine"} {
		f.push("parity/upd", tag, "version "+tag)
	}
	host := tagRegistry(t, f)
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "tagged", "kind": "service", "source": map[string]string{"image": host + "/parity/upd:1.0.0"},
		"config": map[string]any{"imageUpdates": "stage", "imageUpdateTrack": "minor", "imageUpdateSoak": 1}})
	p.deployOne(t, id)

	var st tagUpdate
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Error != "" || st.Status != "staged" || st.Current != "1.0.0" || st.Latest != "1.1.0" || st.ChangesetID == "" {
		t.Fatalf("after a check: %+v, want staged 1.0.0 → 1.1.0 in a changeset", st)
	}
	if n := len(p.deployments(t, id)); n != 1 {
		t.Errorf("stage mode deployed by itself (%d deployments)", n)
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/apply", nil, &st)
	if st.Target != "1.1.0" {
		t.Fatalf("apply: %+v", st)
	}
	eventually(t, func() string { return "the update never rolled out: " + toJSON(st) }, func() bool {
		c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
		return strings.HasSuffix(st.Image, ":1.1.0") && (st.Status == "soaking" || st.Status == "up-to-date")
	})
	if len(p.deployments(t, id)) < 2 {
		t.Fatal("applying the update made no deployment")
	}
	p.waitActive(t, id)
}

// Project defaults: a service left on "Project default" follows the
// project's mode and track; skip and unskip move a version on and off its list.
func TestUpdatesProjectDefaultsSkip(t *testing.T) {
	c := item(t, "updates.project-defaults")
	f := newFakeRegistry(t)
	for _, tag := range []string{"3.0.0", "3.1.0", "4.0.0"} {
		f.push("parity/def", tag, "version "+tag)
	}
	host := tagRegistry(t, f)
	p := newProject(t, c)
	c.ok(t, "PUT", "/v1/config/project/autoupdate.default.mode?id="+p.ID, map[string]any{"value": "notify"}, nil)
	c.ok(t, "PUT", "/v1/config/project/autoupdate.default.track?id="+p.ID, map[string]any{"value": "major"}, nil)
	id := p.create(t, map[string]any{"name": "defaulted", "kind": "service", "source": map[string]string{"image": host + "/parity/def:3.0.0"},
		"config": map[string]any{"imageUpdates": "default"}})
	p.deployOne(t, id)

	var st tagUpdate
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Mode != "notify" || st.Track != "major" || st.Status != "available" || st.Latest != "4.0.0" {
		t.Fatalf("project defaults not applied: %+v", st)
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/skip", map[string]any{"version": "4.0.0"}, &st)
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Latest != "3.1.0" || len(st.Skipped) != 1 {
		t.Fatalf("after skipping 4.0.0: %+v, want 3.1.0 offered", st)
	}
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/unskip", map[string]any{"version": "4.0.0"}, &st)
	c.ok(t, "POST", "/v1/resources/"+id+"/image-update/check", nil, &st)
	if st.Latest != "4.0.0" {
		t.Fatalf("after unskip: %+v", st)
	}
	if err := c.call("POST", "/v1/resources/"+id+"/image-update/restore", map[string]any{"confirm": false}, nil); err == nil {
		t.Error("restore without confirm was accepted")
	}
}
