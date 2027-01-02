package api

// Build Lists (core/buildnodes/lists.go, D493): which machines build, how the next
// one is picked, and who uses which list. Who may change the settings of the
// instance or of a workspace may change its lists; everybody who sees a project
// sees the lists it can pick. Live: build.list.updated on config.<scope>[.<id>].

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

var buildListProp = x{"x-kild-impact": "none", "type": "string", "title": "Build list", "default": "",
	"description": "Which machines build this service: the id or the name of a build list. Empty: as the environment (the setting build.list).",
	"x-ui":        x{"widget": "buildlist", "group": "Build", "order": 6.5, "showIf": x{"image": false}, "docs": "../site/src/content/docs/guides/build-machines.mdx#build-lists"}}

func init() { serviceSchema = withProp(serviceSchema, "buildList", buildListProp) }

// BuildMachineOption is a machine that a build list can have.
type BuildMachineOption struct {
	ID           string `json:"id" doc:"server: the server's own machine."`
	Name         string `json:"name"`
	Architecture string `json:"architecture"`
	Builds       bool   `json:"builds" doc:"It may build. False: it is for services only, and no list can take it."`
	OnlyBuilds   bool   `json:"onlyBuilds"`
	Usable       bool   `json:"usable" doc:"A build could start there now, as far as the machine is concerned."`
	Reason       string `json:"reason,omitempty" doc:"Why not."`
	Running      int    `json:"running" doc:"Builds it has now."`
	Slow         bool   `json:"slow,omitempty" doc:"It is connected over HTTP. TCP is faster for builds."`

	MemoryFree  int64   `json:"memoryFree" doc:"Bytes. Negative: not known."`
	MemoryTotal int64   `json:"memoryTotal"`
	CPUFree     float64 `json:"cpuFree" doc:"Processors that are idle."`
	CPUCores    float64 `json:"cpuCores"`
}

// BuildListPlace is where a build list can be kept.
type BuildListPlace struct {
	Scope   string `json:"scope" enum:"instance,workspace"`
	ScopeID string `json:"scopeId,omitempty"`
	Name    string `json:"name"`
	Manage  bool   `json:"manage" doc:"You may make and change lists here."`
}

// BuildListUse is something whose builds go by a list because it was chosen there.
type BuildListUse struct {
	Kind            string     `json:"kind" enum:"workspace,project,environment,service"`
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	ProjectID       string     `json:"projectId,omitempty"`
	ProjectName     string     `json:"projectName,omitempty"`
	EnvironmentID   string     `json:"environmentId,omitempty"`
	EnvironmentName string     `json:"environmentName,omitempty"`
	ref             config.Ref // of the setting, for the three that have one
}

// BuildListView is a build list with what there is to know about it.
type BuildListView struct {
	buildnodes.BuildList
	Place   string         `json:"place" doc:"The name of the place it is kept in."`
	Default bool           `json:"default" doc:"Everything here that chose no other list uses it."`
	Warning string         `json:"warning,omitempty" doc:"Why no build could run by it, as things are."`
	Uses    []BuildListUse `json:"uses" nullable:"false" doc:"Where it was chosen (with uses=true), as far as you can see. What inherits it is not listed."`
	Hidden  int            `json:"hidden" doc:"How many more there are that you cannot see (with uses=true)."`
}

// BuildListsView is GET /v1/build-lists.
type BuildListsView struct {
	Offered     bool                 `json:"offered" doc:"There is more than one machine that builds, or the server may not. False: every build runs on the server, and there is nothing to choose."`
	Set         bool                 `json:"set" doc:"One was chosen at exactly this place: the environment that was asked for, else the project, the workspace, the instance. The one that counts has default."`
	InheritedID string               `json:"inheritedId" doc:"The list that counts here without that choice."`
	Items       []BuildListView      `json:"items" nullable:"false" doc:"A workspace's own first, and the list Default last."`
	Machines    []BuildMachineOption `json:"machines" nullable:"false" doc:"The server's own first."`
	Places      []BuildListPlace     `json:"places" nullable:"false"`
	ShareNote   string               `json:"shareNote,omitempty" doc:"Why machines cannot share the build cache now: the builds of a list with cache share keep theirs to themselves."`
}

// BuildTimeView is how long a build took on a machine.
type BuildTimeView struct {
	Node     string    `json:"node"`
	NodeName string    `json:"nodeName"`
	Emulated bool      `json:"emulated,omitempty"`
	Ms       int64     `json:"ms"`
	At       time.Time `json:"at"`
}

