package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/emulation"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// engineInfo is what the daemon told us at connect time.
type engineInfo struct {
	Engine        string // "docker" or "podman"
	Version       string
	APIVersion    string // the daemon's newest
	MinAPIVersion string
	Endpoint      string
	Arch          string // OCI name
	NCPU          uint32
	MemTotal      uint64
	Kernel        string
	OS            string
	Runtimes      []string
	Rootless      bool
	CgroupVersion string
	CgroupDriver  string
	NoLimits      []string // limits the daemon cannot enforce: "memory", "cpu", "pids"
	SwapLimit     bool
	Emulated      []containerv1.Architecture
	UnprivPort    string // local hosts only: net.ipv4.ip_unprivileged_port_start
	Warnings      []string
}

type versionDoc struct {
	Version       string `json:"Version"`
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string `json:"MinAPIVersion"`
	KernelVersion string `json:"KernelVersion"`
	Platform      struct {
		Name string `json:"Name"`
	} `json:"Platform"`
	Components []struct {
		Name string `json:"Name"`
	} `json:"Components"`
}

type infoDoc struct {
	NCPU            int                        `json:"NCPU"`
	MemTotal        int64                      `json:"MemTotal"`
	KernelVersion   string                     `json:"KernelVersion"`
	OperatingSystem string                     `json:"OperatingSystem"`
	Architecture    string                     `json:"Architecture"`
	Runtimes        map[string]json.RawMessage `json:"Runtimes"`
	SecurityOptions []string                   `json:"SecurityOptions"`
	CgroupVersion   string                     `json:"CgroupVersion"`
	CgroupDriver    string                     `json:"CgroupDriver"`
	MemoryLimit     bool                       `json:"MemoryLimit"`
	SwapLimit       bool                       `json:"SwapLimit"`
	CPUCfsQuota     bool                       `json:"CpuCfsQuota"`
	PidsLimit       bool                       `json:"PidsLimit"`
	Warnings        []string                   `json:"Warnings"`
}

// apiMinor is the minor part of "1.41"; -1 when unreadable.
func apiMinor(v string) int {
	maj, min, ok := strings.Cut(strings.TrimSpace(v), ".")
	n, err := strconv.Atoi(min)
	if !ok || maj != "1" || err != nil {
		return -1
	}
	return n
}

// ociArch maps uname and Go names to OCI architecture names.
func ociArchName(a string) string {
	switch a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "riscv64":
		return "riscv64"
	}
	return a
}

func archEnum(a string) containerv1.Architecture {
	switch ociArchName(a) {
	case "amd64":
		return containerv1.Architecture_ARCHITECTURE_AMD64
	case "arm64":
		return containerv1.Architecture_ARCHITECTURE_ARM64
	case "riscv64":
		return containerv1.Architecture_ARCHITECTURE_RISCV64
	}
	return containerv1.Architecture_ARCHITECTURE_UNSPECIFIED
}

func archName(a containerv1.Architecture) string {
	switch a {
	case containerv1.Architecture_ARCHITECTURE_AMD64:
		return "amd64"
	case containerv1.Architecture_ARCHITECTURE_ARM64:
		return "arm64"
	case containerv1.Architecture_ARCHITECTURE_RISCV64:
		return "riscv64"
	}
	return ""
}

// notUp is a daemon that gives no answer and may do so in a moment: it starts
// after Kild, it is restarted, or it is busy.
type notUp struct {
	name string
	error
}

func (e notUp) Unwrap() error { return e.error }

// silent makes a notUp of err, unless somebody has to change something first.
func silent(name, ep string, err error) error {
	var said *apiError
	switch msg := err.Error(); {
	case errors.As(err, &said) && said.Status < 500, strings.Contains(msg, "permission denied"), strings.Contains(msg, "certificate"):
		return err
	case errors.Is(err, context.DeadlineExceeded) && !strings.Contains(msg, "systemctl"):
		err = fmt.Errorf("%s did not answer in time. If this stays, look at it on the server: `systemctl status docker` or `systemctl status podman.socket`", ep)
	}
	return notUp{name, err}
}

