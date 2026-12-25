package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// client talks to one Kild server.
type client struct {
	base, token, agent string
	deploy, wait       bool
	poll               time.Duration
	retries            int
	hc                 *http.Client

	mu     sync.Mutex
	envs   map[string]*envRead
	types  *serverTypes
	seen   map[string]bool // <environment>/<key> of everything planned in this run
	warned map[string]bool // said once
}

// envRead is one read of an environment, shared by all its resources: a refresh
// of fifty of them is one request.
type envRead struct {
	done chan struct{}
	at   time.Time
	env  *environment
	err  error
}

const envFresh = 5 * time.Second // a refresh reads everything at once; a write here forgets it earlier

type environment struct {
	Revision        int64          `json:"revision"`
	Resources       []state        `json:"resources"`
	SharedVariables map[string]any `json:"sharedVariables"`
	ProjectFile     time.Time      `json:"projectFile"`
}

// fileManages: kild apply ran after a tool like Terraform began with the newest
// of what it manages here. An environment that moved to Terraform is not told for ever.
func (e *environment) fileManages() bool {
	var began time.Time
	for _, r := range e.Resources {
		if r.Managed != nil && r.Managed.Since.After(began) {
			began = r.Managed.Since
		}
	}
	return e.ProjectFile.Truncate(time.Second).After(began) // since is in whole seconds
}

type state struct {
	Key      string         `json:"key"`
	ID       string         `json:"id"`
	Resource map[string]any `json:"resource"`
	Managed  *struct {
		Since time.Time `json:"since"`
	} `json:"managed"`
}

// result is what a change did, or would do (IaCOneResult of the API).
type result struct {
	Change      string `json:"change"`
	State       *state `json:"state"`
	Deployments []struct {
		ID         string `json:"id"`
		ResourceID string `json:"resourceId"`
	} `json:"deployments"`
	Missing []struct {
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Message string `json:"message"`
	} `json:"missing"`
	Approval *struct {
		Who string `json:"who"`
		URL string `json:"url"`
	} `json:"approval"`
	Loses    string   `json:"loses"`
	Warnings []string `json:"warnings"`
}

type serverTypes struct {
	Version   string     `json:"version"`
	Templates []template `json:"templates"`
}

type template struct {
	ID        string         `json:"id"`
	Image     string         `json:"image"`
	Icon      map[string]any `json:"icon"`
	Config    map[string]any `json:"config"`
	Variables map[string]any `json:"variables"`
	Volumes   []struct {
		Name      string         `json:"name"`
		MountPath string         `json:"mountPath"`
		Config    map[string]any `json:"config"`
	} `json:"volumes"`
	Meta any `json:"meta"`
}

// apiError is an answer that says no, in the server's words.
type apiError struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Hint   *struct {
		Title string   `json:"title"`
		Why   string   `json:"why"`
		Steps []string `json:"steps"`
	} `json:"hint"`
}

func (e *apiError) Error() string { return strings.TrimSpace(e.Title + ": " + e.Detail) }

func isCode(err error, codes ...string) bool {
	var e *apiError
	if errors.As(err, &e) {
		for _, c := range codes {
			if e.Code == c {
				return true
			}
		}
	}
	return false
}

// isGone: Kild itself says so. A 404 of an old server, of a feature that is turned
// off or of a proxy in front is none: taking it for one empties the state.
func isGone(err error) bool { return isCode(err, "not_found") }

