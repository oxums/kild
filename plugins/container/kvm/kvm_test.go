package kvm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

func TestSchemaLints(t *testing.T) {
	if issues := schema.Lint(instanceSchema, schema.DefaultLimits); len(issues) > 0 {
		t.Errorf("schema issues: %v", issues)
	}
	if p := require.Lint(tools); len(p) > 0 {
		t.Error(p)
	}
}

// What is missing on the server is named, with the way out of it. Only what a
// person has to change keeps the component from starting.
func TestIncusRequirements(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   func(*fakeIncus, *backend)
		conf  map[string]any
		start bool   // it starts all the same
		says  string // Test connection
	}{
		{name: "all there", set: func(*fakeIncus, *backend) {}, start: true},
		{name: "not installed", says: "Incus is not installed on this server", set: func(f *fakeIncus, b *backend) {
			f.down = true
			b.installed = func() error { return errors.New("incus: not found") }
		}},
		{name: "does not answer", start: true, says: "systemctl status incus", set: func(f *fakeIncus, _ *backend) { f.down = true }},
		{name: "is starting", start: true, says: "Incus is starting or stopping right now (Daemon is starting up)", set: func(f *fakeIncus, _ *backend) { f.starting = true }},
		{name: "too old", says: "needs 6.0.6, or 6.22 or newer", set: func(f *fakeIncus, _ *backend) { f.version = "6.0.4" }},
		{name: "between", says: "limit a project to one image server", set: func(f *fakeIncus, _ *backend) { f.version, f.noLimit = "6.21", true }},
		{name: "no KVM", says: "nested virtualization", set: func(f *fakeIncus, _ *backend) { f.driver, f.warning = "lxc", "KVM support is missing (no /dev/kvm)" }},
		{name: "no vsock", says: "sudo modprobe vhost_vsock", set: func(f *fakeIncus, _ *backend) {
			f.driver, f.warning = "lxc", "vhost_vsock kernel module not loaded"
		}},
		{name: "no QEMU", says: "qemu-system", set: func(f *fakeIncus, _ *backend) {
			f.driver, f.warning = "lxc", "QEMU command not available for CPU architecture"
		}},
		{name: "no pool", start: true, says: "incus admin init --minimal", set: func(f *fakeIncus, _ *backend) { f.pools = nil }},
		{name: "another pool", start: true, says: "there are default", conf: map[string]any{"storagePool": "fast"}, set: func(*fakeIncus, *backend) {}},
		{name: "somebody's project", says: "Kild did not make", set: func(f *fakeIncus, _ *backend) { f.project = map[string]string{"features.images": "true"} }},
		{name: "no image server", start: true, says: "https://images.linuxcontainers.org did not send", set: func(_ *fakeIncus, b *backend) {
			b.images.http.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("no such host") })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake(t)
			b := f.backend()
			c.set(f, b)
			res := b.test(t.Context(), config(c.conf))
			if res.Ok != (c.says == "") || !strings.Contains(res.Message, c.says) {
				t.Errorf("ok %v: %q, want %q", res.Ok, res.Message, c.says)
			}
			if n := len(f.sent("", "")); n > 0 {
				t.Errorf("a look changed something: %d requests", n)
			}
			if err := b.configure(t.Context(), config(c.conf)); (err == nil) != c.start || err != nil && !strings.HasSuffix(err.Error(), "sudo systemctl restart kild-agent") {
				t.Errorf("configure: %v", err)
			}
			if n := len(f.sent("", "")); n > 0 && !c.start { // one that starts makes its project meanwhile
				t.Errorf("a look changed something: %d requests", n)
			}
		})
	}
	if hostreq.Incus.MinVersion != "6.0.6" {
		t.Error("the texts say 6.0.6")
	}
}

// Incus has no events of a project that is not there. The first start makes it,
// and then hears them, without a word about a connection that broke.
func TestIncusFirstStart(t *testing.T) {
	f := newFake(t)
	b := f.backend()
	_, err := newClient(&Config{Project: "kild", RequestTimeout: 5}, b.dial).socket(t.Context(), "http://incus/1.0/events?project=kild")
	if !isCode(err, 404) {
		t.Errorf("a refusal is taken for silence: %v", err)
	}
	var warned atomic.Int32
	b.env.Logger = slog.New(slog.NewTextHandler(writer(func(p []byte) { warned.Add(1); t.Logf("%s", p) }), &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := b.configure(t.Context(), config(nil)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it follows the events", f.followed)
	in := box(t, f, f.client(b))
	f.set(func() { f.halt(in); f.emit(lifecycle("instance-shutdown", in.Name)) })
	eventually(t, "it hears them", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return in.Config[keyStop] == stopGuest })
	if n := warned.Load(); n > 0 {
		t.Errorf("%d warnings", n)
	}
}

type writer func([]byte)

func (w writer) Write(p []byte) (int, error) { w(p); return len(p), nil }

// After a start of the server, Kild's agent may be there first, and Incus
// refuses everything until it is ready. That is no reason to give up.
func TestIncusStartsLater(t *testing.T) {
	f := newFake(t)
	f.starting = true
	b := f.backend()
	if err := b.configure(t.Context(), config(nil)); err != nil {
		t.Fatal(err)
	}
	c := f.client(b)
	_, err := c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	wantErr(t, err, connect.CodeUnavailable, "starting or stopping")
	_, err = apply(t, c, spec())
	wantErr(t, err, connect.CodeUnavailable, "starting or stopping")
	f.set(func() { f.starting = false })
	eventually(t, "it knows Incus", func() bool { return b.server().Version == "7.0.2" })
	box(t, f, c)

	f.set(func() { f.starting = true }) // Incus is updated
	_, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: handleOf(wid)}))
	wantErr(t, err, connect.CodeUnavailable, "starting or stopping")
	f.set(func() { f.starting = false })
	inState(t, c, running)
}

// Other people's instances are not shown, not touched, and not taken over.
func TestIncusForeignInstances(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	f.set(func() { f.project = projectConfig("https://images.linuxcontainers.org") })
	h := handleOf(wid)
	f.add(instance{Name: "somebody", Config: map[string]string{"limits.cpu": "2"}})
	f.add(instance{Name: "a-container", Type: "container", Config: map[string]string{keyWorkload: wid}})
	f.add(instance{Name: h, Config: map[string]string{}})                                       // our name, not our labels
	f.add(instance{Name: "kild-0123456789abcdef", Config: map[string]string{keyWorkload: wid}}) // our labels, not the name they give
	res, err := c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	if err != nil || len(res.Msg.Workloads) != 0 {
		t.Fatalf("listed %v, %v", res, err)
	}
	if err := b.sync(t.Context(), b.cl.Load()); err != nil {
		t.Fatal(err)
	}
	_, err = apply(t, c, spec())
	wantErr(t, err, connect.CodeFailedPrecondition, "Kild did not make", h)
	for _, name := range []string{h, "somebody", "a-container", "kild-0123456789abcdef", "../../1.0", h + "/state?x="} {
		_, e1 := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: name, Force: true}))
		_, e2 := c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: name}))
		_, e3 := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{CheckpointId: name + ".one", LeaveRunning: true}))
		_, e4 := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{CheckpointId: name + ".one"}))
		_, e5 := c.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: name + ".one"}))
		for _, e := range []error{e1, e2, e3, e4, e5} {
			wantErr(t, e, connect.CodeNotFound)
		}
	}
	if sent := f.sent("", "instances"); len(sent) > 0 {
		t.Errorf("touched: %v", sent)
	}
}

// The rule that keeps a new machine off the server's own network comes back
// after somebody restarted the firewall, which removes everybody's.
func TestVmGuardComesBack(t *testing.T) {
	f := newFake(t)
	f.start(map[string]any{"reconcileInterval": 0.01})
	for range 2 {
		eventually(t, "the rule is there", func() bool {
			f.net.mu.Lock()
			defer f.net.mu.Unlock()
			there := f.net.guard
			f.net.guard = false // the firewall is restarted
			return there
		})
	}
}

// Somebody loosens Kild's project by hand: the next machine finds it closed again, with the limits of the admin.
func TestIncusProjectStaysRestricted(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	f.set(func() {
		f.project = projectConfig("https://images.linuxcontainers.org")
		f.project["restricted.devices.disk"], f.project["restricted.virtual-machines.lowlevel"], f.project["limits.memory"] = "allow", "allow", "64GiB"
	})
	box(t, f, c)
	want := projectConfig("https://images.linuxcontainers.org")
	want["limits.memory"] = "64GiB"
	if !maps.Equal(f.project, want) {
		t.Errorf("%v", f.project)
	}
	if err := b.ensureProject(t.Context(), b.cl.Load()); err != nil || len(f.sent("PUT", "/projects/kild")) != 1 {
		t.Errorf("it is written again without a reason: %v", err)
	}
	if d := b.checkConfig(t.Context(), config(map[string]any{"project": "default"}), false); len(d.Errors) != 1 {
		t.Error("Incus' own project is taken")
	}
}

