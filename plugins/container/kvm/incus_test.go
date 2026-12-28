//go:build linux && incus

package kvm

// The component against a real Incus, with real virtual machines: root, KVM and
// about 10 GB of disk. `just test-incus` compiles what is needed and runs it.
//
//	KILD_TEST_INCUS=<directory>   c-kvm, c-container and net-bridge are in it
//	KILD_TEST_CONTAINERD=<socket> for the container; without it, this server's own
//
// An Incus that is missing is installed with the command Kild shows its users,
// and stays installed. The machines are in a project of their own (kild-test),
// which is removed at the end. A test that fails prints what Incus and QEMU said.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	coreconfig "github.com/lu2000luk/kild/core/config"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	"github.com/lu2000luk/kild/plugins/hostreq"
	"github.com/lu2000luk/kild/sdk/go/require"
)

const (
	realProject = "kild-test"
	realNet     = "incus-test"
	realKey     = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIJ8qRSQWnfMOJ7Uy2yEpdSJ2X6tO1fQ7YbqWpB1sYq5P test@kild"
)

type realHost struct {
	*testing.T
	vms, containers containerv1connect.ContainerServiceClient
	net             networkv1connect.NetworkServiceClient
	dns, gateway    string
	image           string
	attached        map[string]string // the address of a workload
}

func sh(ctx context.Context, command string) (string, error) {
	b, err := exec.CommandContext(ctx, "bash", "-c", command).CombinedOutput()
	return string(b), err
}

