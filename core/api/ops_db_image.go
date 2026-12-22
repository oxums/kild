package api

// Changing a database's image or type (D113, docs/08-data-and-storage.md
// "Image and type"). Within an engine the resource keeps its id, name,
// variables and backups and only its image changes (plus, for another product
// of the engine, its start command, ready check and template metadata). A new
// major version or another product may not read the old data files, so the
// switch can start on empty volumes and leave the old ones detached, data
// intact: back up, switch, deploy, restore. That is the dump-and-restore path
// Render ("new database" upgrade), Neon (new project) and Coolify's own
// Postgres upgrade script take, and why Railway refuses a manual major tag
// change on existing data. A type change (Postgres → MySQL) can't carry data
// at all: it stages a replacement through the template path (a fresh
// database, its own variables and volume), with the old database deleted and
// its volumes kept detached.

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/core/vars"
)

// Risks of an image switch.
const (
	riskNone    = "none"    // the same data files
	riskMajor   = "major"   // another major version: it may not read them (Postgres never does)
	riskProduct = "product" // another product of the engine (MySQL ↔ MariaDB, Redis ↔ Valkey ↔ Dragonfly)
	riskUnknown = "unknown" // an image Kild doesn't know
)

// ImageChoice is an image a database can switch to without changing engine.
type ImageChoice struct {
	Image      string `json:"image" doc:"A reference to stage: it keeps the running major version where the image has it."`
	Repo       string `json:"repo"`
	TemplateID string `json:"templateId"`
	Title      string `json:"title"`
	Note       string `json:"note,omitempty" doc:"What it adds."`
	Current    bool   `json:"current,omitempty" doc:"The repository it runs now."`
	Risk       string `json:"risk" enum:"none,major,product,unknown" doc:"none: the same data files. major: another major version, which may not read them (Postgres never does). product: another product of the engine (MySQL and MariaDB; Redis, Valkey and Dragonfly), whose files may not carry over. unknown: an image Kild doesn't know."`
}

// DBReference is a variable of another service that reads this database.
type DBReference struct {
	ResourceID string `json:"resourceId"`
	Resource   string `json:"resource" doc:"Its name."`
	Variable   string `json:"variable"`
	Key        string `json:"key" doc:"The database's variable it reads."`
}

// TypeChoice is a database type it can be replaced with; the data doesn't carry over.
type TypeChoice struct {
	TemplateID  string        `json:"templateId"`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Engine      string        `json:"engine,omitempty"`
	Icon        domain.Icon   `json:"icon,omitzero"`
	Breaks      []DBReference `json:"breaks" doc:"References to this database the new type doesn't export: they stop resolving."`
}

// DatabaseImages is what a database runs and can switch to.
type DatabaseImages struct {
	Image      string        `json:"image"`
	Repo       string        `json:"repo"`
	Tag        string        `json:"tag,omitempty"`
	Major      string        `json:"major,omitempty" doc:"The major version in the tag."`
	TemplateID string        `json:"templateId,omitempty" doc:"The bundled database template whose image it runs; empty when Kild doesn't know the image."`
	Engine     string        `json:"engine,omitempty"`
	Images     []ImageChoice `json:"images" doc:"Same engine: switching keeps the data where the files are compatible."`
	Types      []TypeChoice  `json:"types" doc:"Other engines: changing type starts from an empty database."`
	References []DBReference `json:"references" doc:"Variables of other services that read this database."`
	Volumes    []string      `json:"volumes" doc:"Names of the volumes it mounts: a fresh start or a type change leaves them detached, data intact."`
}

var digits = regexp.MustCompile(`\d+`)

// majorOf is the major version in an image's tag ("16-alpine", "pg17",
// "latest-pg17" → the number; "v2.2.0" → 2); "" when the tag has none.
func majorOf(image string) string { return digits.FindString(templates.Tag(image)) }

