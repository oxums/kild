package static

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/store"
)

// Config is a static site's settings: keys of its spec.config (the settings
// form renders them from the kind's schema, core/api).
type Config struct {
	BuildCommand    string  `json:"buildCommand,omitempty"`
	InstallCommand  string  `json:"installCommand,omitempty"`
	OutputDirectory string  `json:"outputDirectory,omitempty"`
	RootDirectory   string  `json:"rootDirectory,omitempty"`
	BuildImage      string  `json:"buildImage,omitempty"`
	SPA             bool    `json:"spa,omitempty"`
	CleanURLs       *bool   `json:"cleanUrls,omitempty"`
	NotFound        *string `json:"notFound,omitempty"`
	Proxy           []Proxy `json:"proxy,omitempty"`
	SourceMaps      bool    `json:"publicSourceMaps,omitempty"`
}

// Proxy sends a path of the site to a service of the environment, through
// a router rule (no extra hop).
type Proxy struct {
	Path    string `json:"path" doc:"A path or a prefix ending in /*: /api/*."`
	Service string `json:"service" doc:"The resource id of a service or function in the same environment."`
}

// Defaults.
const (
	DefaultOutput   = "dist"
	DefaultNotFound = "404.html"
)

// Clean is whether clean URLs are on (default on).
func (c Config) Clean() bool { return c.CleanURLs == nil || *c.CleanURLs }

// NotFoundPage is the not-found page as a site path ("" for Kild's own).
func (c Config) NotFoundPage() string {
	nf := DefaultNotFound
	if c.NotFound != nil {
		nf = *c.NotFound
	}
	nf = strings.Trim(strings.TrimSpace(nf), "/")
	if nf == "" {
		return ""
	}
	return "/" + nf
}

// Output is the output directory, relative to the root directory.
func (c Config) Output() string {
	o := strings.Trim(strings.TrimSpace(c.OutputDirectory), "/")
	if o == "" && c.OutputDirectory == "" {
		return DefaultOutput
	}
	if o == "" {
		return "."
	}
	return o
}

// ConfigOf reads a resource's static settings.
func ConfigOf(r *domain.Resource) Config {
	var w struct {
		Config Config `json:"config"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &w) // staging validates; a bad spec reads as defaults
	}
	return w.Config
}

// Source is where a site's files come from: a repository (spec.source).
type Source struct {
	Repo   string `json:"repo,omitempty"`
	Branch string `json:"branch,omitempty"`
}

// SourceOf reads a resource's spec.source.
func SourceOf(r *domain.Resource) Source {
	var w struct {
		Source Source `json:"source"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &w)
	}
	return w.Source
}

// State is what a deployment's copy of the spec names (spec.static): its
// files. The resource in the head revision never has one.
type State struct {
	FileSet string `json:"fileSet"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
	Origin  Origin `json:"origin"`
}

// Origin is where a deployment's files came from.
type Origin struct {
	Kind   string    `json:"kind" enum:"upload,build"`
	Repo   string    `json:"repo,omitempty"`
	Branch string    `json:"branch,omitempty"`
	Commit string    `json:"commit,omitempty"`
	Image  string    `json:"image,omitempty"`
	Upload string    `json:"upload,omitempty"`
	By     string    `json:"by,omitempty"`
	At     time.Time `json:"at"`
}

// StateOf reads a deployment resource's spec.static (nil: none).
func StateOf(r *domain.Resource) *State {
	var w struct {
		Static *State `json:"static"`
	}
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &w)
	}
	if w.Static == nil || !ValidHash(w.Static.FileSet) {
		return nil
	}
	return w.Static
}

// FilesOf is deploy.StaticFiles.
func FilesOf(r *domain.Resource) string {
	if st := StateOf(r); st != nil {
		return st.FileSet
	}
	return ""
}

// WithState returns a copy of r whose spec.static is st.
func WithState(r *domain.Resource, st *State) (*domain.Resource, error) {
	cp := *r
	m := map[string]json.RawMessage{}
	if len(r.Spec) > 0 {
		if err := json.Unmarshal(r.Spec, &m); err != nil {
			return nil, fmt.Errorf("the resource's spec is not a JSON object: %w", err)
		}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	m["static"] = raw
	if cp.Spec, err = json.Marshal(m); err != nil {
		return nil, err
	}
	return &cp, nil
}

// safeDir is a clean relative folder for the build's Dockerfile.
func safeDir(name, v string) error {
	if strings.ContainsAny(v, "\"'`$\\\n\r\t*?[]{};&|<>") {
		return fmt.Errorf("%w: %s %q has a character a folder name cannot have here (quotes, $, \\, wildcards, ;, &, |, <, > or a line break)", store.ErrInvalid, name, v)
	}
	p := strings.Trim(v, "/")
	if p == ".." || strings.HasPrefix(p, "../") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || (p != "" && p != "." && path.Clean(p) != p) {
		return fmt.Errorf("%w: %s %q is not a clean folder inside the repository: write it like dist or apps/web/dist (no ..)", store.ErrInvalid, name, v)
	}
	return nil
}

// Check validates a site's settings; services are the ids of the
// environment's resources a proxy may name (nil: not checked).
func (c Config) Check(services map[string]bool) error {
	for name, v := range map[string]string{"config.outputDirectory": c.OutputDirectory, "config.rootDirectory": c.RootDirectory} {
		if err := safeDir(name, v); err != nil {
			return err
		}
	}
	for name, v := range map[string]string{"config.buildCommand": c.BuildCommand, "config.installCommand": c.InstallCommand, "config.buildImage": c.BuildImage} {
		if strings.ContainsAny(v, "\n\r") {
			return fmt.Errorf("%w: %s has a line break: write one command line (join steps with &&, or put them in a package.json script)", store.ErrInvalid, name)
		}
	}
	if nf := c.NotFoundPage(); nf != "" {
		if _, err := CleanPath(nf); err != nil {
			return fmt.Errorf("%w: config.notFound: %v", store.ErrInvalid, err)
		}
	}
	for i, p := range c.Proxy {
		if !strings.HasPrefix(p.Path, "/") || strings.ContainsAny(p.Path, " \t\n\\?#") || strings.Contains(strings.TrimSuffix(p.Path, "*"), "*") {
			return fmt.Errorf("%w: config.proxy[%d].path %q: write a path like /api or a prefix like /api/* (a * only at the end)", store.ErrInvalid, i, p.Path)
		}
		if p.Service == "" {
			return fmt.Errorf("%w: config.proxy[%d]: pick the service that answers %s", store.ErrInvalid, i, p.Path)
		}
		if services != nil && !services[p.Service] {
			return fmt.Errorf("%w: config.proxy[%d]: %s is not a service or function of this environment; pick one that is", store.ErrInvalid, i, p.Service)
		}
	}
	return nil
}

// ProxyRules compiles a site's proxies to router rules (action route), put
// before the site's own rules, so a proxied path goes straight to the
// service from the router.
func ProxyRules(r *domain.Resource) []router.Rule {
	if r == nil || r.Kind != domain.KindStatic {
		return nil
	}
	var out []router.Rule
	for i, p := range ConfigOf(r).Proxy {
		cond := router.Cond{Field: "path", Op: "equals", Value: p.Path}
		if pre, ok := strings.CutSuffix(p.Path, "*"); ok {
			cond = router.Cond{Field: "path", Op: "prefix", Value: pre}
		}
		out = append(out, router.Rule{ID: fmt.Sprintf("static-proxy-%d", i+1), Name: "Proxy " + p.Path,
			When: &cond, Then: router.Action{Type: "route", Service: p.Service}})
	}
	return out
}