// Whatever a person writes ends in values. Every key of every request is compared.
func TestHostileInputIsNeverConfiguration(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	before := len(f.sent("", "")) // Kild's project
	evil := "x\nraw.qemu: -drive file=/etc/shadow\n\"},\"raw.apparmor\":\"x"
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJ8qRSQWnfMOJ7Uy2yEpdSJ2X6tO1fQ7YbqWpB1sYq5P you@laptop"
	for name, change := range map[string]func(*containerv1.WorkloadSpec){
		"image":               func(s *containerv1.WorkloadSpec) { s.Vm.Image = "debian/13/cloud\",\"x\":\"" },
		"image up":            func(s *containerv1.WorkloadSpec) { s.Vm.Image = "../../../etc" },
		"image url":           func(s *containerv1.WorkloadSpec) { s.Vm.Image = "https://evil.example/x" },
		"image dots":          func(s *containerv1.WorkloadSpec) { s.Vm.Image = "debian/../../x" },
		"image unknown":       func(s *containerv1.WorkloadSpec) { s.Vm.Image = "debian/99/cloud" },
		"workload":            func(s *containerv1.WorkloadSpec) { s.WorkloadId = "a/../../b" },
		"label key":           func(s *containerv1.WorkloadSpec) { s.Labels["a b=raw.qemu"] = "x" },
		"label dots":          func(s *containerv1.WorkloadSpec) { s.Labels["..\nraw.qemu"] = "x" },
		"label value":         func(s *containerv1.WorkloadSpec) { s.Labels["kild.vm"] = evil },
		"key":                 func(s *containerv1.WorkloadSpec) { s.Vm.SshKeys = []string{evil} },
		"two keys":            func(s *containerv1.WorkloadSpec) { s.Vm.SshKeys = []string{key + "\nruncmd: [x]"} },
		"netns":               func(s *containerv1.WorkloadSpec) { s.Network.NetnsPath = "/proc/1/ns/net" },
		"netns up":            func(s *containerv1.WorkloadSpec) { s.Network.NetnsPath = "/run/netns/../../proc/1/ns/net" },
		"dns":                 func(s *containerv1.WorkloadSpec) { s.Network.DnsServers = []string{evil} },
		"mounts":              func(s *containerv1.WorkloadSpec) { s.Mounts = []*containerv1.Mount{{Path: "/etc"}} },
		"no vm":               func(s *containerv1.WorkloadSpec) { s.Vm = nil },
		"keys, no cloud-init": func(s *containerv1.WorkloadSpec) { s.Vm.Image, s.Vm.SshKeys = "debian/13", []string{key} },
	} {
		_, err := apply(t, c, spec(change))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if sent := f.sent("", "")[before:]; len(sent) > 0 {
		t.Fatalf("a refused specification was sent on: %v", sent)
	}

	// What is allowed to be anything: cloud-init's text, a host name, limits, a hint.
	in := box(t, f, c, func(s *containerv1.WorkloadSpec) {
		s.Vm.CloudInit, s.Vm.SshKeys, s.Vm.StaticAddress, s.Network.Hostname = evil, []string{key}, true, evil
		s.Env = map[string]string{"raw.qemu": "x", "security.nesting": "true"}
		s.RuntimeHints = map[string]string{"raw.qemu": "x", "limits.kernel": "1"}
		s.Process = &containerv1.Process{User: evil, Command: []string{evil}}
	})
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) {
		s.Vm.CloudInit, s.RuntimeHints, s.Vm.DiskBytes = "another", map[string]string{"raw.qemu": "x"}, 30<<30
	})); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{CheckpointId: in.Name + ".a/../../../x", LeaveRunning: true})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Error(err)
	}
	if _, _, err := exportAll(t, c, in.Name); err != nil {
		t.Error(err)
	}
	keys := []string{"limits.cpu", "limits.memory", "boot.autostart", keyWorkload, keyImage, keyNetwork, keyStatic, keyReady, keyStop, keyRetired, keyClean, keyTemporary, keyApplied,
		keyUserData, keyVendorData, keyNetConfig, keyLabel + "kild.vm", keyLabel + "kild.resource"}
	devices := map[string][]string{"root": {"type", "path", "pool", "size"}, "eth0": {"type", "nictype", "name", "host_name", "hwaddr", "mtu"}}
	top := map[string][]string{
		"POST /instances": {"name", "type", "profiles", "start", "config", "devices", "source"}, "PATCH /instances": {"config", "devices"},
		"POST snapshots": {"name", "stateful"}, "POST backups": {"instance_only", "optimized_storage", "compression_algorithm"}, "PUT state": {"action", "timeout", "force"},
		"POST exec": {"command", "environment", "interactive", "wait-for-websocket", "width", "height"}, "POST /projects": {"name", "description", "config"},
	}
	seen := 0
	for _, r := range f.sent("", "") {
		if r.Method == "DELETE" {
			continue
		}
		seen++
		seg := strings.Split(strings.Trim(r.Path, "/"), "/")
		what := r.Method + " /" + seg[0]
		if len(seg) > 2 {
			what = r.Method + " " + seg[2]
		}
		if diff := outside(r.Body, top[what]); len(diff) > 0 {
			t.Errorf("%s has %v", what, diff)
		}
		if seg[0] != "instances" {
			continue
		}
		cfg, _ := r.Body["config"].(map[string]any)
		if diff := outside(cfg, keys); len(diff) > 0 {
			t.Errorf("%s sets %v", what, diff)
		}
		ds, _ := r.Body["devices"].(map[string]any)
		for n, d := range ds {
			if diff := outside(d.(map[string]any), devices[n]); devices[n] == nil || len(diff) > 0 {
				t.Errorf("%s: device %s with %v", what, n, d)
			}
		}
		if s, _ := r.Body["source"].(map[string]any); s != nil && s["type"] == "image" && (s["alias"] != "debian/13/cloud" || s["server"] != "https://images.linuxcontainers.org") {
			t.Errorf("source %v", s)
		}
	}
	if seen < 6 {
		t.Errorf("only %d requests were compared", seen)
	}
	first := f.made()[0].Body["config"].(map[string]any)
	if first[keyUserData] != evil {
		t.Errorf("cloud-init's text was changed: %q", first[keyUserData])
	}
	vendor := first[keyVendorData].(string)
	var doc map[string]any
	if body, ok := strings.CutPrefix(vendor, "#cloud-config\n"); !ok || json.Unmarshal([]byte(body), &doc) != nil || len(outside(doc, []string{"ssh_authorized_keys"})) > 0 {
		t.Errorf("vendor data %q", vendor) // no host name: this one was none
	}
	if strings.Contains(current(t, c).String(), "etc/shadow") {
		t.Error("cloud-init's text was shown")
	}
}

func outside(m map[string]any, allowed []string) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(m)), func(k string) bool { return slices.Contains(allowed, k) })
}

func TestVmMadeAndKept(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	hold := make(chan struct{})
	f.createHold = hold
	w, err := apply(t, c, spec())
	if err != nil || w.State != containerv1.WorkloadState_WORKLOAD_STATE_CREATING || w.Handle != handleOf(wid) {
		t.Fatalf("%v, %v", w, err)
	}
	eventually(t, "the operation", func() bool { // the fake writes the request down first
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.ops) > 0
	})
	f.set(func() {
		for _, o := range f.ops {
			o.Metadata["download_progress"] = "rootfs: 45% (12.34MB/s)"
		}
	})
	eventually(t, "progress", func() bool {
		p := current(t, c).GetPull()
		return p.GetPhase() == "downloading" && p.Layers[0].Current == 135_000_000 && p.Layers[0].Total == 300_000_000
	})
	if m := current(t, c); !strings.Contains(m.Message, "Downloading debian/13/cloud: 45%") || m.Vm.DiskBytes != 0 {
		t.Errorf("%v", m)
	}
	if w, err := apply(t, c, spec()); err != nil || w.State != containerv1.WorkloadState_WORKLOAD_STATE_CREATING { // again while it is made
		t.Errorf("%v, %v", w, err)
	}
	close(hold)
	w = inState(t, c, running)
	tap := tapOf(w.Handle)
	if f.net.where(tap) != "in /run/netns/kild-1" || w.Vm.DiskBytes != 20<<30 || w.Vm.Image != "debian/13/cloud" || w.Spec.Resources.CpuMillis != 2000 || !w.Vm.Agent {
		t.Errorf("%v, tap %s", w, f.net.where(tap))
	}
	if f.project["restricted"] != "true" || f.project["restricted.devices.disk"] != "block" || f.project["restricted.images.servers"] != "images.linuxcontainers.org" {
		t.Errorf("project %v", f.project)
	}
	n := len(f.changes())
	for range 2 {
		if _, err := apply(t, c, spec()); err != nil {
			t.Fatal(err)
		}
	}
	if more := f.changes()[n:]; len(more) > 0 {
		t.Errorf("the same specification again did something: %v", more)
	}
	// Off, and with fewer rights: nothing here makes a second one or an empty one.
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle})); err != nil {
		t.Fatal(err)
	}
	if w = inState(t, c, exited); w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_ASKED || f.net.where(tap) != "nowhere" {
		t.Errorf("%v", w)
	}
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle})); err != nil {
		t.Errorf("stopping a stopped machine: %v", err)
	}
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Vm.MustExist = true })); err != nil {
		t.Fatal(err)
	}
	inState(t, c, running)
	if len(f.made()) != 1 {
		t.Error("it was made twice")
	}
	if _, err := c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle})); err != nil {
		t.Fatal(err)
	}
	if current(t, c) != nil || f.net.where(tap) != "nowhere" {
		t.Error("something is left of it")
	}
	_, err = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
	wantErr(t, err, connect.CodeNotFound)
	_, err = apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Vm.MustExist = true }))
	wantErr(t, err, connect.CodeNotFound, "sudo incus list")
}

