package dr

import (
	"net/url"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/config"
)

// secretName catches secret-looking keys that no registered setting describes
// (a component's own settings, typos), so they are left out too.
var secretName = regexp.MustCompile(`(?i)(password|passwd|secret|token|credential|private_?key|api_?key)`)

// redactConfig removes secret settings from instance.yaml (settings declared
// IsSecret, secret-looking keys, URLs with a password) and returns the new
// YAML and the dotted keys removed. Comments and layout are kept.
func redactConfig(raw []byte) ([]byte, []string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, err
	}
	if len(doc.Content) == 0 {
		return raw, nil, nil
	}
	var removed []string
	var walk func(n *yaml.Node, prefix string)
	walk = func(n *yaml.Node, prefix string) {
		if n.Kind != yaml.MappingNode {
			return
		}
		kept := n.Content[:0]
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			key := k.Value
			if prefix != "" {
				key = prefix + "." + k.Value
			}
			if v.Kind == yaml.MappingNode {
				walk(v, key)
				kept = append(kept, k, v)
				continue
			}
			if isSecretSetting(key, v) {
				removed = append(removed, key)
				continue
			}
			kept = append(kept, k, v)
		}
		n.Content = kept
	}
	walk(doc.Content[0], "")
	if len(removed) == 0 {
		return raw, nil, nil
	}
	if doc.Content[0].HeadComment != "" {
		doc.Content[0].HeadComment += "\n"
	}
	doc.Content[0].HeadComment += "# kild export left out these secret settings; set them again after the import:\n#   " + strings.Join(removed, "\n#   ")
	out, err := yaml.Marshal(&doc)
	return out, removed, err
}

func isSecretSetting(key string, v *yaml.Node) bool {
	if d, ok := config.Lookup(key); ok {
		return d.Secret
	}
	last := key[strings.LastIndexByte(key, '.')+1:]
	if secretName.MatchString(last) {
		return true
	}
	if v.Kind == yaml.ScalarNode && strings.Contains(v.Value, "://") {
		if u, err := url.Parse(v.Value); err == nil && u.User != nil {
			if _, has := u.User.Password(); has {
				return true
			}
		}
	}
	return false
}
