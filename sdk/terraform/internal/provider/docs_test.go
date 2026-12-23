package provider

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

// The reference pages: docs/ in the layout the registries read
// (https://developer.hashicorp.com/terraform/registry/providers/docs), and the
// same on one page of Kild's own documentation. HashiCorp's generator needs a
// Terraform program and knows no example per resource; this needs neither.
func TestDocs(t *testing.T) {
	pages, site := docPages(), strings.Builder{}
	site.WriteString(`---
title: Terraform provider
description: Every resource, data source and setting of the Terraform and OpenTofu provider for Kild.
---

This page is generated from the provider. How to install and use it: [Terraform and OpenTofu](/guides/terraform/).
`)
	files := map[string]string{}
	for _, p := range pages {
		files["../../docs/"+p.path+".md"] = fmt.Sprintf("---\npage_title: %q\ndescription: %q\n---\n\n# %s\n\n%s", p.title, p.about, p.title, p.body("## "))
		fmt.Fprintf(&site, "\n## %s\n\n%s", p.heading, p.body("### "))
	}
	files["../../../../site/src/content/docs/reference/terraform.md"] = site.String()
	for f, want := range files {
		if os.Getenv("KILD_UPDATE_TERRAFORM") == "1" {
			_ = os.MkdirAll(filepath.Dir(f), 0o755)
			if err := os.WriteFile(f, []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if b, err := os.ReadFile(f); err != nil || strings.ReplaceAll(string(b), "\r\n", "\n") != want {
			t.Errorf("%s is out of date: just terraform-docs", f)
		}
	}
}

// Every example sets only attributes that exist, and every required one.
func TestSamples(t *testing.T) {
	block := regexp.MustCompile(`(?ms)^resource "kild_(\w+)" "\w+" \{\n(.*?)^\}`)
	line := regexp.MustCompile(`(?m)^  (\w+) += `)
	attrs := map[string]map[string]schema.Attribute{}
	for _, d := range defs() {
		attrs[d.name] = d.attrs
	}
	for _, d := range defs() {
		blocks := block.FindAllStringSubmatch(d.sample, -1)
		if len(blocks) == 0 {
			t.Errorf("%s has no example", d.name)
		}
		for _, b := range blocks {
			set := map[string]bool{"depends_on": true}
			for _, l := range line.FindAllStringSubmatch(b[2], -1) {
				set[l[1]] = true
				if attrs[b[1]][l[1]] == nil && l[1] != "depends_on" {
					t.Errorf("the example of %s sets %s of kild_%s, which does not exist", d.name, l[1], b[1])
				}
			}
			for n, a := range attrs[b[1]] {
				if a.IsRequired() && !set[n] {
					t.Errorf("the example of %s leaves out %s of kild_%s", d.name, n, b[1])
				}
			}
		}
	}
}

type page struct{ path, title, heading, about, sample, imports, args string }

func (p page) body(h string) string {
	out := p.about + "\n\n"
	if p.sample != "" {
		out += "```hcl\n" + p.sample + "\n```\n\n"
	}
	out += p.args
	if p.imports != "" {
		out += "\n" + h + "Import" + p.anchor(h) + "\n\nThe import id is " + p.imports + ".\n"
	}
	return out
}

// anchor keeps the headings of one long page apart.
func (p page) anchor(h string) string {
	if h == "### " {
		return " " + p.title
	}
	return ""
}

func docPages() []page {
	ctx := context.Background()
	var ps provider.SchemaResponse
	New("")().Schema(ctx, provider.SchemaRequest{}, &ps)
	out := []page{{path: "index", title: "kild provider", heading: "Provider settings", about: ps.Schema.MarkdownDescription,
		sample: `terraform {
  required_version = ">= 1.11"
  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com"
  # The token comes from the environment variable KILD_TOKEN.
}`, args: table(ps.Schema.Attributes, "")}}
	for _, d := range defs() {
		out = append(out, page{path: "resources/" + d.name, title: "kild_" + d.name, heading: "kild_" + d.name, about: d.about, sample: d.sample, imports: imports(d.imports), args: table(d.attrs, "")})
	}
	for _, kind := range []string{"project", "environment"} {
		var r datasource.SchemaResponse
		(&lookup{kind: kind}).Schema(ctx, datasource.SchemaRequest{}, &r)
		out = append(out, page{path: "data-sources/" + kind, title: "kild_" + kind, heading: "Data source kild_" + kind, about: r.Schema.MarkdownDescription, sample: lookupSamples[kind], args: table(r.Schema.Attributes, "")})
	}
	var r ephemeral.SchemaResponse
	(&shortToken{}).Schema(ctx, ephemeral.SchemaRequest{}, &r)
	return append(out, page{path: "ephemeral-resources/token", title: "kild_token", heading: "Ephemeral resource kild_token", about: r.Schema.MarkdownDescription, sample: shortTokenSample, args: table(r.Schema.Attributes, "")})
}

func imports(s string) string {
	if strings.Contains(s, " ") && !strings.Contains(s, "/") && !strings.Contains(s, "_") {
		return s
	}
	parts := strings.Split(strings.ReplaceAll(s, " or ", ", "), ", ")
	for i := range parts {
		parts[i] = "`" + parts[i] + "`"
	}
	return strings.Join(parts, " or ")
}

type attribute interface {
	GetMarkdownDescription() string
	IsRequired() bool
	IsOptional() bool
	IsComputed() bool
	IsSensitive() bool
	IsWriteOnly() bool
}

func table[A attribute](attrs map[string]A, prefix string) string {
	var out strings.Builder
	if prefix == "" {
		out.WriteString("| Attribute | | |\n|---|---|---|\n")
	}
	names := slices.SortedFunc(maps.Keys(attrs), func(a, b string) int {
		rank := func(n string) int {
			switch x := attrs[n]; {
			case x.IsRequired():
				return 0
			case x.IsOptional():
				return 1
			}
			return 2
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	for _, n := range names {
		a := attrs[n]
		how := "read only"
		if a.IsRequired() {
			how = "**required**"
		} else if a.IsOptional() {
			how = "optional"
		}
		if a.IsWriteOnly() {
			how += ", never stored"
		} else if a.IsSensitive() {
			how += ", sensitive"
		}
		fmt.Fprintf(&out, "| `%s%s` | %s | %s |\n", prefix, n, how, strings.ReplaceAll(strings.ReplaceAll(a.GetMarkdownDescription(), "|", "\\|"), "\n", " "))
		switch nested := any(a).(type) {
		case schema.SingleNestedAttribute:
			out.WriteString(table(nested.Attributes, prefix+n+"."))
		case schema.ListNestedAttribute:
			out.WriteString(table(nested.NestedObject.Attributes, prefix+n+"[]."))
		}
	}
	return out.String()
}
