//go:build !usercli

package conformance

import (
	"bytes"
	"strings"
	"time"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// P2b scenarios: the memory soft limit (capabilities.memory_soft_limit) and
// rewriting file mounts in place (capabilities.live_file_reload). P4b: taking
// memory back (capabilities.reclaim).
func init() {
	Register("container",
		Scenario{Name: "memory-soft-limit", Description: "with memory_soft_limit, a soft limit under the kill line is accepted and a soft limit at or over it is refused; without it, the reason says why", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetMemorySoftLimit() {
				if caps.Msg.Capabilities.GetMemorySoftLimitReason() == "" {
					t.Errorf("memory_soft_limit is false without memory_soft_limit_reason: say why and how to fix it")
				}
				t.Skipf("no soft memory limit here: %s", caps.Msg.Capabilities.GetMemorySoftLimitReason())
			}
			good := spec("memsoft")
			good.Resources.MemoryHighBytes, good.Resources.MemoryBytes, good.Resources.MemoryOomGroup = 96<<20, 128<<20, true
			good.Resources.MemoryLowBytes, good.Resources.OomScoreAdj = 32<<20, 500
			res, err := c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: good}))
			t.Must(err, "Validate")
			for _, e := range res.Msg.Diagnostics.GetErrors() {
				t.Errorf("a soft limit under the kill line was rejected at %q: %s", e.Path, e.Message)
			}
			bad := spec("memsoft")
			bad.Resources.MemoryHighBytes = bad.Resources.MemoryBytes
			res, err = c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: bad}))
			t.Must(err, "Validate")
			if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || !strings.HasPrefix(errs[0].Path, "/resources/memoryHighBytes") {
				t.Errorf("a soft limit equal to the kill line was accepted (errors: %v)", errs)
			}
			w := apply(t, good)
			running := waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			if got := running.GetSpec().GetResources().GetMemoryHighBytes(); got != 96<<20 {
				t.Errorf("the workload's spec lost the soft limit: %d", got)
			}
		}},
		Scenario{Name: "reclaim", Description: "with reclaim, a running workload gives back at most about what was asked for and runs on; one that is gone is NotFound; without it the call is Unimplemented", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			ask := func(handle string) (uint64, error) {
				res, err := c.Reclaim(t.Context(), connect.NewRequest(&containerv1.ReclaimRequest{Handle: handle, Bytes: 4 << 20}))
				if err != nil {
					return 0, err
				}
				return res.Msg.Bytes, nil
			}
			w := apply(t, spec("reclaim"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			if !caps.Msg.Capabilities.GetReclaim() {
				if _, err := ask(w.Handle); connect.CodeOf(err) != connect.CodeUnimplemented {
					t.Errorf("reclaim is false, and the call answers %v, want Unimplemented", err)
				}
				t.Skipf("no memory is taken back here")
			}
			n, err := ask(w.Handle)
			t.Must(err, "Reclaim")
			if n > 64<<20 {
				t.Errorf("asked for 4 MiB, and %d MiB came back", n>>20)
			}
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			_, err = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: w.Handle}))
			t.Must(err, "Delete")
			if _, err := ask(w.Handle); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("a workload that is gone: got %v, want NotFound", err)
			}
		}},
		Scenario{Name: "live-file-reload", Description: "with live_file_reload, Update with files rewrites a mounted file in place and refuses a path that is not mounted", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			if !caps.Msg.Capabilities.GetLiveFileReload() {
				t.Skipf("no live file reload here")
			}
			s := spec("reload")
			s.Files = []*containerv1.FileMount{{Path: "/etc/kild-reload.conf", Content: []byte("v1\n"), Mode: 0o444}}
			w := apply(t, s)
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			_, err = c.Update(t.Context(), connect.NewRequest(&containerv1.UpdateRequest{Handle: w.Handle,
				Files: []*containerv1.FileMount{{Path: "/etc/kild-reload.conf", Content: []byte("v2\n")}}}))
			t.Must(err, "Update files")
			if caps.Msg.Capabilities.GetFiles() {
				t.Eventually(5*time.Second, "the mounted file still shows the old content after Update", func() bool {
					rs, err := c.ReadFile(t.Context(), connect.NewRequest(&filesv1.ReadFileRequest{Target: w.Handle, Path: "/etc/kild-reload.conf"}))
					if err != nil {
						return false
					}
					var buf bytes.Buffer
					for rs.Receive() {
						buf.Write(rs.Msg().GetData())
					}
					return strings.Contains(buf.String(), "v2")
				})
			}
			_, err = c.Update(t.Context(), connect.NewRequest(&containerv1.UpdateRequest{Handle: w.Handle,
				Files: []*containerv1.FileMount{{Path: "/etc/not-mounted.conf", Content: []byte("x")}}}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("rewriting a path that is not mounted: got %v, want InvalidArgument", err)
			}
		}},
	)
}