// A failure says what to do, and the next Apply tries again, also with another system.
func TestVmMakingFails(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	f.createErr = "Failed creating instance: write /x: no space left on device"
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	w := inState(t, c, broken)
	if !strings.Contains(w.Message, "incus storage info") || w.Vm.Image != "" || w.Vm.DiskBytes != 0 || w.Pull.GetPhase() != "failed" {
		t.Errorf("%v", w)
	}
	f.set(func() { f.createErr = "" })
	box(t, f, c, func(s *containerv1.WorkloadSpec) { s.Vm.Image, s.Vm.MustExist = "alpine/3.23/cloud", true })
	w = current(t, c)
	if w.Vm.Image != "alpine/3.23/cloud" || w.Vm.FirmwareNote == "" {
		t.Errorf("%v", w)
	}

	// Made, but it does not start: what was made stays, and is started next time.
	f2 := newFake(t)
	_, c = f2.start(nil)
	f2.startErr = "Failed to run: qemu: Cannot allocate memory"
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	if w = inState(t, c, broken); !strings.Contains(w.Message, "free -h") {
		t.Error(w.Message)
	}
	f2.set(func() { f2.startErr = "" })
	box(t, f2, c)
	if len(f2.made()) != 1 {
		t.Error("it was made twice")
	}
}

// The agent is restarted while a machine is made.
func TestVmHalfMade(t *testing.T) {
	half := func(f *fakeIncus) (*fakeInstance, *machine) {
		f.project = projectConfig("https://images.linuxcontainers.org")
		m := &machine{Handle: handleOf(wid), Workload: wid, Image: "debian/13/cloud", Labels: map[string]string{"kild.vm": "1"}, CPUs: 2, Memory: 2 << 30, Disk: 20 << 30, Pool: "default",
			Net: &netJoin{Netns: "/run/netns/kild-1"}}
		return f.add(instance{Name: m.Handle, Config: m.config(), Devices: m.devices()}), m
	}
	t.Run("Incus goes on", func(t *testing.T) {
		f := newFake(t)
		half(f)
		hold := make(chan struct{})
		f.set(func() { f.op(handleOf(wid), "Creating instance", hold, func(*fakeOp) error { return nil }) })
		_, c := f.start(nil)
		inState(t, c, containerv1.WorkloadState_WORKLOAD_STATE_CREATING)
		close(hold)
		inState(t, c, running)
		if n := len(f.made()); n > 0 {
			t.Error("it was made again")
		}
	})
	t.Run("nothing goes on", func(t *testing.T) {
		f := newFake(t)
		half(f)
		_, c := f.start(nil)
		if w := inState(t, c, broken); !strings.Contains(w.Message, "Deploy again") {
			t.Error(w.Message)
		}
		if len(f.sent("DELETE", "")) > 0 {
			t.Error("it was deleted without being asked for again")
		}
		box(t, f, c, func(s *containerv1.WorkloadSpec) { s.Vm.MustExist = true }) // the core saw it in the list
		if len(f.sent("DELETE", "/instances/")) != 1 || len(f.made()) != 1 {
			t.Error("the rest was not replaced")
		}
	})
	t.Run("it ran", func(t *testing.T) {
		f := newFake(t)
		in, _ := half(f)
		in.LastUsedAt = time.Now()
		_, c := f.start(nil)
		inState(t, c, exited)
		box(t, f, c)
		if len(f.sent("DELETE", "/instances/")) > 0 || len(f.made()) > 0 {
			t.Fatal("a machine that ran was replaced")
		}
	})
	t.Run("left over copies", func(t *testing.T) {
		f := newFake(t)
		f.project = projectConfig("https://images.linuxcontainers.org")
		f.add(instance{Name: "kild-tmp-aa", Config: map[string]string{keyTemporary: "true"}})
		f.add(instance{Name: "kild-tmp-bb", Config: map[string]string{keyTemporary: "true", keyWorkload: wid}})
		f.add(instance{Name: "mine", Config: map[string]string{keyTemporary: "true"}})
		b, _ := f.start(nil)
		eventually(t, "the copy is deleted", func() bool { return len(f.sent("DELETE", "/instances/")) > 0 })
		if err := b.sync(t.Context(), b.cl.Load()); err != nil {
			t.Fatal(err)
		}
		if d := f.sent("DELETE", ""); len(d) != 1 || d[0].Path != "/instances/kild-tmp-aa" {
			t.Errorf("deleted %v", d)
		}
	})
}

// A system that ignores the shutdown runs on, and nothing of it was changed.
func TestVmStopTimeout(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	f.set(func() { in.ignores = true })
	before := maps.Clone(in.Config)
	n := len(f.sent("PATCH", ""))
	_, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name}))
	wantErr(t, err, connect.CodeAborted, "runs on", "stopTimeout")
	_, err = apply(t, c, spec(func(s *containerv1.WorkloadSpec) {
		s.Resources.MemoryBytes, s.Labels["kild.new"], s.Vm.DiskBytes = 4<<30, "1", 40<<30
	}))
	wantErr(t, err, connect.CodeAborted, "Nothing was changed")
	if len(f.sent("PATCH", "")) != n || !maps.Equal(before, in.Config) || !in.on() {
		t.Error("a refused change changed something")
	}
	if !strings.HasSuffix(f.net.where(tapOf(in.Name)), "kild-1") {
		t.Error("it lost its network")
	}
	res, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Force: true}))
	if err != nil || res.Msg.Workload.State != exited || res.Msg.Workload.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_ASKED {
		t.Fatalf("%v, %v", res, err)
	}

	// Its resource is gone: asked first, then cut off, and stamped.
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	if res, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Retire: true})); err != nil || res.Msg.Workload.State != exited || res.Msg.Workload.Vm.RetiredAtMs == 0 {
		t.Fatalf("%v, %v", res, err)
	}
	if w, err := apply(t, c, spec()); err != nil || w.Vm.RetiredAtMs != 0 || w.State != running { // the deletion was reverted
		t.Errorf("%v, %v", w, err)
	}
}

func TestVmResize(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	w, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Resources.CpuMillis, s.Resources.MemoryBytes = 3500, 4<<30 }))
	if err != nil || w.State != running || in.Config["limits.cpu"] != "4" || in.Config["limits.memory"] != "4294967296" {
		t.Fatalf("%v, %v, %v", w, err, in.Config)
	}
	if s := f.sent("PUT", "/state"); len(s) != 3 || s[1].Body["action"] != "stop" || s[1].Body["force"] != false {
		t.Errorf("%v", s)
	}
	// Incus refuses the change: it runs again as it was.
	f.set(func() { f.patchErr = "Invalid value" })
	_, err = apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Resources.CpuMillis = 1000 }))
	wantErr(t, err, connect.CodeFailedPrecondition, "Invalid value")
	f.set(func() { f.patchErr = "" })
	if inState(t, c, running); in.Config["limits.cpu"] != "4" {
		t.Error("changed all the same")
	}
}

func TestVmDiskShrink(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	n := len(f.changes())
	_, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) {
		s.Vm.DiskBytes, s.Resources.CpuMillis, s.Labels["kild.new"] = 10<<30, 8000, "1"
	}))
	wantErr(t, err, connect.CodeInvalidArgument, "20 GiB", "10 GiB", "cannot become smaller")
	if len(f.changes()) != n || !in.on() {
		t.Error("a refused change did something")
	}
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Vm.DiskBytes = 0 })); err != nil || in.Devices["root"]["size"] != "21474836480" {
		t.Errorf("0 leaves it: %v, %v", err, in.Devices)
	}
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Vm.DiskBytes = 30 << 30 })); err != nil || in.Devices["root"]["size"] != "32212254720" || len(f.sent("PUT", "/state")) != 1 {
		t.Errorf("it grows while it runs: %v, %v", err, in.Devices)
	}
	f.set(func() { in.Devices["root"]["size"] = "40GiB" }) // by hand
	if w := current(t, c); w.Vm.DiskBytes != 40<<30 {
		t.Errorf("%d", w.Vm.DiskBytes)
	}
}

