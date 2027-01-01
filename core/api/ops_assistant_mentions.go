package api

// Mentions of the assistant (D453): what "@name" in a message points at. The
// client sends ids; here each one is looked up with the rights of the person
// who asks, and everything else about it (names, state, summary) is written
// by Kild. What they may not see is answered like what is gone, so a mention
// tells nobody that something exists. One lookup of each environment, project
// and error database serves a whole message.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/monitors"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry/query"
	"github.com/lu2000luk/kild/core/vars"
	"github.com/lu2000luk/kild/core/workflows"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// mentionReader looks mentions up for one person and one request.
type mentionReader struct {
	s        *Server
	p        *auth.Principal
	envs     map[string]*mentionEnv
	projects map[string]*domain.Project     // nil: not theirs to see
	found    map[string]*issues.Issue       // by project/id
	flowsOf  map[string]*workflows.Overview // by project
	tctx     context.Context                // for the telemetry store
	stored   bool                           // a conversation is shown: its traces are not asked for again, they never change
	broken   bool                           // Kild's own store failed: what is missing may be there
}

func (s *Server) mentionReader(p *auth.Principal) *mentionReader {
	return &mentionReader{s: s, p: p, envs: map[string]*mentionEnv{}, projects: map[string]*domain.Project{}, found: map[string]*issues.Issue{}, flowsOf: map[string]*workflows.Overview{}}
}

// miss notes why something was not found: that it is not there, or theirs, is one thing, a store that fails another.
func (r *mentionReader) miss(err error) {
	var answer huma.StatusError // what an operation says itself
	if errors.As(err, &answer) && answer.GetStatus() < 500 {
		return
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, authz.ErrForbidden) && !errors.Is(err, issues.ErrNotFound) && !errors.Is(err, workflows.ErrNotFound) {
		r.broken = true
		r.s.log.Warn("mention not looked up", "err", err)
	}
}

type mentionEnv struct {
	e     *domain.Environment
	pr    *domain.Project
	head  *domain.Document
	draft *domain.Document // read when it is needed
}

func (r *mentionReader) env(ctx context.Context, id string) *mentionEnv {
	if v, ok := r.envs[id]; ok {
		return v
	}
	var out *mentionEnv
	e, pr, err := r.s.Authz.Env(ctx, r.p, authz.Read, id)
	if err == nil {
		var doc *domain.Document
		if doc, _, err = r.s.envState(ctx, id); err == nil {
			out = &mentionEnv{e: e, pr: pr, head: doc}
		}
	}
	r.miss(err)
	r.envs[id] = out
	return out
}

// documents are what the person has staged, with the names they see, then what is deployed: something they mean to delete is only there.
func (r *mentionReader) documents(ctx context.Context, v *mentionEnv) func(func(*domain.Document) bool) {
	return func(yield func(*domain.Document) bool) {
		if v.draft == nil {
			d, err := r.s.draftOrHead(ctx, r.p, v.e)
			if err != nil {
				d = domain.NewDocument()
			}
			v.draft = d
		}
		if yield(v.draft) {
			yield(v.head)
		}
	}
}

func (r *mentionReader) project(ctx context.Context, id string) *domain.Project {
	if pr, ok := r.projects[id]; ok {
		return pr
	}
	pr, err := r.s.Authz.Project(ctx, r.p, authz.Read, id)
	if err != nil {
		r.miss(err)
		pr = nil
	}
	r.projects[id] = pr
	return pr
}

