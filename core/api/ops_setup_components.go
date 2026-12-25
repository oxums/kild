package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/store"
)

// The setup wizard proposes the components for this host (docs/12 "First
// run": "Setup wizard that inspects the host and proposes components", step 6
// "the chosen components as cards"): one default per kind, then every other
// component this build ships (D76), so a project or service can choose another
// one without anyone setting it up first.

// ComponentProposal is one component the wizard offers.
type ComponentProposal struct {
	Kind        string `json:"kind" doc:"Contract kind: c, b, bc, net, n, o, g, v, s."`
	KindTitle   string `json:"kindTitle" doc:"What the kind does, e.g. Containers."`
	Component   string `json:"component" doc:"The component, e.g. c/container."`
	Name        string `json:"name" doc:"Name the instance gets when created."`
	Why         string `json:"why" doc:"One line: why this one."`
	Default     bool   `json:"default" doc:"The kind's recommended default; the other proposals of its kind follow it and are extras projects can choose instead."`
	Recommended bool   `json:"recommended" doc:"Ticked by default: the default, and every extra that works with its default configuration while component.setup.install_all is on. False once it exists."`
	NeedsSetup  bool   `json:"needsSetup,omitempty" doc:"Needs credentials or an endpoint before it is useful, so setup never creates it; reason says what. Add it in Components."`
	Available   bool   `json:"available" doc:"False when this host can't run it; reason says why and what to do instead."`
	Reason      string `json:"reason,omitempty"`
	Existing    string `json:"existing,omitempty" doc:"Default: the kind's current default instance. Extra: an instance of this component. Creating is skipped when set."`
}

type proposalSpec struct {
	kind, title, component, name, why string
	linux                             bool   // needs Linux with cgroup v2
	kvm                               bool   // runs VMs (D357): where this machine has no KVM, needs says so
	needs                             string // non-empty: what it needs first; never created by setup
	tailscale                         bool   // uses the host's own Tailscale (D109): offered once it is installed and connected
}

// proposals are the defaults, one per kind, in the order a deployment needs them.
var proposals = []proposalSpec{
	{kind: "g", title: "Source", component: "g/github", name: "GitHub", why: "Clones public repositories, and private ones once a GitHub App is connected."},
	{kind: "b", title: "Builder", component: "b/railpack", name: "Railpack", why: "Detects how to build most apps without a Dockerfile; Dockerfiles work too.", linux: true},
	{kind: "bc", title: "Build cache", component: "bc/local", name: "Local build cache", why: "Keeps build layers on this disk, so rebuilds take seconds."},
	{kind: "c", title: "Containers", component: "c/container", name: "Containers", why: "Runs your services as containers on this host (crun or runc), no Docker needed.", linux: true},
	{kind: "net", title: "Network", component: "net/bridge", name: "Bridge network", why: "Private network between services, with outbound internet.", linux: true},
	{kind: "n", title: "Ingress", component: "n/caddy", name: "Caddy", why: "Public URLs with automatic HTTPS (Let's Encrypt, or a local CA for *.localhost).", linux: true},
	{kind: "o", title: "Telemetry", component: "o/victoria", name: "Logs and metrics", why: "Stores logs and metrics on this host (VictoriaLogs, VictoriaMetrics)."},
	{kind: "v", title: "Volumes", component: "v/dir", name: "Local volumes", why: "Persistent storage as directories on this disk."},
	{kind: "s", title: "Bucket storage", component: "s/local", name: "Local buckets", why: "S3-compatible buckets kept as files on this disk."},
	{kind: "f", title: "Functions", component: "f/deno", name: "Deno functions", why: "Runs functions written in the dashboard as Deno isolates, each with its own permissions (D13). Needs the deno binary: the component says how to install it."},
}

