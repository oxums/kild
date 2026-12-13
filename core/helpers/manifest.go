package helpers

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/lu2000luk/kild/core/config"
)

// manifestJSON pins every helper by sha256. Each entry's checksum_source says
// where its digest came from; a release signs this file (docs/14-dev-release.md).
//
//go:embed manifest.json
var manifestJSON []byte

// Archive formats an artifact may come in.
const (
	TarGz = "tar.gz"
	Zip   = "zip"
	Raw   = "raw" // the download is the binary itself
)

// Artifact is one helper build for one os/arch.
type Artifact struct {
	URL      string   `json:"url"`
	SHA256   string   `json:"sha256"`
	Size     int64    `json:"size,omitempty"`     // bytes of the download; 0: trust Content-Length
	Unpacked int64    `json:"unpacked,omitempty"` // bytes of the extracted files, for the disk check
	Archive  string   `json:"archive"`
	Files    []string `json:"files"` // paths inside the archive; the first is the main binary
}

// Helper is one downloadable program.
type Helper struct {
	Name           string              `json:"name"`
	Version        string              `json:"version"`
	Description    string              `json:"description"`
	Homepage       string              `json:"homepage,omitempty"`
	ChecksumSource string              `json:"checksum_source,omitempty"`
	Platforms      map[string]Artifact `json:"platforms"` // "linux/amd64"
	Overridden     bool                `json:"overridden,omitempty"`
}

