package main

import (
	"encoding/json"
	"testing"
)

func TestSubset(t *testing.T) {
	in := `{"openapi":"3.1.0","info":{"title":"Kild"},"paths":{
	  "/v1/sandboxes/{id}":{"get":{"tags":["Sandboxes"],"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Sandbox"}}}}}}},
	  "/v1/projects":{"get":{"tags":["Projects"],"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Project"}}}}}}}},
	  "components":{"schemas":{"Sandbox":{"properties":{"meta":{"$ref":"#/components/schemas/Meta"}}},"Meta":{},"Project":{}}}}`
	out, err := subset([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Paths) != 1 || doc.Paths["/v1/sandboxes/{id}"] == nil {
		t.Fatalf("paths: %v", doc.Paths)
	}
	if len(doc.Components.Schemas) != 2 || doc.Components.Schemas["Meta"] == nil {
		t.Fatalf("schemas (Sandbox and the Meta it references, not Project): %v", doc.Components.Schemas)
	}
	if _, err := subset([]byte(`{"paths":{"/x":{"get":{"tags":["Other"]}}}}`)); err == nil {
		t.Fatal("a document without sandbox operations must fail")
	}
}