// resolveMentions answers list as Kild knows it, in the same order. Each thing is looked up once, however often it is
// mentioned. stored: they are those of a conversation, resolved when it was sent.
func (s *Server) resolveMentions(ctx context.Context, p *auth.Principal, list []*assistant.Mention, stored bool) []*assistant.Mention {
	r := s.mentionReader(p)
	r.stored = stored
	tctx, cancel := context.WithTimeout(ctx, assistant.SetMentionsTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	r.tctx = tctx
	errs := map[string][]string{}
	for _, m := range list {
		if m.Kind == assistant.MentionError && !slices.Contains(errs[m.ProjectID], m.ID) {
			errs[m.ProjectID] = append(errs[m.ProjectID], m.ID)
		}
	}
	for project, ids := range errs {
		c, err := s.issueScope(ctx, project)
		if err != nil {
			continue
		}
		l, err := s.issues().svc.Get(ctx, project, ids...)
		r.miss(err)
		for _, i := range l {
			if c.envs[i.Env] != nil {
				r.found[project+"/"+i.ID] = i
			}
		}
	}
	done := map[string]*assistant.Mention{}
	out := make([]*assistant.Mention, len(list))
	for i, in := range list {
		same := *in
		same.Label = ""
		key, _ := json.Marshal(same)
		if d := done[string(key)]; d != nil {
			m := *d
			m.Label, out[i] = clip(oneLine(in.Label), 200), &m
			continue
		}
		m := &assistant.Mention{Kind: in.Kind, Label: clip(oneLine(in.Label), 200), ID: in.ID, ProjectID: in.ProjectID, EnvironmentID: in.EnvironmentID, ResourceID: in.ResourceID}
		if in.Kind == assistant.MentionMetric || in.Kind == assistant.MentionQuery { // only these have words of the client
			m.Name, m.Query, m.Range, m.Summary = clip(oneLine(in.Name), 200), in.Query, clip(oneLine(in.Range), 100), in.Summary
		}
		if in.Kind == assistant.MentionTrace {
			m.Name = clip(oneLine(in.Name), 200) // until the telemetry store says more
			if stored {
				m.Summary = in.Summary
			}
		}
		m.Gone = !r.fill(ctx, m)
		if m.Gone {
			m.Name = clip(oneLine(firstNonEmpty(in.Name, in.Label)), 120) // what they called it themselves
			m.ResourceKind, m.Resource, m.Environment, m.Project, m.Summary, m.Icon = "", "", "", "", "", nil
			m.ProjectID, m.EnvironmentID, m.ResourceID = in.ProjectID, in.EnvironmentID, in.ResourceID // nothing found out on the way
			if r.broken {
				m.Gone, m.Summary = false, "Kild could not look it up just now"
			}
		}
		done[string(key)], out[i] = m, m
	}
	return out
}

// iconOf is the icon the canvas shows.
func iconOf(x *domain.Resource) *domain.Icon {
	if x.Icon.Kind == "" {
		return &defaultIcon
	}
	return &x.Icon
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// fill writes what Kild knows about m; false: it is not there, or not theirs to see.
func (r *mentionReader) fill(ctx context.Context, m *assistant.Mention) bool {
	s := r.s
	switch m.Kind {
	case assistant.MentionProject:
		m.ProjectID = firstNonEmpty(m.ID, m.ProjectID)
		pr := r.project(ctx, m.ProjectID)
		if pr == nil {
			return false
		}
		m.ID, m.Name, m.Icon = pr.ID, pr.Name, &pr.Icon
		return true
	case assistant.MentionEnvironment:
		v := r.env(ctx, firstNonEmpty(m.ID, m.EnvironmentID))
		if v == nil {
			return false
		}
		m.ID, m.EnvironmentID, m.ProjectID, m.Name, m.Project = v.e.ID, v.e.ID, v.pr.ID, v.e.Name, v.pr.Name
		if v.e.Protected {
			m.Summary = "protected"
		}
		return true
	case assistant.MentionService, assistant.MentionVolume, assistant.MentionVariable, assistant.MentionFile:
		return r.inEnv(ctx, m)
	}

	// The rest belongs to a project, and an error or a chart to an environment of it as well.
	if m.Kind == assistant.MentionError { // seen with rights on its environment alone
		i := r.found[m.ProjectID+"/"+m.ID]
		if i == nil {
			return false
		}
		m.EnvironmentID, m.ResourceID = i.Env, i.Service
		m.Name = clip(oneLine(strings.TrimPrefix(i.Type+": "+i.Message, ": ")), 200)
		m.Summary = fmt.Sprintf("%s, %d times, last %s", i.Status, i.Count, i.LastSeen.UTC().Format(time.RFC3339))
		if i.File != "" {
			m.Summary += fmt.Sprintf(", in %s:%d", i.File, i.Line)
		}
		r.place(ctx, m)
		return true
	}
	if m.Kind == assistant.MentionWorkflow { // the same
		return r.workflow(ctx, m)
	}
	pr := r.project(ctx, m.ProjectID)
	if pr == nil {
		return false
	}
	m.Project = pr.Name
	if m.EnvironmentID != "" {
		if v := r.env(ctx, m.EnvironmentID); v == nil || v.pr.ID != pr.ID {
			return false
		}
	}
	switch m.Kind {
	case assistant.MentionDashboard:
		d, err := s.dashboardIn(ctx, r.p, pr.ID, m.ID)
		if err != nil {
			r.miss(err)
			return false
		}
		m.Name, m.Summary = d.Name, fmt.Sprintf("%d panels", len(d.Panels))
		if d.Builtin {
			m.Summary += ", built in"
		}
	case assistant.MentionMonitor:
		mo, err := s.obs2.monitors.Get(ctx, m.ID)
		if err != nil || mo.ProjectID != pr.ID {
			r.miss(err)
			return false
		}
		m.Name, m.EnvironmentID, m.ResourceID, m.Summary = mo.Name, mo.EnvironmentID, mo.ServiceID, mo.Kind
		if mo.State != nil {
			m.Summary += ", " + mo.State.State
		}
	case assistant.MentionTrace:
		return r.trace(ctx, m)
	case assistant.MentionMetric:
		if m.ID != "" {
			did, pid, _ := strings.Cut(m.ID, "/")
			d, err := s.dashboardIn(ctx, r.p, pr.ID, did)
			if err != nil {
				r.miss(err)
				return false
			}
			i := slices.IndexFunc(d.Panels, func(x monitors.Panel) bool { return x.ID == pid })
			if i < 0 {
				return false
			}
			m.Name = firstNonEmpty(d.Panels[i].Title, "Panel")
			m.Query = d.Panels[i].Query
			m.Summary = "panel of the dashboard " + d.Name + " (" + d.Panels[i].Signal + ")"
		} else if m.Query == "" && (m.ResourceID == "" || m.EnvironmentID == "") { // a queue's charts have no query, but a queue
			return false
		}
	case assistant.MentionQuery:
		if m.ID != "" {
			_, q, err := s.readSaved(ctx, m.ID)
			if err != nil {
				r.miss(err)
				return false
			}
			m.Name, m.Query, m.Range = q.Name, q.Query, firstNonEmpty(m.Range, q.Range)
		} else if m.Query == "" {
			return false
		}
	default:
		return false
	}
	r.place(ctx, m)
	return true
}

// workflow fills in a workflow, whose id is its name, or one of its runs.
func (r *mentionReader) workflow(ctx context.Context, m *assistant.Mention) bool {
	c, err := r.s.issueScope(ctx, m.ProjectID)
	if err != nil {
		r.miss(err)
		return false
	}
	eng := r.s.workflows().eng
	if m.ResourceID != "" {
		o, err := r.flows(ctx, c)
		if err != nil {
			r.miss(err)
			return false
		}
		i := slices.IndexFunc(o.Workflows, func(w workflows.Workflow) bool { return w.ServiceID == m.ResourceID && w.Name == m.ID })
		if i < 0 {
			return false
		}
		*m = *workflowMention(c, &o.Workflows[i], m)
		r.place(ctx, m)
		return true
	}
	env, _, err := eng.EnvOf(ctx, m.ProjectID, c.ids(), m.ID)
	if err != nil {
		r.miss(err)
		return false
	}
	l, err := eng.Runs(ctx, m.ProjectID, workflows.Filter{Envs: []string{env}, Q: m.ID, Limit: 1})
	if err != nil || len(l) == 0 || l[0].ID != m.ID {
		r.miss(err)
		return false
	}
	m.EnvironmentID, m.ResourceID = env, l[0].ServiceID
	r.place(ctx, m)
	m.ResourceID = "" // it says what the id is of
	m.Name = clip(oneLine(l[0].Workflow), 190) + " " + m.ID[max(0, len(m.ID)-6):]
	m.Summary = fmt.Sprintf("a run, %s, %d of %d steps done, started %s", l[0].Status, l[0].StepsDone, l[0].Steps, l[0].CreatedAt.UTC().Format(time.RFC3339))
	return true
}

// flows are the workflows of a project, read once.
func (r *mentionReader) flows(ctx context.Context, c *issueScope) (*workflows.Overview, error) {
	if o := r.flowsOf[c.pr.ID]; o != nil {
		return o, nil
	}
	o, err := r.s.workflows().eng.Overview(ctx, c.pr.ID, c.ids(), 1)
	if err != nil {
		return nil, err
	}
	r.flowsOf[c.pr.ID] = &o
	return &o, nil
}

func workflowMention(c *issueScope, w *workflows.Workflow, label *assistant.Mention) *assistant.Mention {
	n := w.Counts
	return &assistant.Mention{Kind: assistant.MentionWorkflow, Label: label.Label, ID: w.Name, Name: clip(oneLine(w.Name), 200), ProjectID: c.pr.ID, Project: c.pr.Name, EnvironmentID: w.EnvironmentID, ResourceID: w.ServiceID,
		Summary: fmt.Sprintf("a workflow, %d runs in progress, %d failed", n.Running+n.Waiting+n.Paused+n.Stopped, n.Failed)}
}

// place adds the names of where m is.
func (r *mentionReader) place(ctx context.Context, m *assistant.Mention) {
	if m.EnvironmentID == "" {
		return
	}
	v := r.env(ctx, m.EnvironmentID)
	if v == nil {
		return
	}
	m.Environment, m.Project = v.e.Name, v.pr.Name
	if m.ResourceID != "" {
		for doc := range r.documents(ctx, v) {
			if x := doc.Resources[m.ResourceID]; x != nil {
				m.Resource = x.Name
				return
			}
		}
	}
}

func (r *mentionReader) inEnv(ctx context.Context, m *assistant.Mention) bool {
	if m.EnvironmentID == "" { // a page that lists services of a whole project may not know it
		id := m.ResourceID
		if m.Kind == assistant.MentionService || m.Kind == assistant.MentionVolume {
			id = m.ID
		}
		m.EnvironmentID, _ = r.s.index.env(ctx, id)
	}
	v := r.env(ctx, m.EnvironmentID)
	if v == nil {
		return false
	}
	m.ProjectID, m.Project, m.Environment = v.pr.ID, v.pr.Name, v.e.Name
	for doc := range r.documents(ctx, v) {
		switch m.Kind {
		case assistant.MentionService, assistant.MentionVolume:
			x := doc.Resources[m.ID]
			if x == nil {
				continue
			}
			m.Kind, m.Name, m.ResourceKind = assistant.MentionService, x.Name, string(x.Kind)
			m.Icon = iconOf(x)
			if x.Kind == domain.KindVolume {
				m.Kind = assistant.MentionVolume
			}
			return true
		case assistant.MentionVariable: // the name and whether it is a secret; never a value
			all := doc.SharedVariables
			if m.ResourceID != "" {
				x := doc.Resources[m.ResourceID]
				if x == nil {
					continue
				}
				all, m.Resource = x.Variables, x.Name
			}
			val, ok := all[m.ID]
			switch {
			case ok && vars.IsSealed(val):
				m.Summary = "secret: its value can't be read"
			case ok:
				m.Summary = ""
			case m.ResourceID != "" && strings.HasPrefix(m.ID, "KILD_"):
				m.Summary = "set by Kild"
			default:
				continue
			}
			if m.ResourceID == "" {
				m.Summary = strings.TrimPrefix(m.Summary+", shared by the environment", ", ")
			}
			m.Name = m.ID
			return true
		case assistant.MentionFile:
			x := doc.Resources[m.ResourceID]
			if x == nil || x.Kind != domain.KindFunction {
				continue
			}
			m.Name, m.Resource, m.Summary = m.ID, x.Name, ""
			if sp := functions.Of(x); sp == nil || !slices.ContainsFunc(sp.Files, func(f functions.File) bool { return f.Path == m.ID }) {
				m.Summary = "not in the saved code: it may be new in the editor, or come from a repository"
			}
			return true
		}
	}
	return false
}

var traceID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// trace reads the root span. A telemetry store that is slow or away leaves the id alone, which is all the tools need.
func (r *mentionReader) trace(ctx context.Context, m *assistant.Mention) bool {
	m.ID = strings.ToLower(m.ID)
	if !traceID.MatchString(m.ID) {
		return false
	}
	m.Name = firstNonEmpty(m.Name, "Trace "+m.ID[:8])
	if r.stored {
		r.place(ctx, m)
		return true
	}
	c, ok := r.s.telemetryClient()
	if !ok {
		return true
	}
	res, err := c.GetTrace(r.tctx, connect.NewRequest(&telemetryv1.GetTraceRequest{TraceId: m.ID}))
	if err != nil {
		return connect.CodeOf(err) != connect.CodeNotFound
	}
	spans := query.Merge(slices.DeleteFunc(res.Msg.Spans, func(sp *telemetryv1.Span) bool { return sp.Labels["project"] != m.ProjectID }))
	if len(spans) == 0 {
		return false
	}
	root, failed := spans[0], false
	for _, sp := range spans {
		if sp.ParentSpanId == "" {
			root = sp
		}
		failed = failed || sp.Error
	}
	if root.Labels[query.LabelRun] != "" {
		failed = root.Error
	}
	m.Name = clip(firstNonEmpty(oneLine(root.Name), m.Name), 200)
	m.EnvironmentID, m.ResourceID = root.Labels["environment"], root.Labels["service"]
	m.Summary = traceSummary(root.Service, root.DurationUs, len(spans), failed, query.Pending(root))
	r.place(ctx, m)
	return true
}

func traceSummary(service string, us int64, spans int, failed, runs bool) string {
	took := fmt.Sprintf("%.1f ms", float64(us)/1000)
	if runs {
		took = "in progress"
	}
	out := fmt.Sprintf("%s, %s, %d spans", oneLine(service), took, spans)
	if failed {
		out += ", failed"
	}
	return strings.TrimPrefix(out, ", ")
}

// mentionsOf checks and resolves the mentions of a message to send.
func (s *Server) mentionsOf(ctx context.Context, p *auth.Principal, chain config.Chain, list []*assistant.Mention) ([]*assistant.Mention, error) {
	if most := assistant.SetMentionsMax.Get(s.cfg, chain); len(list) > most {
		return nil, fmt.Errorf("%w: this message mentions %d things and may mention %d (assistant.mentions.max): remove some, or send them in a second message", store.ErrInvalid, len(list), most)
	}
	list = slices.DeleteFunc(list, func(m *assistant.Mention) bool { return m == nil })
	for _, m := range list { // the streaming route has no schema that checks this
		if len(m.ID) > 300 || len(m.ProjectID)+len(m.EnvironmentID)+len(m.ResourceID) > 300 || utf8.RuneCountInString(m.Query) > 20_000 || utf8.RuneCountInString(m.Summary) > 20_000 {
			return nil, fmt.Errorf("%w: a mention is too long: its id may have 300 characters, its query and summary 20000 each", store.ErrInvalid)
		}
	}
	if len(list) == 0 {
		return nil, nil
	}
	return s.resolveMentions(ctx, p, list, false), nil
}

// conversationView is c as the panel shows it, its mentions as they are now: renamed, or gone.
func (s *Server) conversationView(ctx context.Context, p *auth.Principal, c *assistant.Conversation) assistant.ConversationView {
	v := assistant.ViewOf(c)
	var all []*assistant.Mention
	for _, it := range v.Items {
		all = append(all, it.Mentions...)
	}
	if len(all) == 0 {
		return v
	}
	all = s.resolveMentions(ctx, p, all, true)
	for i := range v.Items {
		n := len(v.Items[i].Mentions)
		v.Items[i].Mentions, all = all[:n:n], all[n:]
	}
	return v
}

// MentionList is what the @ menu offers.
type MentionList struct {
	Items []*assistant.Mention `json:"items" nullable:"false" doc:"Grouped by kind, the best matches of each first."`
}

var mentionKinds = []string{assistant.MentionService, assistant.MentionVolume, assistant.MentionVariable, assistant.MentionFile, assistant.MentionMetric, assistant.MentionDashboard,
	assistant.MentionQuery, assistant.MentionError, assistant.MentionMonitor, assistant.MentionWorkflow, assistant.MentionTrace, assistant.MentionEnvironment, assistant.MentionProject}

// mentionMatch collects one kind: names that start with q first, then those that hold it.
type mentionMatch struct {
	q    string
	list []*assistant.Mention
}

func (l *mentionMatch) add(m *assistant.Mention) {
	if strings.Contains(strings.ToLower(m.Name), l.q) {
		l.list = append(l.list, m)
	}
}

func (l *mentionMatch) best(n int) []*assistant.Mention {
	rank := func(m *assistant.Mention) int {
		if strings.HasPrefix(strings.ToLower(m.Name), l.q) {
			return 0
		}
		return 1
	}
	sort.SliceStable(l.list, func(i, j int) bool {
		a, b := l.list[i], l.list[j]
		if x, y := rank(a), rank(b); x != y {
			return x < y
		}
		if x, y := strings.ToLower(a.Name), strings.ToLower(b.Name); x != y {
			return x < y
		}
		return a.Resource+a.ID < b.Resource+b.ID
	})
	return l.list[:min(n, len(l.list))]
}

func (s *Server) searchMentions(ctx context.Context, p *auth.Principal, q, envID, projectID string, kinds []string) ([]*assistant.Mention, error) {
	r := s.mentionReader(p)
	var env *mentionEnv
	if envID != "" {
		if env = r.env(ctx, envID); env == nil {
			return nil, fmt.Errorf("environment %s: %w", envID, store.ErrNotFound)
		}
		projectID = env.pr.ID
	}
	var pr *domain.Project
	if projectID != "" {
		if pr = r.project(ctx, projectID); pr == nil && env == nil {
			return nil, fmt.Errorf("project %s: %w", projectID, store.ErrNotFound)
		}
	}
	n := assistant.SetMentionsResults.Get(s.cfg, config.Instance)
	by := map[string]*mentionMatch{}
	for _, k := range mentionKinds {
		if len(kinds) == 0 || slices.Contains(kinds, k) {
			by[k] = &mentionMatch{q: strings.ToLower(strings.TrimLeft(q, " "))}
		}
	}
	wants := func(ks ...string) bool { return slices.ContainsFunc(ks, func(k string) bool { return by[k] != nil }) }
	add := func(m *assistant.Mention) {
		if l := by[m.Kind]; l != nil {
			l.add(m)
		}
	}
	// One kind that can't be read leaves the others: this is a menu, and the page of that kind says what is wrong.
	skip := func(kind string, err error) bool {
		if err != nil {
			s.log.Debug("mentions: a kind left out", "kind", kind, "err", err)
		}
		return err != nil
	}

	if env != nil && wants(assistant.MentionService, assistant.MentionVolume, assistant.MentionVariable, assistant.MentionFile) {
		doc, err := s.draftOrHead(ctx, p, env.e)
		if err != nil {
			return nil, err
		}
		at := func(m assistant.Mention) {
			m.ProjectID, m.Project, m.EnvironmentID, m.Environment = env.pr.ID, env.pr.Name, env.e.ID, env.e.Name
			add(&m)
		}
		for name := range doc.SharedVariables {
			at(assistant.Mention{Kind: assistant.MentionVariable, ID: name, Name: name})
		}
		for id, x := range doc.Resources {
			kind := assistant.MentionService
			if x.Kind == domain.KindVolume {
				kind = assistant.MentionVolume
			}
			at(assistant.Mention{Kind: kind, ID: id, Name: x.Name, ResourceKind: string(x.Kind), Icon: iconOf(x)})
			for name := range x.Variables {
				at(assistant.Mention{Kind: assistant.MentionVariable, ID: name, Name: name, ResourceID: id, Resource: x.Name})
			}
			if by[assistant.MentionFile] != nil && x.Kind == domain.KindFunction {
				if sp := functions.Of(x); sp != nil {
					for _, f := range sp.Files {
						at(assistant.Mention{Kind: assistant.MentionFile, ID: f.Path, Name: f.Path, ResourceID: id, Resource: x.Name})
					}
				}
			}
		}
	}
	if pr != nil && wants(assistant.MentionDashboard, assistant.MentionMetric) {
		if list, err := s.obs2.monitors.Dashboards(ctx, pr.ID, p.UserID()); !skip("dashboard", err) {
			for _, d := range append([]*monitors.Dashboard{monitors.BuiltinProject(pr.ID)}, list...) {
				add(&assistant.Mention{Kind: assistant.MentionDashboard, ID: d.ID, Name: d.Name, ProjectID: pr.ID, Project: pr.Name})
				for _, x := range d.Panels {
					if x.Title != "" {
						add(&assistant.Mention{Kind: assistant.MentionMetric, ID: d.ID + "/" + x.ID, Name: x.Title, ProjectID: pr.ID, Project: pr.Name, Summary: d.Name})
					}
				}
			}
		}
	}
	if pr != nil && by[assistant.MentionQuery] != nil {
		if list, err := s.savedFor(ctx, p, pr.ID); !skip("query", err) {
			for _, x := range list {
				add(&assistant.Mention{Kind: assistant.MentionQuery, ID: x.ID, Name: x.Name, ProjectID: pr.ID, Project: pr.Name, Range: x.Range})
			}
		}
	}
	if pr != nil && by[assistant.MentionMonitor] != nil {
		if list, err := s.obs2.monitors.List(ctx, pr.ID); !skip("monitor", err) {
			for _, x := range list {
				add(&assistant.Mention{Kind: assistant.MentionMonitor, ID: x.ID, Name: x.Name, ProjectID: pr.ID, Project: pr.Name, EnvironmentID: x.EnvironmentID, Summary: x.State.State})
			}
		}
	}
	if wants(assistant.MentionProject, assistant.MentionEnvironment) {
		prs, envs, _, err := s.visibleProjects(ctx, p, "", store.Page{Limit: 1000})
		if err != nil {
			return nil, err
		}
		names := map[string]string{}
		for _, x := range prs {
			names[x.ID] = x.Name
			add(&assistant.Mention{Kind: assistant.MentionProject, ID: x.ID, Name: x.Name, ProjectID: x.ID})
		}
		for _, x := range envs {
			if projectID == "" || x.ProjectID == projectID {
				add(&assistant.Mention{Kind: assistant.MentionEnvironment, ID: x.ID, Name: x.Name, EnvironmentID: x.ID, ProjectID: x.ProjectID, Project: names[x.ProjectID]})
			}
		}
	}
	if pr != nil && by[assistant.MentionWorkflow] != nil {
		c, err := s.issueScope(ctx, projectID)
		if err == nil {
			var o *workflows.Overview
			if o, err = r.flows(ctx, c); err == nil {
				names := s.issueServiceNames(ctx, c.ids())
				for i := range o.Workflows {
					if w := &o.Workflows[i]; envID == "" || w.EnvironmentID == envID {
						m := workflowMention(c, w, &assistant.Mention{})
						m.Resource, m.Environment = names[w.ServiceID], c.envs[w.EnvironmentID].Name
						add(m)
					}
				}
			}
		}
		skip("workflow", err)
	}
	// These two search in their own stores.
	if projectID != "" && by[assistant.MentionError] != nil {
		list, err := s.mentionErrors(ctx, projectID, envID, by[assistant.MentionError].q, n)
		skip("error", err)
		by[assistant.MentionError].list = list
	}
	if pr != nil && by[assistant.MentionTrace] != nil {
		list, err := s.mentionTraces(ctx, pr, envID, by[assistant.MentionTrace].q, n)
		skip("trace", err)
		by[assistant.MentionTrace].list = list
	}
	out := []*assistant.Mention{}
	for _, k := range mentionKinds {
		switch l := by[k]; {
		case l == nil:
		case k == assistant.MentionError || k == assistant.MentionTrace: // newest first already
			out = append(out, l.list...)
		default:
			out = append(out, l.best(n)...)
		}
	}
	return out, nil
}

func (s *Server) mentionErrors(ctx context.Context, projectID, envID, q string, n int) ([]*assistant.Mention, error) {
	c, err := s.issueScope(ctx, projectID)
	if err != nil {
		return nil, err
	}
	f := issues.Filter{Envs: c.ids(), Search: q, Sort: "last", Limit: n}
	if envID != "" {
		f.Envs = []string{envID}
	}
	if q == "" {
		f.Status = issues.Open
	}
	pg, err := s.issues().svc.List(ctx, projectID, f)
	if err != nil {
		return nil, err
	}
	out := []*assistant.Mention{}
	for _, i := range pg.Items {
		m := &assistant.Mention{Kind: assistant.MentionError, ID: i.ID, Name: clip(oneLine(strings.TrimPrefix(i.Type+": "+i.Message, ": ")), 200),
			ProjectID: projectID, Project: c.pr.Name, EnvironmentID: i.Env, ResourceID: i.Service, Summary: i.Status}
		if e := c.envs[i.Env]; e != nil {
			m.Environment = e.Name
		}
		out = append(out, m)
	}
	return out, nil
}

// mentionTraces finds traces by their id or by words in a span's name. Without either there is nothing worth listing: every request is a trace.
func (s *Server) mentionTraces(ctx context.Context, pr *domain.Project, envID, q string, n int) ([]*assistant.Mention, error) {
	if len(q) < 2 {
		return nil, nil
	}
	if traceID.MatchString(q) {
		p, err := me(ctx)
		if err != nil {
			return nil, err
		}
		m := s.resolveMentions(ctx, p, []*assistant.Mention{{Kind: assistant.MentionTrace, ID: q, ProjectID: pr.ID}}, false)
		return slices.DeleteFunc(m, func(m *assistant.Mention) bool { return m.Gone }), nil
	}
	c, ok := s.telemetryClient()
	if !ok {
		return nil, errNoStore
	}
	text := `"` + strings.NewReplacer(`"`, " ", `\`, " ").Replace(q) + `" project=` + pr.ID
	if envID != "" {
		text += " environment=" + envID
	}
	if err := badQuery(text); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, assistant.SetMentionsTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	start, end := timeRange(0, 0, setTraceRange.Get(s.cfg, config.Instance))
	res, err := c.SearchTraces(ctx, connect.NewRequest(&telemetryv1.SearchTracesRequest{Query: text, StartMs: start, EndMs: end, Limit: uint32(n)}))
	if err != nil {
		return nil, err
	}
	out := []*assistant.Mention{}
	for _, t := range res.Msg.Traces {
		out = append(out, &assistant.Mention{Kind: assistant.MentionTrace, ID: t.TraceId, Name: clip(firstNonEmpty(oneLine(t.RootName), "Trace "+t.TraceId), 200), ProjectID: pr.ID, Project: pr.Name,
			EnvironmentID: t.Labels["environment"], ResourceID: t.Labels["service"], Summary: traceSummary(t.Service, t.DurationUs, int(t.Spans), t.Error, t.Labels[query.LabelPending] != "")})
	}
	return out, nil
}

func (s *Server) registerAssistantMentions() {
	type in struct {
		Q             string   `query:"q" maxLength:"200" doc:"Part of the name. Traces: words in a span's name, or a trace id."`
		EnvironmentID string   `query:"environmentId" doc:"Services, volumes, variables and function files come from here."`
		ProjectID     string   `query:"projectId" doc:"The project, when no environment is given."`
		Kinds         []string `query:"kinds" enum:"service,volume,environment,variable,file,project,metric,query,dashboard,trace,error,monitor,workflow" doc:"Only these kinds. Default: every one."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "search-assistant-mentions", Method: http.MethodGet, Path: "/v1/assistant/mentions", Tags: []string{"Assistant"},
		Summary: "Find what a message to the assistant can mention",
		Description: "What you may see whose name holds q, at most assistant.mentions.results of each kind. Send the entries you pick in mentions of POST /v1/assistant/messages, " +
			"with @label in the text. Variables come without their values. A kind whose store does not answer is left out."},
		func(ctx context.Context, in *in) (*struct{ Body MentionList }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := s.searchMentions(ctx, p, in.Q, in.EnvironmentID, in.ProjectID, in.Kinds)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body MentionList }{MentionList{Items: items}}, nil
		})
}
