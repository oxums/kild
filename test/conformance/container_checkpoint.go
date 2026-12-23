//go:build !usercli

package conformance

import (
	"bytes"
	"strings"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
)

// P3 scenarios (D90): checkpoints, which sandboxes use for pause, resume and
// snapshots. Backends that report capabilities.checkpoint NONE must answer
// the calls Unimplemented and refuse restore_from.
func init() {
	Register("container",
		Scenario{Name: "checkpoint-restore", Description: "with checkpoints: a snapshot leaves the workload running, a pause stops it, Restore resumes it with its files, restore_from starts a copy; without: Unimplemented", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			cp := caps.Msg.Capabilities.GetCheckpoint()
			if cp == containerv1.Checkpoint_CHECKPOINT_NONE || cp == containerv1.Checkpoint_CHECKPOINT_UNSPECIFIED {
				_, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: "none", CheckpointId: "x"}))
				if code := connect.CodeOf(err); code != connect.CodeUnimplemented {
					t.Errorf("Checkpoint without the capability: got %v, want Unimplemented", err)
				}
				s := spec("restorefrom")
				s.RestoreFrom = "x"
				res, err := c.Validate(t.Context(), connect.NewRequest(&containerv1.ValidateRequest{Spec: s}))
				t.Must(err, "Validate")
				if errs := res.Msg.Diagnostics.GetErrors(); len(errs) == 0 || errs[0].Path != "/restoreFrom" {
					t.Errorf("restore_from was accepted by a backend without checkpoints (errors %v)", errs)
				}
				t.Skipf("no checkpoints on this backend")
			}
			files := caps.Msg.Capabilities.GetFiles()
			// A backend may refuse what was saved of another environment, or of none.
			const env, shop = "kild.environment", "conformance"
			first := spec("ckpt")
			first.Labels[env] = shop
			w := apply(t, first)
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			const path, body = "/tmp/kild-checkpoint.txt", "saved before the checkpoint\n"
			if files {
				write(t, w.Handle, path, body)
			}
			snap, pause := "conf-snap-"+randID(), "conf-pause-"+randID()
			t.Cleanup(func() {
				for _, id := range []string{snap, pause} {
					_, _ = c.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: id}))
				}
			})
			res, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: w.Handle, CheckpointId: snap, LeaveRunning: true}))
			t.Must(err, "Checkpoint (snapshot)")
			if res.Msg.GetCheckpoint().GetId() != snap || res.Msg.GetWorkload().GetState() != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				t.Errorf("a snapshot must leave the workload running: %v", res.Msg)
			}
			if _, err := c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: w.Handle, CheckpointId: snap, LeaveRunning: true})); connect.CodeOf(err) != connect.CodeAlreadyExists {
				t.Errorf("checkpointing twice under one id: got %v, want AlreadyExists", err)
			}
			_, err = c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: w.Handle, CheckpointId: pause}))
			t.Must(err, "Checkpoint (pause)")
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_EXITED)
			_, err = c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: w.Handle, CheckpointId: pause}))
			t.Must(err, "Restore (resume)")
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			if files {
				if got := read(t, w.Handle, path); got != body {
					t.Errorf("after resume %s holds %q, want %q", path, got, body)
				}
			}
			s := spec("fromsnap")
			s.RestoreFrom, s.Labels[env] = snap, shop
			copyW := apply(t, s)
			waitState(t, copyW.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			if files {
				if got := read(t, copyW.Handle, path); got != body {
					t.Errorf("a workload started from the snapshot holds %q at %s, want %q", got, path, body)
				}
			}
			_, err = c.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: pause}))
			t.Must(err, "DeleteCheckpoint")
			_, err = c.Checkpoint(t.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: w.Handle, CheckpointId: pause}))
			t.Must(err, "Checkpoint again after deleting the id")
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_EXITED)
			_, _ = c.DeleteCheckpoint(t.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: pause}))
			if _, err := c.Restore(t.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: w.Handle, CheckpointId: pause})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("restoring a deleted checkpoint: got %v, want NotFound", err)
			}
		}},
	)
}

func write(t *T, handle, path, body string) {
	ws := containerClient(t).WriteFile(t.Context())
	t.Must(ws.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{Target: handle, Path: path, Truncate: true}}}), "WriteFile start")
	t.Must(ws.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte(body)}}), "WriteFile data")
	_, err := ws.CloseAndReceive()
	t.Must(err, "WriteFile")
}

func read(t *T, handle, path string) string {
	rs, err := containerClient(t).ReadFile(t.Context(), connect.NewRequest(&filesv1.ReadFileRequest{Target: handle, Path: path}))
	t.Must(err, "ReadFile")
	var buf bytes.Buffer
	for rs.Receive() {
		buf.Write(rs.Msg().GetData())
	}
	if err := rs.Err(); err != nil && !strings.Contains(err.Error(), "EOF") {
		t.Errorf("ReadFile %s: %v", path, err)
	}
	return buf.String()
}
