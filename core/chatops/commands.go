package chatops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// Commands are the same on every platform. Each runs as the linked Kild
// user through the API (Service.API), so the API's own checks decide; a
// refusal is relayed with what, why and whom to ask.

// reply is a command's answer.
type reply struct {
	msg     *chatv1.Message
	private bool
}

func say(severity, title, text string) *reply {
	return &reply{msg: &chatv1.Message{Title: title, Text: text, Severity: severity}}
}

func private(r *reply) *reply { r.private = true; return r }

// privateCommands answer only the caller (the platform must know at the
// acknowledgement).
func (s *Service) privateCommands() []string {
	out := []string{"help", "link", "unlink", "whoami"}
	if SetLogsPrivate.Get(s.Config, config.Instance) {
		out = append(out, "logs")
	}
	return out
}

// call is one interaction being run.
type call struct {
	s        *Service
	instance string
	platform string
	prefix   string // what is typed before a command's name
	verb     string // the command being run, for "run this instead" texts
	in       *chatv1.Interaction
	ident    *Identity
	user     *domain.User
}

// help lists the commands the way this platform types them (plugins/chat's
// table has the same names and fields).
func help(prefix string) string {
	lines := []string{
		"status [service or environment]: what runs and how it is",
		"deploy <service> [environment]: deploy the current revision again",
		"rollback <service> [environment]: go back to the previous deployment",
		"logs <service> [environment] [lines]: the newest log lines",
		"sleep <environment> and " + prefix + "wake <environment>",
		"approve <request> and " + prefix + "reject <request> [reason]",
		"ask <question>: ask the Kild assistant",
		"link, " + prefix + "unlink, " + prefix + "whoami: your Kild account",
	}
	return prefix + strings.Join(lines, "\n"+prefix) +
		"\nName things as service, environment/service or project/environment/service. In a channel subscribed to a project, that project is assumed."
}

// prefix is what people type before a command's name on the platform.
func (s *Service) prefix(ctx context.Context, instance string, in *chatv1.Interaction) string {
	return cmp.Or(in.GetCommandPrefix(), s.caps(ctx, instance).GetCommandPrefix(), "/kild ")
}

// args are a command's arguments: the platform's fields, or read from the text.
type args struct{ service, environment, lines, request, reason, question string }

func argsOf(verb, rest string, in *chatv1.Interaction) args {
	f := in.Fields
	if len(f) == 0 {
		return parseArgs(verb, rest)
	}
	return args{service: f["service"], environment: f["environment"], lines: f["lines"], request: f["request"], reason: f["reason"], question: f["question"]}
}

// parseArgs reads the arguments of a command typed as one text.
func parseArgs(verb, rest string) args {
	words := strings.Fields(rest)
	word := func(i int) string {
		if i < len(words) {
			return words[i]
		}
		return ""
	}
	switch verb {
	case "status", "deploy", "rollback":
		return args{service: word(0), environment: word(1)}
	case "logs":
		a := args{}
		if n := len(words); n > 0 {
			if v, err := strconv.Atoi(words[n-1]); err == nil && v > 0 {
				a.lines, words = words[n-1], words[:n-1]
			}
		}
		a.service, a.environment = word(0), word(1)
		return a
	case "sleep", "wake":
		return args{environment: word(0)}
	case "approve", "reject":
		id, reason, _ := strings.Cut(rest, " ")
		return args{request: id, reason: strings.TrimSpace(reason)}
	case "ask":
		return args{question: rest}
	}
	return args{}
}

