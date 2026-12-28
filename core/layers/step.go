// Package layers knows what is in BuildKit's cache (D395): what a record is,
// which rule decides about it, and what a clean-up takes. It does no I/O, so
// the builder (which joins records to builds) and the API share it.
package layers

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Kind is what a layer is for. BuildKit's own types are only regular,
// exec.cachemount, source.local, source.git.checkout, frontend and internal
// (https://docs.docker.com/reference/cli/docker/buildx/prune/#filter); the finer ones come from the step's command.
type Kind string

const (
	Base   Kind = "base"   // an image pulled for FROM
	System Kind = "system" // apt-get install
	Deps   Kind = "deps"   // npm ci
	Folder Kind = "folder" // RUN --mount=type=cache
	App    Kind = "app"    // every other step
	Source Kind = "source" // the checkout and the build context
	Own    Kind = "own"    // BuildKit's own: frontends and bookkeeping
)

// Kinds in the order screens show them.
var Kinds = []Kind{Base, System, Deps, Folder, App, Source, Own}

// Valid reports whether k is a kind a rule can name.
func (k Kind) Valid() bool { return slices.Contains(Kinds, k) }

// BuildKit's record types.
const (
	typeRegular  = "regular"
	typeFolder   = "exec.cachemount"
	typeLocal    = "source.local"
	typeGit      = "source.git.checkout"
	typeFrontend = "frontend"
	typeInternal = "internal"
)

// builtin is what commands install, the one place that says so. The setting
// cache.kinds adds to it.
var builtin = map[Kind][]string{
	System: {"apt-get install", "apt install", "apk add", "dnf install", "microdnf install", "yum install", "zypper install", "pacman -S", "mise install"},
	Deps: {"npm ci", "npm install", "npm i", "pnpm install", "pnpm i", "pnpm fetch", "yarn install", "yarn --frozen-lockfile", "yarn --immutable", "bun install", "bun i", "deno install", "deno cache",
		"pip install", "pip3 install", "uv sync", "uv pip install", "poetry install", "pipenv install", "pipenv sync", "pdm install", "pdm sync", "conda install",
		"go mod download", "cargo fetch", "cargo chef cook", "bundle install", "composer install", "mix deps.get", "mix deps.compile", "gem install",
		"mvn dependency:go-offline", "gradle dependencies", "dotnet restore", "swift package resolve", "npx playwright install", "playwright install"},
}

// Table finds the kind of a command.
type Table struct{ rows []row }

type row struct {
	kind Kind
	text string
}

// NewTable is the built-in table with more on top: {"system": ["nix-env -i"],
// "deps": [...], "app": [...]}. "app" takes a command out of the other two.
func NewTable(more map[string][]string) (Table, error) {
	var t Table
	for _, k := range []Kind{App, Deps, System} {
		for _, p := range more[string(k)] {
			if p = strings.Join(strings.Fields(p), " "); p != "" {
				t.rows = append(t.rows, row{k, p})
			}
		}
	}
	for k := range more {
		if k != string(App) && k != string(Deps) && k != string(System) {
			return Table{}, fmt.Errorf("%q is not a kind commands can have. Use system, deps or app", k)
		}
	}
	for _, k := range []Kind{Deps, System} {
		for _, p := range builtin[k] {
			t.rows = append(t.rows, row{k, p})
		}
	}
	return t, nil
}

// CheckTable validates the setting cache.kinds.
func CheckTable(s string) error {
	var m map[string][]string
	if err := json.Unmarshal([]byte(cmp.Or(s, "{}")), &m); err != nil {
		return fmt.Errorf(`want {"system": ["nix-env -i"], "deps": ["just install"]}: %w`, err)
	}
	_, err := NewTable(m)
	return err
}

// Of is the kind of a record. A command the table does not know is an app
// layer: nothing is guessed further.
func (t Table) Of(recordType, description string) Kind {
	switch recordType {
	case typeFolder:
		return Folder
	case typeLocal, typeGit:
		return Source
	case typeFrontend, typeInternal:
		return Own
	}
	if strings.HasPrefix(description, "pulled from ") {
		return Base
	}
	if strings.HasPrefix(description, "shared git repo for ") {
		return Source
	}
	return t.command(Parse(description).Command)
}

func (t Table) command(cmd string) Kind {
	c := " " + strings.Join(strings.Fields(cmd), " ") + " "
	for _, r := range t.rows {
		for rest, at := c, 0; ; {
			i := strings.Index(rest[at:], r.text)
			if i < 0 {
				break
			}
			i += at
			before, after := rest[i-1], rest[i+len(r.text)]
			if edge(before) && edge(after) {
				return r.kind
			}
			at = i + 1
		}
	}
	return App
}

