package coding

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var devVars = DevVars{WorkspaceFolder: "/workspaces/web", DevcontainerID: "devbox_1"}

func parseOK(t *testing.T, p, src string) *Devcontainer {
	t.Helper()
	dc, err := ParseDevcontainer(p, []byte(src), devVars)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return dc
}

func parseErr(t *testing.T, src string) *ConfigError {
	t.Helper()
	_, err := ParseDevcontainer(".devcontainer/devcontainer.json", []byte(src), devVars)
	var ce *ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("want a ConfigError, got %v", err)
	}
	return ce
}

// TestDevcontainerParse is edge case 1 and the golden files: the official
// templates (github.com/devcontainers/templates, src/go, src/javascript-node,
// src/python, with the image variant option applied) parse as written,
// comments included; the spec's examples
// (https://containers.dev/implementors/json_reference/) give what the spec
// says; invalid JSON names its line; unsupported properties are refused all
// together, never ignored.
func TestDevcontainerParse(t *testing.T) {
	t.Run("golden templates", func(t *testing.T) {
		for name, image := range map[string]string{
			"go":              "mcr.microsoft.com/devcontainers/go:2-1.24-bookworm",
			"javascript-node": "mcr.microsoft.com/devcontainers/javascript-node:5-22-bookworm",
			"python":          "mcr.microsoft.com/devcontainers/python:3-3.12-bookworm",
		} {
			raw, err := os.ReadFile(filepath.Join("testdata", "devcontainer", name+".jsonc"))
			if err != nil {
				t.Fatal(err)
			}
			dc, err := ParseDevcontainer(".devcontainer/devcontainer.json", raw, devVars)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if dc.Image != image || dc.Name == "" || len(dc.Notes) != 0 {
				t.Fatalf("%s: %+v", name, dc)
			}
		}
	})

	t.Run("spec parallel lifecycle object", func(t *testing.T) {
		dc := parseOK(t, ".devcontainer.json", `{"image": "ubuntu", "postCreateCommand": {"server": "npm start", "db": ["mysql", "-u", "root", "-p", "my database"]}}`)
		want := map[string]DevLifecycle{"server": {Shell: "npm start"}, "db": {Args: []string{"mysql", "-u", "root", "-p", "my database"}}}
		if !reflect.DeepEqual(dc.PostCreate.Parallel, want) {
			t.Fatalf("parallel: %+v", dc.PostCreate)
		}
	})

	t.Run("the covered properties", func(t *testing.T) {
		dc := parseOK(t, ".devcontainer/devcontainer.json", `{
			// a comment, and trailing commas, as VS Code allows
			"image": "mcr.microsoft.com/devcontainers/base:bookworm",
			"features": {
				"ghcr.io/devcontainers/features/node:1": "20",
				"ghcr.io/devcontainers/features/go:1": {"version": "1.24"},
				"./local-tool": {},
			},
			"overrideFeatureInstallOrder": ["ghcr.io/devcontainers/features/go"],
			"forwardPorts": [3000, 5432],
			"portsAttributes": {"3000": {"label": "App"}},
			"onCreateCommand": "make deps",
			"updateContentCommand": ["npm", "ci"],
			"postCreateCommand": "echo ${containerWorkspaceFolderBasename}",
			"postStartCommand": "make dev &",
			"remoteUser": "vscode",
			"containerEnv": {"GOFLAGS": "-mod=mod", "WHERE": "${localEnv:HOME:/home/me}"},
			"remoteEnv": {"PATH": "${containerEnv:PATH}:/opt/bin", "GONE": null},
			"workspaceFolder": "/workspaces/app",
			"mounts": ["source=gocache,target=/home/vscode/.cache,type=volume", {"source": "npm", "target": "/npm/", "type": "volume"}],
			"hostRequirements": {"cpus": 4, "memory": "8gb", "storage": "32gb", "gpu": "optional"},
			"customizations": {"vscode": {"extensions": ["golang.go"]}, "jetbrains": {}},
			"waitFor": "postCreateCommand",
		}`)
		if dc.Image != "mcr.microsoft.com/devcontainers/base:bookworm" || dc.RemoteUser != "vscode" || dc.WorkspaceFolder != "/workspaces/app" {
			t.Fatalf("basics: %+v", dc)
		}
		var refs []string
		for _, f := range dc.Features {
			refs = append(refs, f.Ref)
		}
		if !reflect.DeepEqual(refs, []string{"ghcr.io/devcontainers/features/go:1", "./.devcontainer/local-tool", "ghcr.io/devcontainers/features/node:1"}) {
			t.Fatalf("features in install order: %v", refs)
		}
		if dc.Features[2].Options["version"] != "20" {
			t.Fatalf("a string is the version option: %+v", dc.Features[2])
		}
		if !reflect.DeepEqual(dc.ForwardPorts, []int{3000, 5432}) || dc.PortLabels[3000] != "App" {
			t.Fatalf("ports: %v %v", dc.ForwardPorts, dc.PortLabels)
		}
		if dc.OnCreate.Shell != "make deps" || !reflect.DeepEqual(dc.UpdateContent.Args, []string{"npm", "ci"}) || dc.PostCreate.Shell != "echo web" || dc.PostStart.Shell != "make dev &" {
			t.Fatalf("lifecycle: %+v %+v %+v %+v", dc.OnCreate, dc.UpdateContent, dc.PostCreate, dc.PostStart)
		}
		if dc.ContainerEnv["WHERE"] != "/home/me" || dc.ContainerEnv["GOFLAGS"] != "-mod=mod" {
			t.Fatalf("containerEnv (an unset localEnv is its default): %v", dc.ContainerEnv)
		}
		if _, ok := dc.RemoteEnv["GONE"]; ok || envLine("PATH", dc.RemoteEnv["PATH"]) != `export PATH="${PATH}:/opt/bin"` {
			t.Fatalf("remoteEnv: %v %q", dc.RemoteEnv, envLine("PATH", dc.RemoteEnv["PATH"]))
		}
		if !reflect.DeepEqual(dc.Mounts, []DevMount{{Source: "gocache", Target: "/home/vscode/.cache"}, {Source: "npm", Target: "/npm"}}) {
			t.Fatalf("mounts: %+v", dc.Mounts)
		}
		if dc.CPUs != 4 || dc.MemoryBytes != 8<<30 || dc.StorageBytes != 32<<30 {
			t.Fatalf("hostRequirements: %v %v %v", dc.CPUs, dc.MemoryBytes, dc.StorageBytes)
		}
		if !reflect.DeepEqual(dc.Extensions, []string{"golang.go"}) || len(dc.Notes) != 3 {
			t.Fatalf("customizations and notes: %v %v", dc.Extensions, dc.Notes)
		}
	})

	t.Run("dockerfile relative to devcontainer.json", func(t *testing.T) {
		dc := parseOK(t, ".devcontainer/devcontainer.json", `{"build": {"dockerfile": "Dockerfile", "context": "..", "args": {"V": "1"}}}`)
		if dc.Dockerfile != ".devcontainer/Dockerfile" || dc.Context != "." || dc.BuildArgs["V"] != "1" {
			t.Fatalf("%+v", dc)
		}
		legacy := parseOK(t, ".devcontainer/devcontainer.json", `{"dockerFile": "app.Dockerfile"}`)
		if legacy.Dockerfile != ".devcontainer/app.Dockerfile" || legacy.Context != ".devcontainer" {
			t.Fatalf("legacy dockerFile: %+v", legacy)
		}
	})

	t.Run("invalid JSON names its line", func(t *testing.T) {
		ce := parseErr(t, "{\n  \"image\": \"x\",\n  \"forwardPorts\": [3000\n}")
		if ce.Line != 4 || !strings.Contains(ce.Error(), "line 4") || !strings.Contains(ce.Msg, "devcontainer read-configuration") {
			t.Fatalf("%+v", ce)
		}
		if ce := parseErr(t, `["not an object"]`); ce.Msg != "the file must be one JSON object" {
			t.Fatalf("%+v", ce)
		}
	})

	t.Run("unsupported properties are refused together", func(t *testing.T) {
		ce := parseErr(t, `{"image": "x", "privileged": true, "runArgs": ["--net=host"], "dockerComposeFile": "c.yml", "madeUp": 1, "forwardPorts": ["db:5432"], "mounts": ["source=/var/run/docker.sock,target=/var/run/docker.sock,type=bind"], "hostRequirements": {"gpu": true}}`)
		for _, want := range []string{"privileged:", "runArgs:", "dockerComposeFile:", "madeUp: not part of what Kild supports", "forwardPorts db:5432", "only type=volume", "hostRequirements.gpu", "Supported: image"} {
			if !strings.Contains(ce.Msg, want) {
				t.Errorf("missing %q in %s", want, ce.Msg)
			}
		}
	})

	t.Run("other refusals", func(t *testing.T) {
		for src, want := range map[string]string{
			`{"image": "x", "build": {"dockerfile": "D"}}`:                  "both image and build.dockerfile",
			`{"build": {"dockerfile": "D", "target": "dev"}}`:               "build.target",
			`{"build": {"dockerfile": "D", "options": ["--network=host"]}}`: "build.options",
			`{"build": {"dockerfile": "../../D"}}`:                          "inside the repository",
			`{"image": "x", "workspaceFolder": "app"}`:                      "absolute path",
			`{"image": "x", "containerEnv": {"1BAD": "v"}}`:                 "environment variable name",
			`{"image": "x", "features": {"../outside": {}}}`:                "inside .devcontainer",
			`{"image": "x", "postCreateCommand": {"a": {"b": "c"}}}`:        "postCreateCommand",
		} {
			_, err := ParseDevcontainer(".devcontainer/devcontainer.json", []byte(src), devVars)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: want %q, got %v", src, want, err)
			}
		}
	})
}

// TestFeatureOptionEnv pins the spec's option name rule
// (https://containers.dev/implementors/features/#option-resolution).
func TestFeatureOptionEnv(t *testing.T) {
	for in, want := range map[string]string{"version": "VERSION", "installTools": "INSTALLTOOLS", "1st-option": "_ST_OPTION", "go.path": "GO_PATH", "__x": "_X"} {
		if got := OptionEnv(in); got != want {
			t.Errorf("OptionEnv(%q) = %q, want %q", in, got, want)
		}
	}
}
