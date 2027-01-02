// Package doctor inspects the host Kild runs on and reports each finding as a
// check with a status, what was found, why it matters and the exact fix
// (docs/12-ui-ux.md "Doctor page", "First run" step 2). The setup wizard's
// host chips, the doctor page, `kild doctor` and the diagnostic bundle all
// read the same Report.
//
// Everything the checks touch goes through Probe, so tests run them against a
// fake /proc, /sys and /etc on any OS.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/helpers"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/tailscale"

	"github.com/lu2000luk/kild/core/initsys"
)

// Settings (the config system: nothing below is hard-coded).
var (
	SetDiskWarn = config.NewInt("doctor.disk.warn_free", 10<<30,
		config.Desc("Low disk warning", "Warn when the data directory's disk has less free space than this (images, logs and builds need room)."),
		config.UnitOf("bytes"), config.Range(0, 1<<44), config.GroupOf("doctor"))
	SetDiskFail = config.NewInt("doctor.disk.fail_free", 1<<30,
		config.Desc("Disk space minimum", "Fail the disk check below this much free space."),
		config.UnitOf("bytes"), config.Range(0, 1<<44), config.GroupOf("doctor"))
	SetMemWarn = config.NewInt("doctor.memory.warn_total", 1<<30,
		config.Desc("Low memory warning", "Warn when the host has less memory than this."),
		config.UnitOf("bytes"), config.Range(0, 1<<44), config.GroupOf("doctor"))
	SetMemFail = config.NewInt("doctor.memory.fail_total", 512<<20,
		config.Desc("Memory minimum", "Fail the memory check below this much memory."),
		config.UnitOf("bytes"), config.Range(0, 1<<44), config.GroupOf("doctor"))
	SetPorts = config.NewString("doctor.ports", "80,443",
		config.Desc("Ingress ports", "Comma-separated ports the ingress needs free (or already held by Kild's ingress)."), config.GroupOf("doctor"))
	SetIPURLs = config.NewString("doctor.public_ip.urls", "https://api.ipify.org,https://ifconfig.me/ip,https://icanhazip.com",
		config.Desc("Public IP lookup", "Comma-separated URLs that answer with the caller's address in plain text, tried in order. Empty: skip the public address check."),
		config.GroupOf("doctor"), config.IsAdvanced())
	SetNetTimeout = config.NewDuration("doctor.network.timeout", 5*time.Second,
		config.Desc("Network check timeout", "How long each network check (public address, DNS) may take."),
		config.UnitOf("ms"), config.Range(100, 120_000), config.GroupOf("doctor"))
	SetIngressProcs = config.NewString("doctor.ingress.processes", "kild,caddy",
		config.Desc("Ingress process names", "Processes that may hold the ingress ports without a warning (Kild's own ingress)."),
		config.GroupOf("doctor"), config.IsAdvanced())
)

// Status of a check.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip" // could not be checked here (another OS, no network…)
)

// Groups of checks.
const (
	GroupHost       = "host"
	GroupNetwork    = "network"
	GroupComponents = "components"
)

// Check is one finding.
type Check struct {
	ID     string `json:"id" doc:"Stable id, e.g. host.memory."`
	Group  string `json:"group" enum:"host,network,components"`
	Title  string `json:"title" doc:"What was checked, e.g. Memory."`
	Status Status `json:"status" enum:"ok,warn,fail,skip"`
	Value  string `json:"value,omitempty" doc:"What was found, short: 7.8 GB, 2 GB free, Ubuntu 24.04."`
	Detail string `json:"detail,omitempty" doc:"What it means and why it matters."`
	Fix    string `json:"fix,omitempty" doc:"How to fix it, as prose; may name a setting. The runnable part is in command."`
	// Command is never prose: the UI's and CLI's copy actions copy only this.
	Command string `json:"command,omitempty" doc:"The exact shell command that fixes it, nothing else; copy buttons copy only this."`
	Parts   []Part `json:"parts,omitempty" doc:"host.parts, on processors Kild's parts are not all built for: each one, and what to use instead of the missing ones."`
	// Offer is set where the check is made, never guessed from Command, and
	// never sent: only this machine's own report may run its commands (D149).
	Offer Offer `json:"-"`
}