func TestCloudInitError(t *testing.T) {
	const failed = `==status
{"v1":{"init":{"errors":[],"finished":1.0},"modules-final":{"errors":["('scripts_user', RuntimeError('Runparts: 1 failures'))"],"finished":2.0},"stage":null}}
==result
{"v1":{"datasource":"DataSourceNoCloud","errors":["('scripts_user', RuntimeError('Runparts: 1 failures'))"]}}
==disabled
==log
Setting up nginx
/bin/sh: ` + "\x1b[31m" + `nosuch: not found
`
	f := newFake(t)
	_, c := f.start(nil)
	f.initOut = "==status\n{\"v1\":{\"stage\":\"modules-final\"}}\n==result\n\n==disabled\n==log\n"
	box(t, f, c)
	eventually(t, "running", func() bool { return current(t, c).Vm.CloudInit.GetStatus() == "running" })
	f.set(func() { f.initOut = failed })
	eventually(t, "the error", func() bool { return current(t, c).Vm.CloudInit.GetStatus() == "error" })
	ci := current(t, c).Vm.CloudInit
	if len(ci.Errors) != 1 || !strings.Contains(ci.Errors[0], "scripts_user") || !strings.HasSuffix(ci.LogTail, "nosuch: not found") || strings.Contains(ci.LogTail, "\x1b") {
		t.Errorf("%q %q", ci.Errors, ci.LogTail)
	}
	for out, want := range map[string]string{
		"": "", "==status\n\n==result\n\n==disabled\n==log\n": "", "==status\n\n==result\n\n==disabled\ndisabled\n==log\n": "disabled",
		"==status\n{\"v1\":{}}\n==result\n{\"v1\":{\"errors\":[]}}\n==disabled\n==log\n==result\n": "done",
	} {
		if got := parseInit(out).GetStatus(); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

func TestVmSnapshotConsistency(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	take := func(name string) (*containerv1.CheckpointInfo, error) {
		res, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: in.Name, CheckpointId: in.Name + "." + name, LeaveRunning: true}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Checkpoint, nil
	}
	one, err := take("one")
	if err != nil || !one.Clean || !in.wasHeld["one"] || in.frozen {
		t.Fatalf("%v, %v, held %v, still frozen %v", one, err, in.wasHeld, in.frozen)
	}
	f.set(func() { f.noFreeze = true })
	if s, err := take("two"); err != nil || s.Clean {
		t.Errorf("%v, %v", s, err)
	}
	f.set(func() { in.agent = false })
	if s, err := take("three"); err != nil || s.Clean {
		t.Errorf("%v, %v", s, err)
	}
	_, err = take("one")
	wantErr(t, err, connect.CodeAlreadyExists)
	for _, r := range f.sent("POST", "/snapshots") {
		if r.Body["stateful"] != false {
			t.Error("with its memory")
		}
	}
	snaps := func() (out []string) {
		for _, s := range current(t, c).Vm.Snapshots {
			out = append(out, fmt.Sprint(s.Name, s.Clean))
		}
		return out
	}
	if got := snaps(); !slices.Equal(got, []string{"threefalse", "twofalse", "onetrue"}) {
		t.Errorf("%v", got)
	}

	// Going back on ZFS: refused before anything is stopped, and says what is in the way.
	restore := func(name string) (*containerv1.Workload, error) {
		res, err := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: in.Name, CheckpointId: in.Name + "." + name}))
		if err != nil {
			return nil, err
		}
		return res.Msg.Workload, nil
	}
	f.set(func() { f.pools[0].Driver = "zfs" })
	n := len(f.sent("PUT", ""))
	_, err = restore("one")
	wantErr(t, err, connect.CodeFailedPrecondition, "two, three", "Nothing was changed")
	_, err = restore("four")
	wantErr(t, err, connect.CodeNotFound)
	if len(f.sent("PUT", "")) != n || !in.on() {
		t.Error("it was stopped for nothing")
	}
	f.set(func() { f.pools[0].Driver = "btrfs" })
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Labels["kild.deployment"], s.Vm.DiskBytes = "dep_2", 25<<30 })); err != nil {
		t.Fatal(err)
	}
	w, err := restore("one")
	if err != nil || w.State != exited || w.Spec.Labels["kild.deployment"] != "dep_2" || w.Vm.DiskBytes != 25<<30 || w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_ASKED {
		t.Fatalf("%v, %v", w, err)
	}
	if got := snaps(); !slices.Equal(got, []string{"threefalse", "twofalse", "onetrue"}) {
		t.Errorf("the marks went back with the configuration: %v", got)
	}
	if _, err := c.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: in.Name + ".one"})); err != nil || in.Config[keyClean] != "" {
		t.Errorf("%v, %v", err, in.Config[keyClean])
	}
}

// Incus is updated and restarts: machines run on, and nobody is told that they are gone.
func TestIncusRestart(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	watch, err := c.Watch(t.Context(), connect.NewRequest(&containerv1.WatchRequest{IncludeCurrent: true}))
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan *containerv1.WatchResponse, 100)
	go func() {
		for watch.Receive() {
			events <- watch.Msg()
		}
	}()
	if ev := <-events; ev.Workload.State != running {
		t.Fatalf("%v", ev)
	}
	f.stopAll()
	_, err = c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	wantErr(t, err, connect.CodeUnavailable, "go on running", "systemctl status incus")
	_, err = apply(t, c, spec())
	wantErr(t, err, connect.CodeUnavailable)
	_, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name}))
	wantErr(t, err, connect.CodeUnavailable)
	_, err = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: in.Name}))
	wantErr(t, err, connect.CodeUnavailable)

	// Meanwhile the machine restarted from inside, which nobody heard.
	f.set(func() { f.reboot(in); f.down, f.version = false, "7.0.3" })
	eventually(t, "it is joined again", func() bool { return f.net.where(tapOf(in.Name)) == "in /run/netns/kild-1" })
	eventually(t, "the new version", func() bool { return b.server().Version == "7.0.3" })
	if w := current(t, c); w.State != running {
		t.Errorf("%v", w)
	}
	for len(events) > 0 {
		if ev := <-events; ev.Type == containerv1.EventType_EVENT_TYPE_DELETED {
			t.Error("told that it was deleted")
		}
	}
}

// A restart from inside makes a new tap, a shutdown from inside is one, and a dead QEMU is not.
func TestVmGoesOffAndOnByItself(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	n := f.net.joined()
	f.set(func() { f.reboot(in); f.emit(lifecycle("instance-restarted", in.Name)) })
	eventually(t, "joined again", func() bool {
		return f.net.joined() > n && f.net.where(tapOf(in.Name)) == "in /run/netns/kild-1"
	})
	f.set(func() { f.halt(in); in.lag = 2; f.emit(lifecycle("instance-shutdown", in.Name)) }) // Incus tells before it has tidied up
	eventually(t, "shut down from inside", func() bool { return current(t, c).Vm.StopReason == containerv1.VmStopReason_VM_STOP_REASON_GUEST })
	box(t, f, c)
	f.set(func() {
		f.halt(in)
		f.emit(logged("Instance stopped", in.Name, "reason", "disconnect"))
		f.emit(lifecycle("instance-shutdown", in.Name))
	})
	eventually(t, "its process ended", func() bool { return strings.Contains(logOf(t, c, in.Name), "went off by itself") })
	offUnasked(t, c)
}

// offUnasked: off, and nobody wanted that. The core starts such a machine again
// (superviseVM; TestVmProcessDies in core/deploy).
func offUnasked(t *testing.T, c containerv1connect.ContainerServiceClient) {
	t.Helper()
	if w := current(t, c); w.State != exited || w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_UNSPECIFIED {
		t.Errorf("%v", w)
	}
}

// Incus stops a machine that restarts itself, and fails to start it again.
func TestVmRestartCutShort(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	f.set(func() { f.cut(in) })
	eventually(t, "its log says why", func() bool { return strings.Contains(logOf(t, c, in.Name), "https://github.com/lxc/incus/issues/4698") })
	offUnasked(t, c)
	box(t, f, c)
	if at := f.net.where(tapOf(in.Name)); at != "in /run/netns/kild-1" {
		t.Errorf("its network card is %s", at)
	}
}

// The whole server restarts: Incus shuts its machines down, and takes no notes
// meanwhile. Nobody shut them down from inside, so they run again after it.
func TestVmServerRestarts(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	n := len(f.sent("PATCH", ""))
	f.set(func() { f.stopping = true; f.halt(in); f.emit(lifecycle("instance-shutdown", in.Name)) })
	eventually(t, "Kild wants to note it", func() bool { return len(f.sent("PATCH", "")) > n })
	_, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name})) // waits until that is over
	wantErr(t, err, connect.CodeUnavailable, "starting or stopping")
	offUnasked(t, c)
	if s := logOf(t, c, in.Name); strings.Contains(s, "from inside") {
		t.Errorf("its log says:\n%s", s)
	}
}

func TestVmNoDhcp(t *testing.T) {
	f := newFake(t)
	_, c := f.start(map[string]any{"addressWait": 0.05})
	in := box(t, f, c)
	eventually(t, "the note", func() bool { return strings.Contains(current(t, c).Message, "has not asked for an address (DHCP)") })
	if m := current(t, c).Message; !strings.Contains(m, "Static address") || !strings.Contains(m, "#it-has-no-address") {
		t.Error(m)
	}
	f.net.mu.Lock()
	f.net.asked[tapOf(in.Name)] = true
	d := f.net.dhcps[0]
	f.net.mu.Unlock()
	if m := current(t, c).Message; m != "" {
		t.Error(m)
	}
	if d.MAC != macOf(in.Name) || d.Address.String() != "10.7.0.5/24" || d.Host != "box" || d.MTU != 1420 || d.Silent {
		t.Errorf("%+v", d)
	}

	// The address is written into it instead.
	f = newFake(t)
	_, c = f.start(nil)
	box(t, f, c, func(s *containerv1.WorkloadSpec) { s.Vm.StaticAddress = true })
	net := f.made()[0].Body["config"].(map[string]any)[keyNetConfig].(string)
	for _, p := range []string{`"version":1`, `"address":"10.7.0.5/24"`, `"gateway":"10.7.0.1"`, `"dns_nameservers":["10.7.0.1"]`, macOf(handleOf(wid)), `"mtu":1420`} {
		if !strings.Contains(net, p) {
			t.Errorf("%s is not in %s", p, net)
		}
	}
	if !f.net.dhcps[0].Silent {
		t.Error("two ways to one address")
	}

	// Its network went away while it ran: said on its page, and the next Apply restarts it.
	f.net.lose(tapOf(handleOf(wid)))
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	if n := len(f.sent("PUT", "/state")); n != 3 || !strings.HasSuffix(f.net.where(tapOf(handleOf(wid))), "kild-1") {
		t.Errorf("%d, %s", n, f.net.where(tapOf(handleOf(wid))))
	}
}

