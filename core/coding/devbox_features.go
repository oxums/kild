package coding

// Dev container features in a dev box (D293). A feature is a folder with
// install.sh and devcontainer-feature.json, published as an OCI artifact
// (https://containers.dev/implementors/features-distribution/: an OCI image
// manifest whose layer, application/vnd.devcontainers.layer.v1+tar, is the
// folder) or kept in the repository under .devcontainer (./name).
//
// Kild fetches the artifact itself (only references devbox.features.allow
// lets in), reads its metadata, refuses one that asks for privileges a
// sandbox never grants, and runs install.sh as root inside the dev box with
// the options as environment variables (the spec's name rule) and
// _REMOTE_USER, _CONTAINER_USER and their homes, in the order installsAfter,
// dependsOn and overrideFeatureInstallOrder give. Installing in the running
// box instead of as image layers keeps one path for image and Dockerfile
// dev boxes; a prebuild keeps the result in its snapshot.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/image"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/sandbox"

	"github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// FeatureLayer is the media type of a feature's folder in its OCI artifact.
const FeatureLayer = "application/vnd.devcontainers.layer.v1+tar"

// FeatureMeta is what Kild reads of devcontainer-feature.json.
type FeatureMeta struct {
	ID            string                     `json:"id"`
	Version       string                     `json:"version"`
	Name          string                     `json:"name"`
	Options       map[string]FeatureOption   `json:"options"`
	ContainerEnv  map[string]string          `json:"containerEnv"`
	Privileged    bool                       `json:"privileged"`
	Init          bool                       `json:"init"`
	CapAdd        []string                   `json:"capAdd"`
	SecurityOpt   []string                   `json:"securityOpt"`
	Entrypoint    string                     `json:"entrypoint"`
	Mounts        []json.RawMessage          `json:"mounts"`
	InstallsAfter []string                   `json:"installsAfter"`
	DependsOn     map[string]json.RawMessage `json:"dependsOn"`
	OnCreate      *DevLifecycle              `json:"onCreateCommand"`
	UpdateContent *DevLifecycle              `json:"updateContentCommand"`
	PostCreate    *DevLifecycle              `json:"postCreateCommand"`
	PostStart     *DevLifecycle              `json:"postStartCommand"`
}

// FeatureOption is one declared option.
type FeatureOption struct {
	Type    string `json:"type"`
	Default any    `json:"default"`
}

// privileges lists what meta asks for that a dev box never grants.
func (m *FeatureMeta) privileges() []string {
	var out []string
	if m.Privileged {
		out = append(out, "privileged")
	}
	if len(m.CapAdd) > 0 {
		out = append(out, "capAdd "+strings.Join(m.CapAdd, ","))
	}
	if len(m.SecurityOpt) > 0 {
		out = append(out, "securityOpt "+strings.Join(m.SecurityOpt, ","))
	}
	if len(m.Mounts) > 0 {
		out = append(out, "mounts")
	}
	if m.Entrypoint != "" {
		out = append(out, "entrypoint")
	}
	return out
}

// Feature is a feature ready to install.
type Feature struct {
	Ref  string
	Meta FeatureMeta
	Env  map[string]string // its options as install.sh sees them
	Tar  []byte            // the folder (OCI layer); nil for a local feature
	Dir  string            // a local feature's folder in the checkout
}

var reFeatureRef = regexp.MustCompile(`^[A-Za-z0-9._/:@+-]+$`)
var reNonWord = regexp.MustCompile(`[^\w_]`)
var reLeadDigits = regexp.MustCompile(`^[\d_]+`)

// OptionEnv is the spec's option name rule:
// str.replace(/[^\w_]/g, '_').replace(/^[\d_]+/g, '_').toUpperCase().
func OptionEnv(name string) string {
	return strings.ToUpper(reLeadDigits.ReplaceAllString(reNonWord.ReplaceAllString(name, "_"), "_"))
}

