package nodematch

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// labelRE keeps labels usable in a project file, a command and an environment variable with commas.
var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,38}[a-z0-9])?$`)

// Labels makes a list of labels what is saved: lowercase, sorted, each once. The error says what is wrong and how it is right.
func Labels(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	for _, l := range in {
		if l = strings.ToLower(strings.TrimSpace(l)); l == "" {
			continue
		}
		if !labelRE.MatchString(l) {
			return nil, fmt.Errorf("%q cannot be a label. Use 1 to 40 lowercase letters, digits, dots, dashes and underscores, such as ssd", l)
		}
		out = append(out, l)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// ChangeLabels is have with some added and some taken away, as it is saved.
func ChangeLabels(have, add, remove []string) ([]string, error) {
	all, err := Labels(slices.Concat(have, add))
	if err != nil {
		return nil, err
	}
	off, err := Labels(remove)
	return slices.DeleteFunc(all, func(l string) bool { return slices.Contains(off, l) }), err
}

// ParseLabels reads labels with commas between them.
func ParseLabels(s string) ([]string, error) { return Labels(strings.Split(s, ",")) }
