package tmpl

import (
	"encoding/json"
	"strings"
	"text/template"
)

// funcs every template can use.
var funcs = template.FuncMap{
	// q quotes a string as JSON, which is also a valid YAML string.
	"q": func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	},
	"join":      strings.Join,
	"lower":     strings.ToLower,
	"trim":      strings.TrimSuffix,
	"add":       func(a, b int) int { return a + b },
	"hasPrefix": strings.HasPrefix,
	// wild reports a wildcard host ("*.example.com").
	"wild": func(h string) bool { return strings.HasPrefix(h, "*.") },
}