// optionEnv is the options of f as environment variables: each given one,
// then every declared default not given.
func optionEnv(meta FeatureMeta, given map[string]any) map[string]string {
	out := map[string]string{}
	str := func(v any) string {
		switch x := v.(type) {
		case string:
			return x
		case nil:
			return ""
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	for k, o := range meta.Options {
		if o.Default != nil {
			out[OptionEnv(k)] = str(o.Default)
		}
	}
	for k, v := range given {
		out[OptionEnv(k)] = str(v)
	}
	return out
}

// allowed reports whether ref matches one of the patterns (a trailing *
// matches any rest; otherwise the reference without its version must match).
// A reference that is resolved to something else than it reads as (.. segments,
// %2e, ?) never matches: it would get around the list.
func allowed(ref string, patterns []string) bool {
	id := featureID(ref)
	if !reFeatureRef.MatchString(ref) || slices.Contains(strings.Split(id, "/"), "..") {
		return false
	}
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if strings.HasSuffix(p, "*") && strings.HasPrefix(id, strings.TrimSuffix(p, "*")) || p == id {
			return true
		}
	}
	return false
}

// FetchFeature fetches an OCI feature's folder as a tar (Devboxes.Fetch; tests replace it).
type FetchFeature func(ctx context.Context, ref string, maxBytes int64) ([]byte, error)

// fetchOCI resolves ref with its login, if there is one (public registries
// hand out a pull token without), reads its manifest and returns the feature layer, digest checked.
func (d *Devboxes) fetchOCI(ctx context.Context, ref string, maxBytes int64) ([]byte, error) {
	if !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") && !strings.Contains(ref, "@") {
		ref += ":latest"
	}
	auth := docker.NewDockerAuthorizer(docker.WithAuthCreds(func(host string) (string, string, error) {
		if d.Login == nil || image.LoginHost(host) != image.LoginHost(strings.SplitN(ref, "/", 2)[0]) {
			return "", "", nil
		}
		user, password := d.Login(ctx, ref)
		return user, password, nil
	}))
	r := docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(docker.WithPlainHTTP(docker.MatchLocalhost), docker.WithAuthorizer(auth))})
	name, desc, err := r.Resolve(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("could not find feature %s: %w. Check the name and version on https://containers.dev/features", ref, err)
	}
	f, err := r.Fetcher(ctx, name)
	if err != nil {
		return nil, err
	}
	read := func(d ocispec.Descriptor, limit int64) ([]byte, error) {
		if d.Size > limit {
			return nil, fmt.Errorf("feature %s: %d bytes is more than devbox.features.max_bytes (%d)", ref, d.Size, limit)
		}
		rc, err := f.Fetch(ctx, d)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, fmt.Errorf("feature %s is larger than devbox.features.max_bytes (%d)", ref, limit)
		}
		if d.Digest != "" && digest.FromBytes(b) != d.Digest {
			return nil, fmt.Errorf("feature %s: the registry sent content that does not match its digest %s", ref, d.Digest)
		}
		return b, nil
	}
	raw, err := read(desc, 4<<20)
	if err != nil {
		return nil, err
	}
	var man ocispec.Manifest
	if err := json.Unmarshal(raw, &man); err != nil {
		return nil, fmt.Errorf("feature %s: its manifest is not an OCI image manifest: %w", ref, err)
	}
	for _, l := range man.Layers {
		if l.MediaType == FeatureLayer {
			return read(l, maxBytes)
		}
	}
	return nil, fmt.Errorf("%s is not a dev container feature: its manifest has no %s layer", ref, FeatureLayer)
}

// metaFromTar reads devcontainer-feature.json out of a feature's folder.
func metaFromTar(ref string, b []byte) (FeatureMeta, error) {
	var m FeatureMeta
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return m, fmt.Errorf("feature %s has no devcontainer-feature.json", ref)
		}
		if err != nil {
			return m, fmt.Errorf("feature %s: not a tar archive: %w", ref, err)
		}
		if path.Clean(strings.TrimPrefix(h.Name, "./")) == "devcontainer-feature.json" {
			raw, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return m, err
			}
			if err := json.Unmarshal(stripJSONC(raw), &m); err != nil {
				return m, fmt.Errorf("feature %s: devcontainer-feature.json is not valid: %w", ref, err)
			}
			return m, nil
		}
	}
}