type terminal = connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse]

func openExec(t *testing.T, c containerv1connect.ContainerServiceClient, start *containerv1.ExecStart) *terminal {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s := c.Exec(ctx)
	if err := s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: start}}); err != nil {
		t.Fatal(err)
	}
	return s
}

// until reads a terminal until it wrote what is looked for.
func until(t *testing.T, s *terminal, want string) string {
	t.Helper()
	got := ""
	for !strings.Contains(got, want) {
		m, err := s.Receive()
		if err != nil {
			t.Fatalf("after %q: %v", got, err)
		}
		got += string(m.GetStdout())
	}
	return got
}

func TestVmConsoleShared(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	look := func() *terminal {
		return openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Tty: true, Cols: 80, Rows: 24})
	}
	say := func(s *terminal, text string) {
		if err := s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte(text)}}); err != nil {
			t.Fatal(err)
		}
	}
	one := look()
	until(t, one, "earlier line")
	in.console <- "box login: "
	until(t, one, "box login: ")
	two := look()
	if got := until(t, two, "box login: "); !strings.Contains(got, "earlier line") {
		t.Errorf("the second one sees %q", got)
	}
	say(one, "root")
	if got := <-in.typed; got != "root" {
		t.Errorf("%q", got)
	}
	say(two, "\r")
	if got := <-in.typed; got != "\r" {
		t.Errorf("%q", got)
	}
	in.console <- "welcome"
	until(t, one, "welcome")
	until(t, two, "welcome")
	if n := len(f.sent("POST", "/console")); n != 1 {
		t.Errorf("%d connections", n)
	}
	in.console <- strings.Repeat("x", 9000) // more than is kept
	until(t, one, strings.Repeat("x", 8000))
	if got := until(t, look(), "xxxx"); len(got) > 4096 {
		t.Errorf("%d bytes are kept", len(got))
	}

	// It restarts: whoever looks sees it boot. It is shut down: they are told.
	in.console <- "\x00end"
	eventually(t, "connected again", func() bool { return len(f.sent("POST", "/console")) == 2 })
	in.console <- "booting"
	until(t, two, "booting")
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name})); err != nil {
		t.Fatal(err)
	}
	in.console <- "\x00end"
	for {
		m, err := one.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := m.Msg.(*containerv1.ExecResponse_ExitCode); ok {
			if e.ExitCode != 0 {
				t.Error(e.ExitCode)
			}
			break
		}
	}
	_, err := look().Receive()
	wantErr(t, err, connect.CodeFailedPrecondition, "Start it first")

	// Somebody has it open with Incus' own command.
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	f.set(func() { in.attached = true })
	s := look()
	for err = nil; err == nil; _, err = s.Receive() { //nolint:revive // to its end
	}
	wantErr(t, err, connect.CodeFailedPrecondition, "incus console")
}

func TestVmExec(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	s := openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Command: []string{"uname", "-a"}, Env: map[string]string{"A": "b"}})
	until(t, s, "uname -a")
	_ = s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("input")}})
	until(t, s, "got input")
	_ = s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}})
	code := int32(-1)
	for {
		m, err := s.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := m.Msg.(*containerv1.ExecResponse_ExitCode); ok {
			code = e.ExitCode
		}
	}
	if code != 7 {
		t.Errorf("exit code %d", code)
	}
	f.set(func() {
		if !slices.Equal(f.inputs, []string{"uname: whole true"}) {
			t.Errorf("inputs: %q", f.inputs)
		}
		in.agent = false
	})
	_, err := openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Command: []string{"true"}}).Receive()
	wantErr(t, err, connect.CodeFailedPrecondition, "incus-agent")
}

// TestVmExecCut: the caller is gone in the middle of a command's input. A second
// command ends that one with all it started, and only then its connection
// closes. It is never told that its input is complete.
func TestVmExecCut(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	s := openExec(t, c, &containerv1.ExecStart{Handle: in.Name, Command: []string{"restore"}})
	until(t, s, "restore")
	_ = s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("half")}})
	until(t, s, "got half")
	_ = s.CloseResponse()
	var got []string
	for end := time.Now().Add(10 * time.Second); len(got) < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		f.set(func() { got = slices.Clone(f.inputs) })
	}
	if !slices.Equal(got, []string{"sh: whole true", "restore: whole false"}) {
		t.Fatalf("inputs: %q", got)
	}
	var mark, line string
	for _, r := range f.sent("POST", "/exec") {
		command, env := r.Body["command"].([]any), stringMap(r.Body["environment"])
		if command[0] == "restore" {
			mark = env["KILD_EXEC"]
		} else if script, _ := command[len(command)-1].(string); strings.Contains(script, "KILD_EXEC") {
			line = script
		}
	}
	if mark == "" || !strings.Contains(line, mark) {
		t.Errorf("the second command looks for another one: mark %q, script %q", mark, line)
	}
}

func exportAll(t *testing.T, c containerv1connect.ContainerServiceClient, handle string) (*containerv1.VmArchive, int, error) {
	t.Helper()
	s, err := c.ExportVm(t.Context(), connect.NewRequest(&containerv1.ExportVmRequest{Handle: handle}))
	if err != nil {
		return nil, 0, err
	}
	var a *containerv1.VmArchive
	n := 0
	for s.Receive() {
		if a == nil {
			a = s.Msg().GetArchive()
		}
		n += len(s.Msg().GetData())
	}
	return a, n, s.Err()
}

func TestVmExport(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c, func(s *containerv1.WorkloadSpec) { s.Vm.CloudInit = "#cloud-config\n# secret" })
	left := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.instances) == 1 && len(in.Snapshots) == 0 && !in.frozen && in.on()
	}
	a, n, err := exportAll(t, c, in.Name)
	if err != nil || n != 800_000 || a.GetImage() != "debian/13/cloud" || a.DiskBytes != 20<<30 || !a.Clean || !left() {
		t.Errorf("%v, %d bytes, %v", a, n, err)
	}
	copied := f.made()[1].Body
	cfg := stringMap(copied["config"])
	if cfg[keyTemporary] != "true" || cfg[keyWorkload] != "" || cfg[keyUserData] != "" || cfg[keyLabel+"kild.vm"] != "" || cfg[keyNetwork] != "" {
		t.Errorf("%v", cfg)
	}
	if _, ok := copied["config"].(map[string]any)[keyUserData]; !ok {
		t.Error("the copy takes the cloud-init text over")
	}
	if d := deviceMap(copied["devices"]); d["eth0"]["host_name"] == tapOf(in.Name) {
		t.Error("two machines with one card")
	}
	f.set(func() { f.backupErr = "write: no space left on device" })
	if _, _, err = exportAll(t, c, in.Name); connect.CodeOf(err) != connect.CodeResourceExhausted || !left() {
		t.Errorf("a stream that ended well of a backup that did not: %v", err)
	}
}

func importVM(t *testing.T, c containerv1connect.ContainerServiceClient, pieces int, cut bool) (*containerv1.Workload, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := c.ImportVm(ctx)
	_ = s.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Start{Start: &containerv1.ImportVmStart{WorkloadId: wid, Labels: map[string]string{"kild.vm": "1"}}}})
	for range pieces {
		_ = s.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Data{Data: make([]byte, 100_000)}})
	}
	if cut {
		cancel()
	}
	res, err := s.CloseAndReceive()
	if err != nil {
		return nil, err
	}
	return res.Msg.Workload, nil
}

func TestVmImport(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	w, err := importVM(t, c, 5, false)
	if err != nil {
		t.Fatal(err)
	}
	in := f.instances[handleOf(wid)]
	if w.State != exited || w.WorkloadId != wid || w.Vm.Image != "debian/13/cloud" || w.Spec.Labels["kild.vm"] != "1" || in.Config[keyTemporary] != "" || in.Devices["eth0"]["host_name"] != tapOf(in.Name) {
		t.Errorf("%v %v", w, in.Config)
	}
	h := f.made()[0].Header
	if h.Get("X-Incus-config") != keyTemporary+"=true" || h.Get("X-Incus-devices") != "" || h.Get("X-Incus-name") != in.Name || h.Get("X-Incus-pool") != "default" {
		t.Errorf("%v", h)
	}
	_, err = importVM(t, c, 1, false)
	wantErr(t, err, connect.CodeAlreadyExists)
	if w, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Vm.MustExist = true })); err != nil || w.State != running {
		t.Errorf("%v, %v", w, err)
	}
	f2 := newFake(t)
	f2.version = "6.0.7"
	_, c = f2.start(nil)
	_, err = importVM(t, c, 1, false)
	wantErr(t, err, connect.CodeFailedPrecondition, "7.0.2 (long-term support)", "Update Incus")
	for v, old := range map[string]bool{"6.0.7": true, "6.23": true, "7.0.0": true, "7.0.2": false, "7.0.9": false, "7.1": true, "7.5.1": true, "7.6": false, "7.6.0": false, "8.0": false, "": false} {
		if (serverInfo{Version: v}).oldImport() != old {
			t.Errorf("%q: not %v", v, old)
		}
	}
}