// stay follows no redirect: after one, Go sends a change as a GET, and its
// answer looks like that of a change that was made.
func stay(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// notYet is the answer while the provider block has values known only after the apply.
var notYet = &apiError{Title: "Kild is not known yet", Detail: "url or token of the provider \"kild\" comes from something that is made in this apply. Apply that first: terraform apply -target=<it>. Or set KILD_URL and KILD_TOKEN."}

// do sends one request, again when the connection or a proxy fails: with the
// same Idempotency-Key, so that a change whose answer got lost is not made twice.
func (c *client) do(ctx context.Context, method, path string, body, out any, header ...string) error {
	if c == nil {
		return notYet
	}
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	key := rand.Text()
	for try := 0; ; try++ {
		err, after := c.once(ctx, method, path, raw, out, key, header)
		if err == nil {
			return nil
		}
		if after < 0 || try >= c.retries {
			return err
		}
		if isCode(err, "environment_busy") {
			key = rand.Text() // that answer is final for its key
		}
		if after == 0 {
			after = min(500*time.Millisecond<<try, 10*time.Second)
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(after):
		}
	}
}

// once answers how long to wait before the next try; negative: there is no point in one.
func (c *client) once(ctx context.Context, method, path string, body []byte, out any, key string, header []string) (error, time.Duration) { //nolint:revive // the error is the answer
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err, -1
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", c.agent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", key)
	}
	for _, h := range header {
		k, v, _ := strings.Cut(h, ": ")
		req.Header.Set(k, v)
	}
	res, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("gave up waiting for %s: %w", c.base, ctx.Err()), -1
		}
		return &apiError{Title: "Kild does not answer", Detail: fmt.Sprintf("%s %s%s: %v. Check url (or KILD_URL), that the server runs, and that this machine reaches it: curl %s/v1/health", method, c.base, path, errors.Unwrap(err), c.base)}, 0
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("the answer to %s %s broke off: %w", method, path, err), 0
	}
	if res.StatusCode < 300 {
		if out == nil || len(raw) == 0 {
			return nil, 0
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return &apiError{Title: "Not a Kild server", Detail: fmt.Sprintf("%s answered something that is not Kild's API (%v). Set url (or KILD_URL) to the address you open the dashboard at.", c.base, err)}, -1
		}
		return nil, 0
	}
	if to := res.Header.Get("Location"); res.StatusCode < 400 && to != "" {
		if u, err := req.URL.Parse(to); err == nil { // a proxy leads to https, most of the time
			to = strings.TrimSuffix(u.String(), req.URL.RequestURI())
		}
		return &apiError{Status: res.StatusCode, Title: "Kild is at another address", Detail: fmt.Sprintf("%s leads to %s, and a change sent there gets lost on the way. Nothing was changed. Set url (or KILD_URL) to %s", c.base, to, to)}, -1
	}
	e := &apiError{}
	if json.Unmarshal(raw, e) != nil || e.Title == "" {
		e = &apiError{Title: "Kild answered " + res.Status, Detail: fmt.Sprintf("%s %s%s did not answer like Kild's API. If there is a proxy in front of it, look at its log.", method, c.base, path)}
	}
	e.Status = res.StatusCode
	if h := e.Hint; h != nil && len(h.Steps) > 0 {
		e.Detail += "\n\n" + h.Title + " " + h.Why + "\n- " + strings.Join(h.Steps, "\n- ")
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		e.Detail += " Set token (or KILD_TOKEN) to a token that is still valid: kild tokens create terraform --scope read,create,edit,deploy,manage"
	case res.StatusCode == http.StatusNotFound && e.Title == "No such endpoint":
		e.Code, e.Title = "old_server", "This Kild server is too old"
		e.Detail = fmt.Sprintf("%s runs Kild %s, which does not have what this provider (%s) asks for. Update the server (sudo kild update), or use the provider of its version.", c.base, c.version(ctx), strings.TrimPrefix(c.agent, "terraform-provider-kild/"))
	}
	switch res.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusTooManyRequests:
		s, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		return e, min(time.Duration(s)*time.Second, time.Minute)
	case http.StatusConflict:
		if e.Code == "idempotency_in_progress" || e.Code == "environment_busy" {
			return e, 0
		}
	}
	return e, -1
}