// probe connects, checks the API version and reads the engine's facts.
func probe(ctx context.Context, c *Config) (*client, engineInfo, error) {
	ep, err := resolveEndpoint(c.Endpoint)
	if err != nil {
		return nil, engineInfo{}, notUp{"Docker or Podman", err}
	}
	cl, err := newClient(ep, c)
	if err != nil {
		return nil, engineInfo{}, err
	}
	var v versionDoc
	if err := cl.do(ctx, "GET", "!/version", nil, nil, &v); err != nil { // unversioned: works whatever the daemon's range
		return nil, engineInfo{}, silent("Docker or Podman", ep, err)
	}
	e := engineInfo{Engine: "docker", Version: v.Version, APIVersion: v.APIVersion, MinAPIVersion: v.MinAPIVersion, Endpoint: ep}
	for _, comp := range v.Components {
		if strings.Contains(strings.ToLower(comp.Name), "podman") {
			e.Engine = "podman"
		}
	}
	if strings.Contains(strings.ToLower(v.Platform.Name), "podman") {
		e.Engine = "podman"
	}
	want := apiMinor(c.APIVersion)
	if have := apiMinor(v.APIVersion); have >= 0 && have < want {
		fix := "upgrade Docker (https://docs.docker.com/engine/install/)"
		if e.Engine == "podman" {
			fix = "upgrade Podman to 4.0 or newer (apt-get install -y podman on Ubuntu 22.04+, dnf install -y podman)"
		}
		return nil, e, fmt.Errorf("%s %s at %s serves Engine API %s, older than the %s c/docker uses: %s, or lower apiVersion if you know the calls still work",
			e.Engine, v.Version, ep, v.APIVersion, c.APIVersion, fix)
	}
	if low := apiMinor(v.MinAPIVersion); low > want {
		return nil, e, fmt.Errorf("%s %s at %s no longer accepts Engine API %s (its oldest is %s): set apiVersion to %s", e.Engine, v.Version, ep, c.APIVersion, v.MinAPIVersion, v.MinAPIVersion)
	}
	var in infoDoc
	if err := cl.do(ctx, "GET", "/info", nil, nil, &in); err != nil {
		name := "Docker"
		if e.Engine == "podman" {
			name = "Podman"
		}
		return nil, e, silent(name, ep, err)
	}
	e.Arch, e.Kernel, e.OS, e.CgroupVersion, e.CgroupDriver = ociArchName(in.Architecture), in.KernelVersion, in.OperatingSystem, in.CgroupVersion, in.CgroupDriver
	e.NCPU, e.MemTotal = uint32(max(in.NCPU, 0)), uint64(max(in.MemTotal, 0)) //nolint:gosec // non-negative, fits
	for r := range in.Runtimes {
		e.Runtimes = append(e.Runtimes, r)
	}
	for _, s := range in.SecurityOptions {
		if strings.Contains(s, "name=rootless") {
			e.Rootless = true
		}
	}
	e.SwapLimit = in.SwapLimit
	have := map[string]bool{"memory": in.MemoryLimit, "cpu": in.CPUCfsQuota, "pids": in.PidsLimit}
	if e.Engine == "podman" {
		// Podman's compat /info under-reports (CpuCfsQuota is false even for
		// rootful root on cgroup v2); its own /libpod/info lists the controllers.
		var lp struct {
			Host struct {
				CgroupManager     string   `json:"cgroupManager"`
				CgroupControllers []string `json:"cgroupControllers"`
			} `json:"host"`
		}
		if err := cl.do(ctx, "GET", "!/v4.0.0/libpod/info", nil, nil, &lp); err == nil {
			e.CgroupDriver = lp.Host.CgroupManager
			have = map[string]bool{}
			for _, c := range lp.Host.CgroupControllers {
				have[c] = !e.Rootless || lp.Host.CgroupManager == "systemd" // rootless cgroupfs cannot set any limit
			}
		}
	}
	for _, l := range []string{"memory", "cpu", "pids"} {
		if !have[l] {
			e.NoLimits = append(e.NoLimits, l)
		}
	}
	local := strings.HasPrefix(ep, "unix://")
	if local {
		if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start"); err == nil {
			e.UnprivPort = strings.TrimSpace(string(b))
		}
	}
	e.Warnings = setupWarnings(e)
	return cl, e, nil
}

// emulated is the admin's list plus binfmt_misc handlers on a local host.
func emulated(listed []string, native string, local bool) []containerv1.Architecture {
	set := map[string]bool{}
	for _, a := range listed {
		set[a] = true
	}
	if local {
		for arch, h := range emulation.Look(emulation.Dir) {
			if h.Usable() {
				set[arch] = true
			}
		}
	}
	var out []containerv1.Architecture
	for _, a := range []string{"amd64", "arm64", "riscv64"} {
		if set[a] && a != native {
			out = append(out, archEnum(a))
		}
	}
	return out
}