// Offer says whether kild doctor may offer to run a check's Command on this machine.
type Offer int

const (
	// OfferNone: print it only. It needs editing first, a reboot or another
	// machine, only shows something, deletes something, or may clash.
	OfferNone Offer = iota
	// OfferYes: ask, Yes preselected.
	OfferYes
	// OfferNo: ask, No preselected (it stops something someone else runs).
	OfferNo
)

// Host is what the host is, for the setup wizard's chips.
type Host struct {
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	Distro       string   `json:"distro,omitempty"`
	Kernel       string   `json:"kernel,omitempty"`
	CPUs         int      `json:"cpus"`
	CPUModel     string   `json:"cpuModel,omitempty"`
	MemTotal     uint64   `json:"memTotal,omitempty"`
	MemAvailable uint64   `json:"memAvailable,omitempty"`
	DataDir      string   `json:"dataDir,omitempty"`
	DiskTotal    uint64   `json:"diskTotal,omitempty"`
	DiskFree     uint64   `json:"diskFree,omitempty"`
	CgroupV2     bool     `json:"cgroupV2"`
	KVM          bool     `json:"kvm"`
	Systemd      bool     `json:"systemd"`
	Container    string   `json:"container,omitempty" doc:"docker, podman, lxc or wsl when Kild runs inside one."`
	Docker       bool     `json:"docker" doc:"An existing Docker install (Kild does not need it)."`
	Firewall     []string `json:"firewall,omitempty" doc:"Firewall tools found: ufw, firewalld, nft, iptables."`
	PublicIP     string   `json:"publicIp,omitempty"`

	init  initsys.Kind // not sent: the host.systemd check says which one it is
	parts []Part       // not sent: the host.parts check has them
}

// Report is the result of a run.
type Report struct {
	At     time.Time `json:"at"`
	Host   Host      `json:"host"`
	Checks []Check   `json:"checks"`
}

// Worst is the most severe status in the report (skip counts as ok).
func (r Report) Worst() Status {
	w := OK
	for _, c := range r.Checks {
		if c.Status == Fail {
			return Fail
		}
		if c.Status == Warn {
			w = Warn
		}
	}
	return w
}

// Limits are the thresholds, from the settings above.
type Limits struct {
	DiskWarn, DiskFail uint64
	MemWarn, MemFail   uint64
	Ports              []int
	IPURLs             []string
	Timeout            time.Duration
	IngressProcs       []string
	Tailscale          tailscale.Client // the host's Tailscale (doctor.tailscale.*)
	// ProxyLo, ProxyHi: the public TCP/UDP port pool (ui.forms.domains.tcp_port_min/max), for the firewall hint.
	ProxyLo, ProxyHi int
}

// LimitsFrom reads the thresholds from the config system (nil: defaults).
func LimitsFrom(r *config.Resolver) Limits {
	if r == nil {
		r = config.NewResolver(nil, nil)
	}
	c := config.Instance
	l := Limits{DiskWarn: uint64(SetDiskWarn.Get(r, c)), DiskFail: uint64(SetDiskFail.Get(r, c)),
		MemWarn: uint64(SetMemWarn.Get(r, c)), MemFail: uint64(SetMemFail.Get(r, c)),
		IPURLs: splitList(SetIPURLs.Get(r, c)), Timeout: SetNetTimeout.Get(r, c), IngressProcs: splitList(SetIngressProcs.Get(r, c)),
		ProxyLo: config.UIDomainsTCPMin.Get(r, c), ProxyHi: config.UIDomainsTCPMax.Get(r, c), Tailscale: TailscaleClient(r)}
	for _, p := range splitList(SetPorts.Get(r, c)) {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			l.Ports = append(l.Ports, n)
		}
	}
	return l
}

// Options select what Run checks.
type Options struct {
	DataDir string
	Groups  []string // empty: host and network
	Domain  string   // with network: check its DNS points here
	Limits  Limits
	// AgentStateDir is the root agent's state directory (agent.StateDir); empty: skip host.agent_state.
	AgentStateDir string
}

