package chatops

import (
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
	in       *chatv1.Interaction
	ident    *Identity
	user     *domain.User
}

const helpText = "/kild status [service or environment]: what runs and how it is\n" +
	"/kild deploy <service> [environment]: deploy the current revision again\n" +
	"/kild rollback <service> [environment]: go back to the previous deployment\n" +
	"/kild logs <service> [environment] [lines]: the newest log lines\n" +
	"/kild sleep <environment> and /kild wake <environment>\n" +
	"/kild approve <request id> and /kild reject <request id> [reason]\n" +
	"/kild ask <question>: ask the Kild assistant\n" +
	"/kild link, /kild unlink, /kild whoami\n" +
	"Name things as service, environment/service or project/environment/service. In a channel subscribed to a project, that project is assumed."

// handle runs one interaction and returns its answer.
func (s *Service) handle(ctx context.Context, instance, platform string, in *chatv1.Interaction) *reply {
	c := &call{s: s, instance: instance, platform: platform, in: in}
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
	switch verb {
	case "", "help":
		return private(&reply{msg: &chatv1.Message{Title: "Kild commands", Text: helpText, Severity: "info"}})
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
		return private(say("success", "Unlinked", "This chat account no longer runs Kild commands. /kild link links it again."))
	case "whoami":
		return private(say("info", "You are "+c.user.Name, fmt.Sprintf("Kild commands from this %s account run as %s (%s), with exactly what that account may do.", platformName(platform), c.user.Name, c.user.Email)))
	case "status":
		return c.status(ctx, rest)
	case "deploy", "rollback", "sleep", "wake":
		return c.dangerous(ctx, verb, rest, false)
	case "logs":
		return c.logs(ctx, rest, "")
	case "approve", "reject":
		id, reason, _ := strings.Cut(rest, " ")
		if id == "" {
			return say("warning", "Which request?", "Name the change request: /kild "+verb+" crq_…. Open requests are on the deployment's message and under Changes › Requests in the dashboard.")
		}
		return c.decide(ctx, id, verb == "approve", strings.TrimSpace(reason))
	case "ask":
		return c.ask(ctx, rest)
	case "button.approve", "button.reject":
		return private(c.decide(ctx, rest, verb == "button.approve", "Rejected from chat"))
	case "button.rollback":
		return c.rollbackTo(ctx, rest, false)
	case "button.logs":
		return c.logs(ctx, "", rest)
	case "button.confirm", "button.cancel":
		return c.confirmed(ctx, rest, verb == "button.confirm")
	}
	return private(say("warning", "Unknown command", "Kild does not know "+strconv.Quote(verb)+".\n"+helpText))
}