// orderInstall sorts features so each comes after what it installsAfter or
// dependsOn (among those listed), keeping the given order otherwise. A
// dependsOn on a feature not listed is refused (Kild does not add features
// on its own), and so is a cycle.
func orderInstall(fs []*Feature) ([]*Feature, error) {
	idx := map[string]int{}
	for i, f := range fs {
		idx[featureID(f.Ref)] = i
	}
	after := make([][]int, len(fs))
	for i, f := range fs {
		deps := slicesOf(f.Meta.InstallsAfter)
		for d := range f.Meta.DependsOn {
			if _, ok := idx[featureID(d)]; !ok {
				return nil, fmt.Errorf("feature %s depends on %s: add it to features in devcontainer.json", f.Ref, d)
			}
			deps = append(deps, d)
		}
		for _, d := range deps {
			if j, ok := idx[featureID(d)]; ok && j != i {
				after[i] = append(after[i], j)
			}
		}
	}
	done := make([]bool, len(fs))
	var out []*Feature
	for len(out) < len(fs) {
		progressed := false
		for i, f := range fs {
			if done[i] {
				continue
			}
			ready := true
			for _, j := range after[i] {
				ready = ready && done[j]
			}
			if ready {
				done[i], progressed = true, true
				out = append(out, f)
			}
		}
		if !progressed {
			var left []string
			for i, f := range fs {
				if !done[i] {
					left = append(left, f.Ref)
				}
			}
			sort.Strings(left)
			return nil, fmt.Errorf("features %s wait for each other (installsAfter or dependsOn in a cycle): set overrideFeatureInstallOrder", strings.Join(left, ", "))
		}
	}
	return out, nil
}

func slicesOf(s []string) []string { return append([]string(nil), s...) }

// installScript runs one feature's install.sh as root, from dir.
const installScript = `set -e
if [ "$(id -u)" != 0 ]; then echo "Features install as root, and this image runs commands as $(id -un). Use an image whose default user is root (set remoteUser for yourself), or remove the features." >&2; exit 97; fi
home() { getent passwd "$1" 2>/dev/null | cut -d: -f6; }
export _REMOTE_USER_HOME="$(home "$_REMOTE_USER")" _CONTAINER_USER_HOME="$(home "$_CONTAINER_USER")"
cd "$KILD_FEATURE_DIR"
chmod +x ./install.sh
./install.sh`

// features installs the configuration's features (the "features" step) and
// writes the dev box's profile: the features' containerEnv and remoteEnv.
func (x *devRun) features() error {
	r, dc := x.r, x.r.Config
	dc.FeatureOnCreate, dc.FeatureUpdateContent, dc.FeaturePostCreate, dc.FeaturePostStart = nil, nil, nil, nil
	r.Profile = nil
	if len(dc.Features) > 0 {
		if err := x.step(DevSettingUp, "features", fmt.Sprintf("Installing %d features.", len(dc.Features))); err != nil {
			return err
		}
		fs, err := x.resolveFeatures()
		if err != nil {
			return err
		}
		user := firstNonEmpty(dc.ContainerUser, "root")
		for i, f := range fs {
			x.logf("Installing %s.", f.Ref)
			env := map[string]string{"_REMOTE_USER": firstNonEmpty(dc.RemoteUser, user), "_CONTAINER_USER": user, "KILD_FEATURE_DIR": f.Dir}
			for k, v := range f.Env {
				env[k] = v
			}
			if f.Tar != nil {
				dir := "/tmp/kild-features/" + strconv.Itoa(i)
				res, err := x.d.Boxes.Run(x.ctx, r.SandboxID, sandbox.SandboxExec{Args: []string{"/bin/sh", "-c", `rm -rf "$1" && mkdir -p "$1" && cat > "$1.tar" && tar -xf "$1.tar" -C "$1" && rm -f "$1.tar"`, "kild", dir},
					Stdin: string(f.Tar), TimeoutMs: x.timeLeft()})
				if err == nil && res.ExitCode != 0 {
					err = fmt.Errorf("exit %d: %s", res.ExitCode, tail(res.Stderr, 300))
				}
				if err != nil {
					return fmt.Errorf("could not unpack feature %s in the dev box (it needs tar): %w", f.Ref, err)
				}
				env["KILD_FEATURE_DIR"] = dir
			}
			if _, err := x.exec("", installScript, nil, env); err != nil {
				return fmt.Errorf("feature %s did not install (%w)", f.Ref, err)
			}
			for _, k := range sortedKeys(f.Meta.ContainerEnv) {
				r.Profile = append(r.Profile, "export "+k+`="`+dqKeep(f.Meta.ContainerEnv[k])+`"`)
			}
			for _, h := range []struct {
				l   *DevLifecycle
				out *[]DevLifecycle
			}{{f.Meta.OnCreate, &dc.FeatureOnCreate}, {f.Meta.UpdateContent, &dc.FeatureUpdateContent}, {f.Meta.PostCreate, &dc.FeaturePostCreate}, {f.Meta.PostStart, &dc.FeaturePostStart}} {
				if !h.l.Empty() {
					*h.out = append(*h.out, *h.l)
				}
			}
		}
	}
	for _, k := range sortedKeys(dc.RemoteEnv) {
		r.Profile = append(r.Profile, envLine(k, dc.RemoteEnv[k]))
	}
	if len(r.Profile) == 0 {
		return nil
	}
	_, err := x.exec("", `p=/etc/profile.d/kild-devbox.sh; mkdir -p /etc/profile.d && printf '%s\n' "$KILD_PROFILE" > "$p.new" && mv "$p.new" "$p"`, nil,
		map[string]string{"KILD_PROFILE": strings.Join(r.Profile, "\n")})
	if err != nil {
		return fmt.Errorf("could not write the dev box's environment to /etc/profile.d (it needs root): %w", err)
	}
	return nil
}