// version is the server's, or words when it does not say.
func (c *client) version(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/schemas/project-file.ts?format=json", nil)
	if err != nil {
		return "in an older version"
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if res, err := c.hc.Do(req); err == nil {
		defer func() { _ = res.Body.Close() }()
		var t serverTypes
		if json.NewDecoder(res.Body).Decode(&t) == nil && t.Version != "" {
			return t.Version
		}
	}
	return "in an older version"
}

func (c *client) environment(ctx context.Context, id string) (*environment, error) {
	if c == nil {
		return nil, notYet
	}
	c.mu.Lock()
	r := c.envs[id]
	if r != nil && (r.at.IsZero() || time.Since(r.at) < envFresh) {
		c.mu.Unlock()
		select {
		case <-r.done:
			return r.env, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	r = &envRead{done: make(chan struct{})}
	c.envs[id] = r
	c.mu.Unlock()
	env := &environment{}
	err := c.do(ctx, http.MethodGet, "/v1/environments/"+url.PathEscape(id)+"/iac/resources", nil, env)
	c.mu.Lock()
	r.env, r.err, r.at = env, err, time.Now()
	if err != nil && c.envs[id] == r {
		delete(c.envs, id)
	}
	c.mu.Unlock()
	close(r.done)
	return env, err
}

func (c *client) forget(env string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.envs, env)
}

// once per run
func (c *client) first(what string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.warned[what]
	c.warned[what] = true
	return !was
}

func (c *client) plan(env, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen[env+"/"+strings.ToLower(key)] = true
}

func (c *client) planned(env, key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen[env+"/"+strings.ToLower(key)]
}

// template is a database template with its values filled in.
func (c *client) template(ctx context.Context, id string) (*template, error) {
	c.mu.Lock()
	t := c.types
	c.mu.Unlock()
	if t == nil {
		t = &serverTypes{}
		if err := c.do(ctx, http.MethodGet, "/v1/schemas/project-file.ts?format=json", nil, t); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.types = t
		c.mu.Unlock()
	}
	var ids []string
	for i := range t.Templates {
		if t.Templates[i].ID == id {
			return &t.Templates[i], nil
		}
		ids = append(ids, t.Templates[i].ID)
	}
	return nil, &apiError{Title: "No such database template", Detail: fmt.Sprintf("This server has no database template %q. It has: %s. Or leave template out and set image.", id, strings.Join(ids, ", "))}
}

// follow waits until the deployments of a change are over.
func (c *client) follow(ctx context.Context, op *op, env, key string, r *result) error {
	if !c.wait {
		return nil
	}
	for _, d := range r.Deployments {
		err := c.followOne(ctx, op, env, key, d.ID, d.ResourceID)
		if isCode(err, "deploy_failed") {
			return err
		}
		if err != nil { // the change is made, and an error here would have Terraform make a new one anew
			op.warn("Not known whether "+key+" runs", fmt.Sprintf("The change is made, and its deployment %s goes on without Terraform: %v\nLook at it with: kild logs %s\nTo wait longer: timeouts = { create = \"40m\", update = \"40m\" }. Not to wait at all: wait_for_deploy = false in the provider.", d.ID, err, key))
			return nil
		}
	}
	return nil
}

// decided are the server's words for a deployment that waits for a person or
// for a date. A service it starts after and the image scan come by themselves.
var decided = regexp.MustCompile(`Waiting for approval|The freeze “|only inside the window “|promote or abort it|resume it to let this deploy go on`)

func (c *client) followOne(ctx context.Context, op *op, env, key, id, resource string) error {
	link := func(project string) string {
		return fmt.Sprintf("%s/p/%s/e/%s", c.base, project, env)
	}
	for {
		var d struct {
			Deployment struct {
				State   string `json:"state"`
				Step    string `json:"step"`
				Message string `json:"message"`
			} `json:"deployment"`
		}
		if err := c.do(ctx, http.MethodGet, "/v1/deployments/"+id, nil, &d); err != nil {
			if ctx.Err() != nil {
				return errors.New("it did not finish in the time that timeouts gives it, or the apply was stopped")
			}
			return err
		}
		switch s := d.Deployment; s.State {
		case "active", "sleeping", "paused", "draining", "removed":
			return nil
		case "skipped":
			if !strings.HasPrefix(s.Message, "Superseded") { // by a newer one, which is as good
				op.warn(key+" was not deployed", fmt.Sprintf("The change is made, and its deployment %s was skipped: %s. What ran before still runs. Deploy it again when that is settled: kild deploy %s", id, strings.TrimSuffix(s.Message, "."), key))
			}
			return nil
		case "waiting":
			if s.Step == "gate" && decided.MatchString(s.Message) {
				op.warn(key+" waits to be deployed", fmt.Sprintf("The change is made. Its deployment waits: %s\nTerraform does not wait for it.", s.Message))
				return nil
			}
		case "failed", "crashed", "cancelled":
			var logs []struct {
				Text string `json:"text"`
			}
			detail := fmt.Sprintf("Deployment %s of %s %s: %s", id, key, s.State, s.Message)
			if err := c.do(ctx, http.MethodGet, "/v1/resources/"+resource+"/logs?limit=20&deploymentId="+id, nil, &logs); err == nil && len(logs) > 0 {
				detail += "\n\nThe last lines of its log:"
				for _, l := range logs {
					detail += "\n  " + l.Text
				}
			}
			project := ""
			var e struct {
				ProjectID string `json:"projectId"`
			}
			if c.do(ctx, http.MethodGet, "/v1/environments/"+env, nil, &e) == nil {
				project = "\n\n" + link(e.ProjectID)
			}
			return &apiError{Code: "deploy_failed", Title: "The deployment of " + key + " " + s.State, Detail: detail + project}
		}
		select {
		case <-ctx.Done():
		case <-time.After(c.poll):
		}
	}
}
