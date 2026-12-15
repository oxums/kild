package templates

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Coolify one-click service templates (coollabsio/coolify templates/compose,
// Apache-2.0) are Compose files with header comments (# documentation:,
// # slogan:, # tags:, # port: …) and "magic" variables Coolify fills at deploy
// time (docs: coolify.io/docs/applications/builds/docker-compose, "Generated
// stack values"). FromCoolify turns one into a Kild template:
//
//   - each SERVICE_<TYPE>_<ID> credential becomes an input whose default is
//     generated now, so every service that uses it gets the same value;
//   - SERVICE_URL_<ID>[_<PORT>] / SERVICE_FQDN_<ID>[_<PORT>] become references to
//     the service's public domain, and a declared port becomes a port;
//   - inline bind-mount content: becomes a file mount (render.go);
//   - header comments become the template's title, description, docs and tags.

var (
	coolifyMagic = regexp.MustCompile(`\$\{?(SERVICE_[A-Z0-9_]+)`)
	coolifyType  = regexp.MustCompile(`^SERVICE_(URL|FQDN|USER|LOWERCASEUSER|PASSWORDWITHSYMBOLS|PASSWORD|REALBASE64|BASE64|HEX)(?:_(32|64|128))?_([A-Z0-9_]+)$`)
)

// IsCoolify reports a Coolify template: magic variables or its header keys.
func IsCoolify(src []byte) bool {
	if coolifyMagic.Match(src) {
		return true
	}
	h := coolifyHeader(src)
	return h["slogan"] != "" && h["documentation"] != ""
}

// coolifyHeader reads the leading "# key: value" comment lines.
func coolifyHeader(src []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(src))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			break
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "#")), ":"); ok && !strings.Contains(k, " ") {
			out[strings.ToLower(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// FromCoolify converts a Coolify template to Kild's format (docs/templates.md).
func FromCoolify(src []byte, id string) ([]byte, []string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, nil, yamlErr(err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("the file is not a Compose file (it needs a services: mapping)")
	}
	root := doc.Content[0]
	services := mapGet(root, "services")
	if services == nil || services.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("the file has no services: mapping")
	}
	var notes []string
	keyOf := map[string]string{} // normalized ID (UMAMI, MY_APP) → service key
	for i := 0; i+1 < len(services.Content); i += 2 {
		key, svc := services.Content[i].Value, services.Content[i+1]
		keyOf[coolifyID(key)] = key
		if svc.Kind != yaml.MappingNode {
			continue
		}
		if mapDelete(svc, "exclude_from_hc") {
			notes = append(notes, key+": exclude_from_hc dropped (Kild judges each service's health on its own)")
		}
		env := mapGet(svc, "environment")
		if env == nil {
			continue
		}
		// SERVICE_URL_<ID>_<PORT> as its own entry declares a domain on that port: keep the port.
		var keep []*yaml.Node
		step := 1
		if env.Kind == yaml.MappingNode {
			step = 2
		}
		for j := 0; j < len(env.Content); j += step {
			name, val := env.Content[j].Value, ""
			if step == 2 {
				val = env.Content[j+1].Value
			} else {
				name, val, _ = strings.Cut(name, "=")
			}
			m := coolifyType.FindStringSubmatch(strings.TrimSpace(name))
			if m == nil || (m[1] != "URL" && m[1] != "FQDN") || (val != "" && !strings.HasPrefix(val, "/")) {
				keep = append(keep, env.Content[j:j+step]...)
				continue
			}
			if _, port := splitPort(m[3]); port > 0 {
				addPort(svc, port)
				addDomain(svc, port)
			}
			if val != "" && val != "/" {
				notes = append(notes, fmt.Sprintf("%s: Coolify served it under the path %s; add that path to the URL where it is used", key, val))
			}
		}
		env.Content = keep
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(root); err != nil {
		return nil, nil, err
	}
	body := out.Bytes()

	// Every magic variable still referenced becomes an input.
	names := map[string]bool{}
	for _, m := range coolifyMagic.FindAllSubmatch(body, -1) {
		names[string(m[1])] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	var inputs []map[string]any
	domainNote := map[string]bool{}
	reencode := false
	for _, n := range sorted {
		m := coolifyType.FindStringSubmatch(n)
		if m == nil {
			notes = append(notes, fmt.Sprintf("%s is a Coolify variable Kild doesn't know; set it as an input value or edit the variable after staging", n))
			inputs = append(inputs, map[string]any{"name": n, "title": n})
			continue
		}
		typ, size, ref := m[1], m[2], m[3]
		in := map[string]any{"name": n}
		switch typ {
		case "URL", "FQDN":
			idPart, _ := splitPort(ref)
			svc := keyOf[idPart]
			if svc == "" {
				in["title"], in["default"] = "Public address ("+idPart+")", ""
				notes = append(notes, fmt.Sprintf("%s names no service of this file; give it a value", n))
				break
			}
			v := "${{ " + svc + ".KILD_PUBLIC_DOMAIN }}"
			if typ == "URL" {
				v = "https://" + v
			}
			in["title"], in["default"] = "Public address of "+svc, v
			if _, port := splitPort(ref); port > 0 {
				addDomain(mapGet(services, svc), port) // the service gets a generated domain on that port
				addPort(mapGet(services, svc), port)
				reencode = true
			} else if n := mapGet(services, svc); hasDomain(n) {
				// declared with a port elsewhere in the file
			} else if !domainNote[svc] {
				domainNote[svc] = true
				notes = append(notes, fmt.Sprintf("%s: give it a public domain (Networking › Generate domain) so its URL variables resolve", svc))
			}
		default:
			in["title"], in["default"] = "Generated "+strings.ToLower(typ)+" ("+ref+")", coolifyValue(typ, size)
		}
		inputs = append(inputs, in)
	}

	if reencode { // a fresh encoder: a second Encode would start a new "---" document
		out.Reset()
		enc = yaml.NewEncoder(&out)
		enc.SetIndent(2)
		if err := enc.Encode(root); err != nil {
			return nil, nil, err
		}
		body = out.Bytes()
	}

	h := coolifyHeader(src)
	meta := map[string]any{"version": FormatVersion, "id": id, "title": firstOf(h["title"], titleOf(id)), "category": "starter"}
	if h["slogan"] != "" {
		meta["description"] = h["slogan"]
	}
	if h["documentation"] != "" {
		meta["docs"] = strings.TrimSuffix(h["documentation"], "?utm_source=coolify.io")
	}
	if h["tags"] != "" {
		var tags []string
		for _, t := range strings.Split(h["tags"], ",") {
			if t = strings.TrimSpace(t); t != "" {
				tags = append(tags, t)
			}
		}
		meta["tags"] = tags
	}
	if len(inputs) > 0 {
		meta["inputs"] = inputs
	}
	ext, err := yaml.Marshal(map[string]any{"x-kild": meta})
	if err != nil {
		return nil, nil, err
	}
	return append(append(body, '\n'), ext...), notes, nil
}

// coolifyID is a service key as Coolify writes it in magic names.
func coolifyID(key string) string {
	return strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(key))
}

// splitPort splits a trailing _<port> off a magic name's ID.
func splitPort(id string) (string, int) {
	if i := strings.LastIndex(id, "_"); i > 0 {
		if p, err := strconv.Atoi(id[i+1:]); err == nil && p > 0 && p < 65536 {
			return id[:i], p
		}
	}
	return id, 0
}

// coolifyValue generates what Coolify would for a credential type.
func coolifyValue(typ, size string) string {
	n, _ := strconv.Atoi(size)
	switch typ {
	case "USER":
		return randomString(16, alnum)
	case "LOWERCASEUSER":
		return randomString(16, "abcdefghijklmnopqrstuvwxyz0123456789")
	case "PASSWORD", "BASE64":
		return randomString(cmpOr(n, 32), alnum)
	case "PASSWORDWITHSYMBOLS":
		return randomString(cmpOr(n, 32), alnum+"!#%&*+-.=?@^_~")
	case "REALBASE64":
		b := make([]byte, cmpOr(n, 32))
		_, _ = rand.Read(b)
		return base64.StdEncoding.EncodeToString(b)
	case "HEX":
		b := make([]byte, (cmpOr(n, 32)+1)/2)
		_, _ = rand.Read(b)
		return hex.EncodeToString(b)[:cmpOr(n, 32)]
	}
	return randomString(32, alnum)
}

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func randomString(n int, charset string) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(charset)))
	for i := range b {
		k, _ := rand.Int(rand.Reader, max)
		b[i] = charset[k.Int64()]
	}
	return string(b)
}

