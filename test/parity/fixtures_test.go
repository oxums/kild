package parity

import (
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Typed views of the API answers the tests read (core/api/views.go).

type status struct {
	State              string `json:"state"`
	DeploymentID       string `json:"deploymentId"`
	Message            string `json:"message"`
	LastDeployFailed   bool   `json:"lastDeployFailed"`
	FailedDeploymentID string `json:"failedDeploymentId"`
	Restarting         bool   `json:"restarting"`
}

type resourceView struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	Hostname     string `json:"hostname"`
	InternalHost string `json:"internalHost"`
	Position     struct{ X, Y float64 }
	References   []string       `json:"references"`
	Status       *status        `json:"status"`
	Config       map[string]any `json:"config"`
	Volumes      []struct {
		ID, Name, MountPath string
	} `json:"volumes"`
}

type stagedChange struct {
	ID, ResourceID, Op, Path, Summary string
	Before, After                     any
}

type changeset struct {
	ID      string         `json:"id"`
	Changes []stagedChange `json:"changes"`
}

type envView struct {
	Resources []resourceView `json:"resources"`
	Wires     []struct {
		A, B    string
		Sources []string
	} `json:"wires"`
	Changeset *changeset `json:"changeset"`
}

func (v envView) res(t *testing.T, id string) resourceView {
	t.Helper()
	for _, r := range v.Resources {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("resource %s is not in the environment view", id)
	return resourceView{}
}

type deployment struct {
	ID, ResourceID, State, Message, RollbackOf string
	Revision                                   int64
}

type resolvedVar struct {
	Name, Value        string
	Secret, Build, Run bool
}

type logLine struct {
	Seq          uint64 `json:"seq"`
	Stream       string `json:"stream"`
	Text         string `json:"text"`
	DeploymentID string `json:"deployment_id"`
}

// ---- a project per test ----

type project struct {
	ID, Env string
	c       *client
}

var seq atomic.Int64

func newProject(t *testing.T, c *client) project {
	t.Helper()
	name := fmt.Sprintf("parity-%d-%d", time.Now().Unix()%100000, seq.Add(1))
	var out struct {
		Project     struct{ ID string }
		Environment struct{ ID string }
	}
	c.ok(t, "POST", "/v1/projects", map[string]any{"name": name}, &out)
	return project{ID: out.Project.ID, Env: out.Environment.ID, c: c}
}

func (p project) envPath() string { return "/v1/environments/" + p.Env }

// stage posts one staged change and returns the changeset.
func (p project) stage(t *testing.T, change map[string]any) changeset {
	t.Helper()
	var cs changeset
	p.c.ok(t, "POST", p.envPath()+"/changeset/changes", change, &cs)
	return cs
}

// create stages a new resource and returns its id. input is NewServiceInput.
func (p project) create(t *testing.T, input map[string]any) string {
	t.Helper()
	cs := p.stage(t, map[string]any{"op": "create", "input": input})
	for _, ch := range cs.Changes {
		if ch.Op == "create" && strings.Contains(ch.Summary, input["name"].(string)) {
			return ch.ResourceID
		}
	}
	t.Fatalf("no create change for %v in %+v", input["name"], cs)
	return ""
}

// service stages an image service (no build) with the given config and variables.
func (p project) service(t *testing.T, name string, config map[string]any, vars map[string]string) string {
	t.Helper()
	id := p.create(t, map[string]any{"name": name, "kind": "service", "source": map[string]string{"image": "nginx:1"}, "config": config})
	if len(vars) > 0 {
		p.setVars(t, id, vars)
	}
	return id
}

// live stages a service as service does, applies it without deploying (resource
// endpoints only know applied resources), then stages vars on top: reads use the draft.
func (p project) live(t *testing.T, name string, config map[string]any, vars map[string]string) string {
	t.Helper()
	id := p.service(t, name, config, nil)
	p.apply(t, false, "parity: add "+name)
	if len(vars) > 0 {
		p.setVars(t, id, vars)
	}
	return id
}

func (p project) update(t *testing.T, id string, patch map[string]any) changeset {
	t.Helper()
	return p.stage(t, map[string]any{"op": "update", "resourceId": id, "patch": patch})
}

func (p project) setVars(t *testing.T, id string, vars map[string]string) {
	t.Helper()
	m := map[string]*string{}
	for k, v := range vars {
		m[k] = &v
	}
	p.update(t, id, map[string]any{"variables": m})
}

type applied struct {
	Revision    int64        `json:"revision"`
	Deployments []deployment `json:"deployments"`
}

func (p project) apply(t *testing.T, deploy bool, message string) applied {
	t.Helper()
	var out applied
	p.c.ok(t, "POST", p.envPath()+"/changeset/apply", map[string]any{"deploy": deploy, "message": message}, &out)
	return out
}

func (p project) view(t *testing.T) envView {
	t.Helper()
	var v envView
	p.c.ok(t, "GET", p.envPath()+"/view", nil, &v)
	return v
}

// waitStatus polls the environment view until resource id's status matches.
func (p project) waitStatus(t *testing.T, id string, want string, ok func(status) bool) status {
	t.Helper()
	var last status
	eventually(t, func() string { return fmt.Sprintf("%s never became %s; last status %+v", id, want, last) }, func() bool {
		for _, r := range p.view(t).Resources {
			if r.ID == id && r.Status != nil {
				last = *r.Status
				return ok(last)
			}
		}
		return false
	})
	return last
}

func (p project) waitActive(t *testing.T, id string) status {
	t.Helper()
	return p.waitStatus(t, id, "active", func(s status) bool { return s.State == "active" })
}

// deployOne stages nothing more: it applies with deploy and waits for id to be active.
func (p project) deployOne(t *testing.T, id string) status {
	t.Helper()
	p.apply(t, true, "parity deploy")
	return p.waitActive(t, id)
}

func (p project) resolved(t *testing.T, id string) (map[string]resolvedVar, []string) {
	t.Helper()
	var out struct {
		Variables []resolvedVar
		Warnings  []string
	}
	p.c.ok(t, "GET", "/v1/resources/"+id+"/variables/resolved", nil, &out)
	m := map[string]resolvedVar{}
	for _, v := range out.Variables {
		m[v.Name] = v
	}
	return m, out.Warnings
}

func (p project) deployments(t *testing.T, id string) []deployment {
	t.Helper()
	var out []deployment
	p.c.ok(t, "GET", "/v1/resources/"+id+"/deployments", nil, &out)
	return out
}

// logs reads a resource's kept log lines; q is the query string (filters).
func logs(t *testing.T, c *client, id string, q url.Values) []logLine {
	t.Helper()
	var out []logLine
	c.ok(t, "GET", "/v1/resources/"+id+"/logs?"+q.Encode(), nil, &out)
	return out
}

// waitLog waits until a line of the resource's logs (filtered by q) satisfies match.
func waitLog(t *testing.T, c *client, id string, q url.Values, what string, match func(logLine) bool) logLine {
	t.Helper()
	var found logLine
	var n int
	eventually(t, func() string {
		return fmt.Sprintf("no %s log line for %s (%d lines matched the filter %s)", what, id, n, q.Encode())
	}, func() bool {
		lines := logs(t, c, id, q)
		n = len(lines)
		for _, l := range lines {
			if match(l) {
				found = l
				return true
			}
		}
		return false
	})
	return found
}

func ptr(s string) *string { return &s }
