package templates

import (
	"cmp"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
)

// Catalog is a set of loaded templates: the bundled gallery.
type Catalog struct {
	list    []*Template
	byID    map[string]*Template
	byImage map[string]engineEntry // image repository → the database template that runs it
	dbs     []engineEntry          // the database templates (category database) and the database each runs
}

type engineEntry struct {
	t *Template
	s *Service
}

// NewCatalog loads every *.yaml in fsys. A file's name is its id unless
// x-kild.id says otherwise; two templates with one id are an error.
func NewCatalog(fsys fs.FS) (*Catalog, error) {
	c := &Catalog{byID: map[string]*Template{}, byImage: map[string]engineEntry{}}
	files, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		src, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		t, err := Load(src, strings.TrimSuffix(path.Base(f), ".yaml"))
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", f, err)
		}
		for _, in := range t.Inputs {
			// A bundled template must work offline: its sources need a fallback list.
			if len(in.Sources) > 0 && len(in.Fallback) == 0 {
				return nil, fmt.Errorf("template %s: input %s has a source but no fallback: list the options to offer when the source can't be fetched", f, in.Name)
			}
		}
		if c.byID[t.ID] != nil {
			return nil, fmt.Errorf("template %s: id %q is also used by another file", f, t.ID)
		}
		c.byID[t.ID] = t
		c.list = append(c.list, t)
		if t.Version == 0 {
			continue
		}
		svcs, _, err := t.expand(nil, nil, false)
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", f, err)
		}
		for i := range svcs {
			s := &svcs[i]
			// Every database is adopted by its image, with an explorer engine or not (ClickHouse, ScyllaDB).
			if s.Kind != domain.KindDatabase || s.Image == "" {
				continue
			}
			for _, img := range append([]string{s.Image}, s.Ext.Images...) {
				// The quick-add database template wins over an app stack that runs the same image.
				if e, dup := c.byImage[Repo(img)]; !dup || e.t.Category != "database" && t.Category == "database" {
					c.byImage[Repo(img)] = engineEntry{t, s}
				}
			}
			if t.Category == "database" && (len(c.dbs) == 0 || c.dbs[len(c.dbs)-1].t != t) {
				c.dbs = append(c.dbs, engineEntry{t, s})
			}
		}
	}
	// A service that runs a bundled database's image without an icon of its own (Cal.com's
	// postgres) shows that database's icon in the gallery, as Render adopts it when deploying.
	for _, t := range c.list {
		for i := range t.Services {
			if si := &t.Services[i]; si.Icon.Kind == "" && si.Image != "" {
				if _, bs := c.Adopt(si.Image); bs != nil {
					si.Icon = bs.Icon
				}
			}
		}
	}
	sort.SliceStable(c.list, func(i, j int) bool {
		if c.list[i].Order != c.list[j].Order {
			return c.list[i].Order < c.list[j].Order
		}
		return c.list[i].Title < c.list[j].Title
	})
	return c, nil
}

// List is every template, by Order then title.
func (c *Catalog) List() []*Template { return c.list }

// Get is the template with id, or nil.
func (c *Catalog) Get(id string) *Template { return c.byID[id] }

// Adopt is the bundled database service that runs image (any tag), or nils.
// Render's RenderInput.Adopt takes it.
func (c *Catalog) Adopt(image string) (*Template, *Service) {
	e, ok := c.byImage[Repo(image)]
	if !ok {
		return nil, nil
	}
	s := *e.s
	return e.t, &s
}

// Database is a database template and the database service it runs.
type Database struct {
	Template *Template
	Service  *Service
}

// Databases is every database template (category database) with its
// database service, in gallery order: what a database can be changed to.
func (c *Catalog) Databases() []Database {
	out := make([]Database, 0, len(c.dbs))
	for _, e := range c.dbs {
		s := *e.s
		out = append(out, Database{e.t, &s})
	}
	slices.SortStableFunc(out, func(a, b Database) int {
		return cmp.Or(cmp.Compare(a.Template.Order, b.Template.Order), cmp.Compare(a.Template.Title, b.Template.Title))
	})
	return out
}

// EngineOf is the explorer engine of an image (postgres, mysql, redis, mongo), or "".
func (c *Catalog) EngineOf(image string) string {
	if e, ok := c.byImage[Repo(image)]; ok {
		return e.s.Ext.Engine
	}
	return ""
}

// Repo is an image reference without tag, digest, docker.io/ or library/:
// "docker.io/library/postgres:17" → "postgres".
func Repo(image string) string {
	image, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(image)), "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	image = strings.TrimPrefix(image, "docker.io/")
	image = strings.TrimPrefix(image, "index.docker.io/")
	return strings.TrimPrefix(image, "library/")
}

// Tag is an image reference's tag, or "".
func Tag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[i+1:]
	}
	return ""
}