// signIn finds the linked Kild user, or the answer to give instead (edge case 7).
func (c *call) signIn(ctx context.Context) *reply {
	id, u, err := c.s.Linked(ctx, c.instance, c.in.UserId)
	switch {
	case errors.Is(err, ErrUnlinked):
		return say("info", "Link your Kild account first",
			fmt.Sprintf("This %s account is not linked to a Kild account, so Kild does not know what you may do. Run /kild link: it answers with a one-time link only you see.", platformName(c.platform)))
	case err != nil:
		return c.failed(err)
	case u.DisabledAt != nil:
		return say("critical", "Your Kild account is disabled",
			fmt.Sprintf("The Kild account %s linked to this chat account was disabled on %s, so it can do nothing. Ask an instance admin (%s) to enable it in Settings › Team, or /kild unlink.",
				u.Email, u.DisabledAt.UTC().Format("2 Jan 2006"), c.s.admins(ctx)))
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
			r.msg.Text = strings.TrimSpace(r.msg.Text + "\nKild refused this for your account " + c.user.Email + ". Ask a project owner to give you the role it needs (Project › Team).")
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
type userError struct{ title, text string }

func (e *userError) Error() string { return e.title + ": " + e.text }

func oops(title, format string, a ...any) error { return &userError{title, fmt.Sprintf(format, a...)} }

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

// projects are the projects a name may be in: one named, the channel's, or every one the user sees.
func (c *call) projects(ctx context.Context, name string) ([]*domain.Project, error) {
	l, err := c.s.Store.ListProjects(ctx, store.ProjectFilter{UserID: c.user.ID}, store.Page{Limit: 1000})
	if err != nil {
		return nil, err
	}
	if name != "" {
		for _, p := range l.Items {
			if strings.EqualFold(p.Name, name) || p.ID == name {
				return []*domain.Project{p}, nil
			}
		}
		return nil, oops("No such project", "You can see no project called %q. /kild status lists what you can see.", name)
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

// splitSpec reads "a/b/c" or "a b" into project, environment and name parts.
func splitSpec(args []string, wantResource bool) (project, env, name string) {
	if len(args) == 0 {
		return "", "", ""
	}
	parts := strings.Split(args[0], "/")
	switch {
	case wantResource && len(parts) >= 3:
		project, env, name = parts[0], parts[1], strings.Join(parts[2:], "/")
	case wantResource && len(parts) == 2:
		env, name = parts[0], parts[1]
	case wantResource:
		name = parts[0]
		if len(args) > 1 {
			env = args[1]
		}
	case len(parts) >= 2:
		project, env = parts[0], parts[1]
	default:
		env = parts[0]
	}
	return
}

// resolve finds a service (wantResource) or an environment by name.
func (c *call) resolve(ctx context.Context, args []string, wantResource bool) (*target, error) {
	pname, ename, rname := splitSpec(args, wantResource)
	if wantResource && rname == "" {
		return nil, oops("Which service?", "Name it: /kild <command> api, or production/api.")
	}
	if !wantResource && ename == "" {
		return nil, oops("Which environment?", "Name it: /kild <command> production, or shop/production.")
	}
	projs, err := c.projects(ctx, pname)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(projs))
	byID := map[string]*domain.Project{}
	for i, p := range projs {
		ids[i], byID[p.ID] = p.ID, p
	}
	envs, err := c.s.Store.ListEnvironments(ctx, ids...)
	if err != nil {
		return nil, err
	}
	var cands []*domain.Environment
	for _, e := range envs {
		if ename == "" || strings.EqualFold(e.Name, ename) || e.ID == ename {
			cands = append(cands, e)
		}
	}
	if len(cands) == 0 {
		return nil, oops("No such environment", "No environment called %q in %s.", ename, projectNames(projs))
	}
	if !wantResource {
		if len(cands) > 1 {
			return nil, oops("Which one?", "%q is in several projects: %s. Say project/environment.", ename, envNames(cands, byID))
		}
		return &target{project: byID[cands[0].ProjectID], env: cands[0]}, nil
	}
	envIDs := make([]string, len(cands))
	for i, e := range cands {
		envIDs[i] = e.ID
	}
	heads, err := c.s.Store.HeadDocuments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	var found []*target
	for _, e := range cands {
		rev := heads[e.ID]
		if rev == nil || rev.Document == nil {
			continue
		}
		for id, r := range rev.Document.Resources {
			if strings.EqualFold(r.Name, rname) || strings.EqualFold(r.Hostname, rname) || id == rname {
				found = append(found, &target{project: byID[e.ProjectID], env: e, resID: id, resName: r.Name})
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, oops("No such service", "No service called %q in %s.", rname, envNames(cands, byID))
	case 1:
		return found[0], nil
	}
	var where []string
	for _, f := range found {
		where = append(where, f.project.Name+"/"+f.env.Name+"/"+f.resName)
	}
	return nil, oops("Which one?", "%q is in several places: %s. Say which, e.g. /kild <command> %s.", rname, strings.Join(where, ", "), where[0])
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

func (c *call) status(ctx context.Context, rest string) *reply {
	args := strings.Fields(rest)
	var t *target
	var err error
	if len(args) > 0 {
		// A service first, then an environment.
		if t, err = c.resolve(ctx, args, true); err != nil {
			if t, err = c.resolve(ctx, args, false); err != nil {
				return c.failed(err)
			}
		}
	} else {
		projs, err := c.projects(ctx, "")
		if err != nil {
			return c.failed(err)
		}
		if len(projs) != 1 {
			return say("info", "Which project?", "You can see "+projectNames(projs)+". Say /kild status <environment> or project/environment, or subscribe this channel to a project in Kild.")
		}
		envs, err := c.s.Store.ListEnvironments(ctx, projs[0].ID)
		if err != nil {
			return c.failed(err)
		}
		var lines []string
		for _, e := range envs {
			lines = append(lines, "• "+e.Name)
		}
		return say("info", projs[0].Name, "Environments:\n"+strings.Join(lines, "\n")+"\n/kild status <environment> shows its services.")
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

// ---- deploy, rollback, sleep, wake (dangerous: confirmed on protected environments) ----

// confirmRec is a waiting confirmation (record chat.confirm).
type confirmRec struct {
	Instance  string    `json:"instance"`
	ChatUser  string    `json:"chatUser"`
	Verb      string    `json:"verb"`
	Args      string    `json:"args"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (c *call) dangerous(ctx context.Context, verb, rest string, confirmed bool) *reply {
	args := strings.Fields(rest)
	t, err := c.resolve(ctx, args, verb == "deploy" || verb == "rollback")
	if err != nil {
		return c.failed(err)
	}
	if !confirmed && t.env.Protected && SetProductionConfirm.Get(c.s.Config, config.Instance) {
		return c.askConfirm(ctx, verb, rest, t)
	}
	switch verb {
	case "deploy":
		var d deployment
		if err := c.api(ctx, http.MethodPost, "/v1/resources/"+t.resID+"/redeploy", struct{}{}, &d); err != nil {
			return c.failed(err)
		}
		return say("info", "Deploying "+t.resName+" in "+t.env.Name, "Deployment "+d.ID+" started; its progress shows on its message in subscribed channels and in Kild.").withLink(c.envLink(t))
	case "rollback":
		return c.rollback(ctx, t)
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
func (c *call) askConfirm(ctx context.Context, verb, rest string, t *target) *reply {
	nonce := domain.NewID("cfm")
	life := SetConfirmLifetime.Get(c.s.Config, config.Instance)
	rec := confirmRec{Instance: c.instance, ChatUser: c.in.UserId, Verb: verb, Args: rest, ExpiresAt: c.s.Now().UTC().Add(life)}
	if err := c.s.Store.PutRecord(ctx, &store.Record{Kind: KindConfirm, ID: nonce, Data: jsonRaw(rec)}); err != nil {
		return c.failed(err)
	}
	what := verb + " " + t.project.Name + "/" + t.env.Name
	if t.resName != "" {
		what = verb + " " + t.resName + " in " + t.project.Name + "/" + t.env.Name
	}
	return &reply{msg: &chatv1.Message{Title: "Confirm: " + what, Severity: "warning",
		Text: fmt.Sprintf("%s is a protected environment, so this asks again. Only %s can confirm, within %s; after that nothing happens and the command must be run again.",
			t.env.Name, c.in.UserName, life.Round(time.Second)),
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
	if err := c.s.Store.DeleteRecord(ctx, KindConfirm, nonce); err != nil {
		return private(c.failed(err))
	}
	if !c.s.Now().Before(rec.ExpiresAt) {
		return private(say("info", "The confirmation expired", "Nothing happened. Run /kild "+rec.Verb+" "+rec.Args+" again."))
	}
	if !yes {
		return private(say("info", "Cancelled", "Nothing happened."))
	}
	return c.dangerous(ctx, rec.Verb, rec.Args, true)
}

type deployment struct {
	ID         string    `json:"id"`
	State      string    `json:"state"`
	Title      string    `json:"title"`
	ResourceID string    `json:"resourceId"`
	CreatedAt  time.Time `json:"createdAt"`
}

// rollback goes back to the newest deployment before the serving one that once ran.
func (c *call) rollback(ctx context.Context, t *target) *reply {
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
			return c.rollbackTo(ctx, d.ID, true)
		}
	}
	return say("warning", "Nothing to roll back to", t.resName+" in "+t.env.Name+" has no earlier deployment that ran. Pick one in Kild under the service's Deployments.").withLink(c.envLink(t))
}

// rollbackTo deploys a deployment's snapshot again. From a button it asks
// first when the environment is protected.
func (c *call) rollbackTo(ctx context.Context, depID string, confirmed bool) *reply {
	if !confirmed && SetProductionConfirm.Get(c.s.Config, config.Instance) {
		if d, err := c.s.Store.GetDeployment(ctx, depID); err == nil {
			if t := c.s.targetOf(ctx, d.EnvironmentID, d.ResourceID); t != nil && t.env.Protected {
				return private(c.askConfirm(ctx, "rollback", t.project.Name+"/"+t.env.Name+"/"+t.resName, t))
			}
		}
	}
	var d deployment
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
func (c *call) logs(ctx context.Context, rest, resID string) *reply {
	max := SetLogsMaxLines.Get(c.s.Config, config.Instance)
	var t *target
	if resID == "" {
		args := strings.Fields(rest)
		if n := len(args); n > 0 {
			if v, err := strconv.Atoi(args[n-1]); err == nil && v > 0 {
				max, args = min(v, max), args[:n-1]
			}
		}
		var err error
		if t, err = c.resolve(ctx, args, true); err != nil {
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
		return private(say("info", "Ask what?", "/kild ask why did the last deploy of api fail?"))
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
	return say("info", "Assistant", answer).withLink(c.s.link("/assistant/" + conv.ID))
}