// resolveFeatures fetches each feature (or reads a local one), checks it is
// allowed and asks for no privileges, and orders them for install.
func (x *devRun) resolveFeatures() ([]*Feature, error) {
	r, dc := x.r, x.r.Config
	chain := x.env.chain()
	allow := strings.Split(SetDevFeaturesAllow.Get(x.d.Config, chain), ",")
	limit := int64(SetDevFeaturesMax.Get(x.d.Config, chain))
	var fs []*Feature
	for _, df := range dc.Features {
		f := &Feature{Ref: df.Ref}
		if local, ok := strings.CutPrefix(df.Ref, "./"); ok {
			f.Dir = path.Join(r.checkout(), local)
			res, err := x.d.Boxes.Run(x.ctx, r.SandboxID, sandbox.SandboxExec{Args: []string{"cat", "--", f.Dir + "/devcontainer-feature.json"}, TimeoutMs: 30_000})
			if err == nil && res.ExitCode != 0 {
				err = errors.New(tail(res.Stderr, 300))
			}
			if err != nil {
				return nil, fmt.Errorf("could not read local feature %s: %w", df.Ref, err)
			}
			if err := json.Unmarshal(stripJSONC([]byte(res.Stdout)), &f.Meta); err != nil {
				return nil, fmt.Errorf("feature %s: devcontainer-feature.json is not valid: %w", df.Ref, err)
			}
		} else {
			if !allowed(df.Ref, allow) {
				return nil, fmt.Errorf("feature %s is not allowed here (devbox.features.allow: %s). Ask an admin to add it, or remove it from devcontainer.json",
					df.Ref, SetDevFeaturesAllow.Get(x.d.Config, chain))
			}
			tarball, err := x.d.Fetch(registry.InProject(x.ctx, x.env.sandbox().ProjectID), df.Ref, limit)
			if err != nil {
				return nil, err
			}
			if f.Meta, err = metaFromTar(df.Ref, tarball); err != nil {
				return nil, err
			}
			f.Tar = tarball
		}
		if p := f.Meta.privileges(); len(p) > 0 {
			return nil, fmt.Errorf("feature %s asks for %s, which dev boxes never grant (they run without extra privileges): remove it from devcontainer.json", df.Ref, strings.Join(p, ", "))
		}
		if f.Meta.Init {
			x.logf("Note: feature %s asks for an init process; Kild runs its own as PID 1.", df.Ref)
		}
		f.Env = optionEnv(f.Meta, df.Options)
		fs = append(fs, f)
	}
	return orderInstall(fs)
}

// dqKeep escapes s for a double-quoted shell string but keeps $ references
// (a feature's containerEnv such as PATH=/opt/x/bin:${PATH}).
func dqKeep(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`").Replace(s)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