func TestRealIncus(t *testing.T) {
	bin := os.Getenv("KILD_TEST_INCUS")
	if bin == "" {
		t.Skip("starts real virtual machines: run `just test-incus` on a Linux machine with KVM")
	}
	ctx := t.Context()
	for _, r := range tools {
		if r.Name == hostreq.KVM.Name {
			continue // a runner's is nested; what is wrong with it, Test connection says
		}
		s := require.Explain(r, require.LocalFacts(), require.Detect(ctx, r, exec.LookPath, nil))
		if s.Met {
			continue
		}
		if len(s.Recipes) == 0 {
			t.Fatalf("%s is missing, and Kild has no command for this system", r.Name)
		}
		t.Logf("%s: %s", r.Name, s.Recipes[0].Command)
		if out, err := sh(ctx, s.Recipes[0].Command); err != nil {
			t.Fatalf("the command that Kild shows for %s failed: %v\n%s", r.Name, err, out)
		}
	}

	h := component.New(component.Options{Config: coreconfig.NewResolver(nil, nil), Logger: slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn})), StateDir: t.TempDir()})
	for id, name := range map[string]string{ID: "c-kvm", "c/container": "c-container", "net/bridge": "net-bridge"} {
		h.Register(component.Definition{ID: id, Mode: component.ModeProcess, Binary: filepath.Join(bin, name)})
	}
	if err := h.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		if t.Failed() {
			for _, in := range h.List() {
				lines, _ := h.Logs(in.ID)
				for _, l := range lines {
					t.Log(in.Component, l.Level, l.Msg, l.Attrs)
				}
			}
			for _, c := range []string{"incus --version", "incus list --all-projects", "incus storage list", "incus project show " + realProject, "ip -br link", "nft list ruleset", "journalctl -u incus --no-pager -n 100",
				"for i in $(incus list --project " + realProject + " -c n -f csv); do incus info --project " + realProject + " --show-log $i; incus config show --project " + realProject + " $i; done", "dmesg | tail -n 50", "df -h"} {
				out, err := sh(bg, c)
				t.Logf("$ %s: %v\n%s", c, err, out)
			}
		}
		c, cancel := context.WithTimeout(bg, 20*time.Second)
		defer cancel()
		_ = h.Close(c)
		out, err := sh(bg, "incus project delete --force "+realProject+" </dev/null || { for i in $(incus list --project "+realProject+" -c n -f csv); do incus delete -f --project "+realProject+" $i; done; "+
			"for i in $(incus image list --project "+realProject+" -c f -f csv); do incus image delete --project "+realProject+" $i; done; incus project delete "+realProject+"; }")
		if err != nil {
			t.Logf("the project %s is left: %s", realProject, out)
		}
	})
	conn := func(id string, change map[string]any) component.Conn {
		t.Helper()
		info, err := h.Describe(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c := map[string]any{}
		if err := json.Unmarshal(info.Defaults, &c); err != nil {
			t.Fatal(err)
		}
		for k, v := range change {
			c[k] = v
		}
		raw, _ := json.Marshal(c)
		sn, err := h.Create(ctx, component.CreateRequest{Component: id, Name: "test", Config: raw})
		if err != nil {
			t.Fatal(err)
		}
		for end := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			s, _ := h.Get(sn.ID)
			if c, err := h.Conn(sn.ID); err == nil && s.State == component.StateServing {
				return c
			}
			if time.Now().After(end) || s.State == component.StateDegraded {
				t.Fatalf("%s does not serve: %s %s", id, s.State, s.Reason)
			}
		}
	}
	socket := os.Getenv("KILD_TEST_CONTAINERD")
	if socket == "" {
		socket = "/run/containerd/containerd.sock"
	}
	nc := conn("net/bridge", map[string]any{"namePrefix": "kild-net-", "ipv4Pool": "10.98.0.0/16", "minIntervalMillis": 50, "egressTableBase": 7900, "egressMarkBase": 20900})
	vc := conn(ID, map[string]any{"project": realProject, "reconcileInterval": 3, "statusCache": 2, "freezeTimeout": 300, "makeTimeout": 20}) // a plain directory copies the disk while it is held
	cc := conn("c/container", map[string]any{"namespace": "kild-runtime-test", "cgroupParent": "/kild-runtime-test", "containerdAddress": socket, "logPollMs": 50})
	r := &realHost{T: t, net: networkv1connect.NewNetworkServiceClient(nc.HTTPClient, nc.BaseURL), vms: containerv1connect.NewContainerServiceClient(vc.HTTPClient, vc.BaseURL),
		containers: containerv1connect.NewContainerServiceClient(cc.HTTPClient, cc.BaseURL), attached: map[string]string{}}

	nw, err := r.net.EnsureNetwork(ctx, connect.NewRequest(&networkv1.EnsureNetworkRequest{Spec: &networkv1.NetworkSpec{Id: realNet, EnvironmentId: realNet, Ipv4: true}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = r.net.DeleteNetwork(context.WithoutCancel(ctx), connect.NewRequest(&networkv1.DeleteNetworkRequest{Id: realNet, Force: true}))
	})
	r.gateway = nw.Msg.Network.GatewayIpv4
	if r.dns = nw.Msg.Network.Dns; r.dns == "" {
		r.dns = r.gateway
	}
	list, err := r.vms.ListVmImages(ctx, connect.NewRequest(&containerv1.ListVmImagesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	version := ""
	for _, i := range list.Msg.Images { // the newest Alpine, which is the smallest system
		if v, ok := strings.CutPrefix(i.Alias, "alpine/"); ok && i.CloudInit && v[0] >= '0' && v[0] <= '9' {
			if v = strings.TrimSuffix(v, "/cloud"); version == "" || require.Compare(v, version) > 0 {
				version, r.image = v, i.Alias
			}
		}
	}
	if r.image == "" {
		t.Fatalf("no Alpine among %d systems", len(list.Msg.Images))
	}
	t.Logf("%d systems, taking %s", len(list.Msg.Images), r.image)

	t.Run("life", func(t *testing.T) { r.on(t).life() })
	t.Run("names", func(t *testing.T) { r.on(t).names() })
	t.Run("display", func(t *testing.T) { r.on(t).display() })
	t.Run("nothing is left", func(t *testing.T) {
		out, err := sh(ctx, "incus list --project "+realProject+" -c n -f csv; ip -o link | grep "+tapPrefix+"; for n in $(ls /run/netns); do ip -n $n -o link | grep "+tapPrefix+"; done; true")
		if err != nil || strings.TrimSpace(out) != "" {
			t.Errorf("%v: %s", err, out)
		}
	})
}

func (r *realHost) on(t *testing.T) *realHost { c := *r; c.T = t; return &c }

// attach gives a workload its place in the environment's network.
func (r *realHost) attach(workload, name string) *containerv1.NetworkJoin {
	r.Helper()
	at, err := r.net.Attach(r.Context(), connect.NewRequest(&networkv1.AttachRequest{NetworkId: realNet, WorkloadId: workload, Aliases: []string{name}, Kind: networkv1.AttachmentKind_ATTACHMENT_KIND_NETNS}))
	if err != nil {
		r.Fatal(err)
	}
	r.attached[workload], _, _ = strings.Cut(at.Msg.Attachment.Ipv4, "/")
	return &containerv1.NetworkJoin{NetnsPath: at.Msg.Attachment.NetnsPath, DnsServers: []string{r.dns}, Hostname: name}
}

func (r *realHost) machine(name, cloudInit string) *containerv1.WorkloadSpec {
	r.Helper()
	id := fmt.Sprintf("real-%s-%d", name, time.Now().UnixNano())
	s := &containerv1.WorkloadSpec{WorkloadId: id, Labels: map[string]string{"kild.vm": "1"}, Network: r.attach(id, name), Resources: &containerv1.Resources{CpuMillis: 1000, MemoryBytes: 512 << 20},
		Vm: &containerv1.VmSpec{Image: r.image, DiskBytes: 5 << 30, SshKeys: []string{realKey}, CloudInit: cloudInit}}
	r.Cleanup(func() {
		_, _ = r.vms.Delete(context.WithoutCancel(r.Context()), connect.NewRequest(&containerv1.DeleteRequest{Handle: handleOf(id)}))
	})
	return s
}

func (r *realHost) apply(c containerv1connect.ContainerServiceClient, s *containerv1.WorkloadSpec) *containerv1.Workload {
	r.Helper()
	res, err := c.Apply(r.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	if err != nil {
		r.Fatal(err)
	}
	return res.Msg.Workload
}

// until waits for a workload to be as asked for.
func (r *realHost) until(c containerv1connect.ContainerServiceClient, handle, what string, ok func(*containerv1.Workload) bool) *containerv1.Workload {
	r.Helper()
	var last *containerv1.Workload
	for end := time.Now().Add(8 * time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
		res, err := c.List(r.Context(), connect.NewRequest(&containerv1.ListRequest{}))
		if err != nil {
			r.Fatal(err)
		}
		last = nil
		for _, w := range res.Msg.Workloads {
			if w.Handle == handle {
				last = w
			}
		}
		if last != nil && ok(last) {
			return last
		}
		if last.GetState() == containerv1.WorkloadState_WORKLOAD_STATE_FAILED {
			break
		}
	}
	r.Fatalf("not %s: %v", what, last)
	return nil
}

func ready(w *containerv1.Workload) bool {
	return w.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING && w.Vm.GetAgent()
}

func (r *realHost) run(c containerv1connect.ContainerServiceClient, handle, script string) (string, int32, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	s := c.Exec(ctx)
	defer func() { _ = s.CloseRequest(); _ = s.CloseResponse() }()
	if err := s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: handle, Command: []string{"sh", "-c", script}}}}); err != nil && !errors.Is(err, io.EOF) {
		return "", 0, err
	}
	var out strings.Builder
	for {
		res, err := s.Receive()
		if err != nil {
			return out.String(), 0, err
		}
		out.Write(res.GetStdout())
		out.Write(res.GetStderr())
		if m, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
			return strings.TrimSpace(out.String()), m.ExitCode, nil
		}
	}
}