// An archive that would bring its own configuration is deleted before it can start.
func TestVmImportForeign(t *testing.T) {
	for _, k := range []string{"raw.qemu", "raw.apparmor", "security.nesting", "smbios11.x", "limits.kernel.x", "boot.host_shutdown_action", "cluster.evacuate", "environment.X"} {
		f := newFake(t)
		_, c := f.start(nil)
		f.imported[k] = "x"
		_, err := importVM(t, c, 1, false)
		wantErr(t, err, connect.CodeFailedPrecondition, k, "deleted again")
		if len(f.instances) != 0 || len(f.sent("PUT", "/state")) > 0 {
			t.Errorf("%s: it is still there", k)
		}
	}
	m := machine{Handle: "kild-x", Pool: "p"}
	for name, change := range map[string]func(*instance){
		"container": func(i *instance) { i.Type = "container" },
		"host disk": func(i *instance) {
			i.Devices["data"] = map[string]string{"type": "disk", "source": "/", "path": "/host"}
		},
		"root":        func(i *instance) { i.Devices["root"]["source"] = "/dev/sda" },
		"root type":   func(i *instance) { i.Devices["root"]["type"] = "unix-block" },
		"agent":       func(i *instance) { i.Devices["agent"] = map[string]string{"type": "disk", "source": "/etc"} },
		"network":     func(i *instance) { i.Devices["eth0"]["nictype"] = "physical" },
		"parent":      func(i *instance) { i.Devices["eth0"]["parent"] = "eth0" },
		"passed on":   func(i *instance) { i.Devices["gpu"] = map[string]string{"type": "gpu"} },
		"a profile":   func(i *instance) { i.Profiles = []string{"default", "admin"} },
		"swapped nic": func(i *instance) { i.Devices["eth0"] = map[string]string{"type": "disk"} },
	} {
		in := instance{Type: typeVM, Config: map[string]string{}, Devices: m.devices()}
		if err := allowed(&in); err != nil {
			t.Fatal(err)
		}
		if change(&in); allowed(&in) == nil {
			t.Errorf("%s is let in", name)
		}
	}
}

func TestVmImportCutShort(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	if _, err := importVM(t, c, 3, true); err == nil {
		t.Fatal("half an archive was taken")
	}
	// The same with a caller that stays, whose source breaks.
	r, w := io.Pipe()
	go func() { _, _ = w.Write(make([]byte, 1000)); _ = w.CloseWithError(errors.New("the store went away")) }()
	_, err := b.importVM(t.Context(), b.cl.Load(), &containerv1.ImportVmStart{WorkloadId: wid}, r)
	wantErr(t, err, connect.CodeAborted, "broke off", "the store went away")
	// Incus gets all there is, and that is half of one.
	for said, want := range map[string]string{
		`Create instance from backup: Error starting unpack: Failed to run: tar --zstd -xf - -C /x: exit status 2 (/*stdin*\ : Read error (39) : premature end)`:  "cut off or damaged",
		`Create instance from backup: Error starting unpack: Failed to run: tar --zstd -xf - -C /x: exit status 2 (tar (child): zstd: Cannot exec: No such file)`: "apt-get install -y zstd",
		`Create instance from backup: Error starting unpack: Failed to run: tar --zstd -xf - -C /x: exit status 2 (tar: root.img: No space left on device)`:       "storage is full",
	} {
		f.set(func() { f.importErr = said })
		_, err := importVM(t, c, 1, false)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), said) {
			t.Errorf("%v, want %q and what Incus said", err, want)
		}
	}
	if len(f.instances) != 0 || current(t, c) != nil {
		t.Error("something of it is left")
	}
}

// What does not fit is refused before anything is copied: a pool that is full
// stops every machine on it, and a plain directory is often the server's own disk.
func TestVmRoom(t *testing.T) {
	f := newFake(t)
	f.pools[0].Driver, f.used, f.free = "dir", 30*gib, 40*gib
	_, c := f.start(nil)
	in := box(t, f, c)
	snap := func(name string) error {
		_, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: in.Name, CheckpointId: in.Name + "." + name, LeaveRunning: true}))
		return err
	}
	if err := snap("one"); err != nil {
		t.Error(err)
	}
	backup := func() error { _, _, err := exportAll(t, c, in.Name); return err }
	n := len(f.changes())
	wantErr(t, backup(), connect.CodeResourceExhausted, "two copies of the machine's disk (60.0 GiB)", "40.0 GiB are free", "minFreeGiB")
	f.set(func() { f.reserve = 10 * gib }) // what only root may fill is no room, and one of the rest has to stay
	wantErr(t, snap("two"), connect.CodeResourceExhausted, "a copy of the machine's disk (30.0 GiB)", "30.0 GiB are free", "sudo incus storage info default")
	f.set(func() { f.then = 60 * gib }) // it was fuller then
	_, err := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: in.Name, CheckpointId: in.Name + ".one"}))
	wantErr(t, err, connect.CodeResourceExhausted, "what the disk had more on it then (30.0 GiB)")
	if len(f.changes()) != n {
		t.Errorf("it began all the same: %v", f.changes()[n:])
	}

	// Another pool shares what is the same, and has to have a little left all the same.
	f.set(func() { f.pools[0].Driver, f.free, f.reserve = "zfs", 2*gib, 0 })
	if err := errors.Join(backup(), snap("three")); err != nil {
		t.Error(err)
	}
	f.set(func() { f.free = gib / 2 })
	wantErr(t, snap("four"), connect.CodeResourceExhausted, "0.5 GiB are free", "stops the machines on it")
	wantErr(t, backup(), connect.CodeResourceExhausted)

	f2 := newFake(t)
	_, c = f2.start(nil)
	f2.set(func() { f2.free = gib / 2 })
	_, err = importVM(t, c, 1, false)
	wantErr(t, err, connect.CodeResourceExhausted, "in the storage pool default")
	f2.set(func() { f2.free = 2 * gib }) // enough for now, and not for the system
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	if w := inState(t, c, broken); !strings.Contains(w.Message, "for this system (1.1 GiB): 2.0 GiB are free") || len(f2.made()) > 0 {
		t.Errorf("%v", w)
	}
}

// The disk that Incus puts a backup on first fills up while it is sent.
func TestVmImportFillsTheDisk(t *testing.T) {
	f := newFake(t)
	b, _ := f.start(nil)
	var sent atomic.Int64
	src := reader(func(p []byte) (int, error) {
		if sent.Add(int64(len(p))) > 100<<20 {
			f.set(func() { f.free = gib / 2 })
		}
		return len(p), nil
	})
	_, err := b.importVM(t.Context(), b.cl.Load(), &containerv1.ImportVmStart{WorkloadId: wid}, src) // it never ends by itself
	wantErr(t, err, connect.CodeResourceExhausted, "not enough room on the disk with /var/lib/incus/backups", "0.5 GiB are free")
}

type reader func([]byte) (int, error)

func (r reader) Read(p []byte) (int, error) { return r(p) }

func TestVmStats(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	s, err := c.Stats(t.Context(), connect.NewRequest(&containerv1.StatsRequest{}))
	if err != nil || !s.Receive() || len(s.Msg().Stats) != 1 {
		t.Fatalf("%v %v", err, s.Err())
	}
	x := s.Msg().Stats[0]
	if x.Cpu < 0.8 || x.Cpu > 1.2 || x.MemoryBytes != 500<<20 || x.MemoryLimitBytes != 2<<30 || x.NetTxBps < 50*x.NetRxBps || x.NetRxBps == 0 {
		t.Errorf("%v", x)
	}
	f.set(func() { in.agent = false })
	if s, err = c.Stats(t.Context(), connect.NewRequest(&containerv1.StatsRequest{Handles: []string{in.Name}})); err != nil || !s.Receive() || s.Msg().Stats[0].MemoryBytes != 900<<20 {
		t.Error("without the agent, what its process holds")
	}
	if rx, tx, ok := netDev("Inter-| x\n face | y\n  eth0: 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16\nkildvm-1:7 0 0 0 0 0 0 0 8 0 0 0 0 0 0 0\n", "kildvm-1"); !ok || rx != 7 || tx != 8 {
		t.Error(rx, tx, ok)
	}
}

func TestListVmImages(t *testing.T) {
	f := newFake(t)
	b, c := f.start(map[string]any{"imageListMinutes": 0.0001})
	names := func() (out []string) {
		res, err := c.ListVmImages(t.Context(), connect.NewRequest(&containerv1.ListVmImagesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range res.Msg.Images {
			out = append(out, fmt.Sprint(i.Alias, " ", i.CloudInit, " ", i.SizeBytes))
		}
		return out
	}
	want := []string{"almalinux/10/cloud true 500000000", "alpine/3.23/cloud true 91000000", "debian/13 false 290000000", "debian/13/cloud true 300000000"}
	if got := names(); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
	b.images.mu.Lock()
	b.images.http.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("no such host") })
	b.images.at = time.Time{} // it is time to read it again
	b.images.mu.Unlock()
	if got := names(); !slices.Equal(got, want) {
		t.Errorf("the last list is not used: %q", got)
	}
}

// ---- DHCP, by its bytes ----