func cmpOr(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

func titleOf(id string) string {
	words := strings.FieldsFunc(id, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mapDelete(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = slices.Delete(m.Content, i, i+2)
			return true
		}
	}
	return false
}

// addPort adds a container port to a service's ports: unless it is listed.
// addDomain gives svc a generated public domain on port (x-kild.domains),
// once per port.
func addDomain(svc *yaml.Node, port int) {
	if svc == nil || svc.Kind != yaml.MappingNode {
		return
	}
	ext := mapGet(svc, "x-kild")
	if ext == nil {
		ext = &yaml.Node{Kind: yaml.MappingNode}
		svc.Content = append(svc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "x-kild"}, ext)
	}
	list := mapGet(ext, "domains")
	if list == nil {
		list = &yaml.Node{Kind: yaml.SequenceNode}
		ext.Content = append(ext.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "domains"}, list)
	}
	p := strconv.Itoa(port)
	for _, d := range list.Content {
		if pn := mapGet(d, "port"); pn != nil && pn.Value == p {
			return
		}
	}
	list.Content = append(list.Content, &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "port"}, {Kind: yaml.ScalarNode, Tag: "!!int", Value: p},
	}})
}

// hasDomain reports whether svc already declares a public domain.
func hasDomain(svc *yaml.Node) bool {
	d := mapGet(mapGet(svc, "x-kild"), "domains")
	return d != nil && len(d.Content) > 0
}

func addPort(svc *yaml.Node, port int) {
	ports := mapGet(svc, "ports")
	if ports == nil {
		ports = &yaml.Node{Kind: yaml.SequenceNode}
		svc.Content = append(svc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "ports"}, ports)
	}
	p := strconv.Itoa(port)
	for _, c := range ports.Content {
		if c.Value == p || strings.HasSuffix(c.Value, ":"+p) {
			return
		}
	}
	ports.Content = append(ports.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: p, Style: yaml.DoubleQuotedStyle})
}