// must runs a script in a machine and answers what it wrote.
func (r *realHost) must(handle, script string) string {
	r.Helper()
	out, code, err := r.run(r.vms, handle, script)
	if err != nil || code != 0 {
		r.Fatalf("%s: exit code %d, %v\n%s", script, code, err, out)
	}
	return out
}

func (r *realHost) life() {
	ctx := r.Context()
	step := func(name string) { r.Logf("%s  %s", time.Now().Format(time.TimeOnly), name) }

	step("it is made and starts")
	s := r.machine("machine", "#cloud-config\nruncmd:\n  - echo made > /root/made\n")
	h := r.apply(r.vms, s).Handle
	w := r.until(r.vms, h, "running", ready)
	if w.Vm.DiskBytes != 5<<30 || w.Vm.Image != r.image || w.Pull.GetPhase() == "failed" {
		r.Errorf("%v", w)
	}
	out, err := sh(ctx, "incus config set --project "+realProject+" "+h+" raw.qemu=-snapshot")
	if err == nil {
		r.Error("the project lets raw.qemu in: it is not restricted")
	}
	r.Logf("raw.qemu: %s", out)
	w = r.until(r.vms, h, "set up by cloud-init", func(w *containerv1.Workload) bool {
		return slices.Contains([]string{"done", "error"}, w.Vm.GetCloudInit().GetStatus())
	})
	r.Logf("cloud-init: %v", w.Vm.CloudInit)
	if got := r.must(h, "cat /root/made"); got != "made" {
		r.Errorf("cloud-init's text was not run: %q", got)
	}
	r.must(h, "grep -rq "+strings.Fields(realKey)[1]+" /root/.ssh /home/*/.ssh")
	address := func() {
		r.Helper()
		var out string
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
			var code int32
			out, code, err = r.run(r.vms, h, "ip -4 addr show && ping -c1 -W2 "+r.gateway)
			if err == nil && code == 0 && strings.Contains(out, r.attached[s.WorkloadId]+"/") {
				return
			}
		}
		r.Fatalf("it is not in its network as %s: %v\n%s", r.attached[s.WorkloadId], err, out)
	}
	address()
	if m := r.until(r.vms, h, "there", ready).Message; m != "" {
		r.Errorf("its page complains: %s", m)
	}

	step("its console asks who is there")
	func() {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		c := r.vms.Exec(ctx)
		if err := c.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Tty: true, Cols: 80, Rows: 24}}}); err != nil {
			r.Fatal(err)
		}
		go func() {
			for ctx.Err() == nil {
				_ = c.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte("\r")}})
				time.Sleep(3 * time.Second)
			}
		}()
		var seen strings.Builder
		for !strings.Contains(seen.String(), "login:") {
			m, err := c.Receive()
			if err != nil {
				r.Fatalf("no login prompt: %v\n%q", err, seen.String())
			}
			seen.Write(m.GetStdout())
		}
	}()
	if _, code, err := r.run(r.vms, h, "exit 7"); err != nil || code != 7 {
		r.Errorf("exit code %d, %v", code, err)
	}

	step("a snapshot, and back to it")
	r.must(h, "command -v fsfreeze || apk add --no-cache util-linux-misc")
	r.must(h, "echo one > /root/state")
	cl := &client{project: realProject}
	foretold, free, _ := newHostNet().Space(cl.diskFile("default", h, ""))
	snap, err := r.vms.Checkpoint(ctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: h, CheckpointId: h + ".first", LeaveRunning: true}))
	if err != nil {
		r.Fatal(err)
	}
	// What a copy takes in a plain directory, which Incus does not say (room). It writes on meanwhile.
	if driver, _ := sh(ctx, "incus storage show default | sed -n 's/^driver: //p'"); strings.TrimSpace(driver) == "dir" {
		blocks, err := sh(ctx, "stat -c %b "+cl.diskFile("default", h, "first"))
		n, _ := strconv.ParseUint(strings.TrimSpace(blocks), 10, 64)
		r.Logf("a copy of its disk: %d MiB foretold, %d MiB taken, %d MiB free before", foretold>>20, n*512>>20, free>>20)
		if err != nil || n == 0 || n*512 > foretold+256<<20 || free == 0 {
			r.Errorf("the copy takes %q blocks (%v)", blocks, err)
		}
	}
	if !snap.Msg.Checkpoint.Clean {
		r.Errorf("it is not clean: %s", r.log(h))
	}
	r.must(h, "echo two > /root/state && sync")
	back, err := r.vms.Restore(ctx, connect.NewRequest(&containerv1.RestoreRequest{Handle: h, CheckpointId: h + ".first"}))
	if err != nil {
		r.Fatal(err)
	}
	if w := back.Msg.Workload; w.State != exited || w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_ASKED {
		r.Errorf("%v", w)
	}
	r.apply(r.vms, s)
	r.until(r.vms, h, "running again", ready)
	if got := r.must(h, "cat /root/state"); got != "one" {
		r.Errorf("after going back it says %q", got)
	}
	if _, err := r.vms.DeleteCheckpoint(ctx, connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: h + ".first"})); err != nil {
		r.Error(err)
	}

	step("it restarts from inside")
	const boot = "cat /proc/sys/kernel/random/boot_id"
	before := r.must(h, boot)
	_, _, _ = r.run(r.vms, h, "(sleep 1; reboot) >/dev/null 2>&1 &")
	for end := time.Now().Add(4 * time.Minute); ; time.Sleep(time.Second) {
		if id, code, err := r.run(r.vms, h, boot); err == nil && code == 0 && id != before {
			break
		}
		if time.Now().After(end) {
			r.Fatal("it did not come back")
		}
	}
	address()

	step("it is shut down from inside")
	_, _, _ = r.run(r.vms, h, "(sleep 1; poweroff) >/dev/null 2>&1 &")
	r.until(r.vms, h, "off by itself", func(w *containerv1.Workload) bool {
		return w.State == exited && w.Vm.StopReason == containerv1.VmStopReason_VM_STOP_REASON_GUEST
	})
	r.apply(r.vms, s)
	r.until(r.vms, h, "running after that", ready)

	step("it gets another size")
	s.Resources.MemoryBytes, s.Vm.DiskBytes = 768<<20, 6<<30
	r.apply(r.vms, s)
	r.until(r.vms, h, "running with its new size", ready)
	if got := r.must(h, "cat /sys/block/sda/size"); got != fmt.Sprint((6<<30)/512) {
		r.Errorf("its disk has %s sectors", got)
	}
	address()

	step("it is stopped, and its power is cut")
	for _, force := range []bool{false, true} {
		res, err := r.vms.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: h, Force: force}))
		if err != nil {
			r.Fatalf("force %v: %v", force, err)
		}
		if w := res.Msg.Workload; w.State != exited || w.Vm.StopReason != containerv1.VmStopReason_VM_STOP_REASON_ASKED {
			r.Errorf("force %v: %v", force, w)
		}
		r.apply(r.vms, s)
		r.until(r.vms, h, "running after a stop", ready)
	}

	step("a backup, and a machine from it")
	exp, err := r.vms.ExportVm(ctx, connect.NewRequest(&containerv1.ExportVmRequest{Handle: h}))
	if err != nil {
		r.Fatal(err)
	}
	var archive bytes.Buffer
	for exp.Receive() {
		archive.Write(exp.Msg().GetData())
	}
	if err := exp.Err(); err != nil {
		r.Fatal(err)
	}
	r.Logf("the archive has %d MiB", archive.Len()>>20)
	if bytes.Contains(archive.Bytes(), []byte(strings.Fields(realKey)[1])) { // compressed, so only a hint
		r.Error("what cloud-init was given is in the archive")
	}
	s2 := r.machine("second", "")
	send := func(b []byte) (*containerv1.Workload, error) {
		imp := r.vms.ImportVm(ctx)
		_ = imp.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Start{Start: &containerv1.ImportVmStart{WorkloadId: s2.WorkloadId, Labels: s2.Labels}}})
		for len(b) > 0 {
			n := min(len(b), chunk)
			if imp.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Data{Data: b[:n]}}) != nil {
				break
			}
			b = b[n:]
		}
		res, err := imp.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg.Workload, nil
	}
	if _, err := send(archive.Bytes()[:archive.Len()/2]); err == nil {
		r.Error("half an archive was taken")
	} else if !strings.Contains(err.Error(), "cut off or damaged") {
		r.Errorf("half an archive: %v", err)
	}
	w, err = send(archive.Bytes())
	if err != nil {
		r.Fatal(err)
	}
	if w.State != exited || w.Vm.Image != r.image || w.Vm.DiskBytes != 6<<30 {
		r.Errorf("%v", w)
	}
	s2.Vm.MustExist, s2.Vm.DiskBytes = true, 0
	r.apply(r.vms, s2)
	r.until(r.vms, w.Handle, "running from the backup", ready)
	if got := r.must(w.Handle, "cat /root/state"); got != "one" {
		r.Errorf("the machine from the backup says %q", got)
	}

	step("they are deleted")
	for _, h := range []string{h, w.Handle} {
		if _, err := r.vms.Delete(ctx, connect.NewRequest(&containerv1.DeleteRequest{Handle: h})); err != nil {
			r.Error(err)
		}
	}
	_, err = r.vms.Apply(ctx, connect.NewRequest(&containerv1.ApplyRequest{Spec: s2}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		r.Errorf("a deleted machine that has to exist: %v", err)
	}
}

