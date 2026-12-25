package doctor

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lu2000luk/kild/sdk/go/require"
)

// Part is one line of "What works on this machine": the parts of Kild that are
// programs or images of others, which are not built for every processor.
type Part struct {
	Title  string `json:"title" doc:"The feature, e.g. Deno functions."`
	Works  bool   `json:"works" doc:"Whether it works on this machine."`
	Detail string `json:"detail,omitempty" doc:"Works: what to know. Does not: why, and what to use instead."`

	components []string // what cannot be added while it does not work
	own        string   // the setting that names a program of the admin's own
}

// part is how Kild knows whether a Part works here. A part without arch,
// helpers and program works everywhere.
type part struct {
	title      string
	components []string
	arch       []string            // works on these only
	helpers    []string            // works where core/helpers has a build of all of them: pinning one switches the part on
	program    require.Requirement // works too where this program is installed: somebody built it
	own        string
	why        string
	instead    string
	know       string // said where it works
}

var most = []string{"amd64", "arm64"}

// parts is checked by hand against each project's release page and registry
// (2026-12-23, docs/01-decisions.md D378). It is asked only on machines that
// are neither amd64 nor arm64, so a mistake here never takes something away there.
var parts = []part{
	{title: "Containers, networks and volumes"},
	{title: "Public addresses with HTTPS"},
	{title: "Builds from a Dockerfile", components: []string{"b/dockerfile"}, helpers: []string{"buildkit"},
		why: "This version of Kild has no BuildKit for this processor.", instead: "Build with GitHub Actions, or deploy images."},
	{title: "Builds without a Dockerfile", components: []string{"b/railpack"}, arch: most,
		why: "Railpack is published for x86-64 and arm64 only.", instead: "Add a Dockerfile to the repository, or build with GitHub Actions."},
	{title: "Nixpacks builds", components: []string{"b/nixpacks"}, arch: most, program: require.Requirement{Binaries: []string{"nixpacks"}, Paths: []string{"~/.local/bin/nixpacks"}}, own: "binary",
		why: "Nixpacks is published for x86-64 and arm64 only.", instead: "Add a Dockerfile to the repository."},
	{title: "Static sites", know: "Upload the built files. To build a site from its repository, set its Build image to one with a build for this processor, such as alpine:3: Kild's default is a Node.js image, which has none."},
	{title: "Logs, metrics and traces", components: []string{"o/victoria"}, helpers: []string{"victoria-logs", "victoria-metrics", "victoria-traces"}, own: "logsSha256",
		why:     "VictoriaMetrics publishes no builds for this processor, and this version of Kild brings none of its own.",
		instead: "Kild runs without them, and keeps nothing. Builds of your own can be named in helpers.victoria-logs.url, helpers.victoria-metrics.url and helpers.victoria-traces.url, with the version and sha256 next to each."},
	{title: "Functions built into images", know: "Python, Go, Rust, PHP and Ruby. The official images of Node.js, Bun, Java and .NET have no build for this processor."},
	{title: "Deno functions", components: []string{"f/deno"}, arch: most, program: require.Requirement{Binaries: []string{"deno"}, Paths: []string{"~/.deno/bin/deno"}}, own: "binary",
		why: "Deno is published for x86-64 and arm64 only.", instead: "Write the function in Python, Go, Rust, PHP or Ruby."},
	{title: "workerd functions", components: []string{"f/workerd"}, arch: most, program: require.Requirement{Binaries: []string{"workerd"}, Paths: []string{"~/.local/bin/workerd"}}, own: "binary",
		why: "workerd is published for x86-64 and arm64 only.", instead: "Write the function in Python, Go, Rust, PHP or Ruby."},
	{title: "WebAssembly functions", components: []string{"f/wasm"}, helpers: []string{"f-wasm"}, program: require.Requirement{Binaries: []string{"f-wasm"}, Paths: []string{"~/.local/bin/f-wasm"}}, own: "binary",
		why: "Kild's runner for them is not built for this processor: its sandbox has not been tested on one.", instead: "Write the function in Python, Go, Rust, PHP or Ruby."},
	{title: "Sandboxes and coding agents", arch: []string{"amd64"},
		why:     "They run in gVisor, which does not exist for this processor, and Kild's own images for them exist for x86-64 only.",
		instead: "Add an x86-64 node: new ones run there by themselves. Here they can run as ordinary containers, for code you trust: set sandbox.backend to agent:container, and sandbox.image to an image with a build, such as debian:trixie."},
	{title: "Dev boxes", arch: most,
		why: "Their image and their browser editor are published for x86-64 and arm64 only.", instead: "Create them on an x86-64 or arm64 node. Here they have a terminal and SSH, once sandbox.backend is agent:container and devbox.default_image names an image with git and curl for this processor, such as buildpack-deps:trixie."},
	{title: "Highly available Postgres", arch: most,
		why: "Kild's image for it exists for x86-64 and arm64 only.", instead: "Use a single Postgres with backups: its official image has a build."},
	{title: "Connection pooling for Postgres", arch: most,
		why: "The image of PgBouncer exists for x86-64 and arm64 only.", instead: "Connect to the database directly, and raise its Max connections when they run out."},
	{title: "Image scanning", helpers: []string{"syft", "grype"},
		why: "Grype is published for x86-64 and arm64 only.", instead: "Scan the image where it is built, for example in GitHub Actions."},
	{title: "gVisor isolation", components: []string{"c/gvisor"}, arch: most,
		why: "gVisor does not exist for this processor.", instead: "Use c/container, and run code you do not trust on an x86-64 or arm64 machine."},
	{title: "microVMs", components: []string{"c/microvm", "v/image"}, arch: most,
		why: "Firecracker does not exist for this processor.", instead: "Use c/container, and run code you do not trust on an x86-64 or arm64 machine."},
	{title: "Cloudflare Tunnel", arch: most, program: require.Requirement{Binaries: []string{"cloudflared"}},
		why: "cloudflared is published for x86-64 and arm64 only.", instead: "Run cloudflared on another machine and set the component's Connector to external, or use Caddy."},
	{title: "Envoy router", arch: most, program: require.Requirement{Binaries: []string{"envoy"}},
		why: "Envoy is published for x86-64 and arm64 only.", instead: "Use Caddy, NGINX or Traefik, which have builds."},
}

