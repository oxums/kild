package api

// Importing a Spin application (D367): POST /v1/imports/spin reads a
// spin.toml (core/imports/spin), shows what every part of it becomes, and with
// apply stages it in the caller's draft. The preview changes nothing; its
// planHash covers everything it was made from, so what is staged is what was
// looked at (as Terraform applies a saved plan).
//
// What an import made carries spec.import: the application, the key of the
// row, and a short hash of each value as the import wrote it. It lives in the
// resource and not in a table, so it follows renames, copies of an environment
// and rollbacks. A value whose hash still fits is the import's to update; any
// other was changed by a person and stays.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	sqlapi "github.com/lu2000luk/kild/core/dataapi/sql"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/flags"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/imports"
	"github.com/lu2000luk/kild/core/imports/spin"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/core/vars"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
)

var (
	setSpinMaxBytes = config.NewInt("imports.spin.max_bytes", 256<<10, config.UnitOf("B"), config.Range(1024, 4<<20), config.IsAdvanced(),
		config.Desc("Spin manifest size", "The largest spin.toml an import reads."))
	setSpinMaxComponents = config.NewInt("imports.spin.max_components", 100, config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Spin components", "The most components a Spin application may have to be imported. Each becomes a function."))
	setSpinMaxEntries = config.NewInt("imports.spin.max_entries", 500, config.Range(1, 10_000), config.IsAdvanced(),
		config.Desc("Spin variables and triggers", "The most variables, and the most triggers, a Spin application may have to be imported."))
	setSpinTimeout = config.NewDuration("imports.spin.read_timeout", 2*time.Minute, config.UnitOf("ms"), config.Range(5_000, 600_000),
		config.Desc("Spin import timeout", "How long an import may take to read a Spin application: its repository, and each component from its registry or address."))
	setSpinMaxDisk = config.NewInt("imports.spin.max_disk", 1<<30, config.UnitOf("B"), config.Range(16<<20, 1<<40), config.IsAdvanced(),
		config.Desc("Spin import disk", "How much one import may write to the server's temporary folder while it reads a repository and components. It is deleted when the import ends."))
	setSpinRedirects = config.NewInt("imports.spin.max_redirects", 5, config.Range(0, 20), config.IsAdvanced(),
		config.Desc("Spin import redirects", "How many redirects an import follows from the address of a repository or a component. Each address is checked like the first one."))
	setSpinParallel = config.NewInt("imports.spin.parallel", 4, config.Range(1, 100), config.IsAdvanced(),
		config.Desc("Spin imports at once", "How many Spin applications the server reads at the same time. More are asked to try again."))
)

// SpinImportRepository is where the application is.
type SpinImportRepository struct {
	URL    string `json:"url" minLength:"1" maxLength:"500" doc:"As source providers name it (github.com/owner/name) or a clone URL."`
	Branch string `json:"branch,omitempty" maxLength:"250" pattern:"^([^\\s~^:?*\\[\\\\-][^\\s~^:?*\\[\\\\]*)?$" doc:"Empty: the default branch."`
	Path   string `json:"path,omitempty" maxLength:"1000" doc:"The spin.toml, or its folder. Empty: the root."`
}

// SpinImportInput is a Spin application, and what the user decided about it.
type SpinImportInput struct {
	EnvironmentID string                `json:"environmentId"`
	Repository    *SpinImportRepository `json:"repository,omitempty" doc:"Give this or manifest."`
	Manifest      string                `json:"manifest,omitempty" maxLength:"4194304" doc:"The text of a spin.toml. Components whose source is a file cannot be imported from it, since the file is not there."`
	Values        map[string]string     `json:"values,omitempty" writeOnly:"true" doc:"Values of the application's variables, by their name in spin.toml. Those of secret ones are sealed. They may hold references like ${{ Postgres.DATABASE_URL }}."`
	Skip          []string              `json:"skip,omitempty" maxItems:"2000" doc:"Keys of optional rows to leave out: component/<id>, database/<engine>. Absent: as at the last import."`
	Apply         bool                  `json:"apply,omitempty" doc:"Stage it in your draft. False: only the preview."`
	PlanHash      string                `json:"planHash,omitempty" doc:"With apply: the planHash of the preview you looked at. 409 when anything changed since."`
}

// SpinImportCheck says whether a component runs here.
type SpinImportCheck struct {
	State   string                `json:"state" enum:"runs,missing,unread,login" doc:"runs: the runner has everything the component asks for. missing: it does not, so the component is not imported. unread: its code could not be read now, and the first deployment checks it. login: its registry wants a login Kild does not have."`
	Text    string                `json:"text"`
	Missing []functions.WitImport `json:"missing" nullable:"false" doc:"The interfaces the runner does not have."`
}

// SpinImportValue is a variable the user can fill in.
type SpinImportValue struct {
	Variable string `json:"variable" doc:"Its key in values."`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required" doc:"The import is refused without it."`
	Filled   bool   `json:"filled" doc:"It has a value: one you sent, or the one in the environment."`
	Default  string `json:"default,omitempty" doc:"What the file says. Never that of a secret."`
}

// SpinImportRow is one part of the application.
type SpinImportRow struct {
	Key        string           `json:"key" doc:"Stable: component/api, kv/default, database/postgres, variable/api_key."`
	Group      string           `json:"group" enum:"becomes,needs,lost" doc:"becomes: Kild has it. needs: a variable without a value. lost: it has no counterpart."`
	Kind       string           `json:"kind" enum:"function,kv,database,variable,other"`
	Title      string           `json:"title"`
	Detail     string           `json:"detail,omitempty" doc:"What it becomes."`
	Action     string           `json:"action" enum:"create,update,unchanged,skip,none" doc:"What applying does. none: nothing, and reason says why."`
	ResourceID string           `json:"resourceId,omitempty" doc:"What an earlier import made of it."`
	Reason     string           `json:"reason,omitempty"`
	Fix        string           `json:"fix,omitempty"`
	Notes      []string         `json:"notes" nullable:"false"`
	Optional   bool             `json:"optional" doc:"May be named in skip."`
	Check      *SpinImportCheck `json:"check,omitempty"`
	Value      *SpinImportValue `json:"value,omitempty"`
	Line       int              `json:"line,omitempty" doc:"Where it is in the file."`
}

// SpinImportPreview is what the application becomes.
type SpinImportPreview struct {
	App      string          `json:"app"`
	Version  int             `json:"version" doc:"Of the manifest: 1 or 2."`
	Commit   string          `json:"commit,omitempty"`
	PlanHash string          `json:"planHash"`
	Rows     []SpinImportRow `json:"rows" nullable:"false"`
	Notes    []string        `json:"notes" nullable:"false" doc:"About the file as a whole."`
	Applied  bool            `json:"applied"`

	Report imports.ImportReport `json:"report" doc:"What did not come along, what to check and what was left out: POST /v1/imports/failures makes a text file of it."`

	Changeset *ChangesetView `json:"changeset,omitempty" doc:"With apply: your draft."`
}

// flagSpin switches the import. What was imported stays and runs on.
var flagSpin = flags.Define("spin", true, flags.Beta, "Spin applications",
	"Import a Spin application: its components become WebAssembly functions, its stores and databases Kild's own.")

func (s *Server) registerSpinImport(tags []string) {
	type spinImportIn struct {
		Body SpinImportInput
	}
	huma.Register(s.api, huma.Operation{OperationID: "import-spin", Method: http.MethodPost, Path: "/v1/imports/spin", Tags: tags, MaxBodyBytes: 8 << 20, // the largest imports.spin.max_bytes, as JSON
		Summary: "Import a Spin application",
		Description: "Reads a spin.toml from a repository or from text and says what each part becomes: a WebAssembly function per component, key-value stores, databases, variables, and what has no counterpart and why. " +
			"Changes nothing until apply is true: then everything is staged in your draft changeset, and deploys when you apply that. Send the preview's planHash with it. " +
			"Importing the same application again updates what the last import made, keeps what was changed since, and never deletes."},
		func(ctx context.Context, in *spinImportIn) (*struct{ Body SpinImportPreview }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, err := s.Authz.Env(ctx, p, authz.Stage, in.Body.EnvironmentID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !flagSpin.On(s.cfg, s.envChain(ctx, e)) {
				return nil, problem(http.StatusNotFound, "feature_off", "Importing Spin applications is turned off", "An admin turned flags.spin off for this project or instance. Turn it on: kild config set flags.spin true.")
			}
			defer s.spinImports.Add(-1)
			if n := setSpinParallel.Get(s.cfg, config.Instance); int(s.spinImports.Add(1)) > n {
				return nil, huma.ErrorWithHeaders(problem(http.StatusTooManyRequests, "imports_busy", "Other imports are running",
					fmt.Sprintf("The server reads at most %d Spin applications at the same time (imports.spin.parallel). Try again in a minute, or have an admin raise it.", n)), http.Header{"Retry-After": {"30"}})
			}
			dir, err := os.MkdirTemp("", "kild-spin-")
			if err != nil {
				return nil, s.fail(err)
			}
			defer func() { _ = os.RemoveAll(dir) }() // best effort
			im := &spinImport{s: s, p: p, e: e, pr: pr, in: &in.Body, dir: dir, homes: map[string][2]string{}}
			if err := im.plan(ctx); err != nil {
				return nil, s.fail(err)
			}
			if in.Body.Apply {
				if err := im.apply(ctx); err != nil {
					return nil, s.fail(err)
				}
			}
			return &struct{ Body SpinImportPreview }{im.out}, nil
		})
}

// spinMark is spec.import of what an import made.
type spinMark struct {
	From string            `json:"from"` // "spin"
	App  string            `json:"app"`
	Key  string            `json:"key"`
	Was  map[string]string `json:"was,omitempty"`  // field → hash of what the import wrote
	Vars map[string]string `json:"vars,omitempty"` // functions: app variable → hash of the default written to its shared variable; "" for a secret
	Skip []string          `json:"skip,omitempty"` // functions: what was left out
}

func spinMarkOf(r *domain.Resource) *spinMark {
	var w struct {
		Import *spinMark `json:"import"`
	}
	if r == nil || json.Unmarshal(r.Spec, &w) != nil || w.Import == nil || w.Import.From != "spin" {
		return nil
	}
	return w.Import
}

func shortHash(v any) string {
	h := sha256.Sum256(mustJSON(v))
	return hex.EncodeToString(h[:8])
}

// spinImport is one request.
type spinImport struct {
	s    *Server
	p    *auth.Principal
	e    *domain.Environment
	pr   *domain.Project
	in   *SpinImportInput
	dir  string // temporary files
	repo *repoReader
	file string // the manifest in the repository

	app    *spin.App
	doc    *domain.Document
	runner string
	caps   *functionv1.Capabilities
	marks  map[string]string // row key → resource id
	skip   map[string]bool
	srcs   map[string]*spinSource
	homes  map[string][2]string
	names  map[string]string // row key → resource name
	ids    map[string]string // row key → resource id, for apply
	dbs    map[string]*templates.Plan
	binds  map[string]spin.Bind
	m      *spin.Plan
	out    SpinImportPreview
	rawSum string // of the manifest
}

func spinProblem(detail string) error {
	return problem(http.StatusUnprocessableEntity, "import_failed", "That Spin application can't be imported", detail)
}

// plan does everything but writing.
func (im *spinImport) plan(ctx context.Context) error {
	s, in := im.s, im.in
	if (in.Repository == nil) == (in.Manifest == "") {
		return spinProblem("Give a repository or the text of a spin.toml, one of the two.")
	}
	timeout := setSpinTimeout.Get(s.cfg, config.Instance)
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rctx, stop := boundDisk(rctx, im.dir, int64(setSpinMaxDisk.Get(s.cfg, config.Instance)))
	defer stop()
	tooMuch := func() error {
		if context.Cause(rctx) != errSpinDisk { //nolint:errorlint // set as it is
			return nil
		}
		return spinProblem(fmt.Sprintf("Its repository and components need more than %d MB of the server's disk (imports.spin.max_disk). Commit less to the repository, leave components out, or have an admin raise it.", setSpinMaxDisk.Get(s.cfg, config.Instance)>>20))
	}
	raw := []byte(in.Manifest)
	if in.Repository != nil {
		if err := s.repoGate(ctx, im.p, im.e.ProjectID, []string{in.Repository.URL}); err != nil {
			return err
		}
		var err error
		if raw, err = im.readManifest(rctx); err != nil {
			if perr := tooMuch(); perr != nil {
				return perr
			}
			if rctx.Err() != nil && ctx.Err() == nil {
				return spinProblem(fmt.Sprintf("The repository did not answer within imports.spin.read_timeout (%s). Try again, or have an admin raise it.", timeout))
			}
			return spinProblem(sentence(err.Error()))
		}
		im.out.Commit = im.repo.commit
	}
	app, err := spin.Parse(raw, spin.Limits{MaxBytes: setSpinMaxBytes.Get(s.cfg, config.Instance), MaxComponents: setSpinMaxComponents.Get(s.cfg, config.Instance), MaxEntries: setSpinMaxEntries.Get(s.cfg, config.Instance)})
	if err != nil {
		return spinProblem(sentence(err.Error()))
	}
	im.app = app
	im.out.App, im.out.Version = app.Name, app.Version
	for k := range in.Values {
		if !slices.ContainsFunc(app.Variables, func(v spin.Variable) bool { return v.Name == k }) {
			return spinProblem(fmt.Sprintf("values has %q, which is not a variable of this application. Use the names under [variables] in spin.toml.", spin.Clean(k)))
		}
	}
	if im.doc, err = s.draftOrHead(ctx, im.p, im.e); err != nil {
		return err
	}
	if err := im.pickRunner(ctx); err != nil {
		return err
	}
	im.marks = im.marked(im.doc)
	im.readSkip()
	im.sources(rctx)
	if err := tooMuch(); err != nil {
		return err
	}
	if err := im.name(ctx); err != nil {
		return err
	}
	im.m = app.Map(im.options(ctx))
	if err := im.rows(ctx); err != nil {
		return err
	}
	im.out.Report = spinReport(&im.out)
	im.out.PlanHash = im.hash(raw, im.doc, nil)
	return nil
}

// spinReport is the rows a person still has something to do about.
func spinReport(p *SpinImportPreview) imports.ImportReport {
	r := imports.ImportReport{From: "spin", Project: p.App, Failed: []imports.Unmapped{}, Notes: []string{}, LeftOut: []string{}}
	for _, row := range p.Rows {
		note := func(s string) { r.Notes = append(r.Notes, row.Title+": "+s) }
		switch {
		case row.Action == "skip":
			r.LeftOut = append(r.LeftOut, row.Title)
		case row.Group == "lost":
			item := row.Title
			if row.Kind == "function" {
				item += ": the component"
			}
			if row.Line > 0 {
				item += fmt.Sprintf(" (line %d of spin.toml)", row.Line)
			}
			why := row.Reason + " Fix: " + row.Fix
			if row.Check != nil {
				for _, m := range row.Check.Missing {
					why += " " + sentence(strings.Join(slices.DeleteFunc([]string{m.Name, m.Cause, m.Fix}, func(s string) bool { return s == "" }), ": "))
				}
			}
			r.Failed = append(r.Failed, imports.Unmapped{Item: item, Why: why})
		case row.Group == "needs":
			note("it has no value yet. Give it one under Shared variables.")
		case row.Kind == "variable": // its notes are the file's description of it
		default:
			if row.Check != nil && (row.Check.State == checkUnread || row.Check.State == checkLogin) {
				note(row.Check.Text)
			}
			if row.Action == "create" && (row.Kind == "kv" || row.Kind == "database") {
				note("it starts empty. Copy the data yourself if you need it.")
			}
			for _, n := range row.Notes {
				note(n)
			}
		}
	}
	r.Notes = append(r.Notes, p.Notes...)
	return r
}

// sentence is an error as the text of a problem.
func sentence(s string) string {
	if s == "" {
		return s
	}
	if first, _, _ := strings.Cut(s, " "); s[0] < utf8.RuneSelf && !strings.ContainsAny(first, "./:") { // not a file or a host
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// pickRunner takes the function runner of the environment when it runs components, else the first that does.
func (im *spinImport) pickRunner(ctx context.Context) error {
	s := im.s
	var ids []string
	if id, err := s.fn.Runner(ctx, s.envChain(ctx, im.e), im.doc, nil); err == nil {
		ids = append(ids, id)
	}
	list, err := s.fn.Runners(ctx)
	if err != nil {
		return err
	}
	for _, ci := range list {
		if ci.Enabled {
			ids = append(ids, ci.ID)
		}
	}
	for _, id := range ids {
		if caps, err := s.fn.Capabilities(ctx, id); err == nil && caps.Artifacts {
			im.runner, im.caps = id, caps
			return nil
		}
	}
	return problem(http.StatusConflict, "no_wasm_runner", "No runner for WebAssembly", "A Spin application becomes WebAssembly functions, and no function runner here runs those, or it does not answer. An admin adds f/wasm in Settings → Components.")
}

// spinKeys is what the row of a resource begins with. A spec is anybody's to write, so a mark on another kind counts for nothing.
var spinKeys = map[domain.ResourceKind]string{domain.KindFunction: "component", domain.KindKV: "kv", domain.KindDatabase: "database"}

// marked are the resources an earlier import of this application made, by row key. Of a copy and its original, the older one counts.
func (im *spinImport) marked(doc *domain.Document) map[string]string {
	out := map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(doc.Resources)) {
		r := doc.Resources[id]
		if m := spinMarkOf(r); m != nil && m.App == im.app.Name && out[m.Key] == "" && strings.HasPrefix(m.Key, spinKeys[r.Kind]+"/") {
			out[m.Key] = id
		}
	}
	return out
}

func (im *spinImport) readSkip() {
	im.skip = map[string]bool{}
	list := im.in.Skip
	if list == nil {
		for _, id := range im.marks {
			list = append(list, spinMarkOf(im.doc.Resources[id]).Skip...)
		}
	}
	for _, k := range list {
		im.skip[k] = true
	}
}

var notUpper = regexp.MustCompile(`[^A-Z0-9]+`)

// sharedName is the environment variable an application variable becomes: with the application's name, so two applications do not share one by accident.
func (im *spinImport) sharedName(variable string) string {
	app := strings.Trim(notUpper.ReplaceAllString(strings.ToUpper(im.app.Name), "_"), "_")
	name := app + "_" + strings.ToUpper(variable)
	if vars.ValidateName(name) != nil {
		name = "APP_" + name
	}
	return name
}

// value is what an application variable has: sent, or in the environment.
func (im *spinImport) value(name string) (v string, sealed, ok bool) {
	if v, ok := im.in.Values[name]; ok && v != "" {
		return v, false, true
	}
	cur, ok := im.doc.SharedVariables[im.sharedName(name)]
	return cur.Value, vars.IsSealed(cur), ok && (cur.Value != "" || cur.SecretRef != "")
}

// name gives everything the import may make a name, and drops the bindings to databases the caller does not want.
func (im *spinImport) name(ctx context.Context) error {
	taken := map[string]bool{}
	for _, r := range im.doc.Resources {
		taken[strings.ToLower(r.Name)] = true
	}
	im.names, im.dbs, im.binds = map[string]string{}, map[string]*templates.Plan{}, im.app.Binds()
	free := func(key string, want ...string) {
		if id := im.marks[key]; id != "" {
			im.names[key] = im.doc.Resources[id].Name
			return
		}
		n := want[0]
		for i := 1; taken[strings.ToLower(n)]; i++ {
			if n = fmt.Sprintf("%s-%d", want[len(want)-1], i); i < len(want) {
				n = want[i]
			}
		}
		taken[strings.ToLower(n)] = true
		im.names[key] = n
	}
	app := strings.Trim(strings.ToLower(notUpper.ReplaceAllString(strings.ToUpper(im.app.Name), "-")), "-")
	for _, c := range im.app.Components {
		free("component/"+c.ID, c.ID, app+"-"+c.ID)
		for _, l := range c.KV {
			if im.names["kv/"+l] == "" {
				free("kv/"+l, app+"-"+l)
			}
		}
	}
	for v, b := range im.binds {
		if _, _, has := im.value(v); has || im.skip["database/"+b.Engine] {
			delete(im.binds, v)
		}
	}
	chain := im.s.envChain(ctx, im.e)
	for _, b := range im.binds {
		key := "database/" + b.Engine
		if im.names[key] != "" {
			continue
		}
		if id := im.marks[key]; id != "" {
			im.names[key] = im.doc.Resources[id].Name
			continue
		}
		c, err := catalogOrFail()
		if err != nil {
			return err
		}
		t := c.Get(b.Engine)
		if t == nil {
			return fmt.Errorf("the %s template is missing", b.Engine)
		}
		plan, err := im.s.render(t, &DeployTemplateInput{}, im.doc, chain)
		if err != nil {
			return err
		}
		for _, r := range plan.Resources {
			if r.Kind == domain.KindDatabase {
				im.names[key] = r.Name
			}
		}
		im.dbs[b.Engine] = plan
	}
	return nil
}

func (im *spinImport) options(ctx context.Context) spin.Options {
	outOf := map[string]bool{}
	for _, c := range im.app.Components {
		s := im.srcs[c.ID]
		outOf[c.ID] = s == nil || s.reason != ""
	}
	var caps *router.Caps
	return spin.Options{
		Out: outOf, Binds: im.binds, Shared: im.sharedName,
		Value: func(n string) (string, bool) {
			if i := slices.IndexFunc(im.app.Variables, func(v spin.Variable) bool { return v.Name == n }); i < 0 || im.app.Variables[i].Secret {
				return "", false
			}
			if v, sealed, ok := im.value(n); ok {
				return v, !sealed
			}
			for _, v := range im.app.Variables {
				if v.Name == n {
					return v.Default, v.HasDefault
				}
			}
			return "", false
		},
		Store: func(l string) string {
			if im.s.kvOn(im.e.ProjectID) != nil {
				return ""
			}
			return im.names["kv/"+l]
		},
		DB: func(engine string) string { return im.names["database/"+engine] },
		Rules: func(_ string, rs []router.Rule) error {
			if caps == nil {
				c := im.s.routerCaps(ctx)
				caps = &c
			}
			return router.Validate(rs, im.s.edge.Limits(config.Instance), *caps, nil)
		},
	}
}

// hash is over everything the preview was made from but the values the caller typed: the file, the commit, what was
// found of each component, what was left out, and what the environment has. Resources in without were staged by this import.
func (im *spinImport) hash(raw []byte, doc *domain.Document, without map[string]bool) string {
	h := sha256.New()
	add := func(v any) { _ = json.NewEncoder(h).Encode(v) } // a hash does not fail
	if raw != nil {
		sum := sha256.Sum256(raw)
		im.rawSum = hex.EncodeToString(sum[:])
	}
	add([]any{im.rawSum, im.out.Commit, slices.Sorted(maps.Keys(im.skip)), im.runner, im.caps.GetImports()})
	for _, c := range im.app.Components {
		if s := im.srcs[c.ID]; s != nil {
			add([]any{c.ID, s.src, s.digest, s.check.State, len(s.check.Missing), s.reason != ""}) // not the texts: an error's words differ from one try to the next
		}
	}
	marks := im.marked(doc)
	for _, k := range slices.Sorted(maps.Keys(marks)) {
		if !without[marks[k]] {
			add([]any{k, marks[k], doc.Resources[marks[k]]})
		}
	}
	names := []string{}
	for id, r := range doc.Resources {
		if !without[id] {
			names = append(names, r.Name)
		}
	}
	slices.Sort(names)
	add(names)
	for _, v := range im.app.Variables {
		if cur, ok := doc.SharedVariables[im.sharedName(v.Name)]; ok {
			add([]any{v.Name, cur})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---- what a function becomes ----

// fields are the parts of a function an import writes, one by one, so each can be kept or updated.
func (im *spinImport) fields(f *spin.Function, id func(component string) string) map[string]any {
	src := im.srcs[f.ID]
	out := map[string]any{"public": f.Public, "net": f.Net, "schedules": f.Schedules, "rules": []router.Rule{}, "source": src.digest}
	if f.Schedules == nil {
		out["schedules"] = []functions.Schedule{}
	}
	if src.src != nil {
		out["source"] = *src.src
	}
	rules := []router.Rule{}
	for _, r := range f.Rules {
		r.Then.Service = id(r.Then.Service)
		rules = append(rules, r)
	}
	out["rules"] = rules
	for k, v := range f.Vars {
		out["var/"+k] = v
	}
	return out
}

func fnRules(r *domain.Resource) (ours, others []router.Rule) {
	var cfg struct {
		Config struct {
			Rules []router.Rule `json:"routerRules"`
		} `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &cfg) // no rules
	ours = []router.Rule{}
	for _, x := range cfg.Config.Rules {
		if strings.HasPrefix(x.ID, spin.RulePrefix) {
			ours = append(ours, x)
		} else {
			others = append(others, x)
		}
	}
	return ours, others
}

// current is fields of a function that is there.
func currentFields(r *domain.Resource) map[string]any {
	sp := functions.Of(r)
	ours, _ := fnRules(r)
	out := map[string]any{"public": sp.HTTP.Public, "net": append([]string{}, sp.Permissions.Net...), "schedules": append([]functions.Schedule{}, sp.Schedules...), "rules": ours, "source": ""}
	switch {
	case sp.Fetched():
		src := *sp.Source
		src.AutoDeploy = nil // a switch beside it, not where the code is
		out["source"] = src
	case sp.Artifact != nil:
		out["source"] = sp.Artifact.Digest
	case len(sp.Files) > 0:
		out["source"] = sp.Files
	}
	for k, v := range r.Variables {
		if vars.IsSealed(v) {
			out["var/"+k] = v
		} else {
			out["var/"+k] = v.Value
		}
	}
	return out
}

// merge decides field by field between what the last import wrote (was), what is there and what the file wants now:
// set has what to write (nil: remove), kept what a person changed.
func mergeSpin(was map[string]string, cur, want map[string]any) (set map[string]any, kept []string, now map[string]string) {
	set, now = map[string]any{}, map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		h := shortHash(want[k])
		now[k] = h
		c, there := cur[k]
		switch {
		case there && shortHash(c) == h:
		case there && shortHash(c) != was[k], !there && was[k] != "": // changed, or removed, by a person
			kept = append(kept, k)
		default:
			set[k] = want[k]
		}
	}
	for k, h := range was {
		if _, wanted := want[k]; wanted || !strings.HasPrefix(k, "var/") {
			continue
		}
		if c, there := cur[k]; there && shortHash(c) == h {
			set[k] = nil
		}
	}
	return set, kept, now
}

var spinFieldNames = map[string]string{"public": "who may call it", "net": "its hosts", "schedules": "its schedule", "rules": "its router rules", "source": "its source"}

// spinChange is what applying does with one component.
type spinChange struct {
	set    map[string]any
	kept   []string
	mark   *spinMark
	domain bool // give it a web address
	cur    *domain.Resource
}

func (im *spinImport) change(f *spin.Function, id func(string) string) *spinChange {
	key := "component/" + f.ID
	ch := &spinChange{mark: &spinMark{From: "spin", App: im.app.Name, Key: key, Vars: map[string]string{}, Skip: slices.Sorted(maps.Keys(im.skip))}}
	want := im.fields(f, id)
	var old *spinMark
	if rid := im.marks[key]; rid != "" {
		ch.cur = im.doc.Resources[rid]
		old = spinMarkOf(ch.cur)
		ch.set, ch.kept, ch.mark.Was = mergeSpin(old.Was, currentFields(ch.cur), want)
	} else {
		ch.set, ch.mark.Was = want, map[string]string{}
		for k, v := range want {
			ch.mark.Was[k] = shortHash(v)
		}
	}
	if old != nil && old.Was["domain"] != "" {
		ch.mark.Was["domain"] = "1"
	} else if f.Domain {
		ch.mark.Was["domain"] = "1"
		cfg := map[string]any{}
		if ch.cur != nil {
			cfg = specOf(ch.cur).Config
		}
		list, _ := cfg["domains"].([]any)
		ch.domain = len(list) == 0
	}
	for _, v := range im.m.Shared {
		if !strings.Contains(string(mustJSON(f.Vars)), "shared."+im.sharedName(v.Name)+" ") {
			continue
		}
		ch.mark.Vars[v.Name] = ""
		if !v.Secret {
			ch.mark.Vars[v.Name] = shortHash(v.Default)
		}
	}
	return ch
}

func (c *spinChange) action() string {
	switch {
	case c.cur == nil:
		return "create"
	case len(c.set) > 0 || c.domain:
		return "update"
	}
	return "unchanged"
}

// shared is what applying does with an application variable's shared variable: nil is nothing.
func (im *spinImport) shared(v spin.Variable) *SharedVariableInput {
	cur, there := im.doc.SharedVariables[im.sharedName(v.Name)]
	if x := im.in.Values[v.Name]; x != "" {
		return &SharedVariableInput{Value: x, Sealed: v.Secret || vars.IsSealed(cur)}
	}
	def := v.Default
	if strings.Contains(def, "${{") {
		def = ""
	}
	if !there {
		if v.Secret {
			return &SharedVariableInput{Sealed: true}
		}
		return &SharedVariableInput{Value: def}
	}
	if v.Secret || vars.IsSealed(cur) || cur.Value == def {
		return nil
	}
	for _, id := range im.marks {
		if m := spinMarkOf(im.doc.Resources[id]); m.Vars[v.Name] != "" && m.Vars[v.Name] == shortHash(cur.Value) {
			return &SharedVariableInput{Value: def}
		}
	}
	return nil // a person's
}

// ---- the preview ----

func (im *spinImport) rows(context.Context) error {
	out := map[string][]SpinImportRow{}
	add := func(r SpinImportRow) {
		if r.Notes == nil {
			r.Notes = []string{}
		}
		r.Reason, r.Fix = sentence(r.Reason), sentence(r.Fix)
		out[r.Group] = append(out[r.Group], r)
	}
	made := map[string]*spin.Function{}
	for i := range im.m.Functions {
		made[im.m.Functions[i].ID] = &im.m.Functions[i]
	}
	preview := func(component string) string { // a function that is not there has no id yet
		if id := im.marks["component/"+component]; id != "" {
			return id
		}
		return component
	}
	for _, c := range im.app.Components {
		key := "component/" + c.ID
		r := SpinImportRow{Key: key, Group: "becomes", Kind: "function", Title: im.names[key], ResourceID: im.marks[key], Optional: true, Line: c.Line}
		f, src := made[c.ID], im.srcs[c.ID]
		if reason, fix := im.app.Unstartable(c.ID); reason != "" {
			r.Group, r.Title, r.Action, r.Reason, r.Fix, r.Optional = "lost", c.ID, "none", reason, fix, false
			add(r)
			continue
		}
		if im.skip[key] {
			r.Action, r.Detail = "skip", "Left out"
			add(r)
			continue
		}
		if f == nil {
			r.Group, r.Title, r.Action, r.Reason, r.Fix, r.Optional = "lost", c.ID, "none", src.reason, src.fix, false
			if src.check.State == checkMissing {
				r.Check = &src.check
			}
			add(r)
			continue
		}
		ch := im.change(f, preview)
		r.Action, r.Check, r.Notes = ch.action(), &src.check, f.Notes
		bits := []string{}
		if len(f.Routes) > 0 {
			bits = append(bits, "answers "+strings.Join(f.Routes, ", "))
		} else if slices.ContainsFunc(im.app.Triggers, func(t spin.Trigger) bool { return t.Component == c.ID && t.Private }) {
			bits = append(bits, "no public address")
		}
		for _, sc := range f.Schedules {
			bits = append(bits, "runs at "+sc.Cron+" UTC")
		}
		r.Detail = spin.Clean(strings.Join(append(bits, src.from), " · "))
		if src.check.State == checkLogin {
			r.Reason, r.Fix = "its registry wants a login", "add a login for it in Settings → Registries, or make the package public"
		}
		if len(ch.kept) > 0 {
			var names []string
			for _, k := range ch.kept {
				if v, ok := strings.CutPrefix(k, "var/"); ok {
					names = append(names, v)
				} else {
					names = append(names, spinFieldNames[k])
				}
			}
			r.Notes = append(slices.Clone(r.Notes), "Changed here since the last import, and kept: "+strings.Join(names, ", ")+".")
		}
		add(r)
	}
	for _, l := range im.m.Stores {
		key := "kv/" + l
		r := SpinImportRow{Key: key, Group: "becomes", Kind: "kv", Title: im.names[key], ResourceID: im.marks[key], Action: "create", Detail: "Key-value store for the label " + l + ". It starts empty: the data of your Spin application is not copied."}
		if r.ResourceID != "" {
			r.Action, r.Detail = "unchanged", "Key-value store for the label "+l
		}
		add(r)
	}
	engines := slices.Clone(im.m.Databases)
	for v, b := range im.app.Binds() {
		if _, _, has := im.value(v); !has && im.skip["database/"+b.Engine] && !slices.Contains(engines, b.Engine) {
			engines = append(engines, b.Engine)
		}
	}
	slices.Sort(engines)
	for _, engine := range engines {
		key, d := "database/"+engine, spin.DatabaseOf(engine)
		r := SpinImportRow{Key: key, Group: "becomes", Kind: "database", Title: im.names[key], ResourceID: im.marks[key], Optional: true, Action: "create"}
		var by []string
		for v, b := range im.app.Binds() {
			if b.Engine == engine {
				by = append(by, v)
			}
		}
		slices.Sort(by)
		r.Detail = d.Title + " database. " + strings.Join(by, ", ") + " gets its address. It starts empty."
		if engine == "postgres" && !sqlapi.SetEnabled.Get(im.s.cfg, config.Instance) {
			r.Notes = append(r.Notes, "Components that use Spin's own Postgres module cannot query it yet: that goes over HTTP, which is off on this server. An admin turns on dataapi.sql.enabled.")
		}
		switch {
		case im.skip[key]:
			r.Title, r.Action, r.Detail = d.Title, "skip", "Left out: fill in "+strings.Join(by, ", ")+" yourself"
		case r.ResourceID != "":
			r.Action = "unchanged"
		}
		add(r)
	}
	for _, v := range im.m.Shared {
		add(im.variableRow(v))
	}
	for i, l := range im.m.Lost {
		title := l.Item
		if l.Component != "" {
			title = l.Component + ": " + l.Item
		}
		add(SpinImportRow{Key: fmt.Sprintf("lost/%d", i+1), Group: "lost", Kind: "other", Title: title, Action: "none", Reason: l.Reason, Fix: l.Fix, Line: l.Line})
	}
	for _, key := range slices.Sorted(maps.Keys(im.marks)) {
		id, isFn := strings.CutPrefix(key, "component/")
		if isFn && !slices.ContainsFunc(im.app.Components, func(c spin.Component) bool { return c.ID == id }) {
			add(SpinImportRow{Key: key, Group: "lost", Kind: "function", Title: im.doc.Resources[im.marks[key]].Name, Action: "none", ResourceID: im.marks[key], Reason: "it was imported before and is no longer in the file", Fix: "nothing happens to it: delete it on the canvas when you do not need it"})
		}
	}
	im.out.Rows = append(append(append([]SpinImportRow{}, out["becomes"]...), out["needs"]...), out["lost"]...)
	im.out.Notes = []string{}
	for _, n := range im.app.Notes {
		im.out.Notes = append(im.out.Notes, fmt.Sprintf("Line %d: %s.", n.Line, n.Text))
	}
	if len(im.m.Unused) > 0 {
		var names []string
		for _, v := range im.m.Unused {
			names = append(names, v.Name)
		}
		im.out.Notes = append(im.out.Notes, "No imported component uses these variables, so they are left out: "+strings.Join(names, ", ")+".")
	}
	return nil
}

func (im *spinImport) variableRow(v spin.Variable) SpinImportRow {
	name := im.sharedName(v.Name)
	_, _, filled := im.value(v.Name)
	reference := strings.Contains(v.Default, "${{")
	r := SpinImportRow{Key: "variable/" + v.Name, Group: "becomes", Kind: "variable", Title: v.Name, Detail: "Shared variable " + name, Line: v.Line, Action: "unchanged",
		Value: &SpinImportValue{Variable: v.Name, Secret: v.Secret, Required: (v.Required || reference) && !v.Secret, Filled: filled}}
	if v.Description != "" {
		r.Notes = append(r.Notes, v.Description)
	}
	if !v.Secret && !reference {
		r.Value.Default = v.Default
	}
	if _, there := im.doc.SharedVariables[name]; !there {
		r.Action = "create"
	} else if im.shared(v) != nil {
		r.Action = "update"
	}
	switch {
	case v.Secret:
		r.Detail = "Sealed shared variable " + name
		if v.HasDefault && v.Default != "" {
			r.Notes = append(r.Notes, "The file has a default for this secret. Everyone who can read the file knows it, so it is not used: make a new one.")
		}
		if !filled {
			r.Group, r.Reason, r.Fix = "needs", "it is a secret, and the import does not take secrets from the file", "fill it in here, or later under Shared variables"
		}
	case reference && !filled:
		r.Group, r.Reason, r.Fix = "needs", "its default has ${{ in it, which Kild would read as a reference to another variable", "write the value you want"
	case v.Required && !filled:
		r.Group, r.Reason, r.Fix = "needs", "the application requires it and the file has no value", "fill it in"
	}
	return r
}

// ---- applying ----

func (im *spinImport) apply(ctx context.Context) (err error) {
	s := im.s
	changed := problem(http.StatusConflict, "import_changed", "It changed since you looked",
		"The application, one of its components or this environment is not what the preview showed. Nothing was staged: look at the preview again, then import.")
	if im.in.PlanHash != im.out.PlanHash {
		return changed
	}
	for _, r := range im.out.Rows {
		if r.Value != nil && r.Value.Required && !r.Value.Filled {
			return problem(http.StatusUnprocessableEntity, "import_value_missing", "A value is missing", fmt.Sprintf("The application needs a value for %s. Send it in values.%s and import again.", r.Title, r.Title))
		}
	}
	if len(im.m.Functions) == 0 {
		return spinProblem("Nothing would be imported: no component can run here, or all are left out. The preview says why for each.")
	}
	im.ids = map[string]string{}
	staged := map[string]bool{} // databases, in a transaction of their own
	defer func() {
		if err == nil {
			return
		}
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second) // also when the caller hung up
		defer cancel()
		for id := range staged {
			if _, derr := s.discard(dctx, im.p, im.e, id); derr != nil {
				s.log.Warn("an import failed and its database stays in the draft", "resource", id, "err", derr)
			}
		}
	}()
	for _, engine := range im.m.Databases {
		key := "database/" + engine
		if im.marks[key] != "" {
			continue
		}
		if err := s.dbQuotaFull(ctx, im.pr, "Importing the database "+im.names[key]); err != nil {
			return err
		}
		st, err := s.stagePlan(ctx, im.p, im.e, im.dbs[engine], &DeployTemplateInput{})
		if err != nil {
			return err
		}
		for _, id := range st.IDs {
			staged[id] = true
		}
		for _, r := range im.dbs[engine].Resources {
			if r.Kind == domain.KindDatabase {
				im.ids[key] = st.IDs[r.Key]
			}
		}
	}
	for _, f := range im.m.Functions {
		key := "component/" + f.ID
		if im.ids[key] = im.marks[key]; im.ids[key] == "" {
			im.ids[key] = domain.NewID(domain.PrefixResource)
		}
	}
	// Uploads and checks first: they take time, and nothing of the draft is held meanwhile.
	ready := map[string]*domain.Resource{}
	for i := range im.m.Functions {
		f := &im.m.Functions[i]
		ch := im.change(f, func(c string) string { return im.ids["component/"+c] })
		if ch.action() == "unchanged" && slices.Equal(ch.mark.Skip, spinMarkOf(ch.cur).Skip) && maps.Equal(ch.mark.Was, spinMarkOf(ch.cur).Was) && maps.Equal(ch.mark.Vars, spinMarkOf(ch.cur).Vars) {
			continue
		}
		r, err := im.function(ctx, f, ch)
		if err != nil {
			return err
		}
		ready[im.ids["component/"+f.ID]] = r
	}
	return s.st.Tx(ctx, func(tx store.Tx) error {
		cs, err := tx.OpenChangeset(ctx, im.e.ID, im.p.User.ID)
		if err != nil {
			return err
		}
		draft, _, err := tx.DraftDocument(ctx, cs.ID)
		if err != nil {
			return err
		}
		if im.hash(nil, draft, staged) != im.out.PlanHash {
			return changed
		}
		put := func(id string, op domain.PatchOp, v any) (err error) {
			cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: id, Op: op, Value: mustJSON(v)})
			return err
		}
		if cs, err = im.stageShared(ctx, tx, cs, draft); err != nil {
			return err
		}
		place := &templates.Plan{}
		for _, l := range im.m.Stores {
			key := "kv/" + l
			if im.marks[key] != "" {
				continue
			}
			im.ids[key] = domain.NewID(domain.PrefixResource)
			place.Resources = append(place.Resources, templates.Resource{Key: im.ids[key]})
			if err := put(im.ids[key], domain.PatchPut, &domain.Resource{Kind: domain.KindKV, Name: im.names[key],
				Spec: mustJSON(map[string]any{"config": defaultConfig(domain.KindKV), "import": spinMark{From: "spin", App: im.app.Name, Key: key}})}); err != nil {
				return err
			}
		}
		for _, engine := range im.m.Databases {
			if id := im.ids["database/"+engine]; id != "" {
				if err := put(id, domain.PatchUpdate, map[string]any{"spec": map[string]any{"import": spinMark{From: "spin", App: im.app.Name, Key: "database/" + engine}}}); err != nil {
					return err
				}
			}
		}
		for _, f := range im.m.Functions {
			id := im.ids["component/"+f.ID]
			if ready[id] == nil {
				continue
			}
			if im.marks["component/"+f.ID] == "" {
				place.Resources = append(place.Resources, templates.Resource{Key: id})
			}
			if err := put(id, domain.PatchPut, ready[id]); err != nil {
				return err
			}
		}
		if len(place.Resources) > 0 {
			chain := s.envChain(ctx, im.e)
			layout, err := tx.Layout(ctx, im.e.ProjectID)
			if err != nil {
				return err
			}
			at := belowLayout(layout, config.UICanvasNodeHeight.Get(s.cfg, chain), config.UICanvasLayoutGapY.Get(s.cfg, chain))
			pos := map[string]domain.Position{}
			for id, p := range planPositions(place, &DeployTemplateInput{Position: &at}, config.UICanvasNodeWidth.Get(s.cfg, chain), config.UICanvasLayoutGapX.Get(s.cfg, chain)) {
				pos[id] = domain.Position{X: p.X, Y: p.Y}
			}
			if err := tx.SetPositions(ctx, im.e.ProjectID, pos); err != nil {
				return err
			}
		}
		if draft, _, err = tx.DraftDocument(ctx, cs.ID); err != nil {
			return err
		}
		if path := vars.Cycle(draft); path != nil {
			return fmt.Errorf("%w: the variables refer to each other in a circle: %s", store.ErrInvalid, strings.Join(path, " → "))
		}
		im.out.Applied = true
		im.out.Changeset, err = s.publishDraft(ctx, tx, im.e, cs)
		return err
	})
}

// stageShared writes the application's variables.
func (im *spinImport) stageShared(ctx context.Context, tx store.Tx, cs *domain.Changeset, draft *domain.Document) (*domain.Changeset, error) {
	in, empty := map[string]*SharedVariableInput{}, map[string]any{}
	for _, v := range im.m.Shared {
		x := im.shared(v)
		switch {
		case x == nil:
		case x.Sealed && x.Value == "": // sealing nothing would look like a value
			empty[im.sharedName(v.Name)] = domain.Variable{Sealed: true}
		default:
			in[im.sharedName(v.Name)] = x
		}
	}
	var err error
	if len(empty) > 0 {
		if cs, err = tx.AddPatch(ctx, cs.ID, domain.Patch{Op: domain.PatchUpdate, Value: mustJSON(map[string]any{"sharedVariables": empty})}); err != nil {
			return nil, err
		}
	}
	if len(in) == 0 {
		return cs, nil
	}
	patch, err := im.s.sharedPatch(ctx, tx, im.e, draft, in)
	if err != nil {
		return nil, err
	}
	return tx.AddPatch(ctx, cs.ID, patch)
}

// function is the resource of a component with what ch sets, checked by its runner.
func (im *spinImport) function(ctx context.Context, f *spin.Function, ch *spinChange) (*domain.Resource, error) {
	s, id, src := im.s, im.ids["component/"+f.ID], im.srcs[f.ID]
	r, runner := ch.cur, ""
	if r == nil {
		r, runner = &domain.Resource{Kind: domain.KindFunction, Name: im.names["component/"+f.ID], Icon: domain.Icon{Kind: domain.IconLucide, Value: "zap"}}, im.runner
	}
	r = cloneResource(r)
	spec := map[string]any{}
	if len(r.Spec) > 0 {
		if err := json.Unmarshal(r.Spec, &spec); err != nil {
			return nil, err
		}
	}
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	sp := *functions.Of(r)
	if r.Variables == nil {
		r.Variables = map[string]domain.Variable{}
	}
	for k, v := range ch.set {
		switch k {
		case "public":
			sp.HTTP.Public = f.Public
		case "net":
			sp.Permissions.Net = f.Net
		case "schedules":
			sp.Schedules = f.Schedules
		case "rules":
			_, others := fnRules(r)
			cfg["routerRules"] = append(v.([]router.Rule), others...)
		case "source":
			auto := (*bool)(nil)
			if sp.Source != nil {
				auto = sp.Source.AutoDeploy
			}
			sp.Files, sp.Entry, sp.Preset, sp.Source, sp.Artifact = nil, "", "", nil, nil
			if src.src != nil {
				next := *src.src
				next.AutoDeploy = auto
				sp.Source = &next
				break
			}
			file, err := os.Open(src.file)
			if err != nil {
				return nil, err
			}
			sp.Artifact, err = s.fn.Upload(ctx, im.caps, id, file, f.ID+".wasm")
			_ = file.Close() // read-only
			if err != nil {
				return nil, err
			}
		default:
			name := strings.TrimPrefix(k, "var/")
			if v == nil {
				delete(r.Variables, name)
			} else {
				r.Variables[name] = domain.Variable{Value: v.(string)}
			}
		}
	}
	if ch.domain {
		cfg["domains"] = []any{map[string]any{"kind": "generated"}}
		if err := s.fillGeneratedHosts(ctx, im.e, r.Name, cfg); err != nil {
			return nil, err
		}
	}
	if len(cfg) > 0 {
		spec["config"] = cfg
	}
	spec["import"] = ch.mark
	r.Spec = mustJSON(spec)
	nr, chk, err := s.prepareFunction(ctx, im.e, &domain.Revision{Document: im.doc}, id, r, sp, runner)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Name, err)
	}
	if len(chk.Errors) > 0 {
		return nil, checkProblem(chk)
	}
	return nr, nil
}