// imageRisk is how risky running img instead of cur is. own is the template
// cur's image belongs to ("" unknown); target is img's database template
// (nil unknown); engine is the database's engine.
func imageRisk(own string, target *templates.Database, engine, cur, img string) (string, error) {
	switch {
	case target != nil && target.Template.ID != own && (own != "" || engine != "") && (engine == "" || target.Service.Ext.Engine != engine):
		return "", problem(http.StatusUnprocessableEntity, "engine_mismatch", templates.Repo(img)+" is another kind of database",
			fmt.Sprintf("%s runs %s, a %s database; this one is %s. An image switch keeps the data files, which another engine can't read. Change the type instead (Settings › Image › Change type, or POST /v1/resources/{id}/database/replace): it starts an empty %s and keeps the old volume.",
				img, target.Template.Title, firstNonEmpty(target.Service.Ext.Engine, target.Template.Title), firstNonEmpty(engine, "another engine"), target.Template.Title))
	case target == nil || own == "":
		if templates.Repo(img) == templates.Repo(cur) && majorOf(img) == majorOf(cur) {
			return riskNone, nil
		}
		return riskUnknown, nil
	case target.Template.ID != own:
		return riskProduct, nil
	case majorOf(img) != majorOf(cur):
		return riskMajor, nil
	}
	return riskNone, nil
}

// dbFamily is the database template a resource's image belongs to and its engine.
func dbFamily(c *templates.Catalog, r *domain.Resource) (own *templates.Database, engine string) {
	if t, s := c.Adopt(specOf(r).imageRef()); s != nil {
		for _, d := range c.Databases() {
			if d.Template.ID == t.ID {
				own = &d
				break
			}
		}
		engine = s.Ext.Engine
	}
	if m := templateMeta(r); engine == "" && m != nil {
		engine = m.Engine
	}
	return own, engine
}

// databaseOf is the database template that runs img, or nil.
func databaseOf(c *templates.Catalog, img string) *templates.Database {
	t, s := c.Adopt(img)
	if s == nil {
		return nil
	}
	for _, d := range c.Databases() {
		if d.Template.ID == t.ID {
			return &d
		}
	}
	return nil
}

// imageChoices lists what a database running cur can switch to within its
// engine: its template's image and images (an extension's image keeps the
// major), then the engine's other products at their default image.
func imageChoices(c *templates.Catalog, own *templates.Database, engine, cur string, defaultImage func(*templates.Template) string) []ImageChoice {
	out := []ImageChoice{}
	if own == nil {
		return out
	}
	major := majorOf(cur)
	s := own.Service
	for _, repo := range append([]string{templates.Repo(s.Image)}, s.Ext.Images...) {
		repo = templates.Repo(repo)
		ch := ImageChoice{Repo: repo, TemplateID: own.Template.ID, Title: own.Template.Title, Note: s.Ext.ImageNotes[repo]}
		for _, x := range s.Ext.Extensions {
			if templates.Repo(x.Image) == repo {
				ch.Image = variantImage(x.Image, cur)
				ch.Note = firstNonEmpty(ch.Note, "Adds "+firstNonEmpty(x.Title, x.Name)+".")
			}
		}
		if ch.Image == "" {
			ch.Image = repo + ":" + firstNonEmpty(major, templates.Tag(defaultImage(own.Template)), "latest")
		}
		if ch.Current = repo == templates.Repo(cur); ch.Current {
			ch.Image = cur
		}
		ch.Risk, _ = imageRisk(own.Template.ID, own, engine, cur, ch.Image)
		out = append(out, ch)
	}
	if engine == "" {
		return out
	}
	for _, d := range c.Databases() {
		if d.Template.ID == own.Template.ID || d.Service.Ext.Engine != engine {
			continue
		}
		out = append(out, ImageChoice{Image: defaultImage(d.Template), Repo: templates.Repo(d.Service.Image), TemplateID: d.Template.ID, Title: d.Template.Title, Note: d.Template.Description, Risk: riskProduct})
	}
	return out
}

