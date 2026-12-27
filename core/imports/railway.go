package imports

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Railway: read a project over Railway's public GraphQL API with the user's
// token (account, workspace or project token), or take a railway.json
// (config as code) for one service.
//
// Docs used: https://docs.railway.com/reference/public-api,
// https://docs.railway.com/guides/manage-services, /guides/manage-variables,
// /guides/manage-domains, /guides/manage-volumes, https://docs.railway.com/reference/config-as-code.

// RailwayProject is what Kild reads of a Railway project's environment.
type RailwayProject struct {
	Name     string           `json:"name"`
	Services []RailwayService `json:"services"`
}

// RailwayService is one service in one environment.
type RailwayService struct {
	Name             string            `json:"name"`
	Image            string            `json:"image,omitempty"`
	Repo             string            `json:"repo,omitempty"`
	Branch           string            `json:"branch,omitempty"`
	RootDirectory    string            `json:"rootDirectory,omitempty"`
	DockerfilePath   string            `json:"dockerfilePath,omitempty"`
	BuildCommand     string            `json:"buildCommand,omitempty"`
	StartCommand     string            `json:"startCommand,omitempty"`
	PreDeployCommand string            `json:"preDeployCommand,omitempty"`
	HealthcheckPath  string            `json:"healthcheckPath,omitempty"`
	CronSchedule     string            `json:"cronSchedule,omitempty"`
	NumReplicas      int               `json:"numReplicas,omitempty"`
	Region           string            `json:"region,omitempty"`
	Variables        map[string]string `json:"variables,omitempty"`
	ServiceDomains   []RailwayDomain   `json:"serviceDomains,omitempty"`
	CustomDomains    []RailwayDomain   `json:"customDomains,omitempty"`
	Mounts           []RailwayMount    `json:"mounts,omitempty"`
}

// RailwayDomain is a *.up.railway.app or custom domain.
type RailwayDomain struct {
	Domain     string `json:"domain"`
	TargetPort int    `json:"targetPort,omitempty"`
}

// RailwayMount is a volume attached to a service.
type RailwayMount struct {
	Volume    string `json:"volume"`
	MountPath string `json:"mountPath"`
}

// RailwayClient reads a project over the GraphQL API.
type RailwayClient struct {
	URL   string // https://backboard.railway.com/graphql/v2 (config imports.api.railway_url)
	Token string
	HC    *http.Client
}

type gqlError struct{ msgs []string }

func (e *gqlError) Error() string { return strings.Join(e.msgs, "; ") }

func (c *RailwayClient) query(ctx context.Context, q string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": q, "variables": vars})
	try := func(header string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if header == "Authorization" {
			req.Header.Set(header, "Bearer "+c.Token)
		} else {
			req.Header.Set(header, c.Token)
		}
		res, err := c.HC.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("the Railway API (%s) did not answer: %w. Check this server's internet access, or set imports.api.railway_url", c.URL, err)
		}
		defer func() { _ = res.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		return res.StatusCode, data, err
	}
	status, data, err := try("Authorization")
	if err == nil && (status == http.StatusUnauthorized || status == http.StatusForbidden || notAuthorized(data)) {
		status, data, err = try("Project-Access-Token") // a project token
	}
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden || notAuthorized(data) {
		return fmt.Errorf("the token was refused by Railway. Fix: create one at railway.com/account/tokens (an account token, or a project token for this project's environment) and paste it again")
	}
	if status != http.StatusOK {
		return fmt.Errorf("the Railway API answered %d: %s", status, truncate(string(data), 300))
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("the Railway API answered something that is not GraphQL JSON: %w", err)
	}
	if len(env.Errors) > 0 {
		e := &gqlError{}
		for _, m := range env.Errors {
			e.msgs = append(e.msgs, m.Message)
		}
		return e
	}
	return json.Unmarshal(env.Data, out)
}

