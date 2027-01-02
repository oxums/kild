package coding

// The dev container configuration of a dev box (D212, D292): the subset of
// devcontainer.json (https://containers.dev/implementors/json_reference/) a
// dev box honours. Read as the spec says: .devcontainer/devcontainer.json,
// then .devcontainer.json, then .devcontainer/<folder>/devcontainer.json one
// level deep; JSON with comments (trailing commas are accepted, as VS Code's
// parser does). A property Kild cannot honour is refused with the list of
// them and why, never silently ignored; a few that change nothing here
// (name, customizations outside VS Code, waitFor...) are accepted and listed
// as notes on the dev box.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ConfigPaths are where devcontainer.json is looked for, in the spec's order
// (the one-level-deep folders come after, sorted).
var ConfigPaths = []string{".devcontainer/devcontainer.json", ".devcontainer.json"}

// DevLifecycle is one lifecycle command: a shell line (run with /bin/sh -c), an
// argv run without a shell, or named commands run in parallel (each must succeed).
type DevLifecycle struct {
	Shell    string                  `json:"shell,omitempty"`
	Args     []string                `json:"args,omitempty"`
	Parallel map[string]DevLifecycle `json:"parallel,omitempty"`
}

// Empty reports a missing command.
func (l *DevLifecycle) Empty() bool {
	return l == nil || l.Shell == "" && len(l.Args) == 0 && len(l.Parallel) == 0
}

func (l *DevLifecycle) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	switch {
	case len(b) == 0 || string(b) == "null":
		return nil
	case b[0] == '"':
		return json.Unmarshal(b, &l.Shell)
	case b[0] == '[':
		return json.Unmarshal(b, &l.Args)
	case b[0] == '{':
		var m map[string]DevLifecycle
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		for k, v := range m {
			if len(v.Parallel) > 0 {
				return fmt.Errorf("parallel command %q is an object: each entry is a string or an array", k)
			}
		}
		l.Parallel = m
		return nil
	}
	return errors.New("a lifecycle command is a string, an array of strings or an object of them")
}

func (l DevLifecycle) MarshalJSON() ([]byte, error) {
	switch {
	case l.Shell != "":
		return json.Marshal(l.Shell)
	case len(l.Args) > 0:
		return json.Marshal(l.Args)
	case len(l.Parallel) > 0:
		return json.Marshal(l.Parallel)
	}
	return []byte("null"), nil
}

// DevMount is a mounts entry Kild honours: a named volume of the dev box.
type DevMount struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// DevFeature is one entry of features, with its options.
type DevFeature struct {
	Ref     string         `json:"ref" doc:"As written: an OCI reference (ghcr.io/devcontainers/features/node:1) or ./<folder> in .devcontainer."`
	Options map[string]any `json:"options,omitempty"`
}

// Devcontainer is the parsed configuration.
type Devcontainer struct {
	Path            string            `json:"path,omitempty" doc:"Where it was read from; empty: none, so devbox.default_image."`
	Name            string            `json:"name,omitempty"`
	Image           string            `json:"image,omitempty"`
	Dockerfile      string            `json:"dockerfile,omitempty" doc:"build.dockerfile, relative to the repository root."`
	Context         string            `json:"context,omitempty" doc:"build.context, relative to the repository root."`
	BuildArgs       map[string]string `json:"buildArgs,omitempty"`
	Features        []DevFeature      `json:"features,omitempty" doc:"In install order."`
	ForwardPorts    []int             `json:"forwardPorts,omitempty"`
	PortLabels      map[int]string    `json:"portLabels,omitempty" doc:"portsAttributes labels."`
	OnCreate        *DevLifecycle     `json:"onCreateCommand,omitempty"`
	UpdateContent   *DevLifecycle     `json:"updateContentCommand,omitempty"`
	PostCreate      *DevLifecycle     `json:"postCreateCommand,omitempty"`
	PostStart       *DevLifecycle     `json:"postStartCommand,omitempty"`
	RemoteUser      string            `json:"remoteUser,omitempty"`
	ContainerUser   string            `json:"containerUser,omitempty"`
	ContainerEnv    map[string]string `json:"containerEnv,omitempty"`
	RemoteEnv       map[string]string `json:"remoteEnv,omitempty" doc:"${containerEnv:VAR} stays a reference, read in the shell."`
	WorkspaceFolder string            `json:"workspaceFolder,omitempty"`
	Mounts          []DevMount        `json:"mounts,omitempty"`
	CPUs            float64           `json:"cpus,omitempty" doc:"hostRequirements.cpus."`
	MemoryBytes     int64             `json:"memoryBytes,omitempty" doc:"hostRequirements.memory."`
	StorageBytes    int64             `json:"storageBytes,omitempty" doc:"hostRequirements.storage."`
	GPU             string            `json:"gpu,omitempty" enum:"required,optional" doc:"hostRequirements.gpu: a dev box without one does not do, or does."`
	Extensions      []string          `json:"extensions,omitempty" doc:"customizations.vscode.extensions: installed in the browser editor."`
	Notes           []string          `json:"notes,omitempty" doc:"Properties accepted that change nothing here, and why."`
	// The features' own lifecycle commands, in install order (they run before devcontainer.json's).
	FeatureOnCreate      []DevLifecycle `json:"featureOnCreate,omitempty"`
	FeatureUpdateContent []DevLifecycle `json:"featureUpdateContent,omitempty"`
	FeaturePostCreate    []DevLifecycle `json:"featurePostCreate,omitempty"`
	FeaturePostStart     []DevLifecycle `json:"featurePostStart,omitempty"`
}