// Probe is the host as the checks see it. Default() is the real one.
type Probe struct {
	FS         fs.FS // the root filesystem: proc/meminfo, etc/os-release…
	GOOS       string
	GOARCH     string
	NumCPU     int
	DiskUsage  func(path string) (total, free uint64, err error)
	Listen     func(network, addr string) (net.Listener, error)
	LookPath   func(file string) (string, error)
	HTTPGet    func(ctx context.Context, url string) (string, error)
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// Command runs a program and returns its combined output (iptables -S FORWARD); nil: skip those checks.
	Command func(ctx context.Context, name string, args ...string) (string, error)
	User    string // the user Kild runs as (subordinate ID check); empty: skip
	// Lstat reports a path's mode and owner without following a symlink; nil: skip host.agent_state.
	Lstat func(path string) (mode fs.FileMode, uid int, err error)
	// Helper reports whether core/helpers has a build of a program for this machine.
	Helper func(name string) bool
}

// Default probes this machine.
func Default() *Probe {
	return &Probe{FS: os.DirFS("/"), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NumCPU: runtime.NumCPU(),
		DiskUsage: diskUsage, Listen: netx.Listen, LookPath: exec.LookPath, HTTPGet: httpGet, LookupHost: net.DefaultResolver.LookupHost, Command: runCommand, User: currentUser(), Lstat: lstatOwner, Helper: helpers.Default().Supports}
}

func httpGet(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "kild-doctor")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answered %s", url, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 256))
	return strings.TrimSpace(string(b)), err
}

// Run performs the selected checks.
func (p *Probe) Run(ctx context.Context, o Options) Report {
	groups := o.Groups
	if len(groups) == 0 {
		groups = []string{GroupHost, GroupNetwork}
	}
	r := Report{At: time.Now().UTC(), Host: p.Host(o.DataDir), Checks: []Check{}}
	if slices.Contains(groups, GroupHost) {
		r.Checks = append(r.Checks, p.hostChecks(r.Host, o.Limits)...)
		if p.GOOS == "linux" && o.AgentStateDir != "" && p.Lstat != nil {
			r.Checks = append(r.Checks, p.agentStateCheck(o.AgentStateDir))
		}
	}
	if slices.Contains(groups, GroupNetwork) {
		r.Checks = append(r.Checks, p.portChecks(o.Limits)...)
		ip, c := p.publicIP(ctx, o.Limits)
		r.Host.PublicIP = ip
		r.Checks = append(r.Checks, c)
		if o.Domain != "" {
			r.Checks = append(r.Checks, p.dnsChecks(ctx, o.Domain, ip, o.Limits)...)
		}
		r.Checks = append(r.Checks, p.tailscaleChecks(ctx, o.Limits.Tailscale)...)
	}
	return r
}

func (p *Probe) read(name string) string {
	b, err := fs.ReadFile(p.FS, name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (p *Probe) exists(name string) bool {
	_, err := fs.Stat(p.FS, name)
	return err == nil
}

// Host gathers the facts (no network).
func (p *Probe) Host(dataDir string) Host {
	h := Host{OS: p.GOOS, Arch: p.GOARCH, CPUs: p.NumCPU, DataDir: dataDir, parts: p.Parts()}
	h.Distro = osRelease(p.read("etc/os-release"))
	h.Kernel = p.read("proc/sys/kernel/osrelease")
	for line := range strings.SplitSeq(p.read("proc/cpuinfo"), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && (strings.TrimSpace(k) == "model name" || strings.TrimSpace(k) == "uarch") { // riscv64 names only the core
			h.CPUModel = strings.TrimSpace(v)
			break
		}
	}
	h.MemTotal, h.MemAvailable = meminfo(p.read("proc/meminfo"))
	if dataDir != "" && p.DiskUsage != nil {
		h.DiskTotal, h.DiskFree, _ = p.DiskUsage(existingParent(dataDir))
	}
	if p.GOOS == "linux" {
		h.CgroupV2 = p.exists("sys/fs/cgroup/cgroup.controllers")
		h.KVM = p.exists("dev/kvm")
		h.init = initsys.Detect(p.FS)
		h.Systemd = h.init == initsys.Systemd
	}
	switch {
	case strings.Contains(strings.ToLower(h.Kernel), "microsoft"):
		h.Container = "wsl"
	case p.exists(".dockerenv"):
		h.Container = "docker"
	case p.exists("run/.containerenv"):
		h.Container = "podman"
	case strings.Contains(p.read("proc/1/environ"), "container=lxc"):
		h.Container = "lxc"
	}
	if p.LookPath != nil {
		_, err := p.LookPath("docker")
		h.Docker = err == nil || p.exists("var/run/docker.sock")
		for _, t := range []struct{ name, bin string }{{"ufw", "ufw"}, {"firewalld", "firewall-cmd"}, {"nft", "nft"}, {"iptables", "iptables"}} {
			if _, err := p.LookPath(t.bin); err == nil {
				h.Firewall = append(h.Firewall, t.name)
			}
		}
	}
	return h
}

func osRelease(s string) string {
	vals := map[string]string{}
	for line := range strings.SplitSeq(s, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vals[k] = strings.Trim(v, `"'`)
		}
	}
	if v := vals["PRETTY_NAME"]; v != "" {
		return v
	}
	return strings.TrimSpace(vals["NAME"] + " " + vals["VERSION_ID"])
}

func meminfo(s string) (total, avail uint64) {
	for line := range strings.SplitSeq(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n << 10
		case "MemAvailable:":
			avail = n << 10
		}
	}
	return total, avail
}