// Supported lists the helper's os/arch pairs, sorted.
func (h Helper) Supported() []string {
	out := make([]string, 0, len(h.Platforms))
	for p := range h.Platforms {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Manifest is the set of helpers a Kild release knows.
type Manifest struct {
	Schema  int      `json:"schema"`
	Helpers []Helper `json:"helpers"`
}

// Get returns the helper called name.
func (m *Manifest) Get(name string) (Helper, bool) {
	for _, h := range m.Helpers {
		if h.Name == name {
			return h, true
		}
	}
	return Helper{}, false
}

// Names lists the helpers in manifest order.
func (m *Manifest) Names() []string {
	out := make([]string, len(m.Helpers))
	for i, h := range m.Helpers {
		out[i] = h.Name
	}
	return out
}

// Embedded parses the manifest built into this binary.
func Embedded() *Manifest {
	m, err := ParseManifest(manifestJSON)
	if err != nil {
		panic("helpers: embedded manifest: " + err.Error()) // caught by TestEmbeddedManifest
	}
	return m
}

var (
	reName    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	reVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`) // also a directory name
	reSHA256  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ParseManifest decodes and validates a manifest.
func ParseManifest(b []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Schema != 1 {
		return nil, fmt.Errorf("unsupported manifest schema %d (this Kild reads schema 1)", m.Schema)
	}
	seen := map[string]bool{}
	for _, h := range m.Helpers {
		if !reName.MatchString(h.Name) || seen[h.Name] {
			return nil, fmt.Errorf("helper %q: name must be unique, lowercase letters, digits and dashes", h.Name)
		}
		seen[h.Name] = true
		if !reVersion.MatchString(h.Version) {
			return nil, fmt.Errorf("helper %s: bad version %q", h.Name, h.Version)
		}
		for p, a := range h.Platforms {
			if err := validArtifact(a); err != nil {
				return nil, fmt.Errorf("helper %s %s: %w", h.Name, p, err)
			}
		}
	}
	return &m, nil
}

func validArtifact(a Artifact) error {
	u, err := url.Parse(a.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url %q must be an absolute http(s) URL", a.URL)
	}
	if !reSHA256.MatchString(a.SHA256) {
		return fmt.Errorf("sha256 %q must be 64 lowercase hex digits", a.SHA256)
	}
	switch a.Archive {
	case TarGz, Zip:
	case Raw:
		if len(a.Files) != 1 {
			return fmt.Errorf("a raw artifact names exactly one file (the name to save it as)")
		}
	default:
		return fmt.Errorf("archive %q must be tar.gz, zip or raw", a.Archive)
	}
	if len(a.Files) == 0 {
		return fmt.Errorf("files is empty: name the binary inside the archive")
	}
	bases := map[string]bool{}
	for _, f := range a.Files {
		if !safeRel(f) {
			return fmt.Errorf("file %q must be a relative path without '..'", f)
		}
		if bases[path.Base(f)] {
			return fmt.Errorf("two files are called %q", path.Base(f))
		}
		bases[path.Base(f)] = true
	}
	if a.Size < 0 || a.Unpacked < 0 {
		return fmt.Errorf("size and unpacked must not be negative")
	}
	return nil
}

// safeRel reports whether p is a clean relative slash path that stays inside its root.
func safeRel(p string) bool {
	p = strings.TrimPrefix(p, "./")
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.Contains(p, ":") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// ---- per-helper overrides from the config system ----

type override struct{ version, url, sha256 config.StringSetting }

var overrides = map[string]override{}

func init() {
	for _, h := range Embedded().Helpers {
		g := "helpers"
		overrides[h.Name] = override{
			version: config.NewString("helpers."+h.Name+".version", "",
				config.Desc(h.Name+" version override", "Use this version of "+h.Name+" instead of the pinned "+h.Version+". Set url and sha256 too."),
				config.GroupOf(g), config.IsAdvanced()),
			url: config.NewString("helpers."+h.Name+".url", "",
				config.Desc(h.Name+" download URL override", "Download "+h.Name+" for this host from this URL (.tar.gz, .tgz, .zip, or the bare binary). Set version and sha256 too."),
				config.GroupOf(g), config.IsAdvanced()),
			sha256: config.NewString("helpers."+h.Name+".sha256", "",
				config.Desc(h.Name+" sha256 override", "The sha256 of the file at the override URL (64 hex digits). Get it from the project's checksum file or run: sha256sum <file>"),
				config.GroupOf(g), config.IsAdvanced()),
		}
	}
}

// applyOverride replaces the artifact for platform with the configured one, if any.
func applyOverride(h Helper, platform, ver, rawURL, sum string) (Helper, error) {
	if ver == "" && rawURL == "" && sum == "" {
		return h, nil
	}
	key := "helpers." + h.Name
	fail := func(why string) (Helper, error) {
		return h, &Error{Code: CodeBadOverride, Helper: h.Name,
			What: "the " + h.Name + " override in the config is invalid",
			Why:  why,
			Fix:  "set all three of " + key + ".version, " + key + ".url and " + key + ".sha256 (env KILD_HELPERS_" + envPart(h.Name) + "_VERSION/_URL/_SHA256), or clear them to use the pinned " + h.Version}
	}
	var missing []string
	for k, v := range map[string]string{"version": ver, "url": rawURL, "sha256": sum} {
		if v == "" {
			missing = append(missing, key+"."+k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fail(strings.Join(missing, " and ") + " not set: an override needs a version, a URL and its checksum")
	}
	sum = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(sum)), "sha256:")
	a := Artifact{URL: strings.TrimSpace(rawURL), SHA256: sum}
	lu := strings.ToLower(a.URL)
	switch {
	case strings.HasSuffix(lu, ".tar.gz"), strings.HasSuffix(lu, ".tgz"):
		a.Archive = TarGz
	case strings.HasSuffix(lu, ".zip"):
		a.Archive = Zip
	default:
		a.Archive = Raw
	}
	// Keep the binary names the pinned build uses; a raw download is saved under the main one's name.
	if base, ok := h.Platforms[platform]; ok {
		a.Files = base.Files
	} else if ps := h.Supported(); len(ps) > 0 {
		a.Files = h.Platforms[ps[0]].Files
	} else {
		a.Files = []string{h.Name}
	}
	if a.Archive == Raw {
		a.Files = []string{path.Base(a.Files[0])}
	}
	if !reVersion.MatchString(ver) {
		return fail(fmt.Sprintf("version %q may only hold letters, digits, '.', '_', '+' and '-' (it names a directory)", ver))
	}
	if err := validArtifact(a); err != nil {
		return fail(err.Error())
	}
	h.Version = ver
	h.Platforms = map[string]Artifact{platform: a}
	h.Overridden = true
	h.ChecksumSource = "config override"
	return h, nil
}

func envPart(name string) string { return strings.ToUpper(strings.ReplaceAll(name, "-", "_")) }
