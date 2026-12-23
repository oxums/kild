package component

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// Permission is one thing a package says it does outside its own folder. The
// publisher declares and signs the list (manifest.yaml); Kild shows it before
// an install and holds an update that asks for more. It is not enforced: a
// component runs with the rights of the kild server. The exception is run.mode
// wasm (wasm.go), where a component gets what it declared and nothing else.
type Permission struct {
	Name string `yaml:"name" json:"name" doc:"root, files, programs, network, secrets, devices, listen or internet."`
	// Values narrow it: paths, program names, devices, ports or hosts. Empty: any.
	Values []string `yaml:"values,omitempty" json:"values,omitempty" nullable:"false" doc:"What exactly: paths, programs, devices, ports or hosts. Empty: any."`
	Write  bool     `yaml:"write,omitempty" json:"write,omitempty" doc:"files only: it also changes them."`
	Why    string   `yaml:"why,omitempty" json:"why,omitempty" doc:"The publisher's reason, in its own words."`
}

// PermissionNames lists the known permissions, the riskiest first: the order they are shown in.
var PermissionNames = []string{"root", "files", "programs", "network", "secrets", "devices", "listen", "internet"}

// CheckPermissions refuses a list that Kild could not explain to an admin.
func CheckPermissions(ps []Permission) error {
	for _, p := range ps {
		switch {
		case !slices.Contains(PermissionNames, p.Name):
			return fmt.Errorf("permission %q is not one Kild knows (%s)", p.Name, strings.Join(PermissionNames, ", "))
		case p.Write && p.Name != "files":
			return fmt.Errorf("permission %s cannot have write: only files can", p.Name)
		case len(p.Values) == 0 && slices.Contains([]string{"files", "programs", "devices"}, p.Name):
			return fmt.Errorf("permission %s must say which: list them under values", p.Name)
		case p.Name == "files" || p.Name == "devices":
			for _, v := range p.Values {
				if !strings.HasPrefix(v, "/") || path.Clean(v) != v {
					return fmt.Errorf("permission %s: %q must be a full path without . or .. in it, like /etc/nginx", p.Name, v)
				}
			}
		}
	}
	return nil
}

// MorePermissions is what next asks for beyond have: new names, new values,
// a wider path or host, and writing where it only read. Only the additional
// values are listed. Nil: next asks for nothing more.
func MorePermissions(have, next []Permission) []Permission {
	var more []Permission
	for _, p := range next {
		covers := func(value string) bool {
			return slices.ContainsFunc(have, func(h Permission) bool {
				return h.Name == p.Name && (h.Write || !p.Write) &&
					(len(h.Values) == 0 || value != "" && slices.ContainsFunc(h.Values, func(v string) bool { return permits(p.Name, v, value) }))
			})
		}
		if len(p.Values) == 0 {
			if !covers("") {
				more = append(more, p)
			}
			continue
		}
		add := p
		add.Values = nil
		for _, v := range p.Values {
			if !covers(v) {
				add.Values = append(add.Values, v)
			}
		}
		if len(add.Values) > 0 {
			more = append(more, add)
		}
	}
	return more
}

// permits: a permission for have already allows want.
func permits(name, have, want string) bool {
	if name == "files" || name == "devices" { // a package's own list may hold /etc/nginx/../../root
		have, want = path.Clean(have), path.Clean(want)
	}
	switch {
	case have == want:
		return true
	case name == "files" || name == "devices":
		return strings.HasPrefix(want, "/") && (have == "/" || strings.HasPrefix(want, have+"/"))
	case name == "internet" && strings.HasPrefix(have, "*."):
		return strings.HasSuffix(want, have[1:])
	}
	return false
}