// setupWarnings explains host setup the engine lacks, with the fix.
func setupWarnings(e engineInfo) []string {
	var w []string
	if len(e.NoLimits) > 0 {
		msg := fmt.Sprintf("%s cannot enforce %s limits on this host, so workloads run without them.", e.Engine, strings.Join(e.NoLimits, ", "))
		switch {
		case e.Rootless && e.CgroupVersion == "1":
			msg += " Rootless containers need cgroup v2: boot with systemd.unified_cgroup_hierarchy=1 (add it to GRUB_CMDLINE_LINUX in /etc/default/grub, run update-grub, reboot)."
		case e.Rootless && e.CgroupDriver != "systemd":
			msg += " Rootless Podman can set limits only with the systemd cgroup manager: set cgroup_manager = \"systemd\" under [engine] in ~/.config/containers/containers.conf, " +
				"make sure the user has a systemd session (`sudo loginctl enable-linger <user>`), and run `systemctl --user restart podman.socket`."
		case e.Rootless:
			msg += " The cgroup v2 controllers are not delegated to the user Podman runs as. Fix: sudo mkdir -p /etc/systemd/system/user@.service.d && " +
				"printf '[Service]\\nDelegate=cpu cpuset io memory pids\\n' | sudo tee /etc/systemd/system/user@.service.d/delegate.conf && sudo systemctl daemon-reload, " +
				"then log that user out and back in (check with cat /sys/fs/cgroup/user.slice/user-$(id -u).slice/user@$(id -u).service/cgroup.controllers)."
		case e.CgroupVersion == "1":
			msg += " Enable the controllers on the kernel command line (cgroup_enable=memory swapaccount=1, or move to cgroup v2 with systemd.unified_cgroup_hierarchy=1), reboot and restart the daemon."
		default:
			msg += " The cgroup v2 controllers are not enabled for the daemon's cgroup: compare cat /sys/fs/cgroup/cgroup.controllers with cgroup.subtree_control, " +
				"enable them (echo '+cpu +memory +pids' | sudo tee /sys/fs/cgroup/cgroup.subtree_control) and restart the daemon."
		}
		w = append(w, msg)
	}
	return w
}

func (b *backend) configure(ctx context.Context, raw json.RawMessage) error {
	c, err := b.cfg.Set(raw)
	if err != nil {
		return err
	}
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	if started {
		return nil // settings apply on the next start (LiveReload is off)
	}
	limit := time.Duration(c.ConnectTimeoutMs+c.RequestTimeoutMs) * time.Millisecond
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end)*4/5) // or the host gives up first and never hears what this waits for
	}
	pctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cl, e, err := probe(pctx, c)
	var down notUp
	if errors.As(err, &down) {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("waiting for %s: %w", down.name, err))
	}
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.cl, b.engine, b.started = cl, e, true
	b.mu.Unlock()
	b.env.Logger.Info("connected", "engine", e.Engine, "version", e.Version, "api", c.APIVersion, "endpoint", e.Endpoint, "rootless", e.Rootless)
	for _, w := range e.Warnings {
		b.env.Logger.Warn(w)
	}
	go b.watchEvents()
	b.adopt(b.ctx)
	return nil
}

// test backs "Test connection": connect, version, and setup warnings.
func (b *backend) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return &componentv1.TestConfigResponse{Message: err.Error()}
	}
	start := time.Now()
	_, e, err := probe(ctx, &c)
	step := &componentv1.TestStep{Name: "Reach the daemon", Ok: err == nil, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		step.Message = err.Error()
		return &componentv1.TestConfigResponse{Message: err.Error(), Steps: []*componentv1.TestStep{step}}
	}
	mode := "rootful"
	if e.Rootless {
		mode = "rootless"
	}
	step.Message = fmt.Sprintf("%s %s (%s, API %s) at %s", e.Engine, e.Version, mode, e.APIVersion, e.Endpoint)
	limits := &componentv1.TestStep{Name: "Resource limits", Ok: len(e.Warnings) == 0, Message: "CPU, memory and process limits are enforced"}
	if len(e.Warnings) > 0 {
		limits.Message = strings.Join(e.Warnings, " ")
	}
	res := &componentv1.TestConfigResponse{Ok: true, Message: step.Message + ". The socket is root-equivalent on that host.", Steps: []*componentv1.TestStep{step, limits}}
	return res
}