// aptOffer: the apt-get commands run only where apt-get is.
func (p *Probe) aptOffer() Offer {
	if p.LookPath == nil {
		return OfferNone
	}
	if _, err := p.LookPath("apt-get"); err != nil {
		return OfferNone
	}
	return OfferYes
}

// swapOffer: not in WSL or a container (swap comes from outside), never
// over an existing /swapfile, and not where that command makes no swap file.
func (p *Probe) swapOffer(h Host) Offer {
	if h.OS != "linux" || h.Container != "" || p.exists("swapfile") {
		return OfferNone
	}
	if on, _ := hostmem.On(p.FS, "/swapfile"); on != "" && on != "ext4" && on != "xfs" {
		return OfferNone
	}
	return OfferYes
}

func existingParent(p string) string {
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}

func (p *Probe) hostChecks(h Host, l Limits) []Check {
	var out []Check
	add := func(c Check) { c.Group = GroupHost; out = append(out, c) }

	osName := h.OS
	if h.Distro != "" {
		osName = h.Distro
	}
	if h.OS == "linux" {
		add(Check{ID: "host.os", Title: "Operating system", Status: OK, Value: osName, Detail: "Linux: every runtime component can run here."})
	} else {
		add(Check{ID: "host.os", Title: "Operating system", Status: Warn, Value: osName,
			Detail: "Real workloads need Linux (cgroups, namespaces, nftables). On " + h.OS + " Kild runs with fake components only, for development.",
			Fix:    "Install Kild on a 64-bit Linux host with the install script (scripts/install.sh)."})
	}
	switch h.Arch {
	case "amd64", "arm64":
		add(Check{ID: "host.arch", Title: "Architecture", Status: OK, Value: h.Arch})
	case "riscv64":
		add(Check{ID: "host.arch", Title: "Architecture", Status: Warn, Value: h.Arch,
			Detail: "Kild on riscv64 is experimental: it is built and tested under emulation, not on a real machine, and some parts have no build for it (see What works on this machine).",
			Fix:    "Use an x86-64 or arm64 host for production. If you run it on a board, tell us how it went: https://github.com/oxums/kild/issues."})
		add(partsCheck(h.parts))
	default:
		add(Check{ID: "host.arch", Title: "Architecture", Status: Fail, Value: h.Arch,
			Detail: "Kild supports 64-bit x86-64 and arm64 hosts.", Fix: "Use an x86-64 or arm64 host."})
	}
	add(Check{ID: "host.cpu", Title: "CPU", Status: OK, Value: plural(h.CPUs, "core"), Detail: h.CPUModel})

	switch {
	case h.MemTotal == 0:
		add(Check{ID: "host.memory", Title: "Memory", Status: Skip, Detail: "Couldn't read /proc/meminfo on this system."})
	case h.MemTotal < l.MemFail:
		add(Check{ID: "host.memory", Title: "Memory", Status: Fail, Value: Bytes(h.MemTotal),
			Detail: fmt.Sprintf("Kild needs at least %s to run the server and a build.", Bytes(l.MemFail)),
			Fix:    "Use a host with more memory, or add a 2 GB swap file with the command or in Settings, Nodes (Add swap file).", Command: swapCmd, Offer: p.swapOffer(h)})
	case h.MemTotal < l.MemWarn:
		add(Check{ID: "host.memory", Title: "Memory", Status: Warn, Value: Bytes(h.MemTotal),
			Detail: "Builds may run out of memory below " + Bytes(l.MemWarn) + ".",
			Fix:    "Add a 2 GB swap file with the command or in Settings, Nodes (Add swap file), or raise the host's memory. Threshold: doctor.memory.warn_total.", Command: swapCmd, Offer: p.swapOffer(h)})
	default:
		add(Check{ID: "host.memory", Title: "Memory", Status: OK, Value: Bytes(h.MemTotal), Detail: Bytes(h.MemAvailable) + " available"})
	}

	journalFix, journalCmd := " and shrinks the system journal", " && sudo journalctl --vacuum-size=200M"
	if h.init == initsys.OpenRC || h.init == initsys.Runit || h.init == initsys.SysV {
		journalFix, journalCmd = "", "" // no systemd journal to trim
	}
	switch {
	case h.DataDir == "" || h.DiskTotal == 0:
		add(Check{ID: "host.disk", Title: "Disk", Status: Skip, Detail: "Couldn't measure the data directory's disk."})
	case h.DiskFree < l.DiskFail:
		add(Check{ID: "host.disk", Title: "Disk", Status: Fail, Value: Bytes(h.DiskFree) + " free",
			Detail:  fmt.Sprintf("%s has less than %s free: builds, images and the database will fail to write.", h.DataDir, Bytes(l.DiskFail)),
			Fix:     "Free space: the command removes images no workload uses" + journalFix + ". Or move the data directory to a larger disk (KILD_DATA_DIR).",
			Command: "sudo kild agent images prune" + journalCmd, Offer: OfferYes})
	case h.DiskFree < l.DiskWarn:
		add(Check{ID: "host.disk", Title: "Disk", Status: Warn, Value: Bytes(h.DiskFree) + " free",
			Detail: fmt.Sprintf("%s has less than %s free; images and build caches grow quickly.", h.DataDir, Bytes(l.DiskWarn)),
			Fix:    "Free space or grow the disk. Threshold: doctor.disk.warn_free."})
	default:
		add(Check{ID: "host.disk", Title: "Disk", Status: OK, Value: Bytes(h.DiskFree) + " free", Detail: "of " + Bytes(h.DiskTotal) + " at " + h.DataDir})
	}

	if h.OS != "linux" {
		return out
	}
	cgroupFix, cgroupCmd := "Boot with cgroup v2: the command adds systemd.unified_cgroup_hierarchy=1 to GRUB_CMDLINE_LINUX in /etc/default/grub and updates GRUB. Reboot afterwards.",
		`sudo sed -i 's/^GRUB_CMDLINE_LINUX="/&systemd.unified_cgroup_hierarchy=1 /' /etc/default/grub && sudo update-grub`
	if h.init == initsys.OpenRC { // Alpine and Gentoo mount v1 and v2 side by side ("hybrid") unless told otherwise
		cgroupFix, cgroupCmd = `Tell OpenRC to mount only cgroup v2: the command sets rc_cgroup_mode="unified" in /etc/rc.conf and turns the cgroups service on. Reboot afterwards.`,
			`sudo sed -i 's/^#\{0,1\} *rc_cgroup_mode=.*/rc_cgroup_mode="unified"/' /etc/rc.conf && sudo rc-update add cgroups sysinit`
	}
	if h.CgroupV2 {
		add(Check{ID: "host.cgroup", Title: "cgroup v2", Status: OK, Value: "unified", Detail: "Per-service CPU and memory limits and metrics work."})
	} else {
		add(Check{ID: "host.cgroup", Title: "cgroup v2", Status: Fail, Value: "missing",
			Detail: "The container runtime needs the unified cgroup hierarchy for limits and metrics.",
			Fix:    cgroupFix, Command: cgroupCmd})
	}
	switch {
	case len(h.parts) > 0: // no microVM runtime for this processor, with or without KVM: host.parts says so
	case h.KVM:
		add(Check{ID: "host.kvm", Title: "KVM", Status: OK, Value: "available", Detail: "MicroVM runtimes (Firecracker) can run here."})
	default:
		add(Check{ID: "host.kvm", Title: "KVM", Status: Warn, Value: "not available",
			Detail:  "No /dev/kvm: microVM runtimes are disabled; containers work as usual.",
			Fix:     "Only needed for microVMs: enable nested virtualisation on the VM, or use a bare-metal host. Where the CPU supports it, the command loads the KVM module.",
			Command: "sudo modprobe kvm_intel || sudo modprobe kvm_amd", Offer: OfferYes})
	}
	// The id stays host.systemd (the dashboard and scripts know it); it is the
	// init system, whichever of the supported ones it is (D194).
	switch h.init {
	case initsys.Systemd, initsys.OpenRC, initsys.Runit, initsys.SysV:
		add(Check{ID: "host.systemd", Title: "Init system", Status: OK, Value: h.init.Label(),
			Detail: "The installer's services keep the server and agent running and start them after a reboot."})
	default:
		fix, cmd := "Install on a host booted with systemd, OpenRC, runit or SysVinit (the installer sets the services up), or run kild server and sudo kild agent under your own supervisor.", ""
		if h.Container == "wsl" {
			fix = "The command adds [boot] systemd=true to /etc/wsl.conf. Then run wsl --shutdown from Windows and reopen the distro."
			cmd = `printf '[boot]\nsystemd=true\n' | sudo tee -a /etc/wsl.conf`
		}
		add(Check{ID: "host.systemd", Title: "Init system", Status: Warn, Value: "none found",
			Detail: "No systemd, OpenRC, runit or SysVinit runs this host, so nothing restarts the server and agent after a crash or reboot.", Fix: fix, Command: cmd})
	}
	switch h.Container {
	case "":
	case "wsl":
		add(Check{ID: "host.container", Title: "Environment", Status: Warn, Value: "WSL",
			Detail: "Fine for trying Kild. Ports are reachable from Windows only, and the distro stops when idle.", Fix: "For a server, install on a Linux VM or VPS."})
		out = append(out, p.wslNet()...)
	default:
		add(Check{ID: "host.container", Title: "Environment", Status: Warn, Value: "inside " + h.Container,
			Detail: "Inside a container, components that need namespaces, cgroups or KVM may be disabled.", Fix: "Install on the host or a VM instead of a container."})
	}
	out = append(out, p.netChecks(h)...)
	if h.Docker {
		add(Check{ID: "host.docker", Title: "Docker", Status: OK, Value: "found", Detail: "Kild doesn't need Docker and leaves it untouched; both can run side by side."})
	}
	if slices.Contains(h.Firewall, "ufw") && strings.Contains(p.read("etc/ufw/ufw.conf"), "ENABLED=yes") {
		cmd, what := "sudo ufw allow 80/tcp && sudo ufw allow 443/tcp", "the web ports (80, 443)"
		if l.ProxyLo > 0 && l.ProxyHi >= l.ProxyLo {
			r := fmt.Sprintf("%d:%d", l.ProxyLo, l.ProxyHi)
			cmd += " && sudo ufw allow " + r + "/tcp && sudo ufw allow " + r + "/udp"
			what += fmt.Sprintf(" and the public TCP/UDP port pool (%d–%d, ui.forms.domains.tcp_port_min/max)", l.ProxyLo, l.ProxyHi)
		}
		add(Check{ID: "host.firewall", Title: "Firewall", Status: Warn, Value: "ufw active",
			Detail: "ufw may block " + what + ", so other machines can't connect.", Fix: "Allow them through ufw.", Command: cmd, Offer: OfferYes})
	} else if len(h.Firewall) > 0 {
		add(Check{ID: "host.firewall", Title: "Firewall", Status: OK, Value: strings.Join(h.Firewall, ", ")})
	} else {
		add(Check{ID: "host.firewall", Title: "Firewall", Status: Warn, Value: "no tools",
			Detail: "Neither nft nor iptables was found; the network component needs one of them.",
			Fix:    "Install nftables. The command is for Debian and Ubuntu; on Fedora or RHEL use sudo dnf install -y nftables.", Command: "sudo apt-get install -y nftables", Offer: p.aptOffer()})
	}
	return out
}