// BuildWhere is where the next build would run, and why.
type BuildWhere struct {
	Offered      bool             `json:"offered" doc:"False: there is one machine, and nothing to choose."`
	NoBuild      string           `json:"noBuild,omitempty" doc:"Why Kild builds nothing here: it runs an image, or a forge builds it. The rest is then empty."`
	ListID       string           `json:"listId"`
	ListName     string           `json:"listName"`
	SetBy        string           `json:"setBy" enum:"service,environment,project,workspace,instance,default" doc:"Where that list was chosen."`
	InheritedID  string           `json:"inheritedId" doc:"The list it has without a choice of its own."`
	Node         string           `json:"node,omitempty" doc:"Empty while no machine could take it."`
	NodeName     string           `json:"nodeName,omitempty"`
	Architecture string           `json:"architecture" doc:"The processor the image is for."`
	Emulated     bool             `json:"emulated"`
	Waits        bool             `json:"waits" doc:"That machine has as many builds as it may, or all are away for the moment: the build waits."`
	Line         string           `json:"line" doc:"All of it in one sentence."`
	Reason       string           `json:"reason"`
	Looked       []placement.Look `json:"looked" nullable:"false" doc:"Every machine, and why it was picked or not."`
	Times        []BuildTimeView  `json:"times" nullable:"false" doc:"How long the last build of this service took on each machine, without its waits."`
}

func (s *Server) newBuildLists() *buildnodes.Lists {
	return buildnodes.NewLists(s.st, s.cfg, s.log.With("area", "build"), s.nodes)
}

// serverFree is what the server's own machine has free: bytes, and processors.
func (s *Server) serverFree() (int64, float64) {
	u := s.serverNode().Usage
	if u == nil {
		return -1, 0
	}
	return int64(u.MemoryAvailable), max(0, u.CPUCores-u.Load) //nolint:gosec // UsageOf keeps it below
}

// buildMachines are the machines a list can have. What they have free says what others
// do there, so it is for those who pick a machine, and on one that builds nothing for
// admins.
func (s *Server) buildMachines(picks, admin bool) []BuildMachineOption {
	here, running := s.builders.Here(), map[string]int{}
	for _, r := range s.builders.Running() {
		running[r.Node]++
	}
	server := BuildMachineOption{ID: placement.Server, Name: placement.Server, Architecture: runtime.GOARCH, Builds: buildnodes.SetUseServer.Get(s.cfg, config.Instance), Usable: true, Running: here, MemoryFree: -1, MemoryTotal: -1}
	if u := s.serverNode().Usage; u != nil && (server.Builds && picks || admin) {
		server.MemoryFree, server.MemoryTotal = int64(u.MemoryAvailable), int64(u.MemoryTotal) //nolint:gosec // UsageOf keeps them below
		server.CPUFree, server.CPUCores = max(0, u.CPUCores-u.Load), u.CPUCores
	}
	if !server.Builds {
		server.Usable, server.Reason = false, "It does not build (build.nodes.use_server)"
	}
	out := []BuildMachineOption{server}
	places, _ := s.nodes.BuildPlaces() // while they are not known there is the server
	for _, p := range places {
		o := BuildMachineOption{ID: p.ID, Name: p.Name, Architecture: p.Arch, Builds: nodes.Builds(p.Role), OnlyBuilds: p.Role == nodes.RoleBuilds, Reason: p.Out, Running: running[p.ID], Slow: p.Slow, MemoryFree: -1, MemoryTotal: -1}
		if o.Builds && picks || admin {
			o.MemoryFree, o.MemoryTotal, o.CPUFree, o.CPUCores = p.MemoryFree, p.MemoryTotal, p.CPUFree, p.CPUCores
		}
		if !o.Builds {
			o.Reason = onlyServices
		}
		o.Usable = o.Reason == ""
		out = append(out, o)
	}
	return out
}

// buildListPlace checks that the caller may do act where a list is kept.
func (s *Server) buildListPlace(ctx context.Context, act authz.Action, l *buildnodes.BuildList) error {
	p, err := me(ctx)
	if err != nil {
		return err
	}
	switch config.Scope(l.Scope) {
	case config.ScopeWorkspace:
		if l.ScopeID == "" {
			return problem(http.StatusUnprocessableEntity, "invalid", "Which workspace?", "scopeId is empty. Send the id of the workspace the list is for, or scope instance.")
		}
		_, err = s.Authz.Workspace(ctx, p, act, l.ScopeID)
		return err
	case config.ScopeInstance, "":
		l.Scope, l.ScopeID = string(config.ScopeInstance), ""
		return s.Authz.Check(ctx, p, act, authz.Resource{Kind: authz.KindInstance})
	}
	return problem(http.StatusUnprocessableEntity, "invalid", "Not a place for a build list", "A build list belongs to the instance or to a workspace.")
}