func ask(kind byte, change func(q []byte) []byte, opts ...byte) []byte {
	mac := []byte{2, 1, 2, 3, 4, 5}
	q := make([]byte, bootpLen)
	q[0], q[1], q[2] = 1, 1, 6
	copy(q[4:], "\xde\xad\xbe\xef")
	copy(q[28:], mac)
	q = append(append(append(q, cookie...), 53, 1, kind), append(opts, 255)...)
	if change != nil {
		q = change(q)
	}
	f := udpFrame([]byte{255, 255, 255, 255, 255, 255}, [4]byte{}, [4]byte{255, 255, 255, 255}, q)
	copy(f[6:], mac)
	f[34], f[35], f[36], f[37] = 0, 68, 0, 67
	return f
}

func TestDHCP(t *testing.T) {
	d := &dhcp{MAC: "02:01:02:03:04:05", Address: netip.MustParsePrefix("10.7.0.5/24"), Gateway: netip.MustParseAddr("10.7.0.1"), DNS: []netip.Addr{netip.MustParseAddr("10.7.0.1")},
		MTU: 1420, Host: "box", Lease: time.Hour}
	own, other, gw := []byte{10, 7, 0, 5}, []byte{10, 7, 0, 9}, []byte{10, 7, 0, 1}
	opt := func(code byte, v []byte) []byte { return append([]byte{code, byte(len(v))}, v...) }
	from := func(ip []byte) func([]byte) []byte { return func(q []byte) []byte { copy(q[12:16], ip); return q } }
	for _, c := range []struct {
		name  string
		frame []byte
		kind  byte // of the answer; 0: none
		asked bool
	}{
		{"discover", ask(dhcpDiscover, nil), dhcpOffer, true},
		{"request", ask(dhcpRequest, nil, append(opt(50, own), opt(54, gw)...)...), dhcpAck, true},
		{"renew", ask(dhcpRequest, from(own)), dhcpAck, true},
		{"another address", ask(dhcpRequest, nil, opt(50, other)...), dhcpNak, true},
		{"another server's", ask(dhcpRequest, nil, append(opt(50, other), opt(54, other)...)...), 0, true},
		{"inform", ask(dhcpInform, from(own)), dhcpAck, true},
		{"release", ask(7, from(own)), 0, false},
		{"another MAC inside", ask(dhcpDiscover, func(q []byte) []byte { q[30] = 9; return q }), 0, false},
		{"another MAC outside", func() []byte { f := ask(dhcpDiscover, nil); f[7] = 9; return f }(), 0, false},
		{"cut option", ask(dhcpDiscover, func(q []byte) []byte { return append(q[:len(q)-1], 50, 200, 1) }), dhcpOffer, true},
		{"no cookie", ask(dhcpDiscover, func(q []byte) []byte { q[bootpLen] = 0; return q }), 0, false},
		{"empty", nil, 0, false},
	} {
		r, asked := d.answer(c.frame)
		if asked != c.asked || (r != nil) != (c.kind != 0) {
			t.Errorf("%s: %d bytes, asked %v", c.name, len(r), asked)
			continue
		}
		for n := range c.frame { // no length of it makes it fail
			d.answer(c.frame[:n])
		}
		if r == nil {
			continue
		}
		ip, udp, q := r[14:34], r[34:], r[42:]
		if checksum(0, ip) != 0 || int(binary.BigEndian.Uint16(ip[2:])) != len(r)-14 || int(binary.BigEndian.Uint16(udp[4:])) != len(udp) {
			t.Errorf("%s: header", c.name)
		}
		pseudo := append(append(append([]byte{}, ip[12:20]...), 0, 17), udp[4], udp[5])
		if checksum(^checksum(0, pseudo), udp) != 0 {
			t.Errorf("%s: UDP checksum", c.name)
		}
		o := options(q[bootpLen+4:])
		if o[53][0] != c.kind || string(o[54]) != string(gw) || string(q[4:8]) != "\xde\xad\xbe\xef" {
			t.Errorf("%s: %v", c.name, o)
		}
		if c.kind == dhcpNak {
			if o[3] != nil || string(q[16:20]) != "\x00\x00\x00\x00" {
				t.Errorf("%s gives an address", c.name)
			}
			continue
		}
		if string(o[1]) != "\xff\xff\xff\x00" || string(o[3]) != string(gw) || string(o[6]) != string(gw) || string(o[26]) != "\x05\x8c" || string(o[12]) != "box" {
			t.Errorf("%s: %v", c.name, o)
		}
		if c.name == "inform" {
			continue
		}
		if string(q[16:20]) != string(own) || string(o[51]) != "\x00\x00\x0e\x10" {
			t.Errorf("%s: address %v, lease %v", c.name, q[16:20], o[51])
		}
	}
	d.Silent = true
	if r, _ := d.answer(ask(dhcpDiscover, nil)); r != nil {
		t.Error("it answers a system that has the address written into it")
	}
	arp := append(append([]byte{255, 255, 255, 255, 255, 255, 2, 1, 2, 3, 4, 5, 8, 6}, make([]byte, 14)...), append(own, make([]byte, 10)...)...)
	if _, asked := d.answer(arp); !asked {
		t.Error("ARP from its address is a sign of life")
	}
}

// A process that does not answer Incus may still write to the disk, and Incus
// itself would delete, restore or start it all the same: its power is cut first.
func TestVmHangingProcess(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	if _, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{CheckpointId: in.Name + ".one", LeaveRunning: true})); err != nil {
		t.Fatal(err)
	}
	hang := func() { f.set(func() { in.StatusCode = statusError }) }
	hang()
	if w := current(t, c); w.State != containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED || !strings.Contains(w.Message, "cannot say") {
		t.Fatalf("%v", w)
	}
	n := len(f.changes())
	_, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Resources.CpuMillis = 1000 }))
	wantErr(t, err, connect.CodeFailedPrecondition, "no second one on the same disk", "Force off")
	if len(f.changes()) != n {
		t.Error("changed all the same")
	}
	_, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name}))
	wantErr(t, err, connect.CodeAborted, "does not answer", "Force it off")
	if _, err := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{CheckpointId: in.Name + ".one"})); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, c, spec()); err != nil {
		t.Fatal(err)
	}
	hang()
	if res, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Force: true})); err != nil || res.Msg.Workload.State != exited {
		t.Fatalf("%v, %v", res, err)
	}
	hang()
	if _, err := c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: in.Name})); err != nil {
		t.Fatal(err)
	}
}

// Of an instance that Incus cannot read, its list has a name and nothing else.
// That is not a deleted machine, and the others go on.
func TestVmUnreadable(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	if _, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.WorkloadId = "res_other-vm" })); err != nil {
		t.Fatal(err)
	}
	other := handleOf("res_other-vm")
	eventually(t, "the other one runs", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.instances[other] != nil && f.instances[other].on()
	})
	joined := func() bool { return f.net.where(tapOf(in.Name)) == "in /run/netns/kild-1" }
	for what, set := range map[string]func(on bool){
		"its state cannot be read":  func(on bool) { f.stubs = map[string]bool{in.Name: on} },
		"made since the list was":   func(on bool) { f.hidden = on },
		"its project is not to see": func(on bool) { f.hang = map[bool]string{true: "/instances"}[on] },
	} {
		f.set(func() { set(true) })
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_ = b.sync(ctx, b.cl.Load())
		cancel()
		if !joined() {
			t.Errorf("%s: taken for deleted, and its network is gone", what)
		}
		f.set(func() { set(false) })
	}
	f.set(func() { f.stubs = map[string]bool{in.Name: true} })
	if w := current(t, c); w.GetState() != running || !strings.Contains(w.Message, "unavailable on this server") {
		t.Errorf("%v", w)
	}
	for _, force := range []bool{true, false} {
		if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: other, Force: force})); err != nil {
			t.Errorf("the other one: %v", err)
		}
	}
}

// An Incus that takes connections and never answers holds up no call, and Test
// connection says at which step it hangs.
func TestIncusHangs(t *testing.T) {
	f := newFake(t)
	b, c := f.start(map[string]any{"requestTimeout": 0.3, "reconcileInterval": 0.05})
	in := box(t, f, c)
	f.set(func() { f.hang = "/storage-pools" })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	res := b.test(ctx, config(nil)) // its requestTimeout is longer than this call may take
	if last := res.Steps[len(res.Steps)-1]; ctx.Err() != nil || res.Ok || last.Name != "Storage pool" || !strings.Contains(last.Message, "it hangs") || !strings.Contains(last.Message, "sudo systemctl restart incus") {
		t.Errorf("in time: %v, %v", ctx.Err() == nil, res)
	}
	f.set(func() { f.hang = "/" })
	_, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name}))
	wantErr(t, err, connect.CodeUnavailable, "it hangs")
	eventually(t, "the look at all machines gives up", func() bool { return !f.followed() })
	n := f.net.joined()
	f.set(func() { f.hang = ""; f.reboot(in) }) // which nobody heard
	eventually(t, "it is followed again", func() bool { return f.net.joined() > n })
}

// The new size does not start: it runs again with the old one, on the same disk.
func TestVmResizeDoesNotStart(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	box(t, f, c)
	f.set(func() { f.maxMemory = "68719476736" })
	_, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Resources.MemoryBytes, s.Vm.DiskBytes = 64<<30, 30<<30 }))
	wantErr(t, err, connect.CodeResourceExhausted, "too little free memory", "runs again")
	if w := inState(t, c, running); w.Spec.Resources.MemoryBytes != 2<<30 || w.Vm.DiskBytes != 30<<30 || w.Message != "" {
		t.Errorf("%v", w)
	}
	if len(f.made()) != 1 || len(f.sent("DELETE", "")) != 0 {
		t.Error("made again")
	}
}