// Parts is what works on this machine; nil where everything does (amd64,
// arm64) and where Kild runs nothing real (not Linux).
func (p *Probe) Parts() []Part {
	if p.GOOS != "linux" || slices.Contains(most, p.GOARCH) {
		return nil
	}
	out := make([]Part, len(parts))
	for i, s := range parts {
		works := len(s.arch) == 0 || slices.Contains(s.arch, p.GOARCH)
		for _, h := range s.helpers {
			works = works && p.Helper != nil && p.Helper(h)
		}
		if !works && len(s.program.Binaries) > 0 && p.LookPath != nil {
			works = require.Detect(context.Background(), s.program, require.LookFunc(p.LookPath), nil).Met
		}
		out[i] = Part{Title: s.title, Works: works, Detail: s.know, components: s.components, own: s.own}
		if !works {
			out[i].Detail = strings.TrimSpace(s.why + " " + s.instead)
		}
	}
	return out
}

// Missing says why component cannot run on this machine and what to use
// instead, "" when it can.
func (h Host) Missing(component string) string {
	m, _ := h.missing(component)
	return m
}

// Refuse is Missing for a component about to be added with settings: naming a
// program of one's own in them is how to run it anyway.
func (h Host) Refuse(component string, settings map[string]any) string {
	why, own := h.missing(component)
	if v, _ := settings[own].(string); own != "" && v != "" && !(own == "binary" && !strings.ContainsAny(v, `/\`)) {
		return ""
	}
	return why
}

// MissingOn is Missing for another machine, of which only the processor is known.
func MissingOn(arch, component string) string {
	if arch == "" { // it never said
		return ""
	}
	return Host{parts: (&Probe{GOOS: "linux", GOARCH: arch}).Parts()}.Missing(component)
}

func (h Host) missing(component string) (why, own string) {
	for _, p := range h.parts {
		if !p.Works && slices.Contains(p.components, component) {
			return p.Detail, p.own
		}
	}
	return "", ""
}

// partsCheck is the doctor's row of them.
func partsCheck(ps []Part) Check {
	n := 0
	for _, p := range ps {
		if p.Works {
			n++
		}
	}
	c := Check{ID: "host.parts", Group: GroupHost, Title: "What works on this machine", Status: OK, Value: plural(n, "part"), Parts: ps}
	if n < len(ps) {
		c.Status, c.Value = Warn, fmt.Sprintf("%d of %d parts", n, len(ps))
		c.Detail = "Some parts of Kild are programs or images of others that are not built for this processor. They are switched off here, and each says what to use instead."
		c.Fix = "Nothing has to be fixed. For what is missing, use what its line names, or add an x86-64 or arm64 machine as a node, set the service's Architecture to that processor, and place it there."
	}
	return c
}