// handle runs one interaction and returns its answer.
func (s *Service) handle(ctx context.Context, instance, platform string, in *chatv1.Interaction) *reply {
	c := &call{s: s, instance: instance, platform: platform, prefix: s.prefix(ctx, instance, in), in: in}
	verb, rest := "", ""
	if in.Kind == "button" {
		verb, rest, _ = strings.Cut(in.ActionId, ":")
		verb = "button." + verb
	} else {
		fields := strings.Fields(in.Text)
		if len(fields) > 0 {
			verb = strings.ToLower(fields[0])
			rest = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(in.Text), fields[0]))
		}
	}
	c.verb = verb
	a := argsOf(verb, rest, in)
	switch verb {
	case "", "help":
		return private(&reply{msg: &chatv1.Message{Title: "Kild commands", Text: help(c.prefix), Severity: "info"}})
	case "link":
		m, err := s.startLink(ctx, instance, platform, in)
		if err != nil {
			return private(c.failed(err))
		}
		return private(&reply{msg: m})
	}
	if r := c.signIn(ctx); r != nil {
		return private(r)
	}
	switch verb {
	case "unlink":
		if err := s.Unlink(store.WithActor(ctx, c.user.ID), c.ident); err != nil {
			return private(c.failed(err))
		}
		return private(say("success", "Unlinked", "This chat account no longer runs Kild commands. "+c.prefix+"link links it again."))
	case "whoami":
		return private(say("info", "You are "+c.user.Name, fmt.Sprintf("Kild commands from this %s account run as %s (%s), with exactly what that account may do.", platformName(platform), c.user.Name, c.user.Email)))
	case "status":
		return c.status(ctx, a)
	case "deploy", "rollback", "sleep", "wake":
		return c.dangerous(ctx, verb, a, false)
	case "logs":
		return c.logs(ctx, a, "")
	case "approve", "reject":
		if a.request == "" {
			return say("warning", "Which request?", "Name the change request: "+c.prefix+verb+" crq_…. Open requests are on the deployment's message and under Changes › Requests in the dashboard.")
		}
		return c.decide(ctx, a.request, verb == "approve", a.reason)
	case "ask":
		return c.ask(ctx, a.question)
	case "button.approve", "button.reject":
		return private(c.decide(ctx, rest, verb == "button.approve", "Rejected from chat"))
	case "button.rollback":
		return c.rollbackTo(ctx, rest, false)
	case "button.logs":
		return c.logs(ctx, args{}, rest)
	case "button.confirm", "button.cancel":
		return c.confirmed(ctx, rest, verb == "button.confirm")
	}
	return private(say("warning", "Unknown command", "Kild does not know "+strconv.Quote(verb)+".\n"+help(c.prefix)))
}

// signIn finds the linked Kild user, or the answer to give instead (edge case 7).
func (c *call) signIn(ctx context.Context) *reply {
	id, u, err := c.s.Linked(ctx, c.instance, c.in.UserId)
	switch {
	case errors.Is(err, ErrUnlinked):
		command := c.prefix + "link"
		if c.platform == "slack" && c.in.Kind == "button" { // a press does not tell which commands the app has
			command += " (or /kild link, when your Slack app has only that command)"
		}
		return say("info", "Link your Kild account first",
			fmt.Sprintf("This %s account is not linked to a Kild account, so Kild does not know what you may do. Run %s: it answers with a one-time link only you see.", platformName(c.platform), command))
	case err != nil:
		return c.failed(err)
	case u.DisabledAt != nil:
		return say("critical", "Your Kild account is disabled",
			fmt.Sprintf("The Kild account %s linked to this chat account was disabled on %s, so it can do nothing. Ask an instance admin (%s) to enable it in Settings › Team, or run %sunlink.",
				u.Name, u.DisabledAt.UTC().Format("2 Jan 2006"), c.s.admins(ctx), c.prefix))
	}
	c.ident, c.user = id, u
	return nil
}

// admins names the instance admins (whom to ask).
func (s *Service) admins(ctx context.Context) string {
	l, err := s.Store.ListUsers(ctx, store.Page{Limit: 500})
	if err != nil {
		return "an admin"
	}
	var names []string
	for _, u := range l.Items {
		if (u.Role == domain.InstanceAdmin || u.Role == domain.InstanceOwner) && u.DisabledAt == nil {
			names = append(names, u.Name)
		}
	}
	if len(names) == 0 {
		return "an admin"
	}
	if len(names) > 3 {
		names = append(names[:3], "others")
	}
	return strings.Join(names, ", ")
}

