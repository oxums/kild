package imports

import (
	"bufio"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Heroku: app.json (the app manifest), Procfile, config vars and add-ons.
//
// Docs used: https://devcenter.heroku.com/articles/app-json-schema,
// https://devcenter.heroku.com/articles/procfile,
// https://devcenter.heroku.com/articles/release-phase,
// https://devcenter.heroku.com/articles/config-vars (heroku config --json).

// HerokuInput is what a user pastes from a Heroku app.
type HerokuInput struct {
	AppJSON    string `json:"appJson,omitempty" maxLength:"1048576" doc:"app.json."`
	Procfile   string `json:"procfile,omitempty" maxLength:"65536"`
	ConfigVars string `json:"configVars,omitempty" maxLength:"1048576" doc:"heroku config --json, or KEY=value lines (heroku config --shell)."`
	Repository string `json:"repository,omitempty" doc:"The app's git repository (https URL or owner/name); empty: app.json's repository."`
	Branch     string `json:"branch,omitempty"`
}

type herokuApp struct {
	Name       string                     `json:"name"`
	Repository string                     `json:"repository"`
	Env        map[string]json.RawMessage `json:"env"`
	Addons     []json.RawMessage          `json:"addons"`
	Formation  map[string]struct {
		Quantity int `json:"quantity"`
	} `json:"formation"`
	Scripts    map[string]string `json:"scripts"`
	Buildpacks []struct {
		URL string `json:"url"`
	} `json:"buildpacks"`
	Stack string `json:"stack"`
}

var procLine = regexp.MustCompile(`^([A-Za-z0-9_-]+):\s*(.+)$`)

// herokuAddon maps an add-on plan to a database image and the variable Heroku sets for it.
var herokuAddon = []struct{ match, image, key, ref, as string }{
	{"heroku-postgresql", "postgres:17", "postgres", "DATABASE_URL", "DATABASE_URL"},
	{"heroku-redis", "redis:7", "redis", "REDIS_URL", "REDIS_URL"},
	{"jawsdb-maria", "mysql:8.4", "mysql", "DATABASE_URL", "JAWSDB_MARIA_URL"},
	{"jawsdb", "mysql:8.4", "mysql", "DATABASE_URL", "JAWSDB_URL"},
	{"cleardb", "mysql:8.4", "mysql", "DATABASE_URL", "CLEARDB_DATABASE_URL"},
	{"mongolab", "mongo:7", "mongo", "MONGO_URL", "MONGODB_URI"},
	{"rediscloud", "redis:7", "redis", "REDIS_URL", "REDISCLOUD_URL"},
	{"heroku-key-value-store", "redis:7", "redis", "REDIS_URL", "REDIS_URL"},
}

// FromHeroku maps a Heroku app to a Kild template.
func FromHeroku(in HerokuInput) (*Result, error) {
	a := &app{res: Result{From: "heroku"}}
	var m herokuApp
	if strings.TrimSpace(in.AppJSON) != "" {
		if err := json.Unmarshal([]byte(in.AppJSON), &m); err != nil {
			return nil, fmt.Errorf("app.json is not valid JSON: %w", err)
		}
	}
	a.res.Project = m.Name
	repo := gitURL(firstOf(in.Repository, m.Repository), in.Branch, "")
	if strings.HasPrefix(repo, "https://github.com/") && strings.Count(strings.TrimPrefix(repo, "https://github.com/"), "/") != 1 {
		repo = "" // app.json's repository may be a website, not a repo
	}

	// Processes: the Procfile, else a single web process the builder detects.
	procs, order := map[string]string{}, []string{}
	sc := bufio.NewScanner(strings.NewReader(in.Procfile))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		mm := procLine.FindStringSubmatch(line)
		if mm == nil {
			return nil, fmt.Errorf("line %q of the Procfile is not `type: command`", line)
		}
		if _, dup := procs[mm[1]]; !dup {
			order = append(order, mm[1])
		}
		procs[mm[1]] = strings.TrimSpace(mm[2])
	}
	release := procs["release"]
	if len(procs) == 0 || (len(procs) == 1 && release != "") {
		procs["web"], order = "", append([]string{"web"}, order...)
		a.note("No Procfile web process: the web service starts with what its builder detects")
	}

	// Variables: app.json's env, then the config vars over them.
	env := map[string]string{}
	keys := make([]string, 0, len(m.Env))
	for k := range m.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		raw := m.Env[k]
		var v struct {
			Value     string `json:"value"`
			Generator string `json:"generator"`
			Required  *bool  `json:"required"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			_ = json.Unmarshal(raw, &v.Value) // "KEY": "value" shorthand
		}
		switch {
		case v.Generator == "secret":
			env[k] = "${{ secret(64) }}"
		case v.Value != "":
			env[k] = v.Value
		case v.Required == nil || *v.Required:
			a.skip("env "+k, "app.json requires it and gives no value. Fix: set "+k+" in the service's Variables tab before deploying (or paste the app's config vars).")
		}
	}
	vars, err := parseConfigVars(in.ConfigVars)
	if err != nil {
		return nil, err
	}
	for k, v := range vars {
		env[k] = v
		for i, u := range a.res.Unmapped {
			if u.Item == "env "+k {
				a.res.Unmapped = append(a.res.Unmapped[:i], a.res.Unmapped[i+1:]...)
				break
			}
		}
	}

	// Add-ons: databases become Kild databases; their URL variables become references.
	added := map[string]bool{}
	for _, raw := range m.Addons {
		var ad struct {
			Plan string `json:"plan"`
			As   string `json:"as"`
		}
		if err := json.Unmarshal(raw, &ad); err != nil {
			_ = json.Unmarshal(raw, &ad.Plan)
		}
		name, _, _ := strings.Cut(ad.Plan, ":")
		found := false
		for _, h := range herokuAddon {
			if !strings.HasPrefix(name, h.match) {
				continue
			}
			found = true
			if !added[h.key] {
				added[h.key] = true
				a.add(&service{key: h.key, image: h.image})
				a.skip("add-on "+ad.Plan+": data", "A new database is created; the add-on's data is not copied. Fix: dump it (heroku pg:backups:capture && heroku pg:backups:download for Postgres) and restore it into Kild's database from its Backups tab.")
			}
			as := h.as
			if ad.As != "" {
				as = strings.ToUpper(ad.As) + "_URL"
			}
			if _, had := env[as]; had {
				a.note("%s now points at Kild's %s instead of the Heroku add-on", as, h.key)
			}
			env[as] = "${{ " + h.key + "." + h.ref + " }}"
			break
		}
		if !found {
			a.skip("add-on "+ad.Plan, "Kild has no built-in equivalent. Fix: add the service it provides from the Add menu's templates, or keep using it from Heroku by setting its variables by hand.")
		}
	}

	for _, typ := range order {
		if typ == "release" {
			continue
		}
		s := &service{key: typ, name: firstOf(m.Name, "app") + "-" + typ, repo: repo, command: procs[typ], env: map[string]string{}, config: map[string]any{}}
		if typ == "web" {
			s.name = firstOf(m.Name, "web")
			s.port = 8080 // Heroku apps listen on $PORT; Kild sets PORT to the domain's port
			if release != "" {
				s.config["preDeployCommand"] = release
			}
		}
		for k, v := range env {
			s.env[k] = v
		}
		if f, ok := m.Formation[typ]; ok {
			s.replicas = f.Quantity
			if f.Quantity == 0 {
				a.note("%s: Heroku ran 0 dynos of it; it is added and starts on deploy, sleep or remove it if it should stay off", typ)
			}
		}
		a.add(s)
	}
	for name, script := range m.Scripts {
		a.skip("script "+name, "Kild runs no one-off scripts at import. Fix: run `"+script+"` once from the service's terminal after the first deploy.")
	}
	if len(m.Buildpacks) > 0 {
		a.note("Buildpacks are not used: Kild's builder (Railpack) detects the language. Add a Dockerfile if the build needs something special")
	}
	if repo == "" {
		a.note("No repository was given; connect one to each service after staging")
	}
	return a.finish()
}

// parseConfigVars reads `heroku config --json` or KEY=value lines.
func parseConfigVars(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	out := map[string]string{}
	if s == "" {
		return out, nil
	}
	if strings.HasPrefix(s, "{") {
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, fmt.Errorf("the config vars are not a JSON object of strings (heroku config --json): %w", err)
		}
		return out, nil
	}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export "))
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "===") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			k, v, ok = strings.Cut(line, ":") // heroku config's table output
		}
		if !ok {
			return nil, fmt.Errorf("config var line %q is not KEY=value", line)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}