// extras are the other components this build ships, listed under their kind's
// default. Those without needs work with their default configuration and are
// created next to the default (component.setup.install_all); the others need
// credentials, an endpoint or host software first, so they are only listed.
// A component the build ships that is in neither table is listed as needing
// setup too: creating something unknown with empty settings is never safe.
var extras = []proposalSpec{
	{kind: "g", component: "g/upload", name: "Uploads", why: "Deploy a folder or a .tar.gz without git, from the dashboard or kild up."},
	{kind: "b", component: "b/dockerfile", name: "Dockerfile", why: "Builds the repository's Dockerfile with BuildKit; services with a Dockerfile use it.", linux: true},
	{kind: "b", component: "b/gh", name: "GitHub Actions", why: "Deploys what a GitHub Actions workflow built; pick it in a service's Build settings."},
	{kind: "b", component: "b/gl", name: "GitLab CI", why: "Deploys what a GitLab CI job built; pick it in a service's Build settings. Its token comes from the repository's g/gitlab instance (read_api, Reporter)."},
	{kind: "b", component: "b/fj", name: "Forgejo Actions", needs: "Needs Forgejo 16 or Gitea 1.25 and builders.fj.enabled on (off by default until its API is checked against a real server); a token with read:repository."},
	{kind: "bc", component: "bc/registry", name: "Registry build cache", why: "Keeps build caches in Kild's embedded registry, shared by every build node."},
	{kind: "bc", component: "bc/none", name: "No build cache", why: "Every build starts cold: for a project that must never reuse layers."},
	{kind: "bc", component: "bc/s3", name: "S3 build cache", needs: "Needs an S3 bucket and access keys."},
	{kind: "c", component: "c/docker", name: "Docker", needs: "Needs Docker or Podman running on this host, with its socket readable by kild."},
	{kind: "c", component: "c/microvm", name: "microVMs", linux: true, kvm: true, needs: "Gives every service that uses it a virtual machine with its own kernel. v/image is added with it for their volumes."},
	{kind: "c", component: deploy.ComponentVM, name: "Virtual machines", linux: true, kvm: true, needs: "Runs whole virtual machines (Add → Virtual machine) on Incus, which an admin installs first: the component lists the commands. Services keep their own backend."},
	{kind: "v", component: "v/image", name: "Disk image volumes", linux: true, needs: "Only for services on c/microvm, and added together with it. Containers keep v/dir."},
	{kind: "v", component: "v/btrfs", name: "Btrfs volumes", needs: "Needs a btrfs filesystem for the volume directory (snapshots and quotas)."},
	{kind: "v", component: "v/zfs", name: "ZFS volumes", needs: "Needs a ZFS pool: set the dataset volumes go under, e.g. tank/kild."},
	{kind: "s", component: "s/s3", name: "S3 buckets", needs: "Needs an S3-compatible endpoint, a bucket and access keys."},
	{kind: "s", component: "s/r2", name: "Cloudflare R2", needs: "Needs a Cloudflare account id and an R2 API token."},
	{kind: "f", component: "f/source", name: "Source functions", why: "Builds functions in nine languages (Node, Python, Go, Rust, PHP…) into containers that sleep when idle.", linux: true},
	{kind: "f", component: "f/oci", name: "Image functions", why: "Runs a function from any image that serves HTTP, scaled to zero when idle.", linux: true},
	{kind: "f", component: "f/workerd", name: "workerd functions", needs: "Needs the workerd binary (npm install -g workerd, or set its path in the component settings)."},
	{kind: "f", component: "f/wasm", name: "WebAssembly functions", needs: "Runs functions compiled to WebAssembly, each call in a sandbox of its own. On Linux, Kild downloads the runner for it."},
	{kind: "n", component: "n/ts", name: "Tailscale", tailscale: true,
		why: "Publishes services on your tailnet through this host's Tailscale (Funnel for the internet), with no open port."},
	{kind: "e", component: "e/ts", name: "Tailscale egress", tailscale: true,
		why: "Sends a project's traffic to tailnet machines, and out through the exit node this host uses."},
}

var setInstallAll = config.NewBool("component.setup.install_all", true,
	config.Desc("Set up every component", "Setup and “Add missing components” create, next to each kind's default, every other component this build ships that works with its default configuration "+
		"(Dockerfile and GitHub Actions builders, uploads, registry and no build cache), so projects and services can pick them without setting anything up. "+
		"Off: the setup wizard ticks only the defaults. Components that need credentials are never created for you."))

// noKVM is said before anyone chooses c/microvm on a server that cannot run it.
const noKVM = "This server has no KVM (/dev/kvm is missing), so microVMs do not start on it. A dedicated server usually has it: run sudo modprobe kvm_intel || sudo modprobe kvm_amd. " +
	"A virtual server has it only where its provider allows VMs inside (nested virtualization). Without it, c/gvisor isolates untrusted code. It can be added now, and starts once this server has KVM."