// portChecks tries to bind each ingress port.
func (p *Probe) portChecks(l Limits) []Check {
	var out []Check
	for _, port := range l.Ports {
		c := Check{ID: fmt.Sprintf("network.port.%d", port), Group: GroupNetwork, Title: fmt.Sprintf("Port %d", port)}
		ln, err := p.Listen("tcp", fmt.Sprintf(":%d", port))
		switch {
		case err == nil:
			_ = ln.Close()
			c.Status, c.Value, c.Detail = OK, "free", "The ingress can take it."
		case errors.Is(err, syscall.EADDRINUSE) || strings.Contains(err.Error(), "address already in use") || strings.Contains(err.Error(), "Only one usage"):
			owner := p.portOwner(port)
			if owner != "" && slices.Contains(l.IngressProcs, strings.Fields(owner)[0]) {
				c.Status, c.Value, c.Detail = OK, "in use by "+owner, "Held by Kild's ingress."
				break
			}
			c.Status, c.Value = Warn, "in use"
			if owner != "" {
				c.Value = "in use by " + owner
				name := strings.Fields(owner)[0]
				c.Detail = fmt.Sprintf("%s listens on port %d, so the ingress can't serve your apps there.", owner, port)
				c.Fix = fmt.Sprintf("Stop and disable %s with the command, or move it to another port.", name)
				c.Command = initsys.Detect(p.FS).Hint("disable", shellQuote(name))
				c.Offer = OfferNo
			} else {
				c.Detail = fmt.Sprintf("Another program listens on port %d, so the ingress can't serve your apps there.", port)
				c.Fix = "The command shows which program it is; then stop it or move it to another port."
				c.Command = fmt.Sprintf("sudo ss -ltnp 'sport = :%d'", port)
			}
		case errors.Is(err, syscall.EACCES) || strings.Contains(err.Error(), "permission denied"):
			c.Status, c.Value = Skip, "not checked"
			c.Detail = fmt.Sprintf("Binding port %d needs root or CAP_NET_BIND_SERVICE, which this process doesn't have.", port)
			c.Fix = "Run kild doctor with sudo. For a kild running as a normal user, the command grants the binary CAP_NET_BIND_SERVICE (the installer's unit grants AmbientCapabilities=CAP_NET_BIND_SERVICE instead)."
			c.Command = `sudo setcap cap_net_bind_service=+ep "$(command -v kild)"`
		default:
			c.Status, c.Value, c.Detail = Warn, "error", err.Error()
		}
		out = append(out, c)
	}
	return out
}

