// Command gen writes sdk/clients/openapi.json: the part of Kild's OpenAPI
// document (gen/openapi/kild.json, from `kild openapi`) the sandbox clients
// cover. It keeps the operations tagged Sandboxes, plus the Files operations
// (they take a sandbox id as {id}), and every schema they reach. The
// TypeScript and Python clients are generated from it (`just gen-sdk`).
//
//	go run ./sdk/clients/gen [-in gen/openapi/kild.json] [-out sdk/clients/openapi.json]
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

// tags are the operations the clients carry.
var tags = []string{"Sandboxes", "Files"}

func main() {
	in := flag.String("in", "gen/openapi/kild.json", "the server's OpenAPI document (go run ./cmd/kild openapi)")
	out := flag.String("out", "sdk/clients/openapi.json", "where to write the sandbox subset")
	flag.Parse()
	raw, err := os.ReadFile(*in)
	if err != nil {
		fail("reading %s: %v. Run `go run ./cmd/kild openapi -o %s` (or `just gen`) first", *in, err, *in)
	}
	doc, err := subset(raw)
	if err != nil {
		fail("%s: %v", *in, err)
	}
	if err := os.WriteFile(*out, doc, 0o644); err != nil { //nolint:gosec // a generated, public document
		fail("writing %s: %v", *out, err)
	}
	fmt.Printf("wrote %s\n", *out)
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "gen: "+f+"\n", a...)
	os.Exit(1)
}

// subset keeps the tagged operations and the schemas they reference.
func subset(raw []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	paths, _ := doc["paths"].(map[string]any)
	if paths == nil {
		return nil, fmt.Errorf("no paths")
	}
	kept := map[string]any{}
	for p, item := range paths {
		ops, _ := item.(map[string]any)
		keep := map[string]any{}
		for method, op := range ops {
			o, _ := op.(map[string]any)
			if o == nil {
				continue
			}
			ts, _ := o["tags"].([]any)
			if slices.ContainsFunc(ts, func(t any) bool { s, _ := t.(string); return slices.Contains(tags, s) }) {
				keep[method] = o
			}
		}
		if len(keep) > 0 {
			kept[p] = keep
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("no operations tagged %s: is the document from a kild with the sandbox API (P3)?", strings.Join(tags, " or "))
	}
	comps, _ := doc["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	need := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["$ref"].(string); ok {
				if name, ok := strings.CutPrefix(ref, "#/components/schemas/"); ok && !need[name] {
					need[name] = true
					walk(schemas[name])
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(kept)
	keptSchemas := map[string]any{}
	for name := range need {
		if s, ok := schemas[name]; ok {
			keptSchemas[name] = s
		}
	}
	info, _ := doc["info"].(map[string]any)
	if info == nil {
		info = map[string]any{}
	}
	info["title"] = "Kild Sandboxes API"
	info["description"] = "Sandboxes on Kild (D90): create, run commands, files, pause and resume, snapshots, timeouts. " +
		"Authenticate with `Authorization: Bearer kild_pat_…` (a token from Settings → Tokens). Generated from Kild's OpenAPI document; do not edit."
	sub := map[string]any{"openapi": doc["openapi"], "info": info, "paths": kept, "components": map[string]any{"schemas": keptSchemas}}
	if sec, ok := comps["securitySchemes"]; ok {
		sub["components"].(map[string]any)["securitySchemes"] = sec
	}
	for _, k := range []string{"servers", "security"} {
		if v, ok := doc[k]; ok {
			sub[k] = v
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(sub); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