// buildPlaces finds out which lists count where q points: those of its workspace, and
// the instance's. It checks that the caller may see that place, and completes q.
func (s *Server) buildPlaces(ctx context.Context, p *auth.Principal, q *ChainQuery) (out []BuildListPlace, err error) {
	var pr *domain.Project
	switch { // the nearest decides, and whoever sees it sees the lists it can use
	case q.EnvironmentID != "":
		_, pr, err = s.Authz.Env(ctx, p, authz.Read, q.EnvironmentID)
	case q.ProjectID != "":
		pr, err = s.Authz.Project(ctx, p, authz.Read, q.ProjectID)
	case q.WorkspaceID != "":
		_, err = s.Authz.Workspace(ctx, p, authz.Read, q.WorkspaceID)
	default:
		err = s.Authz.Check(ctx, p, authz.Read, authz.Resource{Kind: authz.KindInstance})
	}
	if err != nil {
		return nil, err
	}
	if pr != nil {
		q.ProjectID, q.WorkspaceID = pr.ID, pr.WorkspaceID
	}
	if q.WorkspaceID != "" {
		w, err := s.st.GetWorkspace(ctx, q.WorkspaceID)
		if err != nil {
			return nil, err
		}
		manage, err := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindWorkspace, ID: w.ID, WorkspaceID: w.ID})
		if err != nil {
			return nil, err
		}
		out = append(out, BuildListPlace{Scope: string(config.ScopeWorkspace), ScopeID: w.ID, Name: w.Name, Manage: manage})
	}
	manage, err := s.Authz.Can(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	return append(out, BuildListPlace{Scope: string(config.ScopeInstance), Name: "This Kild", Manage: manage}), err
}

func (s *Server) buildLists(ctx context.Context, p *auth.Principal, q ChainQuery, uses bool) (*BuildListsView, error) {
	places, err := s.buildPlaces(ctx, p, &q)
	if err != nil {
		return nil, err
	}
	out := &BuildListsView{Offered: s.builders.Offers(), Items: []BuildListView{}, Places: places,
		Machines: s.buildMachines(slices.ContainsFunc(places, func(p BuildListPlace) bool { return p.Manage }), places[len(places)-1].Manage)}
	if out.Offered {
		if _, err := s.deploy.SharedCache(ctx); err != nil {
			out.ShareNote = err.Error()
		}
	}
	lists := s.builders.Lists()
	if lists == nil {
		return out, nil
	}
	all, err := lists.All(ctx, q.WorkspaceID)
	if err != nil {
		return nil, err
	}
	chain := config.Chain{{Scope: config.ScopeInstance}}
	for _, ref := range []config.Ref{{Scope: config.ScopeWorkspace, ID: q.WorkspaceID}, {Scope: config.ScopeProject, ID: q.ProjectID}, {Scope: config.ScopeEnvironment, ID: q.EnvironmentID}} {
		if ref.ID != "" {
			chain = append(chain, ref)
		}
	}
	def, set, _ := buildnodes.Pick(s.cfg, all, chain, "")
	out.Set, out.InheritedID = set.Ref != nil && *set.Ref == chain[len(chain)-1], buildnodes.DefaultList
	if len(chain) > 1 {
		above, _, _ := buildnodes.Pick(s.cfg, all, chain[:len(chain)-1], "")
		out.InheritedID = above.ID
	}
	var by map[string][]BuildListUse
	var see func(projectID, workspaceID string) bool
	if uses {
		if by, err = s.buildListUses(ctx); err != nil {
			return nil, err
		}
		if see, err = s.seesProjects(ctx, p); err != nil {
			return nil, err
		}
	}
	for _, l := range all {
		v := BuildListView{BuildList: l, Default: l.ID == def.ID, Uses: []BuildListUse{}, Warning: listWarning(&l, out.Machines)}
		if i := slices.IndexFunc(places, func(pl BuildListPlace) bool { return pl.Scope == l.Scope }); i >= 0 {
			v.Place = places[i].Name
		}
		for _, u := range by[l.ID] {
			ws := ""
			if u.Kind == "workspace" {
				ws = u.ID
			}
			if see(u.ProjectID, ws) {
				v.Uses = append(v.Uses, u)
			} else {
				v.Hidden++
			}
		}
		out.Items = append(out.Items, v)
	}
	return out, nil
}

// listWarning says that no build could run by a list. One that is only away comes back.
func listWarning(l *buildnodes.BuildList, machines []BuildMachineOption) string {
	for _, m := range machines {
		if m.Builds && (l.Everyone || slices.Contains(l.Pool, m.ID) || slices.Contains(l.Fallbacks, m.ID)) {
			return ""
		}
	}
	if l.Everyone {
		return "No machine of this Kild may build. Let one: kild nodes role server both"
	}
	return "No machine of this list may build any more, so every build by it fails. Add one that may"
}

