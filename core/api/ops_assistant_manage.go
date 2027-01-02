package api

// The assistant's tools for what has no draft (D453): projects, environments,
// dashboards, monitors, saved queries, errors and volume snapshots. Each of
// these calls is a card that runs on the person's click (ops_assistant_act.go).
// The card says what the thing is called and, for a change, what differs from
// now, both read by Kild: the model's words are not on it. A delete gets the
// name it must confirm from here too.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/store"
)

// assistantManage always asks, in every environment.
var assistantManage = []string{
	"create-project", "update-project", "delete-project", "create-environment", "update-environment", "delete-environment",
	"update-dashboard", "delete-dashboard", "create-monitor", "update-monitor", "delete-monitor", "ack-monitor", "silence-monitor", "unsilence-monitor",
	"create-saved-query", "update-saved-query", "delete-saved-query", "delete-issue", "delete-volume-snapshot",
	"switch-port-server", "create-build-list", "update-build-list", "delete-build-list", "choose-build-list",
}

// manageTarget is actTargetOf for assistantManage and for what else is not named by a resource's id alone; nil: neither.
func (s *Server) manageTarget(ctx context.Context, p *auth.Principal, op string, in map[string]json.RawMessage) (*actTarget, error) {
	id := argString(in, "id")
	switch op {
	case "create-project":
		t := &actTarget{shown: []string{"name", "workspaceId"}, title: "Create the project " + argString(in, "name")}
		if id := argString(in, "workspaceId"); id != "" {
			ws, err := s.Authz.Workspace(ctx, p, authz.Read, id)
			if err != nil {
				return nil, err
			}
			t.detail = "workspace: " + ws.Name
		}
		return t, nil
	case "update-project", "delete-project", "create-environment":
		pr, err := s.Authz.Project(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		switch op {
		case "update-project":
			return &actTarget{pr: pr, all: true, title: "Change the project " + pr.Name, detail: changesText(fields(pr), in, false)}, nil
		case "create-environment":
			return &actTarget{pr: pr, shown: []string{"name"}, title: "Create the environment " + argString(in, "name") + " in " + pr.Name}, nil
		}
		envs, err := s.st.ListEnvironments(ctx, pr.ID)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(envs))
		for _, e := range envs {
			names = append(names, e.Name)
		}
		return &actTarget{pr: pr, title: "Delete the project " + pr.Name, detail: "With everything in its environments: " + strings.Join(names, ", "), confirm: pr.Name}, nil
	case "update-environment", "delete-environment", "sleep-environment", "wake-environment":
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		t := &actTarget{env: e, pr: pr}
		switch op {
		case "update-environment":
			t.all, t.title, t.detail = true, "Change the environment "+e.Name, changesText(fields(e), in, false)
		case "sleep-environment":
			t.title = "Put the environment " + e.Name + " to sleep"
		case "wake-environment":
			t.title = "Wake the environment " + e.Name
		default:
			doc, _, err := s.envState(ctx, e.ID)
			if err != nil {
				return nil, err
			}
			t.title, t.detail, t.confirm = "Delete the environment "+e.Name, "With all it holds: "+contentText(doc), e.Name
		}
		return t, nil
	case "switch-port-server":
		e, pr, _, r, err := s.resource(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		to, err := s.portServer(argString(in, "to"))
		if err != nil {
			return nil, err
		}
		port := strings.ToUpper(argString(in, "kind")) + " port " + strings.Trim(string(in["port"]), `"`)
		return &actTarget{env: e, pr: pr, shown: []string{"to", "kind", "port", "confirm"}, title: "Run " + r.Name + " on " + s.nodes.Name(cmp.Or(to, placement.Server)),
			detail: "Its data goes with it, and " + port + " opens there. People who are connected are cut off once.", confirm: "true"}, nil
	case "create-build-list", "update-build-list", "delete-build-list":
		if s.builders.Lists() == nil {
			return nil, problem(http.StatusConflict, "no_data_dir", "This Kild has no data directory", "Without one every build runs on the server, so there are no build lists.")
		}
		if op == "create-build-list" {
			l := buildnodes.BuildList{Scope: argString(in, "scope"), ScopeID: argString(in, "scopeId")}
			if err := s.buildListPlace(ctx, authz.Read, &l); err != nil {
				return nil, err
			}
			of, err := s.buildListFor(ctx, p, l)
			if err != nil {
				return nil, err
			}
			if l, err = s.buildListNext(ctx, in, l); err != nil {
				return nil, err
			}
			return &actTarget{all: true, title: "Make the build list " + l.Name + " for " + of, detail: s.buildListText(nil, l)}, nil
		}
		l, err := s.builders.Lists().Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := s.buildListPlace(ctx, authz.Read, &l); err != nil {
			return nil, err
		}
		of, err := s.buildListFor(ctx, p, l)
		if err != nil {
			return nil, err
		}
		uses, err := s.buildListUses(ctx)
		if err != nil {
			return nil, err
		}
		isDefault, err := s.isDefaultList(ctx, l)
		if err != nil {
			return nil, err
		}
		if op == "delete-build-list" {
			see, err := s.seesProjects(ctx, p)
			if err != nil {
				return nil, err
			}
			return &actTarget{all: true, title: "Delete the build list " + l.Name + " for " + of, detail: goneList(&l, uses[l.ID], isDefault, see), confirm: "true"}, nil
		}
		next, err := s.buildListNext(ctx, in, l)
		if err != nil {
			return nil, err
		}
		detail := s.buildListText(&l, next)
		if isDefault {
			detail += "\nEverything that chose no other list builds by it"
		}
		if n := len(uses[l.ID]); n > 0 {
			detail += fmt.Sprintf("\nPlaces that chose it: %d", n)
		}
		return &actTarget{all: true, title: "Change the build list " + l.Name + " for " + of, detail: detail}, nil
	case "choose-build-list":
		return s.chooseListTarget(ctx, p, in)
	case "take-volume-snapshot", "restore-volume-snapshot", "delete-volume-snapshot":
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, argString(in, "env"))
		if err != nil {
			return nil, err
		}
		v, err := s.volumeFor(ctx, authz.Read, e.ID, id)
		if err != nil {
			return nil, err
		}
		t := &actTarget{env: e, pr: pr, title: "Take a snapshot of the volume " + v.res.Name}
		if op == "take-volume-snapshot" {
			return t, nil
		}
		sn, err := s.findSnapshot(ctx, v, argString(in, "snap"))
		if err != nil {
			return nil, err
		}
		name := firstNonEmpty(sn.Labels[snapLabelName], sn.SnapshotId)
		if op == "restore-volume-snapshot" {
			t.title, t.detail = "Stage a volume from the snapshot "+name, "Of the volume "+v.res.Name
		} else {
			t.title, t.detail, t.confirm = "Delete the snapshot "+name, "Of the volume "+v.res.Name, "true"
		}
		return t, nil
	case "update-dashboard", "delete-dashboard":
		pr, err := s.Authz.Project(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		d, err := s.dashboardIn(ctx, p, pr.ID, argString(in, "dashboardId"))
		if err != nil {
			return nil, err
		}
		if err := s.canWriteDashboard(ctx, p, d); err != nil {
			return nil, err
		}
		if op == "delete-dashboard" {
			return &actTarget{pr: pr, title: "Delete the dashboard " + d.Name, detail: fmt.Sprintf("%d panels", len(d.Panels)), confirm: d.Name}, nil
		}
		var next monitors.Dashboard
		if err := asBody(in, &next); err != nil {
			return nil, err
		}
		if err := s.obs2.monitors.NormalizeDashboard(&next); err != nil {
			return nil, err
		}
		return &actTarget{pr: pr, all: true, title: "Change the dashboard " + d.Name, detail: changesText(fields(d), rawFields(next), true)}, nil
	case "create-monitor":
		pr, err := s.Authz.Project(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		return &actTarget{pr: pr, all: true, title: "Create the monitor " + argString(in, "name"), detail: changesText(nil, s.namedPlace(ctx, p, in), false)}, nil
	case "update-monitor", "delete-monitor", "ack-monitor", "silence-monitor", "unsilence-monitor":
		_, m, err := s.monitorIn(ctx, authz.Read, id, argString(in, "monitorId"))
		if err != nil {
			return nil, err
		}
		pr, err := s.Authz.Project(ctx, p, authz.Read, id)
		if err != nil {
			return nil, err
		}
		t := &actTarget{pr: pr}
		switch op {
		case "update-monitor":
			var next monitors.Monitor // as it will be saved: what a PUT leaves out has defaults
			if err := asBody(in, &next); err != nil {
				return nil, err
			}
			if err := s.obs2.monitors.Prepare(ctx, m, &next); err != nil {
				return nil, err
			}
			t.all, t.title, t.detail = true, "Change the monitor "+m.Name, changesText(parsed(s.namedPlace(ctx, p, rawFields(m))), s.namedPlace(ctx, p, rawFields(next)), true)
		case "delete-monitor":
			t.title, t.detail, t.confirm = "Delete the monitor "+m.Name, "With its alert history", m.Name
		case "ack-monitor":
			t.title = "Acknowledge the alert of " + m.Name
		case "silence-monitor":
			t.title = "Silence the monitor " + m.Name
		default:
			t.title = "End the silence of " + m.Name
			t.confirm = "true"
		}
		return t, nil
	case "create-saved-query":
		pr, err := s.Authz.Project(ctx, p, authz.Read, argString(in, "projectId"))
		if err != nil {
			return nil, err
		}
		return &actTarget{pr: pr, all: true, title: "Save the query " + argString(in, "name"), detail: changesText(nil, in, false)}, nil
	case "update-saved-query", "delete-saved-query":
		_, q, err := s.readSaved(ctx, argString(in, "queryId"))
		if err != nil {
			return nil, err
		}
		if err := s.canEditSaved(ctx, p, q); err != nil {
			return nil, err
		}
		pr, err := s.st.GetProject(ctx, q.ProjectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) { // a query everybody uses outlives its project
			return nil, err
		}
		if op == "delete-saved-query" {
			return &actTarget{pr: pr, title: "Delete the saved query " + q.Name, detail: q.Query, confirm: q.Name}, nil
		}
		return &actTarget{pr: pr, all: true, title: "Change the saved query " + q.Name, detail: changesText(fields(q), in, false)}, nil
	case "update-issue", "delete-issue":
		c, list, err := s.issuesOf(ctx, id, []string{argString(in, "issue")}, true)
		if err != nil {
			return nil, s.failIssues(err)
		}
		i := list[0]
		name := clip(oneLine(strings.TrimPrefix(i.Type+": "+i.Message, ": ")), 80)
		if op == "delete-issue" {
			return &actTarget{env: c.envs[i.Env], pr: c.pr, title: "Delete the error " + name, detail: fmt.Sprintf("%d occurrences", i.Count), confirm: "true"}, nil
		}
		old := fields(i)
		old["assignee"] = i.Assignee // no field of its JSON
		return &actTarget{env: c.envs[i.Env], pr: c.pr, all: true, title: "Change the error " + name, detail: changesText(old, in, false)}, nil
	}
	return nil, nil
}

// chooseListTarget is the card of choose-build-list: where, the list, and the one it had.
func (s *Server) chooseListTarget(ctx context.Context, p *auth.Principal, in map[string]json.RawMessage) (*actTarget, error) {
	if s.builders.Lists() == nil {
		return nil, problem(http.StatusConflict, "no_data_dir", "This Kild has no data directory", "Without one every build runs on the server, so there are no build lists.")
	}
	var c buildListChoice
	if err := asBody(in, &c); err != nil {
		return nil, err
	}
	t := &actTarget{all: true}
	ref := config.Ref{Scope: config.Scope(c.Scope), ID: c.ScopeID}
	q, of := ChainQuery{}, "this Kild"
	switch ref.Scope {
	case config.ScopeInstance:
		ref.ID = ""
		if err := s.Authz.Check(ctx, p, authz.Read, authz.Resource{Kind: authz.KindInstance}); err != nil {
			return nil, err
		}
	case config.ScopeWorkspace:
		ws, err := s.Authz.Workspace(ctx, p, authz.Read, ref.ID)
		if err != nil {
			return nil, err
		}
		q.WorkspaceID, of = ws.ID, "the workspace "+ws.Name
	case config.ScopeProject:
		pr, err := s.Authz.Project(ctx, p, authz.Read, ref.ID)
		if err != nil {
			return nil, err
		}
		t.pr, q.ProjectID, of = pr, pr.ID, "the project "+pr.Name
	case config.ScopeEnvironment:
		e, pr, err := s.Authz.Env(ctx, p, authz.Read, ref.ID)
		if err != nil {
			return nil, err
		}
		t.env, t.pr, q.EnvironmentID, of = e, pr, e.ID, "the environment "+e.Name+" of "+pr.Name
	default:
		return nil, problem(http.StatusUnprocessableEntity, "invalid", "Not a place that uses a build list", "scope is instance, workspace, project or environment. For one service stage config.buildList.")
	}
	v, err := s.buildLists(ctx, p, q, false)
	if err != nil {
		return nil, err
	}
	now, next := "", v.InheritedID
	for _, l := range v.Items {
		if l.Default {
			now = l.Name
		}
	}
	if c.List != "" {
		l, err := s.buildListAt(ctx, ref, c.List)
		if err != nil {
			return nil, err
		}
		next = l.ID
	}
	l, err := s.builders.Lists().Get(ctx, next)
	if err != nil {
		return nil, err
	}
	t.title = "Use the build list " + l.Name + " for " + of
	if t.detail = "Now: " + now; c.List == "" {
		t.detail += "\nThe choice made here is taken back, so it goes by the one it inherits"
	}
	t.detail += "\n" + s.buildListText(nil, l)
	return t, nil
}

// buildListFor words who can use a list.
func (s *Server) buildListFor(ctx context.Context, p *auth.Principal, l buildnodes.BuildList) (string, error) {
	if l.ScopeID == "" {
		return "everybody on this Kild", nil
	}
	ws, err := s.Authz.Workspace(ctx, p, authz.Read, l.ScopeID)
	if err != nil {
		return "", err
	}
	return "the workspace " + ws.Name, nil
}

// buildListNext is a build list as it will be saved. was is the list, or the place of a new one.
func (s *Server) buildListNext(ctx context.Context, in map[string]json.RawMessage, was buildnodes.BuildList) (buildnodes.BuildList, error) {
	var b buildListIn
	if err := asBody(in, &b); err != nil {
		return was, err
	}
	l := b.list(was.ID, 0)
	l.Scope, l.ScopeID = was.Scope, was.ScopeID
	return l, s.builders.Lists().Check(ctx, was.ScopeID, &l)
}

// The words of a build list's choices, as its page has them.
var buildListWords = map[string]string{
	placement.BuildAuto: "Auto", placement.BuildRoom: "More resources available", placement.BuildTurns: "Round robin", placement.BuildSpare: "Spare the server",
	buildnodes.CacheKeep: "Keep on the machine", buildnodes.CacheShare: "Share between machines", buildnodes.CacheClear: "Clear automatically",
}

// buildListText is what a card says of a build list, with every machine by name and in
// order, as somebody agrees to where code is built. With was it is only what changes.
func (s *Server) buildListText(was *buildnodes.BuildList, l buildnodes.BuildList) string {
	lines := func(l buildnodes.BuildList) [][2]string {
		names := func(ids []string) string {
			out := make([]string, len(ids))
			for i, id := range ids {
				out[i] = s.nodes.Name(id)
			}
			return cmp.Or(strings.Join(out, ", "), "none")
		}
		pool := "every machine that may build"
		if !l.Everyone {
			pool = names(l.Pool)
		}
		return [][2]string{{"Name", l.Name}, {"Machines", pool}, {"Picked by", buildListWords[l.Strategy]}, {"When none of them can", names(l.Fallbacks)}, {"Build cache", buildListWords[l.Cache]}}
	}
	var out []string
	for i, x := range lines(l) {
		switch {
		case was == nil:
			if i > 0 { // the title has the name
				out = append(out, x[0]+": "+x[1])
			}
		case lines(*was)[i] != x:
			out = append(out, x[0]+": "+lines(*was)[i][1]+" → "+x[1])
		}
	}
	return cmp.Or(strings.Join(out, "\n"), "Nothing changes")
}

// withConfirm is a delete's arguments with the confirmation it asks for: the card's click is that.
func withConfirm(raw json.RawMessage, confirm string) json.RawMessage {
	in := map[string]json.RawMessage{}
	_ = json.Unmarshal(raw, &in)
	in["confirm"], _ = json.Marshal(confirm)
	out, _ := json.Marshal(in)
	return out
}

func contentText(doc *domain.Document) string {
	n := map[domain.ResourceKind]int{}
	for _, r := range doc.Resources {
		n[r.Kind]++
	}
	var out []string
	for k, c := range n {
		word := string(k)
		if c != 1 {
			word += "s"
		}
		out = append(out, fmt.Sprintf("%d %s", c, word))
	}
	if len(out) == 0 {
		return "nothing"
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// Of a call's arguments: which thing it is, and what only Kild writes.
var notChanges = []string{"id", "env", "snap", "issue", "queryId", "dashboardId", "monitorId", "projectId", "confirm", "ownerId", "createdAt", "createdBy", "updatedAt", "state", "builtin", "serviceName"}

// changesText is what a call would change, a line for each field: "threshold: 80 → 90". replace: fields left out
// are lost, as with every PUT, and are listed too. old nil: a new thing.
func changesText(old map[string]any, in map[string]json.RawMessage, replace bool) string {
	next := parsed(in)
	if replace {
		for k, v := range old {
			if _, ok := next[k]; !ok && !emptyJSON(v) {
				next[k] = nil
			}
		}
	}
	keys := make([]string, 0, len(next))
	for k := range next {
		if !slices.Contains(notChanges, k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		a, b := old[k], next[k]
		switch {
		case emptyJSON(a) && emptyJSON(b) || reflect.DeepEqual(a, b):
		case old == nil:
			out = append(out, k+": "+jsonText(b))
		case jsonText(a) == jsonText(b): // two lists as long as each other
			out = append(out, k+": changed")
		default:
			out = append(out, k+": "+jsonText(a)+" → "+jsonText(b))
		}
	}
	return clip(strings.Join(out, "\n"), 2000)
}

func parsed(in map[string]json.RawMessage) map[string]any {
	out := map[string]any{}
	for k, raw := range in {
		var v any
		_ = json.Unmarshal(raw, &v)
		out[k] = v
	}
	return out
}

// restText lists the arguments a card's own words do not tell.
func restText(in map[string]json.RawMessage, told []string) string {
	rest := maps.Clone(in)
	for _, k := range told {
		delete(rest, k)
	}
	return changesText(nil, rest, false)
}

// fields and rawFields are v's JSON, field by field, without what only its owner may know.
func fields(v any) map[string]any { return parsed(rawFields(v)) }

func rawFields(v any) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	b, _ := json.Marshal(v)
	_ = json.Unmarshal([]byte(forModel(string(b))), &out)
	return out
}

// asBody decodes a call's body fields as the operation will.
func asBody(in map[string]json.RawMessage, v any) error {
	b, _ := json.Marshal(in)
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%w: the body: %w", store.ErrInvalid, err)
	}
	return nil
}

// namedPlace is in with the names of its environment and service instead of their ids.
func (s *Server) namedPlace(ctx context.Context, p *auth.Principal, in map[string]json.RawMessage) map[string]json.RawMessage {
	m := &assistant.Mention{EnvironmentID: argString(in, "environmentId"), ResourceID: argString(in, "serviceId")}
	s.mentionReader(p).place(ctx, m)
	in = maps.Clone(in)
	for id, name := range map[string]string{"environmentId": m.Environment, "serviceId": m.Resource} {
		if name != "" {
			delete(in, id)
			in[strings.TrimSuffix(id, "Id")], _ = json.Marshal(name)
		}
	}
	return in
}

func emptyJSON(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case float64:
		return v == 0
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

func jsonText(v any) string {
	switch v := v.(type) {
	case nil:
		return "none"
	case string:
		return clip(oneLine(v), 200)
	case []any:
		if len(v) == 0 {
			return "none"
		}
		return fmt.Sprintf("%d entries", len(v))
	}
	b, _ := json.Marshal(v)
	return clip(string(b), 200)
}

// pingToken is the secret half of a heartbeat's address: whoever knows it can say that a job ran.
var pingToken = regexp.MustCompile(`("(?:pingToken|pingUrl)":\s*)"[^"]*"`)

// forModel takes out of an answer what no model provider should be sent.
func forModel(text string) string { return pingToken.ReplaceAllString(text, `$1""`) }