// noKVMForVMs is noKVM for c/kvm, which has nothing to fall back to.
const noKVMForVMs = "This server has no KVM (/dev/kvm is missing), so virtual machines do not start on it. A dedicated server usually has it: run sudo modprobe kvm_intel || sudo modprobe kvm_amd, then sudo systemctl restart incus. " +
	"A virtual server has it only where its provider allows VMs inside (nested virtualization): ask them, or use a dedicated server."

// isFake marks the development components (b/fake, c/fake…): kild dev starts them; setup never offers them.
func isFake(id string) bool { return strings.HasSuffix(id, "/fake") }

// buildProposals is the wizard's list for a host: defaults in kind order, each followed by the extras of its kind
// that this build ships, then components of kinds without a default. agent: the root agent runs the c, v and net defaults.
// tailscale: why the host's Tailscale can't be used (nil: installed and connected).
func buildProposals(defs []string, insts []*domain.ComponentInstance, h doctor.Host, agent, installAll bool, tailscale error) []ComponentProposal {
	known := map[string]bool{}
	titles := map[string]string{}
	for _, p := range proposals {
		titles[p.kind] = p.title
		known[p.component] = true
	}
	for _, p := range extras {
		known[p.component] = true
	}
	byKind := map[string][]proposalSpec{}
	for _, p := range extras {
		if slices.Contains(defs, p.component) {
			byKind[p.kind] = append(byKind[p.kind], p)
		}
	}
	var others []proposalSpec // shipped, but in neither table
	for _, d := range defs {
		if !known[d] && !isFake(d) {
			kind, _, _ := strings.Cut(d, "/")
			others = append(others, proposalSpec{kind: kind, component: d, name: d,
				needs: "Configure it before use: Components › Add shows the settings it needs."})
		}
	}

	propose := func(p proposalSpec, isDefault bool) ComponentProposal {
		cp := ComponentProposal{Kind: p.kind, KindTitle: or(titles[p.kind], p.kind), Component: p.component, Name: p.name, Why: p.why,
			Default: isDefault, Available: true, NeedsSetup: p.needs != ""}
		for _, in := range insts {
			if (isDefault && in.Kind == p.kind && in.IsDefault) || (!isDefault && in.Component == p.component && cp.Existing == "") {
				cp.Existing = in.ID
			}
		}
		// The root agent runs this kind (containers, volumes, network): a copy in the server could not.
		if id, ok := deploy.AgentInstance(p.kind); ok && agent && isDefault && cp.Existing == "" {
			cp.Existing, cp.Why = id, "Run by the kild agent (root) on this host. "+p.why
		}
		switch {
		case !slices.Contains(defs, p.component):
			cp.Available, cp.Reason = false, "This build of Kild doesn't include "+p.component+"."
		case h.Missing(p.component) != "": // no build for this processor (D378)
			cp.Available, cp.Reason = false, h.Missing(p.component)
		case p.linux && h.OS != "linux":
			cp.Available, cp.Reason = false, "Needs Linux (this host runs "+h.OS+"). For development, kild dev starts fake components instead."
		case p.linux && !h.CgroupV2:
			cp.Available, cp.Reason = false, "Needs cgroup v2, which this host lacks. The doctor page shows how to enable it."
		case p.tailscale && tailscale != nil:
			cp.Available, cp.Reason = false, "Uses this host's own Tailscale, which isn't ready: "+tailscale.Error()+"."
		case p.component == deploy.ComponentVM:
			cp.Reason, cp.Why = p.needs, p.needs
			if !h.KVM {
				cp.Reason = noKVMForVMs
			}
		case p.kvm && !h.KVM: // not unavailable: it can be added first and starts once KVM is there
			cp.Reason, cp.Why = noKVM, p.needs
		case p.kvm:
			cp.Reason, cp.Why = p.needs, p.needs
			if _, brought := helpers.Embedded().Get("kild-guest-kernel"); !brought {
				cp.Reason += " This version of Kild does not bring the VMs' kernel and kild-init yet: add those two files first, its docs say how."
			}
		case cp.NeedsSetup:
			cp.Reason = p.needs
			if strings.HasPrefix(p.needs, "Needs ") {
				cp.Reason += " Add it in Components once you have them."
			}
			if cp.Why == "" {
				cp.Why = p.needs
			}
		}
		cp.Recommended = cp.Available && !cp.NeedsSetup && cp.Existing == "" && (isDefault || installAll)
		return cp
	}

	out := make([]ComponentProposal, 0, len(proposals)+len(extras)+len(others))
	for _, p := range proposals {
		// A default this processor has no build of (D378) gives way to the first extra that works as it is.
		others := byKind[p.kind]
		if h.Missing(p.component) != "" {
			if i := slices.IndexFunc(others, func(x proposalSpec) bool { return x.needs == "" && !x.tailscale && h.Missing(x.component) == "" }); i >= 0 {
				rest := slices.Delete(slices.Clone(others), i, i+1)
				p, others = others[i], append(rest, p)
			}
		}
		out = append(out, propose(p, true))
		for _, x := range others {
			out = append(out, propose(x, false))
		}
	}
	for _, p := range extras { // extras of a kind with no default (e/ts)
		if _, ok := titles[p.kind]; !ok && slices.Contains(defs, p.component) {
			out = append(out, propose(p, false))
		}
	}
	for _, p := range others {
		out = append(out, propose(p, false))
	}
	return out
}

