package source

import (
	"encoding/json"
	"runtime"
)

// Config is the instance config, by the keys of settings.
type Config map[string]any

// setting is one entry of the instance config; the schema and the defaults come from here.
type setting struct {
	key         string
	def         any // string or int
	min, max    int
	title, desc string
	group       string
	advanced    bool
}

func image(key, def, title, desc, group string) setting {
	return setting{key: key, def: def, title: title, desc: desc, group: group}
}

// start is a language's start limit; the engine reads it from the image's label (core/deploy, plannedStart).
func start(preset, label string, seconds int) setting {
	return setting{key: preset + "StartSeconds", def: seconds, min: 1, max: 3600, title: "Start limit", group: label,
		desc: "How long a new or waking " + label + " function may take, in seconds, until it listens on its port. A function's own healthcheckTimeout (Settings → Deploy) wins."}
}

func memory(preset, label, does string) setting {
	return setting{key: preset + "BuildMemoryMB", def: 2048, min: 256, max: 1 << 20, title: "Build memory", group: label,
		desc: "Memory in MB the " + label + " compiler may use. " + does}
}

// rustImages are what Rust functions are built and run in. On riscv64 it is not Alpine: Rust 1.97 has no such build, and
// what a newer one compiles needs libgcc, which alpine does not have (that target links musl dynamically:
// https://doc.rust-lang.org/rustc/platform-support/riscv64gc-unknown-linux-musl.html).
func rustImages(arch string) (build, run string) {
	if arch == "riscv64" {
		return "rust:1.97-slim-trixie", "gcr.io/distroless/cc-debian13"
	}
	return "rust:1.97-alpine", "alpine:3.24"
}

var rustImage, rustRuntimeImage = rustImages(runtime.GOARCH)

var settings = []setting{
	image("nodeImage", "node:24-alpine", "Node image", "Base image of Node functions. Node 24 runs .ts files directly (type stripping).", "Node"),
	start("node", "Node", 300),
	image("bunImage", "oven/bun:1-alpine", "Bun image", "Base image of Bun functions.", "Bun"),
	start("bun", "Bun", 300),
	image("pythonImage", "python:3.13-slim", "Python image", "Base image of Python functions.", "Python"),
	start("python", "Python", 300),
	image("goImage", "golang:1.27-alpine", "Go build image", "Compiles Go functions, to a static binary (no cgo).", "Go"),
	image("goRuntimeImage", "alpine:3.24", "Go runtime image", "What a compiled Go function runs in.", "Go"),
	memory("go", "Go", "Go keeps to it as far as it can and compiles one package at a time for each 512 MB."),
	start("go", "Go", 300),
	image("rustImage", rustImage, "Rust build image", "Compiles Rust functions. Its C library must be the runtime image's (musl for Alpine).", "Rust"),
	image("rustRuntimeImage", rustRuntimeImage, "Rust runtime image", "What a compiled Rust function runs in.", "Rust"),
	memory("rust", "Rust", "One crate is compiled at a time for each 1024 MB."),
	start("rust", "Rust", 300),
	image("phpImage", "php:8.5-apache", "PHP image", "Runs PHP functions: an official php image with Apache. Use your own, built on it, to add PHP extensions.", "PHP"),
	image("composerImage", "composer:2.10", "Composer image", "Installs the packages of composer.json.", "PHP"),
	start("php", "PHP", 300),
	image("rubyImage", "ruby:4.0-slim", "Ruby image", "Runs Ruby functions, and installs their gems in a build stage with a C compiler (Debian based).", "Ruby"),
	start("ruby", "Ruby", 300),
	image("javaImage", "maven:3.9-eclipse-temurin-25-alpine", "Java build image", "Compiles Java functions, with Maven when they have a pom.xml.", "Java"),
	image("javaRuntimeImage", "eclipse-temurin:25-jre-alpine", "Java runtime image", "What a compiled Java function runs in. Not older than the build image's Java.", "Java"),
	memory("java", "Java", "It is the compiler's heap."),
	start("java", "Java", 600),
	image("dotnetImage", "mcr.microsoft.com/dotnet/sdk:10.0-alpine", ".NET build image", "Compiles .NET functions.", ".NET"),
	image("dotnetRuntimeImage", "mcr.microsoft.com/dotnet/aspnet:10.0-alpine", ".NET runtime image", "What a compiled .NET function runs in: the ASP.NET Core runtime of the build image's version.", ".NET"),
	memory("dotnet", ".NET", "It is the compiler's heap."),
	start("dotnet", ".NET", 600),
	{key: "defaultPort", def: 8080, min: 1, max: 65535, title: "Port", desc: "The port the shim listens on ($PORT).", group: "Runtime"},
	{key: "user", def: "10001:10001", title: "Run as", desc: "The uid:gid functions run as. Not root, so a function that is broken into cannot own its container.", group: "Runtime", advanced: true},
}

func (c Config) str(key string) string {
	if v, _ := c[key].(string); v != "" {
		return v
	}
	for _, s := range settings {
		if s.key == key {
			return s.def.(string)
		}
	}
	panic("f/source has no setting " + key)
}

func (c Config) num(key string) int {
	if v, _ := c[key].(float64); v > 0 { // JSON
		return int(v)
	}
	for _, s := range settings {
		if s.key == key {
			return s.def.(int)
		}
	}
	panic("f/source has no setting " + key)
}

// instanceSchema is the config as JSON Schema.
var instanceSchema = func() []byte {
	props := map[string]any{}
	for i, s := range settings {
		ui := map[string]any{"group": s.group, "order": i + 1}
		if s.advanced {
			ui["advanced"] = true
		}
		p := map[string]any{"default": s.def, "title": s.title, "description": s.desc, "x-ui": ui}
		if _, ok := s.def.(int); ok {
			p["type"], p["minimum"], p["maximum"] = "integer", s.min, s.max
		} else {
			p["type"], p["pattern"] = "string", `^\S*$` // it goes into a Dockerfile line
		}
		props[s.key] = p
	}
	b, err := json.MarshalIndent(map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "title": "Source functions", "properties": props}, "", "  ")
	if err != nil {
		panic(err)
	}
	return b
}()
