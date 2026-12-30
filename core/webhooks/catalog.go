package webhooks

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/notify"
)

// WebhookEventType is one webhook event type a subscription can name.
type WebhookEventType struct {
	Name        string          `json:"name" doc:"Dotted, e.g. deployment.live."`
	Group       string          `json:"group" doc:"For grouping in pickers."`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Severity    notify.Severity `json:"severity" enum:"info,warning,critical"`
	Example     json.RawMessage `json:"example" doc:"An example data object (the payload's data field)."`
}

// Deployment event types are derived from deployment.created and
// deployment.state events: state → type.
var deployStateTypes = map[domain.DeploymentState]string{
	domain.DeployBuilding:  "deployment.building",
	domain.DeployDeploying: "deployment.deploying",
	domain.DeployActive:    "deployment.live",
	domain.DeployPaused:    "deployment.paused",
	domain.DeployFailed:    "deployment.failed",
	domain.DeployCrashed:   "deployment.crashed",
	domain.DeployRemoved:   "deployment.removed",
	domain.DeployCancelled: "deployment.cancelled",
}

// ownTypes are the types this package derives from store events (or sends itself).
var ownTypes = []WebhookEventType{
	{Name: "deployment.created", Group: "Deployments", Title: "Deployment created", Description: "A deployment was queued (push, redeploy, rollback or apply).", Severity: notify.Info},
	{Name: "deployment.building", Group: "Deployments", Title: "Deployment building", Description: "The image is being built.", Severity: notify.Info},
	{Name: "deployment.deploying", Group: "Deployments", Title: "Deployment deploying", Description: "Containers are starting and health checks run.", Severity: notify.Info},
	{Name: "deployment.live", Group: "Deployments", Title: "Deployment live", Description: "A deployment is serving traffic.", Severity: notify.Info},
	{Name: "deployment.paused", Group: "Deployments", Title: "Deployment paused", Description: "Someone paused a service or function; it serves nothing until resumed (a new deploy of it stays paused too).", Severity: notify.Warning},
	{Name: "deployment.failed", Group: "Deployments", Title: "Deployment failed", Description: "A build or deploy failed.", Severity: notify.Critical},
	{Name: "deployment.crashed", Group: "Deployments", Title: "Service crashed", Description: "A running service crashed.", Severity: notify.Critical},
	{Name: "deployment.removed", Group: "Deployments", Title: "Deployment removed", Description: "A deployment was replaced or its service deleted.", Severity: notify.Info},
	{Name: "deployment.cancelled", Group: "Deployments", Title: "Deployment cancelled", Description: "Someone cancelled a deployment before it finished.", Severity: notify.Info},
	{Name: "sleep.asleep.auto", Group: "Sleep", Title: "Went to sleep by itself", Description: "Kild put a service to sleep: no traffic, its environment's schedule, or a machine low on memory.", Severity: notify.Info},
	{Name: "sleep.asleep.manual", Group: "Sleep", Title: "Put to sleep by hand", Description: "Someone put a service or its environment to sleep.", Severity: notify.Info},
	{Name: "sleep.awake.auto", Group: "Sleep", Title: "Woke up by itself", Description: "Traffic or its environment's schedule woke a sleeping service, and it serves again.", Severity: notify.Info},
	{Name: "sleep.awake.manual", Group: "Sleep", Title: "Started by hand", Description: "Someone started a sleeping service or its environment, and it serves again.", Severity: notify.Info},
	{Name: "changeset.applied", Group: "Changes", Title: "Changes applied", Description: "Staged changes became a new revision of an environment.", Severity: notify.Info},
	{Name: "environment.created", Group: "Environments", Title: "Environment created", Description: "A new environment was added to the project.", Severity: notify.Info},
	{Name: "environment.deleted", Group: "Environments", Title: "Environment deleted", Description: "An environment and everything in it was deleted.", Severity: notify.Warning},
	{Name: TypeTest, Group: "Webhooks", Title: "Test event", Description: "Sent when someone presses Send test; never sent on its own.", Severity: notify.Info},
}

// deployType is the event type of a deployment's change, "" when it is not
// worth one (queued, waiting, draining, skipped). Falling asleep and waking up
// are the service's, not a deployment's: a wake is no deploy that went live.
func deployType(d *domain.DeploymentChange) string {
	how := ".auto"
	if d.ByHand() {
		how = ".manual"
	}
	switch {
	case d.State == domain.DeploySleeping:
		return "sleep.asleep" + how
	case d.State == domain.DeployActive && d.From == domain.DeploySleeping:
		return "sleep.awake" + how
	}
	return deployStateTypes[d.State]
}

