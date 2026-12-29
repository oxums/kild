//go:build !usercli

package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/volume/dir"
	"github.com/lu2000luk/kild/plugins/volume/image"
)

func containerClient(t *T) containerv1connect.ContainerServiceClient {
	c := t.Conn()
	return containerv1connect.NewContainerServiceClient(c.HTTPClient, c.BaseURL)
}

// spec is a small, valid workload every backend should run.
func spec(name string) *containerv1.WorkloadSpec {
	return &containerv1.WorkloadSpec{
		WorkloadId: "conf-" + name + "-" + randID(),
		Image:      &containerv1.Image{Ref: "docker.io/library/nginx:1.27-alpine"},
		Process:    &containerv1.Process{Command: []string{"nginx", "-g", "daemon off;"}},
		Env:        map[string]string{"KILD_CONFORMANCE": "1"},
		Resources:  &containerv1.Resources{CpuMillis: 500, MemoryBytes: 128 << 20, Pids: 256},
		Ports:      []*containerv1.Port{{Name: "http", Port: 80, Protocol: containerv1.Protocol_PROTOCOL_TCP}},
		Stop:       &containerv1.StopPolicy{Signal: "SIGTERM", GracePeriodMs: 5000},
		Labels:     map[string]string{"kild/conformance": name},
	}
}

// apply runs a workload and deletes it after the scenario.
func apply(t *T, s *containerv1.WorkloadSpec) *containerv1.Workload {
	c := containerClient(t)
	res, err := c.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	t.Must(err, "Apply")
	w := res.Msg.Workload
	if w.GetHandle() == "" {
		t.Fatalf("Apply returned no handle")
	}
	t.Cleanup(func() {
		_, _ = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle}))
		_, _ = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
	})
	return w
}

func find(t *T, handle string) *containerv1.Workload {
	res, err := containerClient(t).List(t.Context(), connect.NewRequest(&containerv1.ListRequest{}))
	t.Must(err, "List")
	for _, w := range res.Msg.Workloads {
		if w.Handle == handle {
			return w
		}
	}
	return nil
}

func waitState(t *T, handle string, want containerv1.WorkloadState) *containerv1.Workload {
	var last *containerv1.Workload
	t.Eventually(30*time.Second, "workload "+handle+" never reached "+want.String(), func() bool {
		last = find(t, handle)
		return last != nil && last.State == want
	})
	return last
}

// scratchVolume makes a volume the backend can mount and returns its id and
// lease generation. A backend reading v/dir's layout (volumeRoot in its
// config: c/container) gets a v/dir volume leased to workloadID, made here
// directly (the suite runs on the backend's host, as root); one that mounts
// disk images (volumeRoot too: c/microvm) a v/image one; the others take any id.
func scratchVolume(t *T, workloadID string) (string, uint64) {
	id := "conf-vol-" + randID()
	var cfg struct {
		VolumeRoot string `json:"volumeRoot"`
	}
	_ = json.Unmarshal(t.Config(), &cfg)
	if cfg.VolumeRoot == "" {
		return id, 1
	}
	vdir := filepath.Join(cfg.VolumeRoot, id)
	t.Cleanup(func() { _ = os.RemoveAll(vdir) })
	meta, _ := json.Marshal(dir.Meta{VolumeID: id, Generation: 1, Lease: &dir.LeaseMeta{WorkloadID: workloadID, Generation: 1}})
	caps, err := containerClient(t).GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	data := dir.DataPath(cfg.VolumeRoot, id)
	disk := slices.Contains(caps.Msg.GetCapabilities().GetVolumeKinds(), image.Kind)
	if disk {
		data = vdir
	}
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Skipf("can't make a volume under volumeRoot %s (%v): run the suite as root on the backend's host", cfg.VolumeRoot, err)
	}
	if disk {
		if out, err := exec.CommandContext(t.Context(), "mkfs.ext4", "-q", image.DiskPath(cfg.VolumeRoot, id), "64M").CombinedOutput(); err != nil {
			t.Fatalf("mkfs.ext4 for a scratch volume: %v: %s", err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(vdir, "meta.json"), meta, 0o600); err != nil {
		t.Skipf("can't write the volume's meta.json (%v)", err)
	}
	return id, 1
}

// execOut runs a command in a workload and returns its output and exit code.
func execOut(t *T, handle string, tty bool, cmd ...string) (string, int32) {
	stream := containerClient(t).Exec(t.Context())
	t.Must(stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: handle, Command: cmd, Tty: tty}}}), "Exec start")
	defer func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() }()
	var out strings.Builder
	for {
		res, err := stream.Receive()
		if err != nil {
			t.Fatalf("Exec %v ended without an exit code: %v (output %q)", cmd, err, out.String())
		}
		out.Write(res.GetStdout())
		out.Write(res.GetStderr())
		if x, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
			return out.String(), x.ExitCode
		}
	}
}