// ConfigError is a devcontainer.json Kild cannot use: what, where, how to fix it.
type ConfigError struct {
	Path, Msg string
	Line      int
}

func (e *ConfigError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s line %d: %s", e.Path, e.Line, e.Msg)
	}
	return e.Path + ": " + e.Msg
}

// noted are accepted with no effect here, with why (listed on the dev box).
var noted = map[string]string{
	"$schema":              "a schema reference for editors",
	"waitFor":              "Kild waits for every create command before the dev box is ready",
	"userEnvProbe":         "commands run in a login shell of the remote user",
	"updateRemoteUserUID":  "a dev box has no local user to match",
	"shutdownAction":       "a dev box stops when it is idle (devbox.idle_timeout) or when you stop it",
	"otherPortsAttributes": "only forwardPorts are forwarded",
	"overrideCommand":      "Kild always keeps the dev box up with its own process",
}

// refused are properties Kild will not honour, with why.
var refused = map[string]string{
	"privileged":             "privileged containers are never run (sandboxes run under gVisor without extra privileges)",
	"capAdd":                 "added capabilities are refused for the same reason",
	"securityOpt":            "security options are refused for the same reason",
	"runArgs":                "docker run arguments have no meaning on Kild's sandbox runtime",
	"init":                   "Kild runs its own process as PID 1",
	"appPort":                "use forwardPorts",
	"initializeCommand":      "it runs on the local machine, and a dev box has none",
	"postAttachCommand":      "use postStartCommand",
	"dockerComposeFile":      "Docker Compose dev containers are not supported: use image or build",
	"service":                "Docker Compose dev containers are not supported",
	"runServices":            "Docker Compose dev containers are not supported",
	"workspaceMount":         "Kild mounts the dev box's own volume at /workspaces",
	"forwardPortsAttributes": "use portsAttributes",
}

var reMemory = regexp.MustCompile(`^(\d+)([tgmk]b)?$`)