func (b *backend) health(ctx context.Context) error {
	cl, err := b.conn()
	if err != nil {
		return nil // not configured yet
	}
	return cl.do(ctx, "GET", "!/_ping", nil, nil, nil)
}

// adopt re-reads managed containers after a (re)start: nothing is restarted,
// only failed applies are forgotten (they live in memory).
func (b *backend) adopt(ctx context.Context) {
	ws, _ := b.listAll(ctx, nil)
	b.sweepHelpers(ctx)
	b.env.Logger.Info("re-adopted workloads", "count", len(ws))
}

// watchEvents turns daemon container events into Watch events. It reconnects
// after errors and resends every workload's state after a reconnect.
func (b *backend) watchEvents() {
	first := true
	for b.ctx.Err() == nil {
		cl, err := b.conn()
		if err != nil {
			return
		}
		f, _ := json.Marshal(map[string][]string{"type": {"container"}, "label": {labelManaged + "=" + ID, labelInstance + "=" + b.env.InstanceID}})
		res, err := cl.send(b.ctx, cl.stream, "GET", "/events", url.Values{"filters": {string(f)}}, nil, nil)
		if err == nil {
			if !first {
				b.resync(b.ctx)
			}
			first = false
			dec := json.NewDecoder(res.Body)
			for {
				var ev struct {
					Status string `json:"status"`
					Action string `json:"Action"`
					Actor  struct {
						Attributes map[string]string `json:"Attributes"`
					} `json:"Actor"`
				}
				if err = dec.Decode(&ev); err != nil {
					break
				}
				act := ev.Action
				if act == "" {
					act = ev.Status
				}
				b.onEvent(act, ev.Actor.Attributes["name"])
			}
			_ = res.Body.Close()
		}
		if b.ctx.Err() != nil {
			return
		}
		b.env.Logger.Warn("daemon event stream broke; reconnecting", "err", err)
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(time.Duration(max(50, b.cfg.Get().EventRetryMs)) * time.Millisecond):
		}
	}
}

func (b *backend) onEvent(action, name string) {
	if name == "" {
		return
	}
	typ := containerv1.EventType_EVENT_TYPE_STATE
	switch {
	case action == "start":
	case action == "die":
		typ = containerv1.EventType_EVENT_TYPE_EXITED
		b.mu.Lock()
		delete(b.stopping, name)
		b.mu.Unlock()
	case action == "oom":
		typ = containerv1.EventType_EVENT_TYPE_OOM
	case strings.HasPrefix(action, "health_status"):
		typ = containerv1.EventType_EVENT_TYPE_HEALTH
	case action == "destroy" || action == "remove":
		return // Delete broadcasts its own event with the last known state
	default:
		return
	}
	b.publish(b.ctx, name, typ)
}

func (b *backend) publish(ctx context.Context, handle string, typ containerv1.EventType) {
	w, err := b.describe(ctx, handle)
	if err != nil {
		if !errors.Is(err, errNotManaged) && !isStatus(err, 404) {
			b.env.Logger.Warn("describe after event", "handle", handle, "err", err)
		}
		return
	}
	b.broadcast(typ, w)
}

func (b *backend) resync(ctx context.Context) {
	ws, _ := b.listAll(ctx, nil)
	for _, w := range ws {
		b.broadcast(containerv1.EventType_EVENT_TYPE_STATE, w)
	}
}

// broadcast sends to every matching watcher; one that cannot keep up is dropped.
func (b *backend) broadcast(typ containerv1.EventType, w *containerv1.Workload) {
	ev := &containerv1.WatchResponse{Type: typ, Workload: w, TimeMs: time.Now().UnixMilli()}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch, f := range b.watchers {
		if len(f) > 0 && !f[w.Handle] {
			continue
		}
		select {
		case ch <- ev:
		default:
			delete(b.watchers, ch)
			close(ch)
		}
	}
}

// sysLog keeps a backend message (pulled, started, stopping) for Logs.
func (b *backend) sysLog(handle, msg string) {
	n := b.cfg.Get().SystemLogLines
	if n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := append(b.sysLogs[handle], &containerv1.LogEntry{TimeMs: time.Now().UnixMilli(), Stream: containerv1.LogStream_LOG_STREAM_SYSTEM, Text: msg})
	if len(l) > n {
		l = l[len(l)-n:]
	}
	b.sysLogs[handle] = l
}