// apiError is a refused API call.
type apiError struct {
	Status int    `json:"status"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

func (e *apiError) Error() string {
	if e.Detail == "" {
		return e.Title
	}
	return e.Title + ": " + e.Detail
}

// api runs one operation as the linked user; a non-2xx answer is an *apiError.
func (c *call) api(ctx context.Context, method, path string, body, out any) error {
	status, raw := c.s.API.Call(ctx, c.user, method, path, body)
	if status < 200 || status > 299 {
		e := &apiError{Status: status}
		_ = json.Unmarshal(raw, e)
		if e.Title == "" {
			e.Title = http.StatusText(status)
		}
		return e
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// failed turns an error into an answer with what, why and whom to ask.
func (c *call) failed(err error) *reply {
	var ae *apiError
	if errors.As(err, &ae) {
		r := say("critical", ae.Title, ae.Detail)
		if ae.Status == http.StatusForbidden && c.user != nil {
			r.msg.Text = strings.TrimSpace(r.msg.Text + "\nKild refused this for the account " + c.user.Name + ". Ask a project owner to give you the role it needs (Project › Team).")
		}
		return r
	}
	var ue *userError
	if errors.As(err, &ue) {
		return say("warning", ue.title, ue.text)
	}
	c.s.Log.Warn("chat command failed", "instance", c.instance, "err", err)
	return say("critical", "Something went wrong", err.Error()+"\nRun it again; if it keeps failing, an admin finds the details in the server log (area=chat).")
}

// userError is a mistake in what the user typed.
type userError struct {
	title, text string
	missing     bool // the name means nothing here (it may be another kind of thing)
}

func (e *userError) Error() string { return e.title + ": " + e.text }

func oops(title, format string, a ...any) error {
	return &userError{title: title, text: fmt.Sprintf(format, a...)}
}

func missing(title, format string, a ...any) error {
	return &userError{title: title, text: fmt.Sprintf(format, a...), missing: true}
}

func isMissing(err error) bool {
	var ue *userError
	return errors.As(err, &ue) && ue.missing
}

// ---- names ----

// target is what a command names.
type target struct {
	project *domain.Project
	env     *domain.Environment
	resID   string
	resName string
	machine bool // it is a virtual machine
}

// channelProjects are the projects the channel is subscribed for.
func (c *call) channelProjects(ctx context.Context) []string {
	if c.s.Subs == nil {
		return nil
	}
	chans, err := c.s.Subs.ChatChannels(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, ch := range chans {
		if ch.Scope == "project" && ch.ChatInstance == c.instance && ch.ChatChannel == c.in.ChannelId && !slices.Contains(out, ch.ScopeID) {
			out = append(out, ch.ScopeID)
		}
	}
	return out
}

// projects are the projects a name may be in: the named ones (two workspaces
// may each have one), the channel's, or every one the user sees.
func (c *call) projects(ctx context.Context, name string) ([]*domain.Project, error) {
	l, err := c.s.Store.ListProjects(ctx, store.ProjectFilter{UserID: c.user.ID}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	if name != "" {
		var out []*domain.Project
		for _, p := range l.Items {
			if named(name, p.Name, p.ID) {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil, missing("No such project", "You can see no project called %q. %sstatus lists what you can see.", name, c.prefix)
		}
		return out, nil
	}
	if ids := c.channelProjects(ctx); len(ids) > 0 {
		var out []*domain.Project
		for _, p := range l.Items {
			if slices.Contains(ids, p.ID) {
				out = append(out, p)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return l.Items, nil
}

// place is where a name says something is; empty parts say nothing.
type place struct{ project, env string }

// named reports whether what someone typed or picked is this name or id.
func named(typed, name, id string) bool { return strings.EqualFold(typed, name) || typed == id }

func (w place) has(p *domain.Project, e *domain.Environment) bool {
	return (w.project == "" || named(w.project, p.Name, p.ID)) && (w.env == "" || named(w.env, e.Name, e.ID))
}

// splitService reads "name", "environment/name" or "project/environment/name", of names or ids.
func splitService(s string) (place, string) {
	switch p := strings.SplitN(s, "/", 3); len(p) {
	case 3:
		return place{p[0], p[1]}, p[2]
	case 2:
		return place{env: p[0]}, p[1]
	}
	return place{}, s
}

// splitEnvironment reads "environment" or "project/environment", of names or ids.
func splitEnvironment(s string) place {
	if p := strings.Split(s, "/"); len(p) > 1 {
		return place{p[0], p[1]}
	}
	return place{env: s}
}

// environments are those of projs that are in every place given.
func (c *call) environments(ctx context.Context, projs []*domain.Project, in ...place) (all, match []*domain.Environment, byID map[string]*domain.Project, err error) {
	ids := make([]string, len(projs))
	byID = map[string]*domain.Project{}
	for i, p := range projs {
		ids[i], byID[p.ID] = p.ID, p
	}
	if all, err = c.s.Store.ListEnvironments(ctx, ids...); err != nil {
		return nil, nil, nil, err
	}
	return all, within(all, byID, in...), byID, nil
}

func within(all []*domain.Environment, byID map[string]*domain.Project, in ...place) []*domain.Environment {
	var out []*domain.Environment
	for _, e := range all {
		if !slices.ContainsFunc(in, func(w place) bool { return !w.has(byID[e.ProjectID], e) }) {
			out = append(out, e)
		}
	}
	return out
}

// heads reads the newest documents of environments in one query.
func (s *Service) heads(ctx context.Context, es []*domain.Environment) (map[string]*domain.Revision, error) {
	ids := make([]string, len(es))
	for i, e := range es {
		ids[i] = e.ID
	}
	return s.Store.HeadDocuments(ctx, ids)
}

// find lists the services called name in environments.
func (c *call) find(ctx context.Context, es []*domain.Environment, byID map[string]*domain.Project, name string) ([]*target, error) {
	heads, err := c.s.heads(ctx, es)
	if err != nil {
		return nil, err
	}
	var found []*target
	for _, e := range es {
		rev := heads[e.ID]
		if rev == nil || rev.Document == nil {
			continue
		}
		for id, r := range rev.Document.Resources {
			if named(name, r.Name, id) || strings.EqualFold(r.Hostname, name) {
				found = append(found, &target{project: byID[e.ProjectID], env: e, resID: id, resName: r.Name})
			}
		}
	}
	return found, nil
}

// resolve finds a service (wantResource) or an environment by name or id.
// A service may say where it is itself, and environment says it too: only
// what is in both places counts, so a command never acts on the other one.
func (c *call) resolve(ctx context.Context, service, environment string, wantResource bool) (*target, error) {
	var in place
	name := ""
	if wantResource {
		if in, name = splitService(service); name == "" {
			return nil, oops("Which service?", "Name it: %s%s api, or production/api.", c.prefix, c.verb)
		}
	}
	at := splitEnvironment(environment)
	if !wantResource && at.env == "" {
		return nil, oops("Which environment?", "Name it: %s%s production, or shop/production.", c.prefix, c.verb)
	}
	projs, err := c.projects(ctx, cmp.Or(in.project, at.project))
	if err != nil {
		return nil, err
	}
	all, cands, byID, err := c.environments(ctx, projs, in, at)
	if err != nil {
		return nil, err
	}
	if !wantResource {
		switch len(cands) {
		case 0:
			return nil, missing("No such environment", "No environment called %q in %s.", at.env, projectNames(projs))
		case 1:
			return &target{project: byID[cands[0].ProjectID], env: cands[0]}, nil
		}
		ts := make([]*target, len(cands))
		for i, e := range cands {
			ts[i] = &target{project: byID[e.ProjectID], env: e}
		}
		return nil, c.whichOne(at.env, ts)
	}
	found, err := c.find(ctx, cands, byID, name)
	if err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, c.nowhere(ctx, name, in, at, projs, all, byID)
	case 1:
		return found[0], nil
	}
	return nil, c.whichOne(name, found)
}

// nowhere explains why no service called name is where a command says.
func (c *call) nowhere(ctx context.Context, name string, in, at place, projs []*domain.Project, all []*domain.Environment, byID map[string]*domain.Project) error {
	mine := within(all, byID, in)
	if in.env != "" && len(mine) == 0 {
		return missing("No such environment", "No environment called %q in %s.", in.env, projectNames(projs))
	}
	if at.env == "" {
		return missing("No such service", "No service called %q in %s.", name, envNames(mine, byID))
	}
	// The environment of its own field may name another project than the service does.
	atProjs := projs
	if in.project != "" && at.project != "" {
		var err error
		if atProjs, err = c.projects(ctx, at.project); err != nil {
			return err
		}
	}
	_, theirs, atByID, err := c.environments(ctx, atProjs, at)
	if err != nil {
		return err
	}
	if len(theirs) == 0 {
		return missing("No such environment", "No environment called %q in %s.", at.env, projectNames(atProjs))
	}
	found, err := c.find(ctx, mine, byID, name)
	if err != nil {
		return err
	}
	if len(found) > 0 {
		return oops("Not in that environment", "%s is in %s, not in %s, so nothing was done. Leave the environment out, or name the one it is in.",
			found[0].resName, strings.Join(targetPlaces(found), ", "), envNames(theirs, atByID))
	}
	return missing("No such service", "No service called %q in %s.", name, envNames(theirs, atByID))
}

// path names a target by its ids: names may change, and may hold spaces.
func (t *target) path() string {
	p := t.project.ID + "/" + t.env.ID
	if t.resID != "" {
		p += "/" + t.resID
	}
	return p
}

// whichOne asks to say which of several targets is meant, with one to copy:
// by its ids where the names would not tell it apart or hold a space (typed
// arguments end at one).
func (c *call) whichOne(typed string, ts []*target) error {
	n := map[string]int{}
	name := func(t *target) string {
		return strings.TrimSuffix(t.project.Name+"/"+t.env.Name+"/"+t.resName, "/")
	}
	for _, t := range ts {
		n[name(t)]++
	}
	var where []string
	example := ""
	for _, t := range ts {
		w, say := name(t), name(t)
		if n[w] > 1 || strings.ContainsFunc(w, unicode.IsSpace) {
			w, say = w+" ("+t.path()+")", t.path()
		}
		where, example = append(where, w), cmp.Or(example, say)
	}
	return oops("Which one?", "%q is in several places: %s. Say which, e.g. %s%s %s.", typed, strings.Join(where, ", "), c.prefix, c.verb, example)
}

func targetPlaces(ts []*target) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.project.Name+"/"+t.env.Name)
	}
	return out
}

func projectNames(ps []*domain.Project) string {
	if len(ps) == 0 {
		return "the projects you can see (none)"
	}
	var n []string
	for _, p := range ps {
		n = append(n, p.Name)
	}
	return strings.Join(n, ", ")
}

func envNames(es []*domain.Environment, byID map[string]*domain.Project) string {
	var n []string
	for _, e := range es {
		n = append(n, byID[e.ProjectID].Name+"/"+e.Name)
	}
	return strings.Join(n, ", ")
}

func (c *call) envLink(t *target) string {
	return c.s.link("/p/" + t.project.ID + "/e/" + t.env.ID)
}

// ---- status ----

type viewOut struct {
	Resources []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		URL    string `json:"url"`
		Status *struct {
			State            string    `json:"state"`
			Message          string    `json:"message"`
			Since            time.Time `json:"since"`
			LastDeployFailed bool      `json:"lastDeployFailed"`
		} `json:"status"`
	} `json:"resources"`
}

// statusOf finds what status is asked about: a service, an environment, or
// one name that may be either (a service first).
func (c *call) statusOf(ctx context.Context, a args) (*target, error) {
	if a.service == "" {
		return c.resolve(ctx, "", a.environment, false)
	}
	t, err := c.resolve(ctx, a.service, a.environment, true)
	if a.environment != "" || !isMissing(err) {
		return t, err
	}
	if t, err := c.resolve(ctx, "", a.service, false); !isMissing(err) {
		return t, err
	}
	return nil, missing("Nothing called that", "No service or environment called %q that you can see here. %sstatus lists what there is.", a.service, c.prefix)
}

func (c *call) status(ctx context.Context, a args) *reply {
	var t *target
	if a.service != "" || a.environment != "" {
		var err error
		if t, err = c.statusOf(ctx, a); err != nil {
			return c.failed(err)
		}
	} else {
		projs, err := c.projects(ctx, "")
		if err != nil {
			return c.failed(err)
		}
		if len(projs) != 1 {
			return say("info", "Which project?", "You can see "+projectNames(projs)+". Say "+c.prefix+"status <environment> or project/environment, or subscribe this channel to a project in Kild.")
		}
		envs, err := c.s.Store.ListEnvironments(ctx, projs[0].ID)
		if err != nil {
			return c.failed(err)
		}
		var lines []string
		for _, e := range envs {
			lines = append(lines, "• "+e.Name)
		}
		return say("info", projs[0].Name, "Environments:\n"+strings.Join(lines, "\n")+"\n"+c.prefix+"status <environment> shows its services.")
	}
	var v viewOut
	if err := c.api(ctx, http.MethodGet, "/v1/environments/"+t.env.ID+"/view", nil, &v); err != nil {
		return c.failed(err)
	}
	m := &chatv1.Message{Title: t.project.Name + " › " + t.env.Name, Severity: "success", Link: c.envLink(t), LinkLabel: "Open in Kild"}
	var lines []string
	for _, r := range v.Resources {
		if t.resID != "" && r.ID != t.resID {
			continue
		}
		state := "not deployed"
		if r.Status != nil {
			state = r.Status.State
			if w := domain.ListenWord(domain.DeploymentState(state), r.Status.Message); w != "" {
				state = w
				if w != "starting" && m.Severity == "success" {
					m.Severity = "warning"
				}
			}
			if r.Status.LastDeployFailed {
				state += ", newest deploy failed"
				m.Severity = "warning"
			}
			if r.Status.State == string(domain.DeployFailed) || r.Status.State == string(domain.DeployCrashed) {
				m.Severity = "critical"
			}
		}
		line := "• " + r.Name + ": " + state
		if r.URL != "" {
			line += " (" + r.URL + ")"
		}
		lines = append(lines, line)
	}
	slices.Sort(lines)
	if len(lines) == 0 {
		lines = []string{"Nothing deployed here yet."}
	}
	m.Text = strings.Join(lines, "\n")
	return &reply{msg: m}
}

// ---- deploy, rollback, sleep, wake (all but wake: confirmed on protected environments) ----

// confirmRec is a waiting confirmation (record chat.confirm).
type confirmRec struct {
	Instance   string    `json:"instance"`
	ChatUser   string    `json:"chatUser"`
	Verb       string    `json:"verb"`
	Args       string    `json:"args"`                 // the target's ids (target.path); names as typed in records from before D398
	Deployment string    `json:"deployment,omitempty"` // rollback: what it goes back to, so one that goes live meanwhile changes nothing
	Prefix     string    `json:"prefix,omitempty"`     // how the command was typed: the button's answer may name it
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (c *call) dangerous(ctx context.Context, verb string, a args, confirmed bool) *reply {
	c.verb = verb
	t, err := c.resolve(ctx, a.service, a.environment, verb == "deploy" || verb == "rollback")
	if err != nil {
		return c.failed(err)
	}
	if verb == "rollback" { // it asks once it knows what it goes back to
		return c.rollback(ctx, t, confirmed)
	}
	if verb != "wake" && !confirmed && t.env.Protected && SetProductionConfirm.Get(c.s.Config, config.Instance) {
		return c.askConfirm(ctx, verb, t, nil)
	}
	switch verb {
	case "deploy":
		var d deployment
		if err := c.api(ctx, http.MethodPost, "/v1/resources/"+t.resID+"/redeploy", struct{}{}, &d); err != nil {
			return c.failed(err)
		}
		return say("info", "Deploying "+t.resName+" in "+t.env.Name, "Deployment "+d.ID+" started; its progress shows on its message in subscribed channels and in Kild.").withLink(c.envLink(t))
	case "sleep", "wake":
		if err := c.api(ctx, http.MethodPost, "/v1/environments/"+t.env.ID+"/"+verb, struct{}{}, nil); err != nil {
			return c.failed(err)
		}
		word := map[string]string{"sleep": "is going to sleep", "wake": "is waking up"}[verb]
		return say("success", t.project.Name+" › "+t.env.Name+" "+word, "").withLink(c.envLink(t))
	}
	return nil
}

// targetOf names a resource of an environment (buttons carry ids only).
func (s *Service) targetOf(ctx context.Context, envID, resID string) *target {
	e, err := s.Store.GetEnvironment(ctx, envID)
	if err != nil {
		return nil
	}
	p, err := s.Store.GetProject(ctx, e.ProjectID)
	if err != nil {
		return nil
	}
	t := &target{project: p, env: e, resID: resID, resName: resID}
	if heads, err := s.Store.HeadDocuments(ctx, []string{e.ID}); err == nil && heads[e.ID] != nil && heads[e.ID].Document != nil {
		if r := heads[e.ID].Document.Resources[resID]; r != nil {
			t.resName, t.machine = r.Name, r.Kind == domain.KindVM
		}
	}
	return t
}

func (r *reply) withLink(l string) *reply {
	if l != "" {
		r.msg.Link, r.msg.LinkLabel = l, "Open in Kild"
	}
	return r
}

// askConfirm answers with a button that expires (edge case 15): nothing runs until it is pressed.
// back is what a rollback goes back to.
func (c *call) askConfirm(ctx context.Context, verb string, t *target, back *deployment) *reply {
	nonce := domain.NewID("cfm")
	life := SetConfirmLifetime.Get(c.s.Config, config.Instance)
	rec := confirmRec{Instance: c.instance, ChatUser: c.in.UserId, Verb: verb, Args: t.path(), Prefix: c.prefix, ExpiresAt: c.s.Now().UTC().Add(life)}
	goesBack := ""
	if back != nil {
		rec.Deployment = back.ID
		goesBack = fmt.Sprintf("It goes back to %q (%s).\n", back.Title, back.ID)
	}
	if err := c.s.Store.PutRecord(ctx, &store.Record{Kind: KindConfirm, ID: nonce, Data: jsonRaw(rec)}); err != nil {
		return c.failed(err)
	}
	what := verb + " " + t.project.Name + "/" + t.env.Name
	if t.resName != "" {
		what = verb + " " + t.resName + " in " + t.project.Name + "/" + t.env.Name
	}
	return &reply{msg: &chatv1.Message{Title: "Confirm: " + what, Severity: "warning",
		Text: fmt.Sprintf("%s%s is a protected environment, so this asks again. Only %s can confirm, within %s; after that nothing happens and the command must be run again.",
			goesBack, t.env.Name, c.in.UserName, life.Round(time.Second)),
		Buttons: []*chatv1.Button{{ActionId: "confirm:" + nonce, Label: "Yes, " + verb, Style: "danger"}, {ActionId: "cancel:" + nonce, Label: "Cancel"}}}}
}

// confirmed runs (or drops) a confirmed command once.
func (c *call) confirmed(ctx context.Context, nonce string, yes bool) *reply {
	defer c.s.lock("confirm:" + nonce)()
	r, err := c.s.Store.GetRecord(ctx, KindConfirm, nonce)
	if errors.Is(err, store.ErrNotFound) {
		return private(say("info", "Already handled", "This confirmation was used or cancelled."))
	}
	if err != nil {
		return private(c.failed(err))
	}
	var rec confirmRec
	_ = json.Unmarshal(r.Data, &rec)
	if rec.Instance != c.instance || rec.ChatUser != c.in.UserId {
		return private(say("warning", "Not yours to confirm", "Only the person who ran the command can confirm it. Run it yourself if you need it."))
	}
	c.prefix = cmp.Or(rec.Prefix, c.prefix)
	if err := c.s.Store.DeleteRecord(ctx, KindConfirm, nonce); err != nil {
		return private(c.failed(err))
	}
	if !c.s.Now().Before(rec.ExpiresAt) {
		return private(say("info", "The confirmation expired", "Nothing happened. Run "+c.prefix+rec.Verb+" again."))
	}
	if !yes {
		return private(say("info", "Cancelled", "Nothing happened."))
	}
	if rec.Deployment != "" {
		return c.rollbackTo(ctx, rec.Deployment, true)
	}
	return c.dangerous(ctx, rec.Verb, parseArgs(rec.Verb, rec.Args), true)
}

type deployment struct {
	ID            string    `json:"id"`
	State         string    `json:"state"`
	Title         string    `json:"title"`
	EnvironmentID string    `json:"environmentId"`
	ResourceID    string    `json:"resourceId"`
	CreatedAt     time.Time `json:"createdAt"`
}

// rollback goes back to the newest deployment before the serving one that once ran.
func (c *call) rollback(ctx context.Context, t *target, confirmed bool) *reply {
	var list []deployment
	if err := c.api(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(t.resID)+"/deployments?limit=50", nil, &list); err != nil {
		return c.failed(err)
	}
	serving := -1
	for i, d := range list {
		if d.State == string(domain.DeployActive) || d.State == string(domain.DeploySleeping) {
			serving = i
			break
		}
	}
	for _, d := range list[serving+1:] {
		if d.State == string(domain.DeployRemoved) || d.State == string(domain.DeployActive) || d.State == string(domain.DeploySleeping) {
			return c.rollbackTo(ctx, d.ID, confirmed)
		}
	}
	return say("warning", "Nothing to roll back to", t.resName+" in "+t.env.Name+" has no earlier deployment that ran. Pick one in Kild under the service's Deployments.").withLink(c.envLink(t))
}

// rollbackTo deploys a deployment's snapshot again. It asks first when the
// environment is protected, and only who may see the deployment is asked.
func (c *call) rollbackTo(ctx context.Context, depID string, confirmed bool) *reply {
	var d deployment
	if !confirmed && SetProductionConfirm.Get(c.s.Config, config.Instance) {
		if err := c.api(ctx, http.MethodGet, "/v1/deployments/"+url.PathEscape(depID), nil, &d); err != nil {
			return c.failed(err)
		}
		if t := c.s.targetOf(ctx, d.EnvironmentID, d.ResourceID); t != nil && t.env.Protected {
			r := c.askConfirm(ctx, "rollback", t, &d)
			r.private = c.in.Kind == "button"
			return r
		}
	}
	if err := c.api(ctx, http.MethodPost, "/v1/deployments/"+url.PathEscape(depID)+"/rollback", struct{}{}, &d); err != nil {
		return c.failed(err)
	}
	return say("info", "Rolling back", "Deployment "+d.ID+" ("+d.Title+") started.")
}

// ---- logs ----

type logLine struct {
	Text  string `json:"text"`
	Level string `json:"level"`
	Time  string `json:"time"`
}

// logs shows the newest lines, scrubbed and capped (edge case 16).
func (c *call) logs(ctx context.Context, a args, resID string) *reply {
	max := SetLogsMaxLines.Get(c.s.Config, config.Instance)
	var t *target
	if resID == "" {
		if v, err := strconv.Atoi(a.lines); err == nil && v > 0 {
			max = min(v, max)
		}
		var err error
		if t, err = c.resolve(ctx, a.service, a.environment, true); err != nil {
			return c.failed(err)
		}
		resID = t.resID
	} else if d, err := c.s.Store.ListDeployments(ctx, store.DeploymentFilter{ResourceID: resID}, store.Page{Limit: 1}); err == nil && len(d.Items) > 0 {
		t = c.s.targetOf(ctx, d.Items[0].EnvironmentID, resID)
	}
	var lines []logLine
	if err := c.api(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(resID)+"/logs?limit="+strconv.Itoa(max), nil, &lines); err != nil {
		return c.failed(err)
	}
	text := make([]string, 0, len(lines))
	for _, l := range lines {
		text = append(text, l.Text)
	}
	body := strings.Join(text, "\n")
	projectID := ""
	if t != nil {
		projectID = t.project.ID
	}
	body = c.s.scrub(ctx, projectID, body)
	title := "Logs"
	link := ""
	if t != nil {
		title = "Logs of " + t.resName + " in " + t.env.Name
		link = c.s.link("/p/" + t.project.ID + "/e/" + t.env.ID + "?logs=" + url.QueryEscape(resID))
	}
	if body == "" {
		body = "No log lines yet."
	}
	r := &reply{msg: &chatv1.Message{Title: title, Text: body, Code: true, Severity: "info", Link: link, LinkLabel: "Full logs",
		Footer: fmt.Sprintf("Newest %d lines, secrets masked", len(lines))}}
	r.private = SetLogsPrivate.Get(c.s.Config, config.Instance)
	return r
}

// scrub masks a project's secrets in text; when the redactor cannot be
// built, nothing is shown rather than risking a secret.
func (s *Service) scrub(ctx context.Context, projectID, text string) string {
	if s.Redact == nil {
		return text
	}
	mask, err := s.Redact(ctx, projectID)
	if err != nil {
		s.Log.Warn("building the redactor for a chat log excerpt", "project", projectID, "err", err)
		return "(hidden: Kild could not load this project's secrets to mask them; open the logs in Kild)"
	}
	return mask(text)
}

// ---- approvals ----

type changeRequest struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Kind    string `json:"kind"`
	Decider *struct {
		Name string `json:"name"`
	} `json:"decider"`
	DecidedAt *time.Time `json:"decidedAt"`
	Reason    string     `json:"reason"`
}

// decide approves or rejects a change request as the user. The permission
// is the API's, checked now (at the press, never at the send). Presses are
// serialized per request and the state read again inside, so two people
// pressing Approve give one approval and the second is told who approved
// (edge case 5); a request no longer open changes nothing (edge case 6).
func (c *call) decide(ctx context.Context, id string, approve bool, reason string) *reply {
	defer c.s.lock("crq:" + id)()
	var r changeRequest
	if err := c.api(ctx, http.MethodGet, "/v1/change-requests/"+url.PathEscape(id), nil, &r); err != nil {
		return c.failed(err)
	}
	if r.State != "open" {
		who := "someone"
		if r.Decider != nil && r.Decider.Name != "" {
			who = r.Decider.Name
		}
		when := ""
		if r.DecidedAt != nil {
			when = " at " + r.DecidedAt.UTC().Format("15:04 MST")
		}
		text := "Nothing happened."
		switch r.State {
		case "approved":
			text = "It was already approved by " + who + when + ". Nothing happened."
		case "rejected":
			text = "It was rejected by " + who + when + ". Nothing happened."
		case "expired":
			text = "It lapsed before anyone decided. Nothing happened; deploy again to ask again."
		case "withdrawn":
			text = "Its author withdrew it. Nothing happened."
		}
		return say("info", "No longer waiting", text)
	}
	if approve {
		if err := c.api(ctx, http.MethodPost, "/v1/change-requests/"+url.PathEscape(id)+"/approve", struct{}{}, nil); err != nil {
			return c.failed(err)
		}
		return say("success", "Approved", "You approved "+id+" as "+c.user.Name+".")
	}
	if err := c.api(ctx, http.MethodPost, "/v1/change-requests/"+url.PathEscape(id)+"/reject", map[string]string{"reason": reason}, nil); err != nil {
		return c.failed(err)
	}
	return say("success", "Rejected", "You rejected "+id+" as "+c.user.Name+".")
}

// ---- ask ----

func (c *call) ask(ctx context.Context, q string) *reply {
	if strings.TrimSpace(q) == "" {
		return private(say("info", "Ask what?", c.prefix+"ask why did the last deploy of api fail?"))
	}
	body := map[string]string{"text": q, "page": "chat (" + c.platform + ")"}
	if ids := c.channelProjects(ctx); len(ids) == 1 {
		body["projectId"] = ids[0]
	}
	var conv struct {
		ID    string `json:"id"`
		Items []struct {
			Role string `json:"role"`
			Text string `json:"text"`
		} `json:"items"`
	}
	if err := c.api(ctx, http.MethodPost, "/v1/assistant/messages", body, &conv); err != nil {
		return c.failed(err)
	}
	answer := ""
	for i := len(conv.Items) - 1; i >= 0; i-- {
		if conv.Items[i].Role == "assistant" {
			answer = conv.Items[i].Text
			break
		}
	}
	if answer == "" {
		answer = "The assistant gave no answer."
	}
	r := say("info", "Assistant", answer)
	r.msg.Markdown = true
	return r.withLink(c.s.link("/assistant/" + conv.ID))
}