func parseSize(s string) (int64, bool) {
	m := reMemory.FindStringSubmatch(strings.ToLower(strings.TrimSpace(s)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	mul := map[string]int64{"": 1, "kb": 1 << 10, "mb": 1 << 20, "gb": 1 << 30, "tb": 1 << 40}[m[2]]
	return n * mul, true
}

// stripJSONC blanks comments and trailing commas, keeping every offset (so
// line numbers stay right). Strings are left alone.
func stripJSONC(b []byte) []byte {
	out := bytes.Clone(b)
	blank := func(i int) {
		if out[i] != '\n' && out[i] != '\r' {
			out[i] = ' '
		}
	}
	lastComma := -1 // a comma seen since the last value: blanked when a closer follows
	for i := 0; i < len(out); i++ {
		c := out[i]
		switch {
		case c == '"':
			for i++; i < len(out) && out[i] != '"'; i++ {
				if out[i] == '\\' {
					i++
				}
			}
			lastComma = -1
		case c == '/' && i+1 < len(out) && out[i+1] == '/':
			for ; i < len(out) && out[i] != '\n'; i++ {
				blank(i)
			}
		case c == '/' && i+1 < len(out) && out[i+1] == '*':
			stop := len(out)
			if end := bytes.Index(out[i+2:], []byte("*/")); end >= 0 {
				stop = i + 2 + end + 2
			}
			for j := i; j < stop; j++ {
				blank(j)
			}
			i = stop - 1
		case c == ',':
			lastComma = i
		case c == '}' || c == ']':
			if lastComma >= 0 {
				out[lastComma] = ' '
			}
			lastComma = -1
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
		default:
			lastComma = -1
		}
	}
	return out
}

func lineOf(b []byte, off int64) int {
	if off > int64(len(b)) {
		off = int64(len(b))
	}
	return bytes.Count(b[:off], []byte("\n")) + 1
}

// ParseDevcontainer reads devcontainer.json at path p (relative to the
// repository root). Variables are substituted as for a cloud host: localEnv
// is empty (or its default), the workspace folders are the dev box's.
func ParseDevcontainer(p string, raw []byte, vars DevVars) (*Devcontainer, error) {
	clean := stripJSONC(raw)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(clean, &top); err != nil {
		ce := &ConfigError{Path: p, Msg: "not valid JSON: " + err.Error() + ". Fix it, or check it with the Dev Containers CLI (devcontainer read-configuration)."}
		var se *json.SyntaxError
		var te *json.UnmarshalTypeError
		switch {
		case errors.As(err, &se):
			ce.Line = lineOf(clean, se.Offset)
		case errors.As(err, &te):
			ce.Line, ce.Msg = lineOf(clean, te.Offset), "the file must be one JSON object"
		}
		return nil, ce
	}
	dc := &Devcontainer{Path: p}
	var bad []string
	if raw := top["workspaceFolder"]; raw != nil { // first: the other properties may name it
		var f string
		if json.Unmarshal(vars.expand(raw), &f) == nil && path.IsAbs(f) {
			vars.ContainerFolder = path.Clean(f)
		}
	}
	field := func(k string, v any) error {
		if err := json.Unmarshal(vars.expand(top[k]), v); err != nil {
			return &ConfigError{Path: p, Msg: fmt.Sprintf("%s: %v", k, err)}
		}
		return nil
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var err error
		switch k {
		case "name":
			err = field(k, &dc.Name)
		case "image":
			err = field(k, &dc.Image)
		case "build", "dockerFile", "context":
			err = dc.build(p, k, top[k], vars)
		case "features":
			err = dc.features(p, top[k], vars)
		case "overrideFeatureInstallOrder":
			// applied after features are read (below)
		case "forwardPorts":
			var ports []any
			if err = field(k, &ports); err == nil {
				for _, x := range ports {
					n, ok := x.(float64)
					if !ok || n != float64(int(n)) || n < 1 || n > 65535 {
						bad = append(bad, fmt.Sprintf("forwardPorts %v: only port numbers of the dev box itself are forwarded (\"service:port\" names a Docker Compose service, which a dev box has not)", x))
						continue
					}
					dc.ForwardPorts = append(dc.ForwardPorts, int(n))
				}
			}
		case "portsAttributes":
			var attrs map[string]struct {
				Label string `json:"label"`
			}
			if err = field(k, &attrs); err == nil {
				for port, a := range attrs {
					if n, perr := strconv.Atoi(port); perr == nil && a.Label != "" {
						if dc.PortLabels == nil {
							dc.PortLabels = map[int]string{}
						}
						dc.PortLabels[n] = a.Label
					}
				}
			}
		case "onCreateCommand":
			err = field(k, &dc.OnCreate)
		case "updateContentCommand":
			err = field(k, &dc.UpdateContent)
		case "postCreateCommand":
			err = field(k, &dc.PostCreate)
		case "postStartCommand":
			err = field(k, &dc.PostStart)
		case "remoteUser":
			err = field(k, &dc.RemoteUser)
		case "containerUser":
			err = field(k, &dc.ContainerUser)
		case "containerEnv":
			err = field(k, &dc.ContainerEnv)
		case "remoteEnv":
			var env map[string]*string
			if err = field(k, &env); err == nil {
				dc.RemoteEnv = map[string]string{}
				for n, v := range env {
					if v != nil { // null unsets: nothing to set
						dc.RemoteEnv[n] = *v
					}
				}
			}
		case "workspaceFolder":
			err = field(k, &dc.WorkspaceFolder)
			if err == nil && !path.IsAbs(dc.WorkspaceFolder) {
				bad = append(bad, "workspaceFolder "+strconv.Quote(dc.WorkspaceFolder)+": give an absolute path inside the dev box, e.g. /workspaces/app")
			}
			dc.WorkspaceFolder = path.Clean(dc.WorkspaceFolder)
		case "mounts":
			bad = append(bad, dc.mounts(top[k], vars)...)
		case "hostRequirements":
			bad = append(bad, dc.host(top[k])...)
		case "customizations":
			var c map[string]json.RawMessage
			if err = field(k, &c); err == nil {
				for tool, v := range c {
					if tool != "vscode" {
						dc.Notes = append(dc.Notes, "customizations."+tool+": settings for "+tool+", which Kild does not run")
						continue
					}
					var vs struct {
						Extensions []string `json:"extensions"`
					}
					_ = json.Unmarshal(v, &vs)
					dc.Extensions = vs.Extensions
				}
			}
		default:
			if why, ok := noted[k]; ok {
				dc.Notes = append(dc.Notes, k+": "+why)
			} else if why, ok := refused[k]; ok {
				bad = append(bad, k+": "+why)
			} else {
				bad = append(bad, k+": not part of what Kild supports")
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if len(bad) > 0 {
		return nil, &ConfigError{Path: p, Msg: "Kild cannot honour these properties, so the dev box was not created: " + strings.Join(bad, "; ") +
			". Remove them (or move them under a devcontainer.json Kild does not read), then try again. Supported: image, build, features, forwardPorts, portsAttributes, " +
			"onCreateCommand, updateContentCommand, postCreateCommand, postStartCommand, remoteUser, containerUser, containerEnv, remoteEnv, workspaceFolder, mounts (volumes), hostRequirements, customizations."}
	}
	for _, env := range []map[string]string{dc.ContainerEnv, dc.RemoteEnv} {
		for n := range env {
			if !reEnvName.MatchString(n) {
				return nil, &ConfigError{Path: p, Msg: fmt.Sprintf("environment variable name %q: use letters, digits and _, not starting with a digit", n)}
			}
		}
	}
	for _, f := range []string{dc.Dockerfile, dc.Context} {
		if f == ".." || strings.HasPrefix(f, "../") {
			return nil, &ConfigError{Path: p, Msg: "build.dockerfile and build.context must stay inside the repository"}
		}
	}
	if dc.Image != "" && dc.Dockerfile != "" {
		return nil, &ConfigError{Path: p, Msg: "both image and build.dockerfile are set: keep one"}
	}
	if raw := top["overrideFeatureInstallOrder"]; raw != nil {
		var order []string
		if err := json.Unmarshal(raw, &order); err != nil {
			return nil, &ConfigError{Path: p, Msg: "overrideFeatureInstallOrder: " + err.Error()}
		}
		dc.orderFeatures(order)
	}
	sort.Strings(dc.Notes)
	return dc, nil
}

func (dc *Devcontainer) build(p, k string, raw json.RawMessage, vars DevVars) error {
	dir := path.Dir(p)
	rel := func(s string) string { return path.Clean(path.Join(dir, s)) }
	switch k {
	case "dockerFile": // the legacy top-level form
		var f string
		if err := json.Unmarshal(vars.expand(raw), &f); err != nil {
			return &ConfigError{Path: p, Msg: "dockerFile: " + err.Error()}
		}
		dc.Dockerfile = rel(f)
		if dc.Context == "" {
			dc.Context = path.Clean(dir)
		}
		return nil
	case "context":
		var c string
		if err := json.Unmarshal(vars.expand(raw), &c); err != nil {
			return &ConfigError{Path: p, Msg: "context: " + err.Error()}
		}
		dc.Context = rel(c)
		return nil
	}
	var b struct {
		Dockerfile string            `json:"dockerfile"`
		Context    *string           `json:"context"`
		Args       map[string]string `json:"args"`
		Target     string            `json:"target"`
		Options    []string          `json:"options"`
		CacheFrom  any               `json:"cacheFrom"`
	}
	if err := json.Unmarshal(vars.expand(raw), &b); err != nil {
		return &ConfigError{Path: p, Msg: "build: " + err.Error()}
	}
	if b.Dockerfile == "" {
		return &ConfigError{Path: p, Msg: "build.dockerfile is missing: name the Dockerfile, relative to devcontainer.json"}
	}
	if len(b.Options) > 0 {
		return &ConfigError{Path: p, Msg: "build.options: docker build options are not supported here; set what you need in the Dockerfile or build.args"}
	}
	if b.Target != "" {
		return &ConfigError{Path: p, Msg: "build.target: building one stage of a Dockerfile is not supported; make the stage you want the Dockerfile's last one, or build the image elsewhere and use image"}
	}
	if b.CacheFrom != nil {
		dc.Notes = append(dc.Notes, "build.cacheFrom: the builder uses Kild's build cache instead")
	}
	dc.Dockerfile, dc.BuildArgs = rel(b.Dockerfile), b.Args
	dc.Context = path.Clean(dir)
	if b.Context != nil {
		dc.Context = rel(*b.Context)
	}
	return nil
}

func (dc *Devcontainer) features(p string, raw json.RawMessage, vars DevVars) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return &ConfigError{Path: p, Msg: "features: " + err.Error()}
	}
	refs := make([]string, 0, len(m))
	for r := range m {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	for _, r := range refs {
		f := DevFeature{Ref: r}
		v := bytes.TrimSpace(vars.expand(m[r]))
		switch {
		case len(v) > 0 && v[0] == '"': // shorthand for the version option
			var s string
			_ = json.Unmarshal(v, &s)
			f.Options = map[string]any{"version": s}
		case len(v) > 0 && v[0] == '{':
			if err := json.Unmarshal(v, &f.Options); err != nil {
				return &ConfigError{Path: p, Msg: "features." + r + ": " + err.Error()}
			}
		case string(v) == "true" || string(v) == "null":
		default:
			return &ConfigError{Path: p, Msg: "features." + r + ": give its options as an object ({} for none) or a version string"}
		}
		if strings.HasPrefix(r, "./") || strings.HasPrefix(r, "../") {
			if strings.HasPrefix(r, "../") {
				return &ConfigError{Path: p, Msg: "features." + r + ": a local feature lives in a folder inside .devcontainer"}
			}
			f.Ref = "./" + path.Clean(path.Join(path.Dir(p), r))
		}
		dc.Features = append(dc.Features, f)
	}
	return nil
}

// orderFeatures puts the features named in order first, in that order (overrideFeatureInstallOrder).
func (dc *Devcontainer) orderFeatures(order []string) {
	rank := func(ref string) int {
		for i, o := range order {
			if featureID(ref) == featureID(o) {
				return i
			}
		}
		return len(order)
	}
	sort.SliceStable(dc.Features, func(i, j int) bool { return rank(dc.Features[i].Ref) < rank(dc.Features[j].Ref) })
}

// featureID is a feature reference without its version (installsAfter and
// overrideFeatureInstallOrder name features so).
func featureID(ref string) string {
	if i := strings.LastIndex(ref, "@"); i > 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return strings.ToLower(ref)
}

func (dc *Devcontainer) mounts(raw json.RawMessage, vars DevVars) (bad []string) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return []string{"mounts: give an array"}
	}
	for _, e := range list {
		e = bytes.TrimSpace(vars.expand(e))
		m := map[string]string{}
		if len(e) > 0 && e[0] == '"' {
			var s string
			_ = json.Unmarshal(e, &s)
			for _, kv := range strings.Split(s, ",") {
				k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
				switch k {
				case "src":
					k = "source"
				case "dst", "destination":
					k = "target"
				}
				m[k] = v
			}
		} else if err := json.Unmarshal(e, &m); err != nil {
			bad = append(bad, "mounts "+string(e)+": an entry is a string (source=…,target=…,type=…) or an object")
			continue
		}
		switch {
		case m["type"] != "volume":
			bad = append(bad, fmt.Sprintf("mounts %s: only type=volume mounts are honoured (a bind mount names a path on the host, which a dev box cannot reach)", m["target"]))
		case m["source"] == "" || !path.IsAbs(m["target"]) || path.Clean(m["target"]) == "/":
			bad = append(bad, fmt.Sprintf("mounts %s: a volume mount needs a source name and an absolute target other than /", m["target"]))
		default:
			dc.Mounts = append(dc.Mounts, DevMount{Source: m["source"], Target: path.Clean(m["target"])})
		}
	}
	return bad
}

func (dc *Devcontainer) host(raw json.RawMessage) (bad []string) {
	var h struct {
		CPUs    float64 `json:"cpus"`
		Memory  string  `json:"memory"`
		Storage string  `json:"storage"`
		GPU     any     `json:"gpu"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return []string{"hostRequirements: " + err.Error()}
	}
	dc.CPUs = h.CPUs
	if h.Memory != "" {
		if n, ok := parseSize(h.Memory); ok {
			dc.MemoryBytes = n
		} else {
			bad = append(bad, "hostRequirements.memory "+strconv.Quote(h.Memory)+": write it as 4gb, 512mb…")
		}
	}
	if h.Storage != "" {
		if n, ok := parseSize(h.Storage); ok {
			dc.StorageBytes = n
		} else {
			bad = append(bad, "hostRequirements.storage "+strconv.Quote(h.Storage)+": write it as 32gb…")
		}
	}
	switch g := h.GPU.(type) {
	case nil:
	case bool:
		if g {
			dc.GPU = gpuRequired
		}
	case map[string]any:
		dc.GPU = gpuRequired
		dc.Notes = append(dc.Notes, "hostRequirements.gpu: it gets one GPU, whatever cores and memory say")
	default:
		if g != gpuOptional {
			bad = append(bad, fmt.Sprintf("hostRequirements.gpu %v: write true, false or \"optional\"", g))
			break
		}
		dc.GPU = gpuOptional
	}
	return bad
}

// DevVars are the values of the spec's variables in a dev box.
type DevVars struct {
	WorkspaceFolder string // where the repository is checked out, e.g. /workspaces/app
	ContainerFolder string // the container workspace folder, when workspaceFolder names another
	DevcontainerID  string
}

var reVar = regexp.MustCompile(`\$\{(localEnv|containerEnv|localWorkspaceFolder|containerWorkspaceFolder|localWorkspaceFolderBasename|containerWorkspaceFolderBasename|devcontainerId)(?::([A-Za-z_][A-Za-z0-9_]*)(?::([^}]*))?)?\}`)

// expand substitutes variables inside a raw JSON value. ${containerEnv:…} is
// kept (remoteEnv reads it in the shell, envLine); unset localEnv is its
// default or empty, as the spec says.
func (v DevVars) expand(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte("${")) {
		return raw
	}
	return reVar.ReplaceAllFunc(raw, func(m []byte) []byte {
		g := reVar.FindSubmatch(m)
		var s string
		switch string(g[1]) {
		case "localEnv":
			s = string(g[3])
		case "containerEnv":
			return m
		case "localWorkspaceFolder":
			s = v.WorkspaceFolder
		case "localWorkspaceFolderBasename":
			s = path.Base(v.WorkspaceFolder)
		case "containerWorkspaceFolder":
			s = firstNonEmpty(v.ContainerFolder, v.WorkspaceFolder)
		case "containerWorkspaceFolderBasename":
			s = path.Base(firstNonEmpty(v.ContainerFolder, v.WorkspaceFolder))
		case "devcontainerId":
			s = v.DevcontainerID
		}
		q, _ := json.Marshal(s)
		return q[1 : len(q)-1] // inside a JSON string already
	})
}

var reContainerEnv = regexp.MustCompile(`\$\{containerEnv:([A-Za-z_][A-Za-z0-9_]*)(?::([^}]*))?\}`)

// envLine is `export K="…"` for one remoteEnv entry: ${containerEnv:X:def}
// becomes the shell's ${X:-def}, everything else is literal.
func envLine(k, v string) string {
	var b strings.Builder
	b.WriteString("export " + k + `="`)
	last := 0
	for _, m := range reContainerEnv.FindAllStringSubmatchIndex(v, -1) {
		b.WriteString(dq(v[last:m[0]]))
		b.WriteString("${" + v[m[2]:m[3]])
		if m[4] >= 0 {
			b.WriteString(":-" + dq(v[m[4]:m[5]]))
		}
		b.WriteString("}")
		last = m[1]
	}
	b.WriteString(dq(v[last:]) + `"`)
	return b.String()
}

// dq escapes s for the inside of a double-quoted shell string.
func dq(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")
	return r.Replace(s)
}

var reEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