// CurrentPatterns replaces names that subscriptions stored before the events
// were renamed. It changes ps in place.
func CurrentPatterns(ps []string) []string {
	for i, p := range ps {
		if p == "deployment.sleeping" {
			ps[i] = "sleep.asleep.*"
		}
	}
	return ps
}

// TypeTest is the event type of test deliveries.
const TypeTest = "webhook.test"

// Catalog lists every webhook event type: the ones derived here and every
// notification type (notify.Events()), sorted by group then name.
func Catalog() []WebhookEventType {
	byName := map[string]WebhookEventType{}
	for _, t := range notify.Events() {
		byName[t.Name] = WebhookEventType{Name: t.Name, Group: t.Group, Title: t.Title, Description: t.Description, Severity: t.Severity}
	}
	for _, t := range ownTypes {
		byName[t.Name] = t
	}
	out := make([]WebhookEventType, 0, len(byName))
	for _, t := range byName {
		t.Example = example(t.Name, t.Title)
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b WebhookEventType) int {
		if c := strings.Compare(a.Group, b.Group); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func isOwnType(name string) bool {
	return slices.ContainsFunc(ownTypes, func(t WebhookEventType) bool { return t.Name == name })
}

// KnownPattern reports whether a subscription pattern names something in
// the catalog: "*", a group glob with at least one match, or an exact type.
func KnownPattern(p string) bool {
	if p == "*" {
		return true
	}
	for _, t := range Catalog() {
		if notify.Match(p, t.Name) {
			return true
		}
	}
	return false
}

// mapped reports whether a stored event kind can become a webhook event
// (the dispatcher's wake-up filter; the mapping itself is in toEvent).
func mapped(kind string) bool {
	switch kind {
	case "deployment.created", "deployment.state", "changeset.applied", "environment.created", "environment.deleted":
		return true
	}
	return !isOwnType(kind) && isNotifyType(kind)
}

func isNotifyType(kind string) bool {
	return slices.ContainsFunc(notify.Events(), func(t notify.EventType) bool { return t.Name == kind })
}

// event is a mapped outbox event, ready to fan out.
type event struct {
	Seq       uint64
	Type      string
	ProjectID string
	EnvID     string
	Time      time.Time
	Data      any
	// For chat formats.
	Title, Body, Link string
	Severity          notify.Severity
	Fields            map[string]string
}

// Envelope is the Standard Webhooks payload.
type Envelope struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      any       `json:"data"`
}

// Ref names a thing in payloads.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// DeploymentData is the data of deployment.* and sleep.* events. The deployment never
// carries its snapshot (variables), so no secret value can leak.
type DeploymentData struct {
	Deployment  *domain.Deployment `json:"deployment"`
	Project     Ref                `json:"project"`
	Environment Ref                `json:"environment"`
	Resource    Ref                `json:"resource"`
	Previous    string             `json:"previousState,omitempty"`
}

// ChangesetData is the data of changeset.applied: what changed, never values.
type ChangesetData struct {
	ID          string   `json:"id"`
	Project     Ref      `json:"project"`
	Environment Ref      `json:"environment"`
	Revision    int64    `json:"revision"`
	Message     string   `json:"message,omitempty"`
	AuthorID    string   `json:"authorId,omitempty"`
	Resources   []string `json:"resources" doc:"Ids of the resources the changes touched."`
}

// EnvironmentData is the data of environment.* events.
type EnvironmentData struct {
	Project     Ref `json:"project"`
	Environment Ref `json:"environment"`
}

// nameCache maps environments to projects and names (they rarely change;
// environment.updated and project.updated events drop entries).
type nameCache struct {
	mu   sync.Mutex
	envs map[string]Ref // env id → project id (ID) and env name (Name)
	proj map[string]string
}

func (c *nameCache) init() { c.envs, c.proj = map[string]Ref{}, map[string]string{} }

func (c *nameCache) forget(ev domain.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch ev.Kind {
	case "environment.updated", "environment.deleted":
		delete(c.envs, ev.SubjectID)
	case "project.updated", "project.deleted":
		delete(c.proj, ev.SubjectID)
	}
}

func (s *Service) envRef(ctx context.Context, envID string) (project Ref, env Ref, ok bool) {
	s.names.mu.Lock()
	e, hit := s.names.envs[envID]
	s.names.mu.Unlock()
	if !hit {
		got, err := s.st.GetEnvironment(ctx, envID)
		if err != nil {
			return Ref{}, Ref{}, false
		}
		e = Ref{ID: got.ProjectID, Name: got.Name}
		s.names.mu.Lock()
		s.names.envs[envID] = e
		s.names.mu.Unlock()
	}
	return Ref{ID: e.ID, Name: s.projectName(ctx, e.ID)}, Ref{ID: envID, Name: e.Name}, true
}

func (s *Service) projectName(ctx context.Context, id string) string {
	s.names.mu.Lock()
	n, hit := s.names.proj[id]
	s.names.mu.Unlock()
	if hit {
		return n
	}
	p, err := s.st.GetProject(ctx, id)
	if err != nil {
		return ""
	}
	s.names.mu.Lock()
	s.names.proj[id] = p.Name
	s.names.mu.Unlock()
	return p.Name
}

func topicID(topic, prefix string) (string, bool) {
	id, ok := strings.CutPrefix(topic, prefix+".")
	return id, ok && id != "" && !strings.Contains(id, ".")
}

// toEvent maps one outbox event to a webhook event, or nil when it is not one.
func (s *Service) toEvent(ctx context.Context, ev domain.Event) *event {
	s.names.forget(ev)
	out := &event{Seq: ev.Seq, Time: ev.Time, Severity: notify.Info}
	switch ev.Kind {
	case "deployment.created", "deployment.state":
		envID, ok := topicID(ev.Topic, "env")
		if !ok {
			return nil
		}
		var c domain.DeploymentChange
		if json.Unmarshal(ev.Payload, &c) != nil {
			return nil
		}
		d := c.Deployment
		d.Snapshot = nil
		out.Type = "deployment.created"
		if ev.Kind == "deployment.state" {
			if out.Type = deployType(&c); out.Type == "" {
				return nil
			}
		}
		proj, env, ok := s.envRef(ctx, envID)
		if !ok {
			return nil
		}
		res := Ref{ID: d.ResourceID, Name: s.resourceName(ctx, envID, d.ResourceID)}
		out.ProjectID, out.EnvID = proj.ID, envID
		out.Data = DeploymentData{Deployment: &d, Project: proj, Environment: env, Resource: res, Previous: string(c.From)}
		describeDeployment(out, res, env, &d)
		out.Link = "/p/" + proj.ID + "/e/" + envID
	case "changeset.applied":
		envID, ok := topicID(ev.Topic, "env")
		if !ok {
			return nil
		}
		var cs domain.Changeset
		if json.Unmarshal(ev.Payload, &cs) != nil {
			return nil
		}
		proj, env, ok := s.envRef(ctx, envID)
		if !ok {
			return nil
		}
		data := ChangesetData{ID: cs.ID, Project: proj, Environment: env, Revision: cs.AppliedRevision, Message: cs.Message, AuthorID: cs.Person(), Resources: []string{}}
		for _, p := range cs.Patches {
			if p.ResourceID != "" && !slices.Contains(data.Resources, p.ResourceID) {
				data.Resources = append(data.Resources, p.ResourceID)
			}
		}
		out.Type, out.ProjectID, out.EnvID, out.Data = "changeset.applied", proj.ID, envID, data
		out.Title = "Changes applied to " + nonEmpty(env.Name, envID)
		out.Body = cs.Message
		out.Link = "/p/" + proj.ID + "/e/" + envID
	case "environment.created", "environment.deleted":
		projectID, ok := topicID(ev.Topic, "project")
		if !ok {
			return nil
		}
		var e domain.Environment
		_ = json.Unmarshal(ev.Payload, &e) // deleted carries no payload
		proj := Ref{ID: projectID, Name: s.projectName(ctx, projectID)}
		env := Ref{ID: ev.SubjectID, Name: e.Name}
		out.Type, out.ProjectID, out.EnvID = ev.Kind, projectID, ev.SubjectID
		out.Data = EnvironmentData{Project: proj, Environment: env}
		if ev.Kind == "environment.created" {
			out.Title = "Environment " + nonEmpty(env.Name, env.ID) + " created in " + nonEmpty(proj.Name, proj.ID)
			out.Link = "/p/" + projectID + "/e/" + ev.SubjectID
		} else {
			out.Title, out.Severity = "Environment "+nonEmpty(env.Name, env.ID)+" deleted from "+nonEmpty(proj.Name, proj.ID), notify.Warning
		}
	default:
		if isOwnType(ev.Kind) || !isNotifyType(ev.Kind) {
			return nil // deployment.failed etc. from notify are derived from deployment.state already
		}
		projectID, ok := topicID(ev.Topic, "project")
		if !ok {
			return nil // instance-wide notifications have no project webhooks
		}
		var n notify.Notification
		if json.Unmarshal(ev.Payload, &n) != nil {
			return nil
		}
		out.Type, out.ProjectID, out.EnvID = ev.Kind, projectID, n.EnvironmentID
		out.Data = n
		out.Title, out.Body, out.Link, out.Severity, out.Fields = n.Title, n.Body, n.Link, n.Severity, n.Fields
	}
	return out
}

func (s *Service) resourceName(ctx context.Context, envID, resID string) string {
	revs, err := s.st.HeadDocuments(ctx, []string{envID})
	if err != nil || revs[envID] == nil || revs[envID].Document == nil {
		return ""
	}
	if r := revs[envID].Document.Resources[resID]; r != nil {
		return r.Name
	}
	return ""
}

func describeDeployment(out *event, res, env Ref, d *domain.Deployment) {
	name, where := nonEmpty(res.Name, res.ID), nonEmpty(env.Name, env.ID)
	switch out.Type {
	case "deployment.created":
		out.Title = "Deploying " + name + " to " + where
	case "deployment.building":
		out.Title = "Building " + name + " in " + where
	case "deployment.deploying":
		out.Title = "Starting " + name + " in " + where
	case "deployment.live":
		out.Title = name + " is live in " + where
		if domain.ListenWord(d.State, d.Message) == "starting" { // nothing listens on its port yet: the body says it
			out.Title = name + " is deployed in " + where + " and starts"
		}
	case "sleep.asleep.auto":
		out.Title = name + " went to sleep in " + where
	case "sleep.asleep.manual":
		out.Title = name + " was put to sleep in " + where
	case "sleep.awake.auto":
		out.Title = name + " woke up in " + where
	case "sleep.awake.manual":
		out.Title = name + " was started in " + where
	case "deployment.failed":
		out.Title, out.Severity = name+" failed to deploy in "+where, notify.Critical
	case "deployment.crashed":
		out.Title, out.Severity = name+" crashed in "+where, notify.Critical
	case "deployment.removed":
		out.Title = name + " deployment removed in " + where
	case "deployment.cancelled":
		out.Title = name + " deployment cancelled in " + where
	}
	out.Body = d.Message
	out.Fields = map[string]string{"Deployment": d.ID, "State": string(d.State)}
	if d.Revision > 0 {
		out.Fields["Revision"] = itoa(d.Revision)
	}
}

// example returns an example data object for a type.
func example(name, title string) json.RawMessage {
	t := time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC)
	proj, env := Ref{ID: "prj_01example", Name: "shop"}, Ref{ID: "env_01example", Name: "production"}
	var v any
	switch {
	case strings.HasPrefix(name, "deployment."), strings.HasPrefix(name, "sleep."):
		state, from, msg := domain.DeployQueued, domain.DeploymentState(""), "Health check passed"
		switch {
		case strings.HasPrefix(name, "sleep.asleep."):
			state, from, msg = domain.DeploySleeping, domain.DeployActive, "Sleeping: no traffic for 10m. The next request wakes it"
		case strings.HasPrefix(name, "sleep.awake."):
			state, from, msg = domain.DeployActive, domain.DeploySleeping, "Running (woke up in 1.2s)"
		}
		for s, n := range deployStateTypes {
			if n == name {
				state = s
			}
		}
		v = DeploymentData{Project: proj, Environment: env, Resource: Ref{ID: "res_01example", Name: "api"}, Previous: string(from),
			Deployment: &domain.Deployment{ID: "dep_01example", EnvironmentID: env.ID, ResourceID: "res_01example", Revision: 12, State: state,
				Message: msg, CreatedAt: t, UpdatedAt: t}}
	case name == "changeset.applied":
		v = ChangesetData{ID: "chg_01example", Project: proj, Environment: env, Revision: 13, Message: "Raise api memory", Resources: []string{"res_01example"}}
	case strings.HasPrefix(name, "environment."):
		v = EnvironmentData{Project: proj, Environment: env}
	case name == TypeTest:
		v = TestData{Message: "This is a test event from Kild.", Webhook: Ref{ID: "webhook_01example", Name: "Ops alerts"}, Project: proj}
	default:
		v = notify.Notification{Event: name, Severity: notify.Info, Title: title, ProjectID: proj.ID, EnvironmentID: env.ID,
			Link: "/p/" + proj.ID, Fields: map[string]string{"Environment": env.Name}}
	}
	b, _ := json.Marshal(v)
	return b
}

// TestData is the data of webhook.test.
type TestData struct {
	Message string `json:"message"`
	Webhook Ref    `json:"webhook"`
	Project Ref    `json:"project"`
}

func nonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
