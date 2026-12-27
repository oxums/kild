package imports

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// CapRover: a captain-definition file (one app), or a one-click app (v4 YAML:
// Compose-like services plus caproverOneClickApp.variables).
//
// Docs used: https://caprover.com/docs/captain-definition-file.html,
// https://caprover.com/docs/one-click-apps.html,
// https://github.com/caprover/one-click-apps (README: $$cap_appname,
// $$cap_gen_random_hex(n), srv-captain--<name> hosts, caproverExtra).

// CapRoverInput is a captain-definition or a one-click app.
type CapRoverInput struct {
	Definition string            `json:"definition" maxLength:"1048576" doc:"captain-definition (JSON) or a one-click app (YAML)."`
	AppName    string            `json:"appName,omitempty" doc:"The app's name ($$cap_appname); default app."`
	Values     map[string]string `json:"values,omitempty" doc:"One-click variables by id ($$cap_db_pass or cap_db_pass); missing ones take their defaults."`
	Repository string            `json:"repository,omitempty" doc:"captain-definition: the app's git repository (https URL or owner/name)."`
	Branch     string            `json:"branch,omitempty"`
}

var (
	capVar    = regexp.MustCompile(`\$\$cap_[A-Za-z0-9_]+(\([0-9]+\))?`)
	capHost   = regexp.MustCompile(`srv-captain--([A-Za-z0-9_.-]+)`)
	capRandom = regexp.MustCompile(`^\$\$cap_gen_random_hex\(([0-9]+)\)$`)
)

// FromCapRover maps a CapRover app to a Kild template.
func FromCapRover(in CapRoverInput) (*Result, error) {
	src := strings.TrimSpace(in.Definition)
	if strings.HasPrefix(src, "{") {
		return fromCaptainDefinition(in)
	}
	return fromOneClick(in)
}

func fromCaptainDefinition(in CapRoverInput) (*Result, error) {
	var d struct {
		SchemaVersion   int      `json:"schemaVersion"`
		ImageName       string   `json:"imageName"`
		DockerfilePath  string   `json:"dockerfilePath"`
		DockerfileLines []string `json:"dockerfileLines"`
		TemplateID      string   `json:"templateId"`
	}
	if err := json.Unmarshal([]byte(in.Definition), &d); err != nil {
		return nil, fmt.Errorf("captain-definition is not valid JSON: %w", err)
	}
	if d.SchemaVersion != 2 {
		return nil, fmt.Errorf("captain-definition schemaVersion %d is not supported; CapRover's current format is 2 (caprover.com/docs/captain-definition-file.html)", d.SchemaVersion)
	}
	a := &app{res: Result{From: "caprover", Project: in.AppName}}
	name := firstOf(in.AppName, "app")
	s := &service{key: name, name: name, port: 80} // CapRover's default container HTTP port
	switch {
	case d.ImageName != "":
		s.image = d.ImageName
	case len(d.DockerfileLines) > 0:
		s.inline = strings.Join(d.DockerfileLines, "\n") + "\n"
		if in.Repository != "" {
			a.note("dockerfileLines build with an empty context; COPY needs the repository, so move them into a Dockerfile in it")
		}
	default:
		s.repo = gitURL(in.Repository, in.Branch, "")
		s.dockerfile = strings.TrimPrefix(d.DockerfilePath, "./")
	}
	if d.TemplateID != "" {
		a.skip("templateId "+d.TemplateID, "CapRover's deprecated build templates are not supported. Fix: add a Dockerfile to the repository, or let Kild's builder detect the language.")
	}
	a.note("%s: CapRover routes to container port 80 by default; Kild does the same. Change it in Settings › Networking if the app listens elsewhere", name)
	a.add(s)
	return a.finish()
}