// seesProjects says which projects, or workspaces, the caller sees. Every member may
// read what they are a member of, so nobody is asked about one project at a time.
func (s *Server) seesProjects(ctx context.Context, p *auth.Principal) (func(project, workspace string) bool, error) {
	projects, workspaces := map[string]bool{}, map[string]bool{}
	see := func(project, workspace string) bool { return projects[project] || workspaces[workspace] }
	if !authz.CredentialMay(p, authz.Read, authz.KindProject) { // nor does a token for one project: it is told how many there are
		return see, nil
	}
	if p.IsAdmin() {
		return func(string, string) bool { return true }, nil
	}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{UserID: p.User.ID}, page)
		if err != nil {
			return nil, err
		}
		for _, pr := range list.Items {
			projects[pr.ID] = true
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListWorkspaces(ctx, store.WorkspaceFilter{UserID: p.User.ID}, page)
		if err != nil {
			return nil, err
		}
		for _, w := range list.Items {
			workspaces[w.ID] = true
		}
		if list.Next == "" {
			return see, nil
		}
		page.After = list.Next
	}
}

// buildListUses is everything on this server that chose a build list, by the
// list's id. It is read in a handful of queries, whatever there is.
func (s *Server) buildListUses(ctx context.Context) (map[string][]BuildListUse, error) {
	all, err := s.builders.Lists().All(ctx, "*")
	if err != nil {
		return nil, err
	}
	in := map[string][]buildnodes.BuildList{} // by workspace: what a name means there
	lists := func(ws string) []buildnodes.BuildList {
		if in[ws] == nil {
			for _, l := range all {
				if l.ScopeID == "" || l.ScopeID == ws {
					in[ws] = append(in[ws], l)
				}
			}
		}
		return in[ws]
	}
	var refs []config.Ref
	uses := map[config.Ref]BuildListUse{}
	wsOf := map[config.Ref]string{}
	add := func(scope config.Scope, id, ws string, u BuildListUse) {
		u.Kind, u.ID, u.ref = string(scope), id, config.Ref{Scope: scope, ID: id}
		refs, uses[u.ref], wsOf[u.ref] = append(refs, u.ref), u, ws
	}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListWorkspaces(ctx, store.WorkspaceFilter{}, page)
		if err != nil {
			return nil, err
		}
		for _, w := range list.Items {
			add(config.ScopeWorkspace, w.ID, w.ID, BuildListUse{Name: w.Name})
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	projects, ids := map[string]*domain.Project{}, []string{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.st.ListProjects(ctx, store.ProjectFilter{}, page)
		if err != nil {
			return nil, err
		}
		for _, pr := range list.Items {
			projects[pr.ID], ids = pr, append(ids, pr.ID)
			add(config.ScopeProject, pr.ID, pr.WorkspaceID, BuildListUse{Name: pr.Name, ProjectID: pr.ID, ProjectName: pr.Name})
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	out := map[string][]BuildListUse{}
	if len(ids) > 0 {
		envs, err := s.st.ListEnvironments(ctx, ids...)
		if err != nil {
			return nil, err
		}
		envIDs := make([]string, len(envs))
		for i, e := range envs {
			pr := projects[e.ProjectID]
			envIDs[i] = e.ID
			add(config.ScopeEnvironment, e.ID, pr.WorkspaceID, BuildListUse{Name: e.Name, ProjectID: pr.ID, ProjectName: pr.Name, EnvironmentID: e.ID, EnvironmentName: e.Name})
		}
		heads, err := s.st.HeadDocuments(ctx, envIDs)
		if err != nil {
			return nil, err
		}
		for _, e := range envs {
			rev, pr := heads[e.ID], projects[e.ProjectID]
			if rev == nil || rev.Document == nil {
				continue
			}
			for id, r := range rev.Document.Resources {
				ref, _ := specOf(r).Config["buildList"].(string)
				if l, ok := buildnodes.Find(lists(pr.WorkspaceID), ref); ok {
					out[l.ID] = append(out[l.ID], BuildListUse{Kind: "service", ID: id, Name: r.Name, ProjectID: pr.ID, ProjectName: pr.Name, EnvironmentID: e.ID, EnvironmentName: e.Name})
				}
			}
		}
	}
	for some := range slices.Chunk(refs, 500) {
		rows, err := s.st.ListOverrides(ctx, some)
		if err != nil {
			return nil, err
		}
		for _, o := range rows {
			if o.Key != buildnodes.SetList.Key {
				continue
			}
			var ref string
			_ = json.Unmarshal(o.Value, &ref) // "" is no list
			if l, ok := buildnodes.Find(lists(wsOf[o.Ref]), ref); ok {
				out[l.ID] = append(out[l.ID], uses[o.Ref])
			}
		}
	}
	order := []string{"workspace", "project", "environment", "service"}
	for _, u := range out {
		slices.SortFunc(u, func(a, b BuildListUse) int {
			return cmp.Or(slices.Index(order, a.Kind)-slices.Index(order, b.Kind), strings.Compare(a.ProjectName+"\x00"+a.EnvironmentName+"\x00"+a.Name+a.ID, b.ProjectName+"\x00"+b.EnvironmentName+"\x00"+b.Name+b.ID))
		})
	}
	return out, nil
}

// checkBuildList refuses a setting build.list that names nothing at its place.
func (s *Server) checkBuildList(ctx context.Context, ref config.Ref, key string, value any) error {
	if key != buildnodes.SetList.Key || s.builders.Lists() == nil {
		return nil
	}
	def, _ := config.Lookup(key)
	v, err := def.Normalize(value)
	if err != nil {
		return err
	}
	name, _ := v.(string)
	_, err = s.buildListAt(ctx, ref, name)
	return err
}

// buildListAt is the list that a name or an id means at a place.
func (s *Server) buildListAt(ctx context.Context, ref config.Ref, name string) (buildnodes.BuildList, error) {
	ws := ref.ID
	switch ref.Scope {
	case config.ScopeInstance:
		ws = "-"
	case config.ScopeProject, config.ScopeEnvironment:
		r, err := s.Authz.Scope(ctx, ref)
		if err != nil {
			return buildnodes.BuildList{}, err
		}
		ws = r.WorkspaceID
	}
	all, err := s.builders.Lists().All(ctx, ws)
	if err != nil {
		return buildnodes.BuildList{}, err
	}
	l, ok := buildnodes.Find(all, name)
	if !ok {
		names := make([]string, len(all))
		for i, l := range all {
			names[i] = l.Name
		}
		return l, problem(http.StatusUnprocessableEntity, "unknown_build_list", "There is no such build list", fmt.Sprintf("%q is not a list that can be used here. There are: %s.", nodes.Clean(name, 64), strings.Join(names, ", ")))
	}
	return l, nil
}

// isDefaultList says whether everything that chose no other list builds by l.
func (s *Server) isDefaultList(ctx context.Context, l buildnodes.BuildList) (bool, error) {
	all, err := s.builders.Lists().All(ctx, "") // a workspace's list with the name that the instance set is another one
	if err != nil {
		return false, err
	}
	inst, _ := buildnodes.Find(all, fmt.Sprint(s.cfg.Resolve(buildnodes.SetList.Key, config.Instance).Value))
	return inst.ID == l.ID, nil
}

// buildWhere words where a build would run.
func (s *Server) buildWhere(n *deploy.NextBuild, project, service string) *BuildWhere {
	out := &BuildWhere{Offered: s.builders.Offers(), NoBuild: n.NoBuild, ListID: n.List.ID, ListName: n.List.Name, InheritedID: n.Inherited.ID, SetBy: "default", Architecture: n.Architecture, Looked: []placement.Look{}, Times: []BuildTimeView{}}
	if n.Own {
		out.SetBy = "service"
	} else if n.Set.Ref != nil {
		out.SetBy = string(n.Set.Ref.Scope)
	}
	if n.NoBuild != "" {
		return out
	}
	out.Node, out.Waits, out.Emulated, out.Reason, out.Looked = cmp.Or(n.Node, n.Next), n.Busy || n.Soon, n.Emulated, n.Why.Reason, n.Why.Looked
	names := map[string]string{}
	for _, l := range n.Why.Looked {
		names[l.Node] = l.Name
	}
	name := names[out.Node]
	if out.NodeName = name; name == placement.Server {
		name = "the server"
	}
	what := "for " + placement.ArchTitle(n.Architecture)
	if n.Emulated {
		what += " with emulation, which is several times slower"
	}
	switch {
	case n.Busy:
		out.Line = "The next build waits for " + name + ", " + what + "."
	case out.Node != "":
		out.Line = "The next build runs on " + name + ", " + what + "."
	case n.Soon:
		out.Line = "The next build waits until a machine can take it."
	default:
		out.Line = "No machine can build it, so the next build fails."
	}
	for _, t := range deploy.BuildTimes(project, service, n.Architecture) {
		if name, ok := names[t.Node]; ok {
			out.Times = append(out.Times, BuildTimeView{t.Node, name, t.Emulated, t.Took.Milliseconds(), t.At})
		}
	}
	return out
}

func (s *Server) auditBuildList(ctx context.Context, action string, l *buildnodes.BuildList) {
	e := audit.Entry{Action: "build.list." + action, TargetKind: "build_list", TargetID: l.ID, TargetName: l.Name, Meta: map[string]any{"scope": l.Scope, "everyMachine": l.Everyone, "pool": l.Pool, "strategy": l.Strategy, "fallbacks": l.Fallbacks, "cache": l.Cache}}
	e.WorkspaceID = l.ScopeID
	s.auditQuiet(ctx, e)
}

// listsWith names the build lists that have a machine.
func (s *Server) listsWith(ctx context.Context, node string) string {
	if s.builders.Lists() == nil {
		return ""
	}
	all, err := s.builders.Lists().All(ctx, "*")
	if err != nil {
		return ""
	}
	var names []string
	for _, l := range all {
		if slices.Contains(l.Pool, node) || slices.Contains(l.Fallbacks, node) {
			names = append(names, l.Name)
		}
	}
	return strings.Join(names, ", ")
}

type buildListIn struct {
	Scope     string   `json:"scope,omitempty" enum:"instance,workspace" doc:"Where to keep it. Default: instance. A list that is there stays where it is."`
	ScopeID   string   `json:"scopeId,omitempty" maxLength:"64" doc:"The workspace's id."`
	Name      string   `json:"name" maxLength:"256" example:"Fast machines"`
	Everyone  bool     `json:"everyMachine,omitempty" doc:"Every machine that may build shares the builds, also those that join later. pool is then not read."`
	Pool      []string `json:"pool,omitempty" nullable:"false" maxItems:"1000" doc:"The machines that share the builds, by id or name. server is the server's own."`
	Strategy  string   `json:"strategy,omitempty" enum:"auto,resources,round_robin,spare_server" doc:"Default: auto."`
	Cache     string   `json:"cache,omitempty" enum:"keep,share,clear" doc:"What happens to the build cache of services. Left out: as it is, and for a new list share with two machines or more, else keep."`
	Fallbacks []string `json:"fallbacks,omitempty" nullable:"false" maxItems:"1000" doc:"Machines that build when none of the pool can, in this order."`
}

func (in *buildListIn) list(id string, revision int) buildnodes.BuildList {
	return buildnodes.BuildList{ID: id, Scope: in.Scope, ScopeID: in.ScopeID, Name: in.Name, Everyone: in.Everyone, Pool: in.Pool, Strategy: in.Strategy, Fallbacks: in.Fallbacks, Cache: in.Cache, Revision: revision}
}

type buildListChoice struct {
	Scope   string `json:"scope" enum:"instance,workspace,project,environment"`
	ScopeID string `json:"scopeId,omitempty" maxLength:"64" doc:"The id of the workspace, the project or the environment."`
	List    string `json:"list,omitempty" maxLength:"256" doc:"The id or the name of the list. Empty: the one it inherits."`
}

func (s *Server) registerBuildLists() {
	tags := []string{"Build lists"}
	type listsIn struct {
		WorkspaceID   string `query:"workspaceId" doc:"The lists this workspace can use: its own and the instance's."`
		ProjectID     string `query:"projectId" doc:"The lists this project can use."`
		EnvironmentID string `query:"environmentId" doc:"The lists this environment can use."`
		Uses          bool   `query:"uses" doc:"Also say where each list was chosen."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-build-lists", Method: http.MethodGet, Path: "/v1/build-lists", Tags: tags,
		Summary: "Build lists", Description: "Which machines can build: each list has a pool of machines that share the builds, a way to pick the next one, and fallbacks for when none of the pool can. " +
			"The setting build.list says which one a workspace, a project or an environment uses, and config.buildList of a service. Live: build.list.updated on config.<scope>.<id>."},
		func(ctx context.Context, in *listsIn) (*struct{ Body BuildListsView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.buildLists(ctx, p, ChainQuery{in.WorkspaceID, in.ProjectID, in.EnvironmentID}, in.Uses)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body BuildListsView }{*v}, nil
		})

	type listOut struct{ Body buildnodes.BuildList }
	save := func(ctx context.Context, action string, l buildnodes.BuildList) (*listOut, error) {
		out, err := s.builders.Lists().Save(ctx, l)
		if err != nil {
			return nil, s.fail(err)
		}
		s.auditBuildList(ctx, action, &out)
		s.builders.Kick() // builds that wait go by the new one
		return &listOut{out}, nil
	}
	none := func() error {
		if s.builders.Lists() == nil {
			return problem(http.StatusConflict, "no_data_dir", "This Kild has no data directory", "Without one every build runs on the server, so there are no build lists.")
		}
		return nil
	}
	type createBuildListIn struct{ Body buildListIn }
	huma.Register(s.api, huma.Operation{OperationID: "create-build-list", Method: http.MethodPost, Path: "/v1/build-lists", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Make a build list", Description: "It changes nothing until something uses it: choose-build-list for a project or an environment, or config.buildList of a service."},
		func(ctx context.Context, in *createBuildListIn) (*listOut, error) {
			l := in.Body.list("", 0)
			if err := cmp.Or(none(), s.buildListPlace(ctx, authz.Manage, &l)); err != nil {
				return nil, s.fail(err)
			}
			return save(ctx, "created", l)
		})

	// saved loads a list the caller may change.
	saved := func(ctx context.Context, id string) (buildnodes.BuildList, error) {
		if err := none(); err != nil {
			return buildnodes.BuildList{}, err
		}
		l, err := s.builders.Lists().Get(ctx, id)
		if err != nil {
			return l, err
		}
		return l, s.buildListPlace(ctx, authz.Manage, &l)
	}
	type updateBuildListIn struct {
		ID       string `path:"id" doc:"default: the list that is always there."`
		Revision int    `query:"revision" required:"true" doc:"The revision you read. Another one is refused (409 list_changed), so that nobody's change is lost."`
		Body     buildListIn
	}
	huma.Register(s.api, huma.Operation{OperationID: "update-build-list", Method: http.MethodPut, Path: "/v1/build-lists/{id}", Tags: tags,
		Summary: "Change a build list", Description: "For everything that uses it. Builds that wait for a machine go by the new list; one that runs stays where it is. The list default is the one that is always there: with the first change it is written down."},
		func(ctx context.Context, in *updateBuildListIn) (*listOut, error) {
			if _, err := saved(ctx, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return save(ctx, "changed", in.Body.list(in.ID, in.Revision))
		})

	type deleteBuildListIn struct {
		ID      string `path:"id"`
		Confirm bool   `query:"confirm" doc:"Required when something uses it: the answer says what, and which list that gets instead (428)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-build-list", Method: http.MethodDelete, Path: "/v1/build-lists/{id}", Tags: tags,
		Summary: "Delete a build list", Description: "What used it goes back to the list it inherits. Settings that name it are reset. The list default cannot go: it becomes what it was at first."},
		func(ctx context.Context, in *deleteBuildListIn) (*empty, error) {
			l, err := saved(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			by, err := s.buildListUses(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			isDefault, err := s.isDefaultList(ctx, l)
			if err != nil {
				return nil, s.fail(err)
			}
			at := config.Ref{Scope: config.ScopeInstance}
			ofAll := s.cfg.Resolve(buildnodes.SetList.Key, config.Instance)
			uses := by[l.ID]
			if !in.Confirm && (len(uses) > 0 || isDefault) && l.Revision > 0 {
				p, err := me(ctx)
				if err != nil {
					return nil, s.fail(err)
				}
				see, err := s.seesProjects(ctx, p)
				if err != nil {
					return nil, s.fail(err)
				}
				return nil, problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", goneList(&l, uses, isDefault, see)+" Repeat the request with ?confirm=true.")
			}
			if l.ID != buildnodes.DefaultList { // that one is still there afterwards
				if isDefault && ofAll.Locked != "" {
					return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("build.list is set by %s and names this list. Change it there first.", ofAll.Locked))
				}
				if isDefault && ofAll.Source == config.FromOverride {
					uses = append(uses, BuildListUse{Kind: "instance", ref: at})
				}
				for _, u := range uses { // before the list goes, so that a try that fails halfway can be repeated
					if u.ref.Scope == "" { // a service: its choice counts as not made
						continue
					}
					if err := s.cfg.Reset(u.ref, buildnodes.SetList.Key); err != nil {
						return nil, s.fail(err)
					}
					s.settingSaved(ctx, u.ref, buildnodes.SetList.Key, "setting.reset")
				}
			}
			if err := s.builders.Lists().Remove(ctx, l.ID); err != nil {
				return nil, s.fail(err)
			}
			s.auditBuildList(ctx, "deleted", &l)
			s.builders.Kick()
			return nil, nil
		})

	type chooseBuildListIn struct{ Body buildListChoice }
	huma.Register(s.api, huma.Operation{OperationID: "choose-build-list", Method: http.MethodPost, Path: "/v1/build-lists/choose", Tags: tags,
		Summary: "Use a build list somewhere", Description: "Sets the setting build.list there, for everything in it that chose no other list. Builds that wait for a machine go by it at once. For one service set config.buildList instead. Returns the value that now counts."},
		func(ctx context.Context, in *chooseBuildListIn) (*struct{ Body config.Resolved }, error) {
			b, key := in.Body, buildnodes.SetList.Key
			p, ref, _, err := s.settingTarget(ctx, config.Scope(b.Scope), key, b.ScopeID)
			if err = cmp.Or(none(), err); err != nil {
				return nil, s.fail(err)
			}
			if lock := s.cfg.Resolve(key, config.Instance).Locked; ref.Scope == config.ScopeInstance && lock != "" {
				return nil, problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("%s is set by %s; change it there.", key, lock))
			}
			var to any // nil: what it inherits
			action := "setting.reset"
			if b.List != "" {
				l, err := s.buildListAt(ctx, ref, b.List)
				if err != nil {
					return nil, s.fail(err)
				}
				to, action = l.ID, "setting.changed" // an id, which outlives another name
			}
			if err := s.changeSetting(ctx, ref, key, to, p.User.ID); err != nil {
				return nil, s.fail(err)
			}
			return s.settingSaved(ctx, ref, key, action), nil
		})

	type previewBuildListIn struct {
		Body struct {
			List        buildListIn `json:"list"`
			ID          string      `json:"id,omitempty" maxLength:"64" doc:"The list it is a change of."`
			WorkspaceID string      `json:"workspaceId,omitempty" maxLength:"64"`
			ServiceID   string      `json:"serviceId,omitempty" maxLength:"64" doc:"For the next build of this service. Empty: for an image of the server's own processor."`
		}
	}
	type whereOut struct{ Body BuildWhere }
	huma.Register(s.api, huma.Operation{OperationID: "preview-build-list", Method: http.MethodPost, Path: "/v1/build-lists/preview", Tags: tags,
		Summary: "Where a list would build now", Description: "Says which machine, why, and whether it would be emulated there (several times slower). Saves nothing. Refuses what saving would refuse, so an editor can say it while somebody writes."},
		func(ctx context.Context, in *previewBuildListIn) (*whereOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			b := in.Body
			l := b.List.list(b.ID, 0)
			if l.Scope = cmp.Or(l.Scope, string(config.ScopeInstance)); l.Scope == string(config.ScopeWorkspace) {
				b.WorkspaceID = cmp.Or(b.WorkspaceID, l.ScopeID)
			}
			if err = none(); err == nil && b.ServiceID == "" {
				_, err = s.buildPlaces(ctx, p, &ChainQuery{WorkspaceID: b.WorkspaceID})
			}
			f := deploy.BuildFor{Workspace: b.WorkspaceID, Draft: &l}
			project := ""
			if err == nil && b.ServiceID != "" {
				var pr *domain.Project
				var rev *domain.Revision
				if f.Env, pr, rev, _, err = s.resource(ctx, p, authz.Read, b.ServiceID); err == nil {
					f.Workspace, f.Doc, f.Service, project = pr.WorkspaceID, rev.Document, b.ServiceID, pr.ID
				}
			}
			if err == nil {
				err = s.builders.Lists().Check(ctx, f.Workspace, &l)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.deploy.Next(ctx, f)
			if err != nil {
				return nil, s.fail(err)
			}
			return &whereOut{*s.buildWhere(n, project, b.ServiceID)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-service-build-machine", Method: http.MethodGet, Path: "/v1/services/{id}/build-machine", Tags: tags,
		Summary: "Where a service would build", Description: "The machine its next build would run on if it started now, by which list, and every machine with the reason why it is picked or not. Once it was built on several machines, how long that took on each."},
		func(ctx context.Context, in *idPath) (*whereOut, error) {
			p, err := me(ctx)
			if err == nil {
				err = none()
			}
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, rev, _, err := s.resource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			n, err := s.deploy.Next(ctx, deploy.BuildFor{Workspace: pr.WorkspaceID, Env: e, Doc: rev.Document, Service: in.ID})
			if err != nil {
				return nil, s.fail(err)
			}
			return &whereOut{*s.buildWhere(n, pr.ID, in.ID)}, nil
		})
}

// goneList is what deleting a list means.
func goneList(l *buildnodes.BuildList, uses []BuildListUse, isDefault bool, see func(project, workspace string) bool) string {
	const most = 8
	var names []string
	hidden := 0
	for _, u := range uses {
		ws := ""
		if u.Kind == "workspace" {
			ws = u.ID
		}
		name := u.Name
		if u.Kind != "workspace" && u.Kind != "project" {
			name = u.ProjectName + " / " + name
		}
		if !see(u.ProjectID, ws) || len(names) == most {
			hidden++
			continue
		}
		names = append(names, u.Kind+" "+name)
	}
	if hidden > 0 {
		names = append(names, fmt.Sprintf("%d more", hidden))
	}
	if l.ID == buildnodes.DefaultList {
		return "The list Default goes back to what it was at first: every machine that may build, the server last. That counts for everything that uses it."
	}
	say := "Nothing chose it."
	if len(names) > 0 {
		say = l.Name + " is used by " + strings.Join(names, ", ") + ". They get the list they inherit instead."
	}
	if isDefault {
		say = l.Name + " is the list that everything without a choice of its own uses. That becomes Default instead."
		if len(names) > 0 {
			say += " It was also chosen by " + strings.Join(names, ", ") + "."
		}
	}
	return say
}