// typeChoices lists the database types of other engines, each with the
// references to this database it would break.
func typeChoices(c *templates.Catalog, own *templates.Database, engine string, refs []DBReference) []TypeChoice {
	out := []TypeChoice{}
	for _, d := range c.Databases() {
		if own != nil && d.Template.ID == own.Template.ID || engine != "" && d.Service.Ext.Engine == engine {
			continue
		}
		keys := map[string]bool{}
		for _, v := range d.Service.Env {
			keys[v.Name] = true
		}
		for k := range d.Service.Ext.Exports {
			keys[k] = true
		}
		tc := TypeChoice{TemplateID: d.Template.ID, Title: d.Template.Title, Description: d.Template.Description, Engine: d.Service.Ext.Engine, Icon: d.Template.Icon, Breaks: []DBReference{}}
		for _, ref := range refs {
			if !keys[ref.Key] && !isPlatformKey(ref.Key) {
				tc.Breaks = append(tc.Breaks, ref)
			}
		}
		out = append(out, tc)
	}
	return out
}

func isPlatformKey(k string) bool {
	return slices.ContainsFunc(vars.PlatformDefs, func(p vars.PlatformVar) bool { return p.Kind == "" && p.Name == k })
}

// dbReferences is every variable of another resource (but skip, its pooler)
// that reads database id, by resource name then variable.
func dbReferences(doc *domain.Document, id, skip string) []DBReference {
	res := vars.NewResolver(doc)
	out := []DBReference{}
	for oid, o := range doc.Resources {
		if oid == id || oid == skip || o == nil {
			continue
		}
		res.Edges(oid, func(from, to string) {
			if rid, key, _ := strings.Cut(to, "/"); rid == id {
				_, v, _ := strings.Cut(from, "/")
				out = append(out, DBReference{ResourceID: oid, Resource: o.Name, Variable: v, Key: key})
			}
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Resource != out[j].Resource {
			return out[i].Resource < out[j].Resource
		}
		return out[i].Variable < out[j].Variable
	})
	return out
}

var soleRef = regexp.MustCompile(`^\$\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}$`)

// switchVars is what a database switching product adds to its variables: an
// export both products have but read from differently named variables
// (MYSQLPASSWORD: MYSQL_ROOT_PASSWORD on MySQL, MARIADB_ROOT_PASSWORD on
// MariaDB) makes the new name a reference to the old one, since the data was
// initialised with the old value; every other variable the new product has
// and this one lacks is added as the template writes it. Nothing is removed.
func switchVars(have map[string]domain.Variable, want map[string]string) map[string]*string {
	out := map[string]*string{}
	for k, w := range want {
		h, ok := have[k]
		if !ok || vars.IsSealed(h) {
			continue
		}
		mw, mh := soleRef.FindStringSubmatch(w), soleRef.FindStringSubmatch(h.Value)
		if mw == nil || mh == nil || mw[1] == mh[1] {
			continue
		}
		if _, set := have[mw[1]]; !set {
			v := "${{ " + mh[1] + " }}"
			out[mw[1]] = &v
		}
	}
	for k, w := range want {
		_, set := have[k]
		if _, aliased := out[k]; !set && !aliased {
			out[k] = &w
		}
	}
	return out
}

// metaPatch replaces spec.template with m in a merge patch: keys old has and m lacks are removed.
func metaPatch(old, m *templates.Meta) map[string]any {
	out, was := map[string]any{}, map[string]any{}
	_ = remarshal(m, &out)
	_ = remarshal(old, &was)
	for k := range was {
		if _, ok := out[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

// riskDetail explains a risky switch: why, and what to do first.
func riskDetail(risk, name, cur, img, engine string) string {
	why := map[string]string{
		riskMajor:   fmt.Sprintf("%s runs %s; %s is another major version, which may not read the data files the old one wrote (Postgres refuses to start on them).", name, cur, img),
		riskProduct: fmt.Sprintf("%s and %s are different products of the %s engine. Their data files may not be compatible: MariaDB can't open a MySQL 8 data directory, and Valkey can't load a snapshot from Redis 7.4 or later.", templates.Repo(cur), templates.Repo(img), firstNonEmpty(engine, "same")),
		riskUnknown: fmt.Sprintf("Kild doesn't know %s, so it can't tell whether it reads the data %s wrote.", img, cur),
	}[risk]
	return why + " Take a backup first (Backups › Back up now): Kild's backups are a dump made with the engine's own tool (pg_dump, mysqldump, an RDB snapshot…), so they restore into another version or product, which a copy of the data files would not. " +
		"Then switch with freshVolume: it starts on an empty volume and keeps the current one in the environment, detached, with its data; deploy, and restore the backup into it. To confirm, send confirm: \"" + name + "\"."
}

// defaultImageFn renders a template's database image with its default inputs (version settings included).
func (s *Server) defaultImageFn(chain config.Chain) func(*templates.Template) string {
	return func(t *templates.Template) string {
		if p, err := s.render(t, &DeployTemplateInput{}, nil, chain); err == nil {
			for _, r := range p.Resources {
				if r.Kind == domain.KindDatabase {
					return r.Image
				}
			}
		}
		return ""
	}
}

// databaseImages is what GET …/database/images returns.
func (s *Server) databaseImages(ctx context.Context, e *domain.Environment, doc *domain.Document, id string, r *domain.Resource) (*DatabaseImages, error) {
	c, err := catalogOrFail()
	if err != nil {
		return nil, err
	}
	cur := specOf(r).imageRef()
	own, engine := dbFamily(c, r)
	pid, _ := poolerOf(doc, id)
	refs := dbReferences(doc, id, pid)
	v := &DatabaseImages{Image: cur, Repo: templates.Repo(cur), Tag: templates.Tag(cur), Major: majorOf(cur), Engine: engine, References: refs, Volumes: []string{},
		Images: imageChoices(c, own, engine, cur, s.defaultImageFn(s.envChain(ctx, e))), Types: typeChoices(c, own, engine, refs)}
	if own != nil {
		v.TemplateID = own.Template.ID
	}
	for _, va := range r.Volumes {
		if vr := doc.Resources[va.Volume]; vr != nil {
			v.Volumes = append(v.Volumes, vr.Name)
		}
	}
	return v, nil
}

// freshVolumes stages an empty volume for each volume r mounts (same path
// and size) and returns the mounts that use them, the new ids and the names
// of the volumes left detached.
func (s *Server) freshVolumes(ctx context.Context, p *auth.Principal, e *domain.Environment, doc *domain.Document, r *domain.Resource) ([]VolumeMount, []string, []string, error) {
	if len(r.Volumes) == 0 {
		return nil, nil, nil, nil
	}
	taken := map[string]bool{}
	for _, o := range doc.Resources {
		if o != nil {
			taken[strings.ToLower(o.Name)] = true
		}
	}
	plan := &templates.Plan{}
	var detached []string
	for _, va := range r.Volumes {
		old := doc.Resources[va.Volume]
		if old == nil {
			continue
		}
		name := old.Name
		for i := 2; taken[strings.ToLower(name)]; i++ {
			name = fmt.Sprintf("%s-%d", old.Name, i)
		}
		taken[strings.ToLower(name)] = true
		vr := templates.Resource{Key: va.Volume, Name: name, Kind: domain.KindVolume, Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
		if size := volumeSize(old); size > 0 { // shortcut: a volume in a size group gets its group's size as its own, not the group; join it in the volume's settings
			vr.Config = map[string]any{"sizeBytes": size}
		}
		plan.Resources = append(plan.Resources, vr)
		detached = append(detached, old.Name)
	}
	st, err := s.stagePlan(ctx, p, e, plan, &DeployTemplateInput{})
	if err != nil {
		return nil, nil, nil, err
	}
	var mounts []VolumeMount
	var made []string
	for _, va := range r.Volumes {
		if nid := st.IDs[va.Volume]; nid != "" {
			mounts = append(mounts, VolumeMount{Volume: nid, MountPath: va.MountPath})
			made = append(made, nid)
		}
	}
	return mounts, made, detached, nil
}

// switchImage stages database id running img.
func (s *Server) switchImage(ctx context.Context, p *auth.Principal, e *domain.Environment, id, img string, fresh bool, confirm string) (risk string, detached []string, cs *ChangesetView, err error) {
	img = strings.TrimSpace(img)
	if img == "" || strings.ContainsAny(img, " \t\n\"'$`") || templates.Repo(img) == "" {
		return "", nil, nil, fmt.Errorf("%w: image %q is not an image reference: write it as repository:tag, like postgres:17 or ghcr.io/owner/image:tag", store.ErrInvalid, img)
	}
	doc, err := s.draftOrHead(ctx, p, e)
	if err != nil {
		return "", nil, nil, err
	}
	r := doc.Resources[id]
	if r == nil {
		return "", nil, nil, fmt.Errorf("resource %s: %w (deleted in your draft)", id, store.ErrNotFound)
	}
	if r.Kind != domain.KindDatabase {
		return "", nil, nil, problem(http.StatusUnprocessableEntity, "not_a_database", r.Name+" isn't a database", "Change a service's image in its Settings › Source.")
	}
	c, err := catalogOrFail()
	if err != nil {
		return "", nil, nil, err
	}
	cur := specOf(r).imageRef()
	if img == cur {
		return "", nil, nil, problem(http.StatusConflict, "image_unchanged", r.Name+" already runs "+img, "Pick another image or tag.")
	}
	own, engine := dbFamily(c, r)
	target := databaseOf(c, img)
	ownID := ""
	if own != nil {
		ownID = own.Template.ID
	}
	if risk, err = imageRisk(ownID, target, engine, cur, img); err != nil {
		return "", nil, nil, err
	}
	if risk != riskNone && confirm != r.Name {
		return "", nil, nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Back up "+r.Name+" before this switch", riskDetail(risk, r.Name, cur, img, engine))
	}
	rp := &ResourcePatch{Source: &SourceView{Image: img}}
	if risk == riskProduct { // the new product's start command, ready check, login, variables and template metadata
		plan, err := s.render(target.Template, &DeployTemplateInput{}, nil, s.envChain(ctx, e))
		if err != nil {
			return "", nil, nil, err
		}
		i := slices.IndexFunc(plan.Resources, func(x templates.Resource) bool { return x.Kind == domain.KindDatabase })
		if i < 0 {
			return "", nil, nil, problem(http.StatusInternalServerError, "templates_broken", target.Template.Title+" has no database service", "This is a bug in this build: report it with `kild doctor --bundle`.")
		}
		to := plan.Resources[i]
		rp.Config = map[string]any{}
		for _, k := range []string{"startCommand", "healthcheckCommand", "superuserSetup"} {
			rp.Config[k] = to.Config[k] // nil when the new product has none: the old one's would fail there
		}
		rp.Variables = switchVars(r.Variables, to.Variables)
		if to.Meta != nil {
			rp.template = metaPatch(templateMeta(r), to.Meta)
		}
		if own != nil && r.Icon == own.Service.Icon {
			rp.Icon = &to.Icon
		}
	}
	var made []string
	if fresh {
		if rp.Volumes, made, detached, err = s.freshVolumes(ctx, p, e, doc, r); err != nil {
			return "", nil, nil, err
		}
	}
	ch := &changeIn{ID: e.ID}
	ch.Body.Op, ch.Body.ResourceID, ch.Body.Patch = "update", id, rp
	if cs, err = s.stage(ctx, p, e, ch); err != nil {
		for _, v := range made { // don't leave empty volumes staged for a switch that isn't
			_, _ = s.discard(ctx, p, e, v)
		}
		return "", nil, nil, err
	}
	return risk, detached, cs, nil
}

type replaceOut struct {
	ResourceID string            `json:"resourceId" doc:"The new database."`
	IDs        map[string]string `json:"ids" doc:"Resource id by plan key."`
	Detached   []string          `json:"detached" doc:"Volumes of the old database, left in the environment, detached, with their data."`
	Breaks     []DBReference     `json:"breaks" doc:"References that stop resolving: the new type doesn't export their key."`
	Notes      []string          `json:"notes"`
	Changeset  *ChangesetView    `json:"changeset"`
}

// replaceDatabase stages database id's replacement with template t: the old
// database (and its pooler) deleted, its volumes kept detached, the new one
// rendered as a fresh database in its place and under its name, and the
// services that waited on the old one waiting on the new one.
func (s *Server) replaceDatabase(ctx context.Context, p *auth.Principal, e *domain.Environment, id string, in *DeployTemplateInput, confirm string) (*replaceOut, error) {
	chain := s.envChain(ctx, e)
	t, err := s.loadTemplate(&DeployTemplateInput{TemplateID: in.TemplateID}, chain)
	if err != nil {
		return nil, err
	}
	c, err := catalogOrFail()
	if err != nil {
		return nil, err
	}
	doc, err := s.draftOrHead(ctx, p, e)
	if err != nil {
		return nil, err
	}
	r := doc.Resources[id]
	if r == nil {
		return nil, fmt.Errorf("resource %s: %w (deleted in your draft)", id, store.ErrNotFound)
	}
	if r.Kind != domain.KindDatabase {
		return nil, problem(http.StatusUnprocessableEntity, "not_a_database", r.Name+" isn't a database", "Only a database's type can be changed.")
	}
	own, engine := dbFamily(c, r)
	types := typeChoices(c, own, engine, nil)
	if !slices.ContainsFunc(types, func(tc TypeChoice) bool { return tc.TemplateID == t.ID }) {
		return nil, problem(http.StatusUnprocessableEntity, "same_engine", t.Title+" is the same kind of database",
			fmt.Sprintf("%s already runs a %s database, so switch its image instead (Settings › Image, or POST /v1/resources/{id}/database/image): that keeps the data. A type change is for another engine; GET /v1/resources/{id}/database/images lists both.", r.Name, firstNonEmpty(engine, t.Title)))
	}
	pid, _ := poolerOf(doc, id)
	refs := dbReferences(doc, id, pid)
	var breaks []DBReference
	for _, tc := range typeChoices(c, own, engine, refs) {
		if tc.TemplateID == t.ID {
			breaks = tc.Breaks
		}
	}
	var detached []string
	for _, va := range r.Volumes {
		if vr := doc.Resources[va.Volume]; vr != nil {
			detached = append(detached, vr.Name)
		}
	}
	if confirm != r.Name {
		detail := fmt.Sprintf("%s becomes an empty %s database: its data is not converted. Take a backup first (Backups › Back up now) if you may want it back; the old volume%s (%s) stay%s in the environment, detached, with the data. ",
			r.Name, t.Title, map[bool]string{true: "s"}[len(detached) != 1], strings.Join(detached, ", "), map[bool]string{false: "s"}[len(detached) != 1])
		if len(detached) == 0 {
			detail = fmt.Sprintf("%s becomes an empty %s database: its data is not converted, and it mounts no volume, so nothing of it is kept. Take a backup first (Backups › Back up now) if you may want it back. ", r.Name, t.Title)
		}
		if len(breaks) > 0 {
			list := make([]string, len(breaks))
			for i, b := range breaks {
				list[i] = b.Resource + "." + b.Variable + " (reads " + b.Key + ")"
			}
			detail += "These references stop resolving: " + strings.Join(list, ", ") + ". "
		}
		return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Type the database's name to change its type", detail+"To confirm, send confirm: \""+r.Name+"\".")
	}
	in.Name = firstNonEmpty(strings.TrimSpace(in.Name), r.Name)
	if layout, err := s.st.Layout(ctx, e.ProjectID); err == nil {
		if at, ok := layout[id]; ok {
			in.Position = &Position{X: at.X, Y: at.Y}
		}
	}
	rest := *doc // its name is free once it is deleted
	rest.Resources = maps.Clone(doc.Resources)
	delete(rest.Resources, id)
	delete(rest.Resources, pid)
	plan, err := s.renderWith(ctx, t, in, &rest, chain)
	if err != nil {
		return nil, err
	}
	gone := slices.DeleteFunc([]string{id, pid}, func(x string) bool { return x == "" })
	waiting := dependentsOf(doc, gone...) // services that start after it (or its pooler)
	for _, del := range []string{pid, id} {
		if del == "" {
			continue
		}
		ch := &changeIn{ID: e.ID}
		ch.Body.Op, ch.Body.ResourceID, ch.Body.RemoveDependencies = "delete", del, true // repointed at the new database below
		if _, err := s.stage(ctx, p, e, ch); err != nil {
			if del == id && pid != "" {
				_, _ = s.discard(ctx, p, e, pid)
			}
			return nil, err
		}
	}
	undo := func() {
		for _, del := range []string{id, pid} {
			if del != "" {
				_, _ = s.discard(ctx, p, e, del)
			}
		}
	}
	st, err := s.stagePlan(ctx, p, e, plan, in)
	if err != nil {
		undo()
		return nil, err
	}
	nid := st.IDs[plan.Resources[0].Key]
	cs, failed := s.repoint(ctx, p, e, doc, waiting, gone, nid)
	if cs == nil {
		cs = st.Changeset
	}
	st.Plan.Notes = append(st.Plan.Notes, failed...)
	if breaks == nil {
		breaks = []DBReference{}
	}
	if detached == nil {
		detached = []string{}
	}
	return &replaceOut{ResourceID: nid, IDs: st.IDs, Detached: detached, Breaks: breaks, Notes: st.Plan.Notes, Changeset: cs}, nil
}

// dependentsOf is the dependsOn list of every resource outside ids that waits for one of them.
func dependentsOf(doc *domain.Document, ids ...string) map[string][]domain.Dependency {
	out := map[string][]domain.Dependency{}
	for oid, o := range doc.Resources {
		if o != nil && !slices.Contains(ids, oid) && slices.ContainsFunc(o.DependsOn, func(d domain.Dependency) bool { return slices.Contains(ids, d.Service) }) {
			out[oid] = o.DependsOn
		}
	}
	return out
}

// repoint stages each waiting resource's dependsOn with ids replaced by to
// (once), after those were deleted with removeDependencies. It writes the
// draft directly, as stagePlan does: an instant apply would check the edit
// against the head revision, where to doesn't exist yet. It returns the
// changeset (nil if nothing waited) and, as notes, what it couldn't stage.
func (s *Server) repoint(ctx context.Context, p *auth.Principal, e *domain.Environment, doc *domain.Document, waiting map[string][]domain.Dependency, ids []string, to string) (*ChangesetView, []string) {
	if len(waiting) == 0 {
		return nil, nil
	}
	var out *ChangesetView
	var failed []string
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, e.ID, p.User.ID)
		if err != nil {
			return err
		}
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		for oid, deps := range waiting {
			next := []domain.Dependency{}
			for _, d := range deps {
				if slices.Contains(ids, d.Service) {
					d.Service = to
				}
				if !slices.ContainsFunc(next, func(x domain.Dependency) bool { return x.Service == d.Service }) {
					next = append(next, d)
				}
			}
			cur := draft.Resources[oid]
			if cur == nil {
				continue
			}
			mp, err := mergePatchOf(draft, oid, cur, &ResourcePatch{DependsOn: &next}, s.serviceVolumeLimit(e), s.usedFn(e.ID))
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s no longer waits for the deleted resource and couldn't be set to wait for its replacement (%v): set it in its Settings › Starts after", cur.Name, err))
				continue
			}
			if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: oid, Op: domain.PatchUpdate, Value: mustJSON(mp)}); err != nil {
				return err
			}
		}
		out, err = s.publishDraft(ctx, tx, e, cs)
		return err
	})
	if err != nil {
		failed = append(failed, fmt.Sprintf("the services that waited for the deleted resource couldn't be set to wait for its replacement (%v): set them in their Settings › Starts after", err))
	}
	return out, failed
}