func fromOneClick(in CapRoverInput) (*Result, error) {
	var f struct {
		CaptainVersion any                  `yaml:"captainVersion"`
		Services       map[string]yaml.Node `yaml:"services"`
		App            struct {
			Variables []struct {
				ID           string `yaml:"id"`
				Label        string `yaml:"label"`
				DefaultValue string `yaml:"defaultValue"`
			} `yaml:"variables"`
			Instructions struct {
				End string `yaml:"end"`
			} `yaml:"instructions"`
		} `yaml:"caproverOneClickApp"`
	}
	if err := yaml.Unmarshal([]byte(in.Definition), &f); err != nil {
		return nil, fmt.Errorf("the one-click app is not valid YAML: %w", err)
	}
	if v := fmt.Sprint(f.CaptainVersion); v != "4" {
		return nil, fmt.Errorf("captainVersion %s is not supported; give a captain-definition (JSON) or a v4 one-click app (YAML)", v)
	}
	a := &app{res: Result{From: "caprover", Project: in.AppName}}
	appName := slug(firstOf(in.AppName, "app"))
	values := map[string]string{"$$cap_appname": appName}
	for _, v := range f.App.Variables {
		val, given := in.Values[v.ID]
		if !given {
			val, given = in.Values[strings.TrimPrefix(v.ID, "$$")]
		}
		if !given {
			val = v.DefaultValue
		}
		if m := capRandom.FindStringSubmatch(val); m != nil {
			// Made now, so every service that uses the variable gets the same value.
			n, _ := strconv.Atoi(m[1])
			b := make([]byte, (min(max(n, 1), 256)+1)/2)
			_, _ = rand.Read(b)
			val = hex.EncodeToString(b)[:min(max(n, 1), 256)]
		}
		if val == "" {
			a.skip("variable "+v.ID, fmt.Sprintf("%s has no default. Fix: pass it in values, or set the variable that uses it after staging.", firstOf(v.Label, v.ID)))
		}
		values[v.ID] = val
	}
	expand := func(s string) string {
		return capVar.ReplaceAllStringFunc(s, func(m string) string {
			if rm := capRandom.FindStringSubmatch(m); rm != nil {
				return "${{ secret(" + rm[1] + ") }}"
			}
			if v, ok := values[m]; ok {
				return v
			}
			if m == "$$cap_root_domain" {
				return "${{ KILD_PUBLIC_DOMAIN }}"
			}
			return m
		})
	}
	// mention is expand for the report, which never has a variable's value: many are passwords.
	mention := func(s string) string {
		return expand(capVar.ReplaceAllStringFunc(s, func(m string) string {
			if _, ok := values[m]; ok && m != "$$cap_appname" {
				return "<value of " + strings.TrimPrefix(m, "$$") + ">"
			}
			return m
		}))
	}

	keys := make([]string, 0, len(f.Services))
	for k := range f.Services {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	keyOf := map[string]string{} // CapRover app name (expanded) → service key
	type parsed struct {
		s   *service
		raw map[string]any
	}
	var all []parsed
	for _, k := range keys {
		node := f.Services[k]
		var raw map[string]any
		if err := node.Decode(&raw); err != nil {
			return nil, fmt.Errorf("service %s: %w", k, err)
		}
		name := expand(k)
		s := &service{key: name, name: name, env: map[string]string{}}
		if img, _ := raw["image"].(string); img != "" {
			s.image = expand(img)
		}
		a.add(s)
		keyOf[name] = s.key
		all = append(all, parsed{s, raw})
	}
	vols := map[string]bool{}
	for _, p := range all {
		s, raw := p.s, p.raw
		switch env := raw["environment"].(type) {
		case map[string]any:
			for k, v := range env {
				s.env[k] = expand(fmt.Sprint(v))
			}
		case []any:
			for _, e := range env {
				k, v, _ := strings.Cut(fmt.Sprint(e), "=")
				s.env[k] = expand(v)
			}
		}
		for k, v := range s.env {
			// srv-captain--<app> is CapRover's private host for <app>.
			s.env[k] = capHost.ReplaceAllStringFunc(v, func(m string) string {
				if key, ok := keyOf[capHost.FindStringSubmatch(m)[1]]; ok {
					return "${{ " + key + ".KILD_PRIVATE_DOMAIN }}"
				}
				return m
			})
		}
		if vs, ok := raw["volumes"].([]any); ok {
			for _, v := range vs {
				src, dst, found := strings.Cut(expand(fmt.Sprint(v)), ":")
				if !found {
					continue
				}
				if strings.HasPrefix(src, "/") {
					src, dst, _ := strings.Cut(mention(fmt.Sprint(v)), ":")
					a.skip(s.name+": host path "+src, "Kild does not mount host paths. Fix: add a volume at "+dst+" in Settings › Volumes and copy the files into it.")
					continue
				}
				name := slug(src)
				if !vols[name] {
					vols[name] = true
					a.volumes = append(a.volumes, name)
				}
				s.mounts = append(s.mounts, name+":"+dst)
			}
		}
		extra, _ := raw["caproverExtra"].(map[string]any)
		if lines, ok := extra["dockerfileLines"].([]any); ok && s.image == "" {
			var b strings.Builder
			for _, l := range lines {
				b.WriteString(expand(fmt.Sprint(l)) + "\n")
			}
			s.inline = b.String()
		}
		if no, _ := extra["notExposeAsWebApp"].(string); no != "true" {
			if b, _ := extra["notExposeAsWebApp"].(bool); !b {
				s.port = 80
				if p, err := strconv.Atoi(fmt.Sprint(extra["containerHttpPort"])); err == nil && p > 0 {
					s.port = p
				}
			}
		}
		if databaseImage(s.image) != "" && s.port == 80 {
			s.port = 0 // a database is not a web app, whatever caproverExtra says
		}
		if c, ok := raw["command"]; ok {
			s.command = expand(commandString(c))
		}
		for _, k := range []string{"ports", "hostname", "networks", "cap_add", "labels"} {
			if _, ok := raw[k]; ok {
				a.skip(s.name+": "+k, "Not carried over: Kild assigns networking itself (private domains, public domains, TCP proxies). Fix: add a TCP proxy in Settings › Networking if a port must be public.")
			}
		}
	}
	if end := strings.TrimSpace(f.App.Instructions.End); end != "" {
		a.note("CapRover's after-install instructions: %s", truncate(mention(end), 500))
	}
	return a.finish()
}

func commandString(c any) string {
	if l, ok := c.([]any); ok {
		parts := make([]string, len(l))
		for i, p := range l {
			parts[i] = fmt.Sprint(p)
			if strings.ContainsAny(parts[i], " \t\"'") {
				parts[i] = strconv.Quote(parts[i])
			}
		}
		return strings.Join(parts, " ")
	}
	return fmt.Sprint(c)
}
