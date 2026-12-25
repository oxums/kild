package templates

import "slices"

// Unbuilt is the first image t runs with its defaults that has a build for none of archs, and what it
// has builds for; "" when every image has one. An image that platforms does not list is not known to lack anything.
func (t *Template) Unbuilt(platforms map[string][]string, archs []string) (image string, builds []string) {
	defs := t.Defaults(nil)
	lookup := func(name string) (string, bool) { v, ok := defs[name]; return v, ok }
	for _, s := range t.Services {
		has, known := platforms[s.Image]
		if !known || !Holds(s.When, lookup) || slices.ContainsFunc(has, func(a string) bool { return slices.Contains(archs, a) }) {
			continue
		}
		return s.Image, has
	}
	return "", nil
}