func init() {
	Register("container",
		Scenario{Name: "non-root-volume", Description: "non-root image writes its volume: a new volume is given to the workload's user before it starts (D71, volume_init)", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetVolumeInit() {
				t.Skipf("the backend doesn't initialise new volumes (capabilities.volume_init)")
			}
			s := spec("nonroot")
			s.Process = &containerv1.Process{Command: []string{"sleep", "3600"}, User: "1000:1000"}
			s.Ports = nil
			id, gen := scratchVolume(t, s.WorkloadId)
			s.Mounts = []*containerv1.Mount{{VolumeId: id, Path: "/kild-data", Name: "data", LeaseGeneration: gen}}
			w := apply(t, s)
			running := waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			if u := running.GetUser(); u != "" && u != "1000:1000" {
				t.Errorf("Workload.user is %q, want 1000:1000 (or empty when unknown)", u)
			}
			out, code := execOut(t, w.Handle, caps.Msg.Capabilities.GetExecTty(), "sh", "-c", "echo kild > /kild-data/probe && id -u")
			if code != 0 || !strings.Contains(out, "1000") {
				t.Errorf("user 1000 could not write its new volume: exit code %d, output %q", code, out)
			}
		}},
		Scenario{Name: "capabilities", Description: "capabilities name at least one native architecture and an isolation level", Run: func(t *T) {
			res, err := containerClient(t).GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			c := res.Msg.Capabilities
			if c == nil || len(c.NativeArchitectures) == 0 || c.Isolation == containerv1.Isolation_ISOLATION_UNSPECIFIED {
				t.Errorf("incomplete capabilities: %v", c)
			}
		}},
		Scenario{Name: "fingerprint", Description: "Fingerprint reports CPU, memory and architecture", Run: func(t *T) {
			res, err := containerClient(t).Fingerprint(t.Context(), connect.NewRequest(&containerv1.FingerprintRequest{}))
			t.Must(err, "Fingerprint")
			if res.Msg.CpuCores == 0 || res.Msg.MemoryBytes == 0 || res.Msg.Architecture == containerv1.Architecture_ARCHITECTURE_UNSPECIFIED {
				t.Errorf("incomplete fingerprint: %v", res.Msg)
			}
		}},
		Scenario{Name: "validate", Description: "Validate accepts a good spec and rejects one without an image, by JSON pointer", Run: func(t *T) {
			c := containerClient(t)
			res, err := c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: spec("validate")}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("valid spec rejected at %q: %s", e.Path, e.Message)
			}
			bad := spec("validate")
			bad.Image = nil
			res, err = c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: bad}))
			t.Must(err, "Validate")
			errs := res.Msg.Diagnostics.GetErrors()
			if len(errs) == 0 {
				t.Fatalf("a spec without an image was accepted")
			}
			if !strings.HasPrefix(errs[0].Path, "/image") {
				t.Errorf("error path %q should point at /image", errs[0].Path)
			}
		}},
		Scenario{Name: "lifecycle", Description: "Apply → running → logs and stats → Stop → exited → Delete → gone", Run: func(t *T) {
			c := containerClient(t)
			w := apply(t, spec("lifecycle"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)

			stats, err := c.Stats(t.Context(), connect.NewRequest(&containerv1.StatsRequest{Handles: []string{w.Handle}}))
			t.Must(err, "Stats")
			got := false
			for stats.Receive() {
				for _, s := range stats.Msg().Stats {
					got = got || s.Handle == w.Handle && s.MemoryBytes > 0
				}
			}
			t.Must(stats.Err(), "Stats stream")
			if !got {
				t.Errorf("Stats has no sample with memory for the running workload")
			}

			t.Eventually(10*time.Second, "Logs returned nothing for a running workload", func() bool {
				logs, err := c.Logs(t.Context(), connect.NewRequest(&containerv1.LogsRequest{Handle: w.Handle, TailLines: 50}))
				t.Must(err, "Logs")
				n := 0
				for logs.Receive() {
					n += len(logs.Msg().Entries)
				}
				t.Must(logs.Err(), "Logs stream")
				return n > 0
			})

			_, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle}))
			t.Must(err, "Stop")
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_EXITED)
			_, err = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
			t.Must(err, "Delete")
			if find(t, w.Handle) != nil {
				t.Errorf("workload still listed after Delete")
			}
		}},
		Scenario{Name: "apply-idempotent", Description: "applying the same spec twice returns the same workload", Run: func(t *T) {
			s := spec("idempotent")
			a := apply(t, s)
			b := apply(t, s)
			if a.Handle != b.Handle {
				t.Errorf("second Apply created %s, want %s", b.Handle, a.Handle)
			}
		}},
		Scenario{Name: "watch", Description: "Watch reports the current state and later transitions", Run: func(t *T) {
			c := containerClient(t)
			w := apply(t, spec("watch"))
			stream, err := c.Watch(t.Context(), connect.NewRequest(&containerv1.WatchRequest{Handles: []string{w.Handle}, IncludeCurrent: true}))
			t.Must(err, "Watch")
			defer func() { _ = stream.Close() }()
			sawCurrent := false
			for stream.Receive() {
				ev := stream.Msg()
				if ev.Workload.GetHandle() != w.Handle {
					t.Fatalf("Watch filtered by %s sent an event for %s", w.Handle, ev.Workload.GetHandle())
				}
				sawCurrent = true
				if ev.Workload.State == containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
					return
				}
			}
			if !sawCurrent {
				t.Errorf("Watch with include_current sent nothing")
			}
			t.Errorf("Watch ended before the workload ran: %v", stream.Err())
		}},
		Scenario{Name: "survive-restart", Description: "a restarted backend reattaches to running workloads through Recover and List; killing them is a failure", Run: func(t *T) {
			w := apply(t, spec("restart"))
			before := waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			t.Restart()
			res, err := containerClient(t).Recover(t.Context(), connect.NewRequest(&containerv1.RecoverRequest{}))
			t.Must(err, "Recover")
			var got *containerv1.Workload
			for _, x := range res.Msg.Workloads {
				if x.Handle == w.Handle {
					got = x
				}
			}
			switch {
			case got == nil:
				t.Fatalf("Recover lost workload %s", w.Handle)
			case got.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING:
				t.Errorf("workload is %s after the restart, want RUNNING", got.State)
			case got.StartedAtMs != before.StartedAtMs:
				t.Errorf("workload was restarted (started %d, before %d): backends must not touch workloads on restart", got.StartedAtMs, before.StartedAtMs)
			}
			if find(t, w.Handle) == nil {
				t.Errorf("List lost workload %s after the restart", w.Handle)
			}
		}},
		Scenario{Name: "mount-rules", Description: "Validate enforces the volume rules (D46): absolute, unique mount paths, never /, at most max_mounts", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			check := func(what, wantPath string, mounts ...*containerv1.Mount) {
				s := spec("mounts")
				s.Mounts = mounts
				res, err := c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: s}))
				t.Must(err, "Validate")
				for _, e := range res.Msg.Diagnostics.GetErrors() {
					if strings.HasPrefix(e.Path, wantPath) {
						return
					}
				}
				t.Errorf("%s: no error at %s (errors %v)", what, wantPath, res.Msg.Diagnostics.GetErrors())
			}
			check("mount at /", "/mounts/0/path", &containerv1.Mount{VolumeId: "v1", Path: "/"})
			check("relative mount path", "/mounts/0/path", &containerv1.Mount{VolumeId: "v1", Path: "data"})
			check("duplicate mount path", "/mounts/1/path", &containerv1.Mount{VolumeId: "v1", Path: "/data"}, &containerv1.Mount{VolumeId: "v2", Path: "/data/"})
			check("same volume twice", "/mounts/1/volumeId", &containerv1.Mount{VolumeId: "v1", Path: "/a"}, &containerv1.Mount{VolumeId: "v1", Path: "/b"})
			if n := caps.Msg.Capabilities.GetMaxMounts(); n > 0 {
				var many []*containerv1.Mount
				for i := range n + 1 {
					many = append(many, &containerv1.Mount{VolumeId: "v" + string(rune('a'+i%26)) + randID(), Path: "/m" + randID()})
				}
				check("more than max_mounts", "/mounts", many...)
			}
		}},
		Scenario{Name: "stats-stream", Description: "Stats with an interval keeps sending samples until cancelled", Run: func(t *T) {
			c := containerClient(t)
			w := apply(t, spec("stats"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			stream, err := c.Stats(t.Context(), connect.NewRequest(&containerv1.StatsRequest{Handles: []string{w.Handle}, IntervalMs: 200}))
			t.Must(err, "Stats")
			defer func() { _ = stream.Close() }()
			n := 0
			for n < 3 && stream.Receive() {
				n++
			}
			if n < 3 {
				t.Errorf("Stats stream ended after %d samples: %v", n, stream.Err())
			}
		}},
		Scenario{Name: "exec", Description: "Exec runs a command and returns its output and exit code", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			w := apply(t, spec("exec"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			stream := c.Exec(t.Context())
			t.Must(stream.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
				Handle: w.Handle, Command: []string{"echo", "kild"}, Tty: caps.Msg.Capabilities.GetExecTty()}}}), "Exec start")
			var out strings.Builder
			code := int32(-1)
			for code < 0 {
				res, err := stream.Receive()
				if err != nil {
					t.Fatalf("Exec ended without an exit code: %v (output %q)", err, out.String())
				}
				out.Write(res.GetStdout())
				if x, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
					code = x.ExitCode
				}
			}
			_ = stream.CloseRequest()
			_ = stream.CloseResponse()
			if code != 0 || !strings.Contains(out.String(), "kild") {
				t.Errorf("echo kild returned code %d, output %q", code, out.String())
			}
		}},
		Scenario{Name: "exec-input", Description: "Only close_stdin ends a command's input: when the caller is gone in the middle, the command ends with all it started, and takes no half for a whole", Run: func(t *T) {
			w := apply(t, spec("exec-input"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			sh := func(script string) string {
				out, code := execOut(t, w.Handle, false, "/bin/sh", "-c", script)
				return fmt.Sprintf("%s (%d)", strings.TrimSpace(out), code)
			}
			if sh("echo a | tr a b") != "b (0)" {
				t.Skipf("nothing here runs a shell")
			}
			// Three processes, and the input reaches the one that says whether it was whole through another.
			const script = `rm -f /tmp/got /tmp/whole; cat | { cat >/tmp/got; touch /tmp/whole; }`
			start := func(ctx context.Context, input string) *connect.BidiStreamForClient[containerv1.ExecRequest, containerv1.ExecResponse] {
				s := containerClient(t).Exec(ctx)
				t.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{
					Handle: w.Handle, Command: []string{"/bin/sh", "-c", script, "kild-input"}}}}), "Exec start")
				t.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Stdin{Stdin: []byte(input)}}), "Exec stdin")
				return s
			}
			s := start(t.Context(), "all of it")
			t.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_CloseStdin{CloseStdin: true}}), "Exec close_stdin")
			for {
				res, err := s.Receive()
				if err != nil {
					t.Fatalf("a command with a whole input ended without an exit code: %v", err)
				}
				if _, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
					break
				}
			}
			_ = s.CloseRequest()
			_ = s.CloseResponse()
			if got := sh("cat /tmp/got; ls /tmp/whole"); got != "all of it/tmp/whole (0)" {
				t.Fatalf("a whole input: %q", got)
			}

			ctx, gone := context.WithCancel(t.Context())
			defer gone()
			s = start(ctx, "half")
			t.Eventually(20*time.Second, "the command has the first half", func() bool { return sh("cat /tmp/got; ls /tmp/whole 2>/dev/null; true") == "half (0)" })
			gone()
			_ = s.CloseResponse()
			t.Eventually(20*time.Second, "something of the command is left", func() bool {
				return sh(`cat /proc/[0-9]*/cmdline 2>/dev/null | tr '\0' ' ' | grep -c 'kild-[i]nput'`) == "0 (1)"
			})
			if got := sh("sleep 1; cat /tmp/got; ls /tmp/whole 2>/dev/null; true"); got != "half (0)" {
				t.Errorf("half of an input was taken for all of it: %q", got)
			}
		}},
	)
}