// PortOwner names the program listening on a port, "" when unknown.
func (p *Probe) PortOwner(port int) string { return p.portOwner(port) }

// portOwner names the process listening on port ("nginx (pid 812)"), from
// /proc/net/tcp{,6} and /proc/<pid>/fd. Empty when unknown (other OS, no root).
func (p *Probe) portOwner(port int) string {
	inodes := map[string]bool{}
	hexPort := fmt.Sprintf(":%04X", port)
	for _, f := range []string{"proc/net/tcp", "proc/net/tcp6"} {
		for line := range strings.SplitSeq(p.read(f), "\n") {
			fl := strings.Fields(line)
			// sl local_address rem_address st … inode (field 9); 0A = LISTEN
			if len(fl) > 9 && strings.HasSuffix(fl[1], hexPort) && fl[3] == "0A" {
				inodes["socket:["+fl[9]+"]"] = true
			}
		}
	}
	if len(inodes) == 0 {
		return ""
	}
	procs, err := fs.ReadDir(p.FS, "proc")
	if err != nil {
		return ""
	}
	rl, canLink := p.FS.(fs.ReadLinkFS)
	for _, d := range procs {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		fds, err := fs.ReadDir(p.FS, "proc/"+d.Name()+"/fd")
		if err != nil {
			continue
		}
		for _, fd := range fds {
			name := "proc/" + d.Name() + "/fd/" + fd.Name()
			var target string
			if canLink {
				target, _ = rl.ReadLink(name)
			}
			if target == "" {
				target = p.read(name) // test fakes store the link target as content
			}
			if inodes[target] {
				return fmt.Sprintf("%s (pid %s)", p.read("proc/"+d.Name()+"/comm"), d.Name())
			}
		}
	}
	return ""
}