// What somebody changes with Incus' own tools is told, also what was taken out.
// Kild's notes leave it, and the next deployment sets it again.
func TestVmChangedOutside(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	if w := current(t, c); w.Message != "" {
		t.Fatalf("nobody changed anything: %q", w.Message)
	}
	f.set(func() {
		in.Config["limits.memory"], in.Config["limits.cpu.priority"] = "4GiB", "5"
		delete(in.Devices, "eth0")
	})
	says := func() string {
		w := current(t, c)
		for _, want := range []string{"limits.memory is 4GiB and was 2.0 GiB", "eth0 host_name was taken out", "limits.cpu.priority was added (5)"} {
			if !strings.Contains(w.Message, want) {
				t.Errorf("%q does not say %q", w.Message, want)
			}
		}
		return w.Message
	}
	before := says()
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Force: true})); err != nil {
		t.Fatal(err)
	}
	if after := says(); after != before || in.Devices["eth0"] != nil {
		t.Errorf("a stop put something back: %q", after)
	}
	if w, err := apply(t, c, spec()); err != nil || in.Config["limits.memory"] != "2147483648" || in.Devices["eth0"] == nil || strings.Contains(w.Message, "taken out") {
		t.Errorf("%v, %v", w, err)
	}
}

// Incus writes the disk first. When that breaks off, the machine stays off until
// a snapshot is back, also after the agent was restarted. When Incus begins
// nothing, it runs again.
func TestVmRestoreBrokeOff(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	id := in.Name + ".one"
	take := func(c containerv1connect.ContainerServiceClient, id string) error {
		_, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{CheckpointId: id, LeaveRunning: true}))
		return err
	}
	restore := func(c containerv1connect.ContainerServiceClient) error {
		_, err := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{CheckpointId: id}))
		return err
	}
	if err := take(c, id); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.refuses = "Not now" })
	if err := restore(c); err == nil {
		t.Fatal("it was refused")
	}
	if w := inState(t, c, running); w.Message != "" || in.Config[keyRestoring]+in.Config[keyStop] != "" {
		t.Errorf("nothing of it was touched: %v %v", w, in.Config)
	}

	f.set(func() { f.refuses, f.restoreErr = "", "write: no space left on device" })
	wantErr(t, restore(c), connect.CodeResourceExhausted, "storage is full", "Restore one again")
	b.cancel()
	_, c = f.start(nil)
	if w := current(t, c); w.State != exited || !strings.Contains(w.Message, "part old and part new") {
		t.Errorf("%v", w)
	}
	_, err := apply(t, c, spec())
	wantErr(t, err, connect.CodeFailedPrecondition, "Restore one again")
	wantErr(t, take(c, in.Name+".two"), connect.CodeFailedPrecondition, "Restore one again")
	_, _, err = exportAll(t, c, in.Name)
	wantErr(t, err, connect.CodeFailedPrecondition, "Restore one again")
	if in.on() {
		t.Fatal("it runs from half a disk")
	}
	f.set(func() { f.restoreErr = "" })
	if err := restore(c); err != nil {
		t.Fatal(err)
	}
	if w, err := apply(t, c, spec()); err != nil || w.State != running || w.Message != "" {
		t.Errorf("%v, %v", w, err)
	}
}

// What somebody added in Incus is not in a backup, or it could not be put back.
func TestVmExportOfChanged(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	f.set(func() {
		in.Config["security.protection.delete"], in.Config["snapshots.schedule"] = "true", "@daily"
		in.Devices["data"] = map[string]string{"type": "disk", "pool": "default", "source": "vol", "path": "/data"}
	})
	if _, _, err := exportAll(t, c, in.Name); err != nil {
		t.Fatal(err)
	}
	copied := f.made()[1].Body
	if d := deviceMap(copied["devices"])["data"]; len(d) != 1 || d["type"] != "none" {
		t.Errorf("%v", d)
	}
	if v, ok := copied["config"].(map[string]any)["security.protection.delete"]; !ok || v != "" {
		t.Error("the copy could not be deleted")
	}
	if in.Devices["data"]["type"] != "disk" || in.Config["snapshots.schedule"] == "" {
		t.Error("the machine itself was changed")
	}
}

// A backup that was cut off leaves its snapshot. One that is being made keeps it.
func TestVmLeftoverSnapshot(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	defer b.use("kild-tmp-busy")()
	f.set(func() {
		in.Snapshots = []instanceSnapshot{{Name: "kild-tmp-dead"}, {Name: "kild-tmp-busy"}, {Name: "mine"}}
	})
	if err := b.sync(t.Context(), b.cl.Load()); err != nil {
		t.Fatal(err)
	}
	if v := in.view(); v.has("kild-tmp-dead") || !v.has("kild-tmp-busy") || !v.has("mine") {
		t.Errorf("%v", v.Snapshots)
	}
}

// Kild turned it off to change it, and it does not start in any size. That is
// nobody's shutdown: who watches it has to try again.
func TestVmStartFailsAfterItsShutdown(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	f.set(func() { f.startErr = "Cannot allocate memory" })
	_, err := apply(t, c, spec(func(s *containerv1.WorkloadSpec) { s.Resources.CpuMillis = 4000 }))
	wantErr(t, err, connect.CodeResourceExhausted)
	b.refresh(t.Context(), b.cl.Load(), in.Name, "instance-shutdown") // that shutdown is heard of now
	if w := current(t, c); w.State != exited || w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_UNSPECIFIED || in.on() {
		t.Errorf("%v", w)
	}
	f.set(func() { f.startErr = "" })
	box(t, f, c)
	f.set(func() { f.halt(in); f.emit(lifecycle("instance-shutdown", in.Name)) })
	eventually(t, "the next one is from inside", func() bool { return current(t, c).Vm.StopReason == containerv1.VmStopReason_VM_STOP_REASON_GUEST })
}

// A machine that was made and did not start takes corrected keys and cloud-init.
// One that ran keeps what it had: cloud-init would run again over its system.
func TestVmFirstStartTakesCorrections(t *testing.T) {
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJ8qRSQWnfMOJ7Uy2yEpdSJ2X6tO1fQ7YbqWpB1sYq5P you@laptop"
	with := func(text string, keys ...string) *containerv1.WorkloadSpec {
		return spec(func(s *containerv1.WorkloadSpec) { s.Vm.CloudInit, s.Vm.SshKeys, s.Vm.StaticAddress = text, keys, true })
	}
	f := newFake(t)
	f.startErr = "Cannot allocate memory"
	_, c := f.start(nil)
	if _, err := apply(t, c, with("#cloud-config\nold: 1")); err != nil {
		t.Fatal(err)
	}
	inState(t, c, broken)
	in := f.instances[handleOf(wid)]
	static := in.Config[keyNetConfig]
	f.set(func() { f.startErr = "" })
	_, err := apply(t, c, with("", "no key"))
	wantErr(t, err, connect.CodeInvalidArgument, "SSH key 1")
	if w, err := apply(t, c, with("", key)); err != nil || w.State != running {
		t.Fatalf("%v, %v", w, err)
	}
	if in.Config[keyUserData] != "" || !strings.Contains(in.Config[keyVendorData], key) || static == "" || in.Config[keyNetConfig] != static || len(f.made()) != 1 {
		t.Errorf("%v", in.Config)
	}
	if _, err := apply(t, c, with("#cloud-config\nnew: 1")); err != nil || in.Config[keyUserData] != "" || !strings.Contains(in.Config[keyVendorData], key) {
		t.Errorf("%v, %v", err, in.Config)
	}
}

// A deletion that was taken back leaves no date.
func TestVmRetiredAndBack(t *testing.T) {
	f := newFake(t)
	_, c := f.start(nil)
	in := box(t, f, c)
	for _, retire := range []bool{true, false} {
		res, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name, Retire: retire}))
		if err != nil || (res.Msg.Workload.Vm.RetiredAtMs > 0) != retire {
			t.Errorf("%v: %v, %v", retire, res, err)
		}
	}
}

// One that Incus cannot read in any way is shown as it last was, and hides nobody.
func TestVmLost(t *testing.T) {
	f := newFake(t)
	b, c := f.start(nil)
	in := box(t, f, c)
	if err := b.sync(t.Context(), b.cl.Load()); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.stubs, f.lost = map[string]bool{in.Name: true}, map[string]bool{in.Name: true} })
	if w := current(t, c); w.GetState() != containerv1.WorkloadState_WORKLOAD_STATE_UNSPECIFIED || !strings.Contains(w.GetMessage(), "Failed fetching the instance") {
		t.Errorf("%v", w)
	}
	b.mu.Lock()
	clear(b.last)
	b.mu.Unlock()
	if _, err := c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{})); err == nil {
		t.Error("a machine that nobody knows of was left out in silence")
	}
}

func TestVmStartTakesTooLong(t *testing.T) {
	f := newFake(t)
	_, c := f.start(map[string]any{"startTimeout": 0.3})
	in := box(t, f, c)
	if _, err := c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: in.Name})); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.hang = "/state" })
	_, err := apply(t, c, spec())
	wantErr(t, err, connect.CodeDeadlineExceeded, "within 300ms", "startTimeout")
}