func (s *Server) registerDatabaseImage() {
	tags := []string{"Databases"}

	huma.Register(s.api, huma.Operation{OperationID: "list-database-images", Method: http.MethodGet, Path: "/v1/resources/{id}/database/images", Tags: tags,
		Summary: "What a database runs and can switch to",
		Description: "The image it runs (repository, tag, major version); images of the same engine it can switch to, each with what it adds and how risky it is for the data; the database types of other engines, each with the references to this database it would break; " +
			"the variables of other services that read this database, and the volumes it mounts. Uses your draft when you have one."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body *DatabaseImages }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			r := doc.Resources[in.ID]
			if r == nil || r.Kind != domain.KindDatabase {
				return nil, s.fail(fmt.Errorf("database %s: %w (deleted in your draft, or not a database)", in.ID, store.ErrNotFound))
			}
			v, err := s.databaseImages(ctx, e, doc, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *DatabaseImages }{v}, nil
		})

	type switchIn struct {
		ID   string `path:"id" doc:"The database."`
		Body struct {
			Image       string `json:"image" minLength:"1" maxLength:"512" doc:"The image to run, repository:tag. Another engine's image is refused: change the type instead."`
			FreshVolume bool   `json:"freshVolume,omitempty" doc:"Start on empty volumes (same paths and sizes); the current ones stay in the environment, detached, with their data. For a new major version or another product: restore a backup into it after the deploy."`
			Confirm     string `json:"confirm,omitempty" doc:"The database's name: needed when the switch is risky (another major version, another product, or an image Kild doesn't know)."`
		}
	}
	type switchOut struct {
		Body struct {
			Image     string         `json:"image"`
			Risk      string         `json:"risk" enum:"none,major,product,unknown"`
			Detached  []string       `json:"detached" doc:"Volumes left detached (freshVolume)."`
			Changeset *ChangesetView `json:"changeset"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "switch-database-image", Method: http.MethodPost, Path: "/v1/resources/{id}/database/image", Tags: tags,
		Summary: "Switch a database's image within its engine",
		Description: "Stages the image (Postgres → pgvector, a new tag, Redis → Valkey…) in your draft; deploy to apply. Another product of the engine also gets that product's start command, ready check, login and variables (a reference to the old password where the names differ). " +
			"A risky switch (another major version or product, or an unknown image) answers 428 confirmation_required with why and what to do until confirm is the database's name. With freshVolume it starts on empty volumes and keeps the old ones detached."},
		func(ctx context.Context, in *switchIn) (*switchOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			risk, detached, cs, err := s.switchImage(ctx, p, e, in.ID, in.Body.Image, in.Body.FreshVolume, in.Body.Confirm)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &switchOut{}
			out.Body.Image, out.Body.Risk, out.Body.Detached, out.Body.Changeset = strings.TrimSpace(in.Body.Image), risk, detached, cs
			if out.Body.Detached == nil {
				out.Body.Detached = []string{}
			}
			return out, nil
		})

	type replaceIn struct {
		ID   string `path:"id" doc:"The database."`
		Body struct {
			TemplateID string            `json:"templateId" minLength:"1" doc:"A database template of another engine (GET …/database/images lists them as types)."`
			Values     map[string]string `json:"values,omitempty" doc:"The template's inputs (VERSION…); missing ones take their defaults."`
			Name       string            `json:"name,omitempty" maxLength:"100" doc:"The new database's name; empty keeps this one's, so ${{ name.KEY }} references keep resolving where the new type exports KEY."`
			Confirm    string            `json:"confirm,omitempty" doc:"This database's name, typed."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "replace-database", Method: http.MethodPost, Path: "/v1/resources/{id}/database/replace", Tags: tags,
		Summary: "Change a database's type",
		Description: "Stages a fresh database of another engine (Postgres → MySQL) in this one's place, through the template path: the old database and its pooler are deleted, its volumes stay in the environment detached with the data, the new one takes its name and position, and services that started after it start after the new one. " +
			"The data is not converted. Without confirm (the database's name) it answers 428 confirmation_required listing the references that would stop resolving. Deploy to apply; deploying asks once more because it deletes a resource."},
		func(ctx context.Context, in *replaceIn) (*struct{ Body *replaceOut }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, _, _, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.replaceDatabase(ctx, p, e, in.ID, &DeployTemplateInput{TemplateID: in.Body.TemplateID, Values: in.Body.Values, Name: in.Body.Name}, in.Body.Confirm)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *replaceOut }{out}, nil
		})
}