// log is what Kild wrote about a machine.
func (r *realHost) log(handle string) string {
	s, err := r.vms.Logs(r.Context(), connect.NewRequest(&containerv1.LogsRequest{Handle: handle}))
	if err != nil {
		return err.Error()
	}
	var out strings.Builder
	for s.Receive() {
		for _, e := range s.Msg().Entries {
			out.WriteString(e.Text + "\n")
		}
	}
	return out.String()
}

// names: a virtual machine and a container in one environment reach each other by name.
func (r *realHost) names() {
	const page = "this is the machine"
	s := r.machine("machine", "")
	vm := r.apply(r.vms, s).Handle
	id := fmt.Sprintf("real-container-%d", time.Now().UnixNano())
	ctr := r.apply(r.containers, &containerv1.WorkloadSpec{WorkloadId: id, Image: &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"}, Process: &containerv1.Process{}, Network: r.attach(id, "web"),
		Resources: &containerv1.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20, Pids: 64}, Stop: &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 5000}}).Handle
	r.Cleanup(func() {
		bg := context.WithoutCancel(r.Context())
		_, _ = r.containers.Stop(bg, connect.NewRequest(&containerv1.StopRequest{Handle: ctr}))
		_, _ = r.containers.Delete(bg, connect.NewRequest(&containerv1.DeleteRequest{Handle: ctr}))
	})
	r.until(r.vms, vm, "running", ready)
	r.until(r.containers, ctr, "running", func(w *containerv1.Workload) bool { return w.State == running })
	r.must(vm, `(while :; do printf 'HTTP/1.0 200 OK\r\n\r\n`+page+`' | nc -l -p 8080; done) </dev/null >/dev/null 2>&1 &`)
	for _, c := range []struct {
		c            containerv1connect.ContainerServiceClient
		from, to, is string
	}{{r.vms, vm, "web.internal", "nginx"}, {r.containers, ctr, "machine.internal:8080", page}} {
		var out string
		var err error
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
			if out, _, err = r.run(c.c, c.from, "wget -T 3 -qO- http://"+c.to+"/"); err == nil && strings.Contains(out, c.is) {
				break
			}
		}
		if err != nil || !strings.Contains(out, c.is) {
			r.Errorf("%s does not reach %s: %v\n%s", c.from, c.to, err, out)
		}
	}
}
