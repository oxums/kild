package vars

import (
	"path"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/domain"
)

// Suggestion is a variable found in the repository that the resource does not set yet.
type Suggestion struct {
	Name   string `json:"name"`
	Value  string `json:"value,omitempty" doc:"The example value; empty when the file only names it."`
	Source string `json:"source" doc:"The file it was found in."`
	Sealed bool   `json:"sealed,omitempty" doc:"The name looks secret: import it as a sealed variable."`
}

// Suggest scans repository files (path → content) for variables: dotenv
// files (.env.example, .env.sample, .env.template, .env.*; never a bare .env,
// which holds real secrets) and the environment sections of Compose files.
// Names the resource already has, and KILD_ names, are left out. The first
// file naming a variable wins, in path order.
func Suggest(r *domain.Resource, files map[string]string) []Suggestion {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	seen := map[string]bool{}
	var out []Suggestion
	add := func(name, val, src string) {
		name = strings.TrimSpace(name)
		if ValidateName(name) != nil || seen[name] {
			return
		}
		if _, has := r.Variables[name]; has {
			return
		}
		seen[name] = true
		out = append(out, Suggestion{Name: name, Value: val, Source: src, Sealed: looksSecret(name)})
	}
	for _, p := range paths {
		base := strings.ToLower(path.Base(p))
		switch {
		case base == ".env":
			continue
		case strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env.example"):
			for name, val := range parseDotenv(files[p]) {
				add(name, val, p)
			}
		case strings.Contains(base, "compose") && (strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml")):
			for name, val := range parseCompose(files[p]) {
				add(name, val, p)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func looksSecret(name string) bool {
	n := strings.ToUpper(name)
	for _, w := range []string{"SECRET", "PASSWORD", "PASSWD", "TOKEN", "API_KEY", "APIKEY", "PRIVATE_KEY", "CREDENTIAL", "_KEY"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// parseDotenv reads KEY=value lines (export prefix, quotes and # comments allowed).
func parseDotenv(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if strings.HasPrefix(v, "#") {
			v = ""
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}

// parseCompose reads services.*.environment, as a map or a list of KEY=value.
func parseCompose(s string) map[string]string {
	var doc struct {
		Services map[string]struct {
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	out := map[string]string{}
	if yaml.Unmarshal([]byte(s), &doc) != nil {
		return out
	}
	for _, svc := range doc.Services {
		env := svc.Environment
		switch env.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(env.Content); i += 2 {
				out[env.Content[i].Value] = env.Content[i+1].Value
			}
		case yaml.SequenceNode:
			for _, n := range env.Content {
				k, v, _ := strings.Cut(n.Value, "=")
				out[k] = v
			}
		}
	}
	return out
}