func notAuthorized(data []byte) bool {
	return bytes.Contains(bytes.ToLower(data), []byte("not authorized"))
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

type edges[T any] struct {
	Edges []struct {
		Node T `json:"node"`
	} `json:"edges"`
}

// Fetch reads one environment of a project ("" or a name or id; "" is production).
func (c *RailwayClient) Fetch(ctx context.Context, projectID, environment string) (*RailwayProject, []Unmapped, error) {
	var skipped []Unmapped
	var p struct {
		Project struct {
			Name     string                           `json:"name"`
			Services edges[struct{ ID, Name string }] `json:"services"`
			Envs     edges[struct{ ID, Name string }] `json:"environments"`
		} `json:"project"`
	}
	if err := c.query(ctx, `query($id: String!) { project(id: $id) { name services { edges { node { id name } } } environments { edges { node { id name } } } } }`,
		map[string]any{"id": projectID}, &p); err != nil {
		return nil, nil, fmt.Errorf("reading the Railway project %s: %w", projectID, err)
	}
	envID, names := "", []string{}
	want := strings.ToLower(firstOf(environment, "production"))
	for _, e := range p.Project.Envs.Edges {
		names = append(names, e.Node.Name)
		if e.Node.ID == environment || strings.ToLower(e.Node.Name) == want {
			envID = e.Node.ID
		}
	}
	if envID == "" {
		return nil, nil, fmt.Errorf("the Railway project has no environment %q. It has: %s", firstOf(environment, "production"), strings.Join(names, ", "))
	}

	mounts := map[string][]RailwayMount{} // service id → its volumes in this environment
	var vols struct {
		Project struct {
			Volumes edges[struct {
				Name      string `json:"name"`
				Instances edges[struct {
					MountPath     string `json:"mountPath"`
					ServiceID     string `json:"serviceId"`
					EnvironmentID string `json:"environmentId"`
				}] `json:"volumeInstances"`
			}] `json:"volumes"`
		} `json:"project"`
	}
	if err := c.query(ctx, `query($id: String!) { project(id: $id) { volumes { edges { node { name volumeInstances { edges { node { mountPath serviceId environmentId } } } } } } } }`,
		map[string]any{"id": projectID}, &vols); err != nil {
		skipped = append(skipped, Unmapped{"Volumes", "Railway's API did not list them (" + err.Error() + "). Fix: add a volume to each service that had one (Settings › Volumes) at the same mount path."})
	}
	for _, v := range vols.Project.Volumes.Edges {
		for _, in := range v.Node.Instances.Edges {
			if in.Node.EnvironmentID == envID {
				mounts[in.Node.ServiceID] = append(mounts[in.Node.ServiceID], RailwayMount{Volume: v.Node.Name, MountPath: in.Node.MountPath})
			}
		}
	}

	out := &RailwayProject{Name: p.Project.Name}
	for _, e := range p.Project.Services.Edges {
		s, err := c.service(ctx, projectID, envID, e.Node.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("reading the Railway service %s: %w", e.Node.Name, err)
		}
		s.Name, s.Mounts = e.Node.Name, mounts[e.Node.ID]
		out.Services = append(out.Services, *s)
	}
	return out, skipped, nil
}

const railwayService = `query($p: String!, $e: String!, $s: String!) {
  serviceInstance(serviceId: $s, environmentId: $e) { source { image repo } rootDirectory startCommand healthcheckPath numReplicas %s }
  variables(projectId: $p, environmentId: $e, serviceId: $s%s)
  domains(projectId: $p, environmentId: $e, serviceId: $s) { serviceDomains { domain targetPort } customDomains { domain } }
}`

func (c *RailwayClient) service(ctx context.Context, projectID, envID, serviceID string) (*RailwayService, error) {
	var r struct {
		Instance struct {
			Source struct {
				Image string `json:"image"`
				Repo  string `json:"repo"`
			} `json:"source"`
			RootDirectory   string `json:"rootDirectory"`
			StartCommand    string `json:"startCommand"`
			BuildCommand    string `json:"buildCommand"`
			HealthcheckPath string `json:"healthcheckPath"`
			CronSchedule    string `json:"cronSchedule"`
			NumReplicas     int    `json:"numReplicas"`
			Region          string `json:"region"`
		} `json:"serviceInstance"`
		Variables map[string]string `json:"variables"`
		Domains   struct {
			Service []RailwayDomain `json:"serviceDomains"`
			Custom  []RailwayDomain `json:"customDomains"`
		} `json:"domains"`
	}
	vars := map[string]any{"p": projectID, "e": envID, "s": serviceID}
	// The full query first; fields or arguments an older API lacks fall back to the documented minimum.
	err := c.query(ctx, fmt.Sprintf(railwayService, "buildCommand cronSchedule region", ", unrendered: true"), vars, &r)
	var ge *gqlError
	if asGQL(err, &ge) {
		err = c.query(ctx, fmt.Sprintf(railwayService, "", ""), vars, &r)
	}
	if err != nil {
		return nil, err
	}
	in := r.Instance
	return &RailwayService{Image: in.Source.Image, Repo: in.Source.Repo, RootDirectory: in.RootDirectory, StartCommand: in.StartCommand,
		BuildCommand: in.BuildCommand, HealthcheckPath: in.HealthcheckPath, CronSchedule: in.CronSchedule, NumReplicas: in.NumReplicas,
		Region: in.Region, Variables: r.Variables, ServiceDomains: r.Domains.Service, CustomDomains: r.Domains.Custom}, nil
}

func asGQL(err error, target **gqlError) bool {
	e, ok := err.(*gqlError)
	if ok {
		*target = e
	}
	return ok
}

func firstOf(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// RailwayConfig is railway.json / railway.toml (config as code) for one service.
type RailwayConfig struct {
	Build struct {
		Builder        string `json:"builder" toml:"builder"`
		DockerfilePath string `json:"dockerfilePath" toml:"dockerfilePath"`
		BuildCommand   string `json:"buildCommand" toml:"buildCommand"`
	} `json:"build" toml:"build"`
	Deploy struct {
		StartCommand     string `json:"startCommand" toml:"startCommand"`
		PreDeployCommand any    `json:"preDeployCommand" toml:"preDeployCommand"` // a string or a list
		HealthcheckPath  string `json:"healthcheckPath" toml:"healthcheckPath"`
		CronSchedule     string `json:"cronSchedule" toml:"cronSchedule"`
		NumReplicas      int    `json:"numReplicas" toml:"numReplicas"`
	} `json:"deploy" toml:"deploy"`
}

// Service is the config as one service built from repo.
func (rc RailwayConfig) Service(name, repo string) RailwayService {
	pre := ""
	switch v := rc.Deploy.PreDeployCommand.(type) {
	case string:
		pre = v
	case []any:
		var parts []string
		for _, p := range v {
			parts = append(parts, fmt.Sprint(p))
		}
		pre = strings.Join(parts, " && ")
	}
	return RailwayService{Name: name, Repo: repo, DockerfilePath: rc.Build.DockerfilePath, BuildCommand: rc.Build.BuildCommand,
		StartCommand: rc.Deploy.StartCommand, PreDeployCommand: pre, HealthcheckPath: rc.Deploy.HealthcheckPath,
		CronSchedule: rc.Deploy.CronSchedule, NumReplicas: rc.Deploy.NumReplicas}
}

var railwayRef = regexp.MustCompile(`\$\{\{\s*([^}]*?)\s*\}\}`)

// FromRailway maps a Railway project to a Kild template.
func FromRailway(p *RailwayProject) (*Result, error) {
	a := &app{res: Result{From: "railway", Project: p.Name}}
	keyOf := map[string]string{} // Railway name → service key (templates reference services by key)
	sawRailwayVars := false
	vols := map[string]bool{}
	for _, rs := range p.Services {
		s := &service{key: rs.Name, name: rs.Name, env: map[string]string{}, config: map[string]any{}}
		if img := databaseImage(rs.Image); img != "" && rs.Repo == "" {
			s.image = img
			a.add(s)
			keyOf[rs.Name] = s.key
			a.skip(rs.Name+": data", fmt.Sprintf("A new %s database is created with a generated password; Railway's data is not copied. Fix: dump it from Railway (e.g. pg_dump \"$DATABASE_PUBLIC_URL\" > dump.sql) and restore it into Kild's database (its Backups tab › Restore, or psql).", strings.Split(img, ":")[0]))
			continue
		}
		s.image = rs.Image
		if rs.Image == "" {
			s.repo = gitURL(rs.Repo, rs.Branch, rs.RootDirectory)
			s.dockerfile = strings.TrimPrefix(rs.DockerfilePath, strings.Trim(rs.RootDirectory, "/")+"/")
			if rs.Repo != "" && rs.Branch == "" {
				a.note("%s: builds the repository's default branch (Railway's deploy branch is not readable over the API); change it in Settings › Source", rs.Name)
			}
		}
		s.command = rs.StartCommand
		s.replicas = rs.NumReplicas
		if rs.HealthcheckPath != "" {
			s.config["healthcheckPath"] = rs.HealthcheckPath
		}
		if rs.PreDeployCommand != "" {
			s.config["preDeployCommand"] = rs.PreDeployCommand
		}
		if rs.CronSchedule != "" {
			s.config["cronSchedule"] = rs.CronSchedule
		}
		if rs.BuildCommand != "" {
			a.skip(rs.Name+": build command", "Kild has no separate build command: its builders (Railpack, Dockerfile) detect the build. Fix: put `"+rs.BuildCommand+"` in the package's build script or a Dockerfile.")
		}
		if rs.Region != "" {
			a.note("%s: Railway region %s is not carried over (Kild runs on your nodes)", rs.Name, rs.Region)
		}
		keys := make([]string, 0, len(rs.Variables))
		for k := range rs.Variables {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.HasPrefix(k, "RAILWAY_") {
				sawRailwayVars = true
				continue
			}
			s.env[k] = railwayRef.ReplaceAllStringFunc(rs.Variables[k], func(m string) string {
				return "${{ " + strings.ReplaceAll(railwayRef.FindStringSubmatch(m)[1], "RAILWAY_", "KILD_") + " }}"
			})
		}
		for _, d := range rs.ServiceDomains {
			port := d.TargetPort
			if port == 0 {
				port, _ = strconv.Atoi(rs.Variables["PORT"])
			}
			if port == 0 {
				port = 8080
				a.note("%s: Railway's domain %s had no target port; Kild routes it to 8080 (the service's PORT). Change it in Settings › Networking if the app listens elsewhere", rs.Name, d.Domain)
			}
			if s.port == 0 {
				s.port = port
				a.note("%s: gets a generated Kild domain in place of %s", rs.Name, d.Domain)
			}
		}
		for _, d := range rs.CustomDomains {
			a.skip(rs.Name+": domain "+d.Domain, "Custom domains are added after the import, so DNS can be checked. Fix: add "+d.Domain+" in the service's Networking tab, then point its DNS record at Kild.")
		}
		for _, m := range rs.Mounts {
			v := slug(m.Volume)
			if !vols[v] {
				vols[v] = true
				a.volumes = append(a.volumes, v)
			}
			s.mounts = append(s.mounts, v+":"+m.MountPath)
			a.skip(rs.Name+": volume "+m.Volume, "An empty volume is created at "+m.MountPath+"; its files are not copied. Fix: copy them with `railway ssh` and tar, then upload them in Kild's file browser (the service's Files tab).")
		}
		a.add(s)
		keyOf[rs.Name] = s.key
	}
	// ${{ Postgres.DATABASE_URL }} → ${{ postgres.DATABASE_URL }}
	for _, s := range a.services {
		for k, v := range s.env {
			for name, key := range keyOf {
				v = strings.ReplaceAll(v, "${{ "+name+".", "${{ "+key+".")
			}
			s.env[k] = v
		}
	}
	if sawRailwayVars {
		a.note("RAILWAY_* variables were left out: Kild sets the same ones as KILD_* (KILD_PRIVATE_DOMAIN, KILD_PUBLIC_DOMAIN…), and references to them were renamed")
	}
	return a.finish()
}