func (s *Server) componentProposals(ctx context.Context) ([]ComponentProposal, error) {
	insts, err := s.st.ListComponentInstances(ctx, "")
	if err != nil {
		return nil, err
	}
	var defs []string
	if s.host != nil {
		for _, d := range s.host.Definitions() {
			defs = append(defs, d.ID)
		}
	}
	probe := doctorProbe()
	var ts error
	if slices.Contains(defs, "n/ts") || slices.Contains(defs, "e/ts") {
		st, err := probe.TailscaleStatus(ctx, doctor.TailscaleClient(s.cfg))
		if err == nil {
			err = st.Up()
		}
		ts = err
	}
	return buildProposals(defs, insts, probe.Host(s.dataDir), s.agent != nil, setInstallAll.Get(s.cfg, config.Instance), ts), nil
}

// ComponentApplyResult is what happened to one requested component.
type ComponentApplyResult struct {
	Component string `json:"component"`
	ID        string `json:"id,omitempty" doc:"The instance, created or existing."`
	Status    string `json:"status" enum:"created,existing,failed"`
	Error     string `json:"error,omitempty" doc:"What went wrong, with the fix."`
}

func (s *Server) registerSetupComponents() {
	tags := []string{"Setup"}
	huma.Register(s.api, huma.Operation{OperationID: "setup-component-proposals", Method: http.MethodGet, Path: "/v1/setup/components", Tags: tags,
		Summary: "Recommended components for this host (admins)",
		Description: "Each kind's default, followed by the other components of the kind this build ships, checked against this host (Linux, cgroup v2). " +
			"`recommended` marks what the wizard ticks; `needsSetup` marks components that need credentials or an endpoint and are never created here. " +
			"`existing` names the instance that is already there."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ComponentProposal }, error) {
			if _, err := s.instanceAdmin(ctx, authz.Read); err != nil {
				return nil, s.fail(err)
			}
			out, err := s.componentProposals(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []ComponentProposal }{out}, nil
		})

	type applyIn struct {
		Body struct {
			Components []string `json:"components" doc:"Components to create with their default configuration, e.g. [\"c/container\", \"n/caddy\"]. A kind's default proposal (or a component not proposed) becomes its default unless the kind already has one; extras never do." minItems:"1" maxItems:"64"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "setup-apply-components", Method: http.MethodPost, Path: "/v1/setup/components", Tags: tags,
		Summary: "Create the chosen components (admins)",
		Description: "Creates one instance per component with its default configuration, defaults before extras. A kind's default is skipped when the kind already has one, " +
			"an extra when an instance of it exists (status existing). A created default becomes the default of its kind; extras never do. One failure doesn't stop the others; each failed item says why and how to fix it."},
		func(ctx context.Context, in *applyIn) (*struct{ Body []ComponentApplyResult }, error) {
			out, err := s.applyComponents(ctx, func([]ComponentProposal) []string { return in.Body.Components })
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []ComponentApplyResult }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "add-missing-components", Method: http.MethodPost, Path: "/v1/components/add-missing", Tags: []string{"Components"},
		Summary: "Add the components this build ships that are missing (admins)",
		Description: "For installs set up before every component was offered: creates each available proposal that doesn't exist yet and works with its default configuration " +
			"(each kind's default, and the extras), as setup does. Idempotent: a second call creates nothing. Components that need credentials are left out; add them in Components."},
		func(ctx context.Context, _ *empty) (*struct{ Body []ComponentApplyResult }, error) {
			out, err := s.applyComponents(ctx, func(props []ComponentProposal) []string {
				var want []string
				for _, p := range props {
					if p.Available && !p.NeedsSetup && p.Existing == "" {
						want = append(want, p.Component)
					}
				}
				return want
			})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body []ComponentApplyResult }{out}, nil
		})
}

// applyComponents creates what pick chooses from the current proposals in proposal order (defaults first), answering in pick's order.
func (s *Server) applyComponents(ctx context.Context, pick func([]ComponentProposal) []string) ([]ComponentApplyResult, error) {
	p, err := s.instanceAdmin(ctx, authz.Manage)
	if err != nil {
		return nil, err
	}
	if s.host == nil {
		return nil, problem(http.StatusServiceUnavailable, "unavailable", "Components not running", "This server runs without a component host.")
	}
	props, err := s.componentProposals(ctx)
	if err != nil {
		return nil, err
	}
	want := pick(props)
	rank := func(i int) int {
		if r := slices.IndexFunc(props, func(p ComponentProposal) bool { return p.Component == want[i] }); r >= 0 {
			return r
		}
		return len(props) // not proposed: after the rest
	}
	idx := make([]int, len(want))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return rank(a) - rank(b) })
	ctx = store.WithActor(ctx, p.User.ID)
	out := make([]ComponentApplyResult, len(want)) // answered in request order
	for _, i := range idx {
		out[i] = s.applyComponent(ctx, props, want[i])
	}
	return out, nil
}

// applyComponent creates c unless it exists (a default: its kind has a default; an extra: an instance of it). A default
// (or a component setup doesn't propose) becomes the default of a kind without one. It records what it created in props so later items see it.
func (s *Server) applyComponent(ctx context.Context, props []ComponentProposal, c string) ComponentApplyResult {
	r := ComponentApplyResult{Component: c, Status: "failed"}
	kind, _, _ := strings.Cut(c, "/")
	name, isDefault, kindDefault := c, true, ""
	for _, p := range props {
		if p.Kind == kind && p.Default {
			kindDefault = p.Existing
		}
		if p.Component != c {
			continue
		}
		name, isDefault = p.Name, p.Default
		switch {
		case !p.Available, p.NeedsSetup:
			r.Error = p.Reason
			return r
		case !p.Default && p.Existing != "":
			r.ID, r.Status = p.Existing, "existing"
			return r
		}
	}
	if isDefault && kindDefault != "" { // a default, or a component setup doesn't propose: one per kind
		r.ID, r.Status = kindDefault, "existing"
		return r
	}
	snap, err := s.host.Create(ctx, component.CreateRequest{ID: domain.NewID(domain.PrefixComponent), Component: c, Name: name, Config: json.RawMessage(`{}`)})
	if err != nil {
		r.Error = err.Error() + ". Create it by hand in Components › Add, where its settings form shows what it needs."
		return r
	}
	r.ID, r.Status = snap.ID, "created"
	for i := range props {
		if props[i].Component == c {
			props[i].Existing = snap.ID
		}
	}
	if isDefault && kindDefault == "" { // extras never take over: the kind's default stays the proposal's
		if err := s.st.SetDefaultComponentInstance(ctx, kind, snap.ID); err != nil {
			r.Error = "created, but couldn't make it the default: " + err.Error() + ". Use Components › " + name + " › Make default."
			return r
		}
		for i := range props {
			if props[i].Kind == kind && props[i].Default {
				props[i].Existing = snap.ID
			}
		}
	}
	if snap.State == component.StateDegraded {
		r.Error = "created, but it isn't healthy yet: " + doctor.Redact(snap.Reason) + ". The doctor page and its logs say why."
	}
	return r
}
