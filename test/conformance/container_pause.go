//go:build !usercli

package conformance

import (
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// P4b (D466): a sleeping service's workload is held instead of stopped.
// Backends without capabilities.pause say why and answer Unimplemented.
func init() {
	Register("container",
		Scenario{Name: "pause", Description: "with pause: a held workload stays, uses no CPU, is listed, takes a new swap limit, goes on after Unpause, and Stop and Delete end it as any other; without: a reason and Unimplemented", Run: func(t *T) {
			c := containerClient(t)
			caps, err := c.GetCapabilities(t.Context(), connect.NewRequest(&containerv1.GetCapabilitiesRequest{}))
			t.Must(err, "GetCapabilities")
			hold := func(handle string) (*containerv1.Workload, error) {
				res, err := c.Pause(t.Context(), connect.NewRequest(&containerv1.PauseRequest{Handle: handle}))
				if err != nil {
					return nil, err
				}
				return res.Msg.Workload, nil
			}
			if !caps.Msg.Capabilities.GetPause() {
				if caps.Msg.Capabilities.GetPauseReason() == "" {
					t.Errorf("capabilities.pause is false without a pause_reason")
				}
				if _, err := hold("none"); connect.CodeOf(err) != connect.CodeUnimplemented {
					t.Errorf("Pause without the capability: got %v, want Unimplemented", err)
				}
				t.Skipf("no pause on this backend: %s", caps.Msg.Capabilities.GetPauseReason())
			}
			held := func() []*containerv1.Workload {
				res, err := c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{Paused: true}))
				t.Must(err, "List of the paused ones")
				return res.Msg.Workloads
			}
			w := apply(t, spec("pause"))
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			apply(t, spec("pause-other")) // it is not held, and never listed as that

			began := time.Now()
			a, err := hold(w.Handle)
			t.Must(err, "Pause")
			b, err := hold(w.Handle)
			t.Must(err, "Pause again")
			if a.PausedAtMs == 0 || a.PausedAtMs != b.PausedAtMs || a.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
				t.Errorf("a paused workload is running and says since when: %v, then %v", a, b)
			}
			if l := held(); len(l) != 1 || l[0].Handle != w.Handle || l[0].PausedAtMs != a.PausedAtMs || l[0].Wanted {
				t.Errorf("the list of paused ones: %v", l)
			}
			stats, err := c.Stats(t.Context(), connect.NewRequest(&containerv1.StatsRequest{Handles: []string{w.Handle}}))
			t.Must(err, "Stats")
			for stats.Receive() {
				for _, s := range stats.Msg().Stats {
					if s.MemoryBytes == 0 || s.Cpu > 0 {
						t.Errorf("a paused workload keeps its memory and uses no CPU: %v", s)
					}
				}
			}
			t.Must(stats.Err(), "Stats stream")

			t.Restart()
			c = containerClient(t)
			if l := held(); len(l) != 1 || l[0].PausedAtMs != a.PausedAtMs {
				t.Errorf("after a restart of the backend the list of paused ones is %v", l)
			}

			// Its share of the swap goes on changing with the machine's. It is told, and stands still on.
			swap := caps.Msg.Capabilities.GetSwapLimit()
			if swap.GetReady() && swap.Live {
				r := spec("pause").Resources
				r.MemorySwapBytes = proto.Int64(16 << 20)
				_, err := c.Update(t.Context(), connect.NewRequest(&containerv1.UpdateRequest{Handle: w.Handle, Resources: r}))
				t.Must(err, "Update of a paused workload's swap limit")
				if l := held(); len(l) != 1 || l[0].PausedAtMs != a.PausedAtMs {
					t.Errorf("after Update the list of paused ones is %v", l)
				}
			}

			for range 2 { // safe to repeat
				res, err := c.Unpause(t.Context(), connect.NewRequest(&containerv1.UnpauseRequest{Handle: w.Handle}))
				t.Must(err, "Unpause")
				if res.Msg.Workload.PausedAtMs != 0 || res.Msg.Workload.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
					t.Errorf("after Unpause: %v", res.Msg.Workload)
				}
			}
			if l := held(); len(l) != 0 {
				t.Errorf("nothing is paused, and the list has %v", l)
			}
			if swap.GetReady() && swap.Live {
				swapMax(t, w.Handle, "16777216")
			}

			_, err = hold(w.Handle)
			t.Must(err, "Pause")
			_, err = c.Stop(t.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: w.Handle, GracePeriodMs: 5000}))
			t.Must(err, "Stop of a paused workload")
			waitState(t, w.Handle, containerv1.WorkloadState_WORKLOAD_STATE_EXITED)
			if _, err := hold(w.Handle); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Errorf("Pause of a stopped workload: %v, want FailedPrecondition", err)
			}

			gone := apply(t, spec("pause-delete"))
			waitState(t, gone.Handle, containerv1.WorkloadState_WORKLOAD_STATE_RUNNING)
			_, err = hold(gone.Handle)
			t.Must(err, "Pause")
			_, err = c.Delete(t.Context(), connect.NewRequest(&containerv1.DeleteRequest{Handle: gone.Handle}))
			t.Must(err, "Delete of a paused workload")
			if find(t, gone.Handle) != nil {
				t.Errorf("a paused workload is still listed after Delete")
			}
			t.Logf("paused, listed, let go on, stopped and deleted in %s", time.Since(began).Round(time.Millisecond))
		}},
	)
}
