package templates

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

// Dokploy templates (Dokploy/templates blueprints/<name>, MIT) are a
// docker-compose.yml plus a template.toml: [variables] built from helpers
// (${domain}, ${password:32}, ${base64:64}, ${uuid}, ${jwt:secret:payload}…),
// [config] env (a table or "K=V" list) that Dokploy writes to .env,
// [[config.domains]] (serviceName, port, host, path) and [[config.mounts]]
// (filePath, content) that the compose file mounts from ../files/<filePath>.
// FromDokploy resolves the variables now and returns a Kild template plus the
// files to import with it: .env for ${VAR} interpolation and each mount.

type dokployFile struct {
	Variables map[string]any `toml:"variables"`
	Config    struct {
		Domains []struct {
			ServiceName string `toml:"serviceName"`
			Port        int    `toml:"port"`
			Host        string `toml:"host"`
			Path        string `toml:"path"`
		} `toml:"domains"`
		Env    any `toml:"env"`
		Mounts []struct {
			FilePath string `toml:"filePath"`
			Content  string `toml:"content"`
		} `toml:"mounts"`
	} `toml:"config"`
}

var dokployRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::([^}]*))?\}`)

// FromDokploy converts a Dokploy blueprint (compose + template.toml).
func FromDokploy(compose, config []byte, id string) ([]byte, map[string]string, []string, error) {
	var f dokployFile
	if err := toml.Unmarshal(config, &f); err != nil {
		return nil, nil, nil, fmt.Errorf("template.toml: %w", err)
	}
	var notes []string
	// A variable used as a domain's host is that service's public domain.
	domainOf := map[string]string{}
	ports := map[string][]int{}
	for _, d := range f.Config.Domains {
		if d.ServiceName == "" {
			continue
		}
		if m := dokployRef.FindStringSubmatch(d.Host); m != nil && m[2] == "" {
			domainOf[m[1]] = "${{ " + d.ServiceName + ".KILD_PUBLIC_DOMAIN }}"
		}
		if d.Port > 0 {
			ports[d.ServiceName] = append(ports[d.ServiceName], d.Port)
		}
		switch {
		case d.Port == 0:
			notes = append(notes, fmt.Sprintf("%s: Dokploy's domain names no port; give it a public domain in Networking › Generate domain", d.ServiceName))
		case d.Path != "" && d.Path != "/":
			notes = append(notes, fmt.Sprintf("%s: Dokploy served it under %s; add that path to the URL where it is used", d.ServiceName, d.Path))
		}
	}

	vals := map[string]string{}
	var resolve func(name string, depth int) string
	resolve = func(name string, depth int) string {
		if v, ok := vals[name]; ok {
			return v
		}
		raw, ok := f.Variables[name]
		if !ok || depth > 10 {
			return ""
		}
		v := fmt.Sprint(raw)
		if m := dokployRef.FindStringSubmatch(v); m != nil && m[0] == v && m[1] == "domain" && m[2] == "" {
			if d, ok := domainOf[name]; ok {
				vals[name] = d
				return d
			}
			notes = append(notes, fmt.Sprintf("variable %s is a generated domain no service uses; it is left empty", name))
			vals[name] = ""
			return ""
		}
		v = expandDokploy(v, func(n string) (string, bool) {
			if _, ok := f.Variables[n]; ok {
				return resolve(n, depth+1), true
			}
			return "", false
		}, &notes)
		vals[name] = v
		return v
	}
	names := make([]string, 0, len(f.Variables))
	for n := range f.Variables {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		resolve(n, 0)
	}
	sub := func(s string) string {
		return expandDokploy(s, func(n string) (string, bool) {
			v, ok := vals[n]
			return v, ok
		}, &notes)
	}

	files := map[string]string{}
	var env strings.Builder
	switch e := f.Config.Env.(type) {
	case map[string]any:
		keys := make([]string, 0, len(e))
		for k := range e {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&env, "%s=%s\n", k, dotenvQuote(sub(fmt.Sprint(e[k]))))
		}
	case []any:
		for _, line := range e {
			k, v, _ := strings.Cut(fmt.Sprint(line), "=")
			fmt.Fprintf(&env, "%s=%s\n", strings.TrimSpace(k), dotenvQuote(sub(v)))
		}
	}
	if env.Len() > 0 {
		files[".env"] = env.String()
	}
	for _, m := range f.Config.Mounts {
		files[strings.TrimPrefix(m.FilePath, "/")] = sub(m.Content)
	}

	src, err := withPorts(compose, ports)
	if err != nil {
		return nil, nil, nil, err
	}
	if !bytes.Contains(src, []byte("\nx-kild:")) && !bytes.HasPrefix(src, []byte("x-kild:")) {
		ext, _ := yaml.Marshal(map[string]any{"x-kild": map[string]any{"version": FormatVersion, "id": id, "title": titleOf(id), "category": "starter"}})
		src = append(append(bytes.TrimRight(src, "\n"), '\n'), ext...)
	}
	return src, files, notes, nil
}

// dotenvQuote single-quotes a value for .env when it needs it (single quotes
// are literal in Compose's .env, so ${{ … }} and $ survive).
func dotenvQuote(v string) string {
	if v == "" || strings.ContainsAny(v, " #\"'$\\\n") {
		if !strings.ContainsAny(v, "'\n") {
			return "'" + v + "'"
		}
		return strconv.Quote(v)
	}
	return v
}

// expandDokploy replaces ${helper[:arg]} and ${variable} in s.
func expandDokploy(s string, lookup func(string) (string, bool), notes *[]string) string {
	return dokployRef.ReplaceAllStringFunc(s, func(m string) string {
		p := dokployRef.FindStringSubmatch(m)
		name, arg := p[1], p[2]
		if v, ok := lookup(name); ok && arg == "" {
			return v
		}
		n, _ := strconv.Atoi(arg)
		switch name {
		case "password":
			return randomString(cmpOr(n, 32), alnum)
		case "base64":
			b := make([]byte, cmpOr(n, 32)) // the argument counts bytes before encoding
			_, _ = rand.Read(b)
			return base64.StdEncoding.EncodeToString(b)
		case "hash":
			b := make([]byte, (cmpOr(n, 8)+1)/2)
			_, _ = rand.Read(b)
			return hex.EncodeToString(b)[:cmpOr(n, 8)]
		case "uuid":
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
			return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
		case "randomPort":
			k, _ := rand.Int(rand.Reader, big.NewInt(65535-10000))
			return strconv.Itoa(int(k.Int64()) + 10000)
		case "username":
			return randomString(8, "abcdefghijklmnopqrstuvwxyz")
		case "email":
			*notes = append(*notes, "a generated email address is admin@example.com; change it to yours")
			return "admin@example.com"
		case "timestamp", "timestampms", "timestamps":
			t := time.Now()
			if at, err := time.Parse(time.RFC3339, arg); err == nil {
				t = at
			}
			if name == "timestamps" {
				return strconv.FormatInt(t.Unix(), 10)
			}
			return strconv.FormatInt(t.UnixMilli(), 10)
		case "jwt":
			if n > 0 || arg == "" {
				return randomHex(cmpOr(n, 32)) // legacy ${jwt:length}: a random secret
			}
			secretVar, payloadVar, _ := strings.Cut(arg, ":")
			secret, _ := lookup(secretVar)
			payload := `{}`
			if payloadVar != "" {
				payload, _ = lookup(payloadVar)
			}
			return signHS256(secret, payload)
		case "domain":
			return ""
		}
		return m // not ours: leave it for Compose interpolation
	})
}

func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:n]
}

// signHS256 is a JWT over payload (a JSON object; iat added when missing).
func signHS256(secret, payload string) string {
	claims := map[string]any{}
	_ = json.Unmarshal([]byte(payload), &claims)
	if _, ok := claims["iat"]; !ok {
		claims["iat"] = time.Now().Unix()
	}
	body, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding
	unsigned := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(unsigned))
	return unsigned + "." + enc.EncodeToString(mac.Sum(nil))
}

// withPorts adds each domain's port to its service's ports: and x-kild.domains.
func withPorts(compose []byte, ports map[string][]int) ([]byte, error) {
	if len(ports) == 0 {
		return compose, nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(compose, &doc); err != nil {
		return nil, yamlErr(err)
	}
	if len(doc.Content) == 0 {
		return compose, nil
	}
	services := mapGet(doc.Content[0], "services")
	if services == nil {
		return nil, fmt.Errorf("docker-compose.yml has no services: mapping")
	}
	for name, ps := range ports {
		svc := mapGet(services, name)
		if svc == nil || svc.Kind != yaml.MappingNode {
			continue
		}
		for _, p := range ps {
			addPort(svc, p)
			addDomain(svc, p) // a generated domain on that port, created when it is added
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc.Content[0]); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