func (p *Probe) publicIP(ctx context.Context, l Limits) (string, Check) {
	c := Check{ID: "network.public_ip", Group: GroupNetwork, Title: "Public address"}
	if len(l.IPURLs) == 0 {
		c.Status, c.Detail = Skip, "No lookup URL configured (doctor.public_ip.urls)."
		return "", c
	}
	var errs []string
	for _, u := range l.IPURLs {
		cctx, cancel := context.WithTimeout(ctx, l.Timeout)
		s, err := p.HTTPGet(cctx, u)
		cancel()
		if err == nil && net.ParseIP(s) != nil {
			c.Status, c.Value = OK, s
			if ip := net.ParseIP(s); ip.IsPrivate() || ip.IsLoopback() {
				c.Status, c.Detail = Warn, "This address is private: people outside your network can't reach it."
				c.Fix = "Forward ports 80 and 443 on your router to this host, or use a tunnel (Cloudflare Tunnel, Tailscale)."
			} else {
				c.Detail = "Point your domain's A record at it."
			}
			return s, c
		}
		if err == nil {
			err = fmt.Errorf("%s answered something that isn't an address", u)
		}
		errs = append(errs, err.Error())
	}
	c.Status, c.Value = Warn, "unknown"
	c.Detail = "Couldn't reach any address lookup service, so this host may be offline or behind a proxy: " + strings.Join(errs, "; ")
	fix, cmd := initsys.Detect(p.FS).SetEnv("kild", "HTTPS_PROXY=http://<proxy>:<port>")
	c.Fix = "Check outbound HTTPS (curl -sS https://api.ipify.org). Behind a proxy, " + fix + "."
	c.Command = cmd
	return "", c
}