// edge: "npm i" must not be found in "npm init", nor "apt install" in "myapt install".
func edge(b byte) bool { return strings.IndexByte(" ;&|()\"'`/=", b) >= 0 }

// Step is what a record or a build step does, without how it was written down.
type Step struct {
	Command string   // "npm ci", "COPY . .", "FROM node:24"; the same for a step and its record
	Folders []string // the folders it mounts (RUN --mount=type=cache), from a step's name
	Folder  string   // the record is this mounted folder
}

var (
	fromExec  = regexp.MustCompile(`(?s)^(cached )?mount (\S+) from exec (.*)$`)
	bracket   = regexp.MustCompile(`^\[([^\]]*)\]\s*`)
	runFlag   = regexp.MustCompile(`^--(mount|network|security|device)=(\S+)\s+`)
	shellCall = regexp.MustCompile(`(?s)^(?:/usr/bin/env )?(?:/bin/|/usr/bin/)?(?:ba|da|a|z)?sh (?:-\w+ |-o \w+ )*-\w*c (.*)$`)
)

// Parse reads BuildKit's description of a record, or the name of a build's
// step. Both sides of the join go through here, so they meet:
//
//	mount / from exec /bin/sh -c npm ci                         a record
//	[build 4/7] RUN --mount=type=cache,target=/root/.npm npm ci   its step
func Parse(s string) Step {
	var st Step
	s = strings.TrimSpace(s)
	if m := fromExec.FindStringSubmatch(s); m != nil {
		if m[1] != "" {
			st.Folder = m[2]
		}
		st.Command = unshell(m[3])
		return st
	}
	if ref, ok := strings.CutPrefix(s, "pulled from "); ok {
		st.Command = "FROM " + shortRef(ref)
		return st
	}
	s = bracket.ReplaceAllString(s, "")
	switch {
	case strings.HasPrefix(s, "RUN "):
		s = strings.TrimSpace(s[4:])
		for {
			m := runFlag.FindStringSubmatch(s)
			if m == nil {
				break
			}
			if m[1] == "mount" {
				if f := cacheFolder(m[2]); f != "" {
					st.Folders = append(st.Folders, f)
				}
			}
			s = s[len(m[0]):]
		}
		st.Command = unshell(s)
	case strings.HasPrefix(s, "FROM "):
		st.Command = "FROM " + shortRef(strings.TrimSpace(s[5:]))
	default:
		st.Command = unshell(s)
	}
	return st
}

func cacheFolder(mount string) string {
	kv := map[string]string{}
	for _, p := range strings.Split(mount, ",") {
		k, v, _ := strings.Cut(p, "=")
		kv[k] = v
	}
	if kv["type"] != "cache" {
		return ""
	}
	return cmp.Or(kv["target"], kv["dst"], kv["destination"])
}

// unshell takes the shell around a command off, and one pair of quotes with it.
func unshell(s string) string {
	s = strings.TrimSpace(s)
	for range 2 { // sh -c "sh -c 'npm ci'"
		m := shellCall.FindStringSubmatch(s)
		if m == nil {
			break
		}
		s = strings.TrimSpace(m[1])
		if n := len(s); n > 1 && (s[0] == '\'' || s[0] == '"') && s[n-1] == s[0] && strings.Count(s, s[:1]) == 2 {
			s = s[1 : n-1]
		}
	}
	return strings.Join(strings.Fields(s), " ")
}

// shortRef is docker.io/library/node:24@sha256:… as people write it.
func shortRef(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	ref = strings.TrimPrefix(ref, "docker.io/")
	return strings.TrimPrefix(ref, "library/")
}

// Label is a layer's short name: "bun install", ".next/cache", "node:24-slim".
func Label(kind Kind, description string) string {
	st := Parse(description)
	switch {
	case st.Folder != "":
		p := strings.Split(strings.Trim(st.Folder, "/"), "/")
		return strings.Join(p[max(0, len(p)-2):], "/")
	case kind == Base:
		return strings.TrimPrefix(st.Command, "FROM ")
	case kind == Source:
		switch {
		case strings.HasPrefix(description, "git snapshot for "), strings.HasPrefix(description, "shared git repo for "):
			return "git checkout"
		case strings.HasSuffix(description, " dockerfile"):
			return "Dockerfile"
		}
		return "Build context"
	case st.Command == "":
		return "BuildKit"
	}
	return st.Command
}

// IsStep tells the steps a person wrote from what the builder and BuildKit do around them.
func IsStep(name string) bool {
	for _, p := range []string{"[internal]", "[auth]", "exporting ", "importing ", "resolve ", "docker-image://", "connect to BuildKit", "fetch source", "prepare build plan", "preparing ", "writing ", "sending ", "local://", "loading "} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return name != ""
}
