package registry

// Reading a remote repository for automatic updates (core/autoupdate): its
// tag list and an image's OCI labels, authenticated like the pull-through
// cache (login.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"

	"github.com/oxums/kild/core/config"
)

// remoteUpstream is the registry an image reference lives on.
func (r *Registry) remoteUpstream(ref string) (up Upstream, repo, tag string) {
	host, repo, tag := SplitImageRef(ref)
	up = Upstream{Name: host, URL: "https://" + host, Enabled: true}
	if host == "docker.io" {
		up.URL = "https://registry-1.docker.io"
	}
	if h, _, _ := strings.Cut(host, ":"); h == "localhost" || h == "127.0.0.1" {
		up.URL = "http://" + host
	}
	ups, _ := Upstreams(r.cfg)
	for _, u := range ups {
		if u.Name == host {
			return u, repo, tag // the configured URL wins (a private mirror of docker.io, a test)
		}
		if _, at, _ := strings.Cut(u.URL, "://"); at == host { // a name has no port, so registry.example.com:5000 is known by its URL
			up.URL = u.URL
		}
	}
	return up, repo, tag
}

// RemoteTags lists the tags of ref's repository (GET /v2/<repo>/tags/list,
// following Link pagination), at most max.
func (r *Registry) RemoteTags(ctx context.Context, ref string, max int) ([]string, error) {
	up, repo, _ := r.remoteUpstream(ref)
	var out []string
	path := "/tags/list?n=1000"
	for path != "" && len(out) < max {
		res, err := r.upstream(ctx, up, http.MethodGet, repo, path, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tags []string `json:"tags"`
		}
		if res.StatusCode != http.StatusOK {
			err = upstreamErr(up, repo, "tags", res)
		} else {
			err = json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(&page)
		}
		next := res.Header.Get("Link")
		_ = res.Body.Close() // read above
		if err != nil {
			return nil, fmt.Errorf("listing the tags of %s/%s: %w", up.Name, repo, err)
		}
		out = append(out, page.Tags...)
		path = nextPage(next, repo)
	}
	return out[:min(len(out), max)], nil
}

// nextPage turns a Link: </v2/<repo>/tags/list?n=…&last=…>; rel="next" into the path after the repository.
func nextPage(link, repo string) string {
	u, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(link), "<"), ">")
	if !ok || !strings.Contains(link, `rel="next"`) {
		return ""
	}
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(p.Path, "/v2/"+repo)
	if !ok {
		return ""
	}
	if p.RawQuery != "" {
		rest += "?" + p.RawQuery
	}
	return rest
}

// imageConfig is what Kild reads of an image's config.
type imageConfig struct {
	Labels       map[string]string   `json:"Labels"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts"`
}

// RemoteLabels returns the labels of ref's image config (for a multi-platform
// image, the linux one for this host's architecture).
func (r *Registry) RemoteLabels(ctx context.Context, ref string) (map[string]string, error) {
	up, repo, tag := r.remoteUpstream(ref)
	c, err := r.remoteConfig(ctx, up, repo, tagOrDigest(ref, tag), false)
	if err != nil {
		return nil, err
	}
	if c.Labels == nil {
		c.Labels = map[string]string{}
	}
	return c.Labels, nil
}

func tagOrDigest(ref, tag string) string {
	if _, dg, ok := strings.Cut(ref, "@"); ok {
		return dg
	}
	return tag
}

// remoteConfig reads an image's config: of a multi-platform image the linux one
// for this host's architecture, and with anyArch any linux one if it has none.
func (r *Registry) remoteConfig(ctx context.Context, up Upstream, repo, tag string, anyArch bool) (c imageConfig, err error) {
	max := int64(setManifestMax.Get(r.cfg, config.Instance))
	get := func(path string, accept string, v any) error {
		hdr := http.Header{}
		if accept != "" {
			hdr.Set("Accept", accept)
		}
		res, err := r.upstream(ctx, up, http.MethodGet, repo, path, hdr)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }() // read below
		if res.StatusCode != http.StatusOK {
			return upstreamErr(up, repo, tag, res)
		}
		return json.NewDecoder(io.LimitReader(res.Body, max)).Decode(v)
	}
	var m platformManifest
	if err := get("/manifests/"+tag, manifestAccept, &m); err != nil {
		return c, err
	}
	if child := m.child(anyArch); child != "" {
		if err := get("/manifests/"+child, manifestAccept, &m); err != nil {
			return c, err
		}
	}
	if m.Config == nil || m.Config.Digest == "" {
		return c, nil
	}
	var doc struct {
		Config imageConfig `json:"config"`
	}
	err = get("/blobs/"+m.Config.Digest, "", &doc)
	return doc.Config, err
}

// platformManifest is an image manifest or an index, as far as finding a config needs it.
type platformManifest struct {
	Config    *struct{ Digest string } `json:"config"`
	Manifests []struct {
		Digest   string    `json:"digest"`
		Platform *platform `json:"platform"`
	} `json:"manifests"`
}

// child is the digest of an index's linux manifest for this host's
// architecture, with anyArch else the first linux one; "" for none.
func (m *platformManifest) child(anyArch bool) (first string) {
	for _, c := range m.Manifests {
		if c.Platform == nil || c.Platform.OS != "linux" {
			continue
		}
		if c.Platform.Architecture == runtime.GOARCH {
			return c.Digest
		}
		if first == "" && anyArch {
			first = c.Digest
		}
	}
	return first
}
