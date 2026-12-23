package component

import (
	"fmt"
	"strconv"
	"strings"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// negotiate picks, for the component contract and the component's kind
// contract, the highest version both the host (Supported) and the component list.
// No shared version is a permanent error: restarting will not fix it.
func negotiate(info *componentv1.GetInfoResponse) ([]Contract, error) {
	theirs := map[string][]string{}
	for _, c := range info.Contracts {
		theirs[c.Name] = c.Versions
	}
	var out []Contract
	for _, name := range []string{"component", info.Kind} {
		ours, known := Supported[name]
		if !known {
			return nil, permanent(fmt.Errorf("unknown component kind %q: this Kild runs %s. Correct kind in the component's info, or update Kild", name, strings.Join(knownKinds(), ", ")))
		}
		best := ""
		for _, v := range theirs[name] {
			if contains(ours, v) && (best == "" || less(best, v)) {
				best = v
			}
		}
		if best == "" {
			return nil, permanent(fmt.Errorf("no shared %s contract version: host speaks %s, component speaks %s. Update the older of the two; if the component is yours, correct contracts in its info",
				name, list(ours), list(theirs[name])))
		}
		out = append(out, Contract{Name: name, Version: best})
	}
	return out, nil
}

func contains(vs []string, v string) bool {
	for _, x := range vs {
		if x == v {
			return true
		}
	}
	return false
}

// less compares "major.minor" versions numerically.
func less(a, b string) bool {
	am, an := parseVersion(a)
	bm, bn := parseVersion(b)
	return am < bm || am == bm && an < bn
}

func parseVersion(v string) (int, int) {
	major, minor, _ := strings.Cut(v, ".")
	m, _ := strconv.Atoi(major)
	n, _ := strconv.Atoi(minor)
	return m, n
}

func list(vs []string) string {
	if len(vs) == 0 {
		return "none"
	}
	return strings.Join(vs, ", ")
}