func (p *Probe) dnsChecks(ctx context.Context, domain, ip string, l Limits) []Check {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	look := func(h string) ([]string, error) {
		cctx, cancel := context.WithTimeout(ctx, l.Timeout)
		defer cancel()
		return p.LookupHost(cctx, h)
	}
	record := func(id, title, host, need string) Check {
		c := Check{ID: id, Group: GroupNetwork, Title: title}
		addrs, err := look(host)
		switch {
		case err != nil:
			c.Status, c.Value = Fail, "no record"
			c.Detail = fmt.Sprintf("%s doesn't resolve (%v).", host, err)
			c.Fix = fmt.Sprintf("At your DNS provider, add an A record: %s → %s", need, orIP(ip))
		case ip != "" && !slices.Contains(addrs, ip):
			c.Status, c.Value = Fail, strings.Join(addrs, ", ")
			c.Detail = fmt.Sprintf("%s points to %s, but this host's public address is %s.", host, strings.Join(addrs, ", "), ip)
			c.Fix = fmt.Sprintf("Change the A record for %s to %s (DNS changes can take a few minutes).", need, ip)
		default:
			c.Status, c.Value = OK, strings.Join(addrs, ", ")
			if ip == "" {
				c.Status, c.Detail = Warn, "Resolves, but this host's public address is unknown, so it can't be compared."
			}
		}
		return c
	}
	probe := fmt.Sprintf("kild-check-%d.%s", time.Now().UnixNano()%1_000_000, domain)
	w := record("network.dns.wildcard", "Wildcard DNS", probe, "*."+domain)
	if w.Status == Fail {
		w.Status = Warn
		w.Detail += " Each app gets <name>." + domain + "; without a wildcard record you add one record per app."
	}
	return []Check{record("network.dns", "DNS", domain, domain), w}
}

func orIP(ip string) string {
	if ip == "" {
		return "<this host's public IP>"
	}
	return ip
}

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return strconv.Itoa(n) + " " + w + "s"
}

// Bytes formats a size in binary units: 7.8 GB.
func Bytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
