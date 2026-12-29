package conformance

import (
	"strings"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// Volumes on several machines (D356): the fence, and copies between drivers.
// One driver stands for both machines here: the copy has another id.

func volumeCaps(t *T) *volumev1.Capabilities {
	res, err := volumeClient(t).GetCapabilities(t.Context(), connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities
}

func getVolume(t *T, id string) *volumev1.Volume {
	res, err := volumeClient(t).Get(t.Context(), connect.NewRequest(&volumev1.GetRequest{VolumeId: id}))
	t.Must(err, "Get "+id)
	return res.Msg.Volume
}

func fencedAttach(t *T, id string, fence uint64, reopen bool) error {
	_, err := volumeClient(t).Attach(t.Context(), connect.NewRequest(&volumev1.AttachRequest{VolumeId: id, WorkloadId: "w-fence", TakeOver: true, Fence: fence, Reopen: reopen}))
	return err
}

func fencedDetach(t *T, id string, fence uint64) error {
	_, err := volumeClient(t).Detach(t.Context(), connect.NewRequest(&volumev1.DetachRequest{VolumeId: id, Fence: fence}))
	return err
}

func volumeFence(t *T) {
	if caps := volumeCaps(t); !caps.GetTransfer() && !caps.GetShared() {
		t.Skipf("no transfer or shared capability: a volume never changes its machine")
	}
	id := createVolume(t, "fence").VolumeId
	t.Must(fencedAttach(t, id, 0, false), "Attach without a fence, before any was given")
	t.Must(fencedAttach(t, id, 5, false), "Attach with fence 5")
	wantCode(t, fencedAttach(t, id, 4, true), connect.CodeFailedPrecondition, "Attach with fence 4 after 5")
	wantCode(t, fencedAttach(t, id, 0, false), connect.CodeFailedPrecondition, "Attach without a fence after 5")
	wantCode(t, fencedDetach(t, id, 4), connect.CodeFailedPrecondition, "Detach with fence 4 after 5")
	t.Must(fencedDetach(t, id, 6), "Detach with fence 6 and no workload")
	t.Must(fencedDetach(t, id, 6), "the same Detach again")
	t.Restart()
	if v := getVolume(t, id); v.Fence != 6 || !v.Closed || v.Arriving || v.Lease != nil {
		t.Errorf("after a restart: %v, want closed at fence 6 and without a lease", v)
	}
	wantCode(t, fencedAttach(t, id, 7, false), connect.CodeFailedPrecondition, "Attach of a closed volume without reopen")
	wantCode(t, fencedAttach(t, id, 6, true), connect.CodeFailedPrecondition, "reopen with the number it was closed with")
	res, err := volumeClient(t).Create(t.Context(), connect.NewRequest(&volumev1.CreateRequest{Spec: &volumev1.VolumeSpec{VolumeId: id}}))
	t.Must(err, "Create of a closed volume")
	if !res.Msg.Volume.Closed {
		t.Errorf("Create opened a closed volume")
	}
	t.Must(fencedAttach(t, id, 7, true), "reopen with fence 7")
	if v := getVolume(t, id); v.Fence != 7 || v.Closed || v.GetLease().GetWorkloadId() != "w-fence" {
		t.Errorf("after reopening: %v", v)
	}
}

const longAgo = 1_700_000_000_000 // when the volumes that copyVolume copies were made

// copyVolume copies volume from into a volume named to. broken changes what is sent.
func copyVolume(t *T, from, to string, since int64, fence uint64, complete bool, broken func(*volumev1.ImportEnd) *volumev1.ImportEnd) (started int64, err error) {
	c := volumeClient(t)
	out, err := c.Export(t.Context(), connect.NewRequest(&volumev1.ExportRequest{VolumeId: from, ChangedSinceMs: since}))
	t.Must(err, "Export")
	defer func() { _ = out.Close() }()
	in := c.Import(t.Context())
	_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Start{Start: &volumev1.ImportStart{Spec: &volumev1.VolumeSpec{VolumeId: to, SizeBytes: 64 << 20}, Fence: fence, CreatedAtMs: longAgo}}})
	var sum *volumev1.TreeSum
	for out.Receive() {
		m := out.Msg()
		if m.StartedAtMs > 0 {
			started = m.StartedAtMs
		}
		if len(m.Data) > 0 {
			_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_Data{Data: m.Data}}) // an error comes with the answer
		}
		sum = m.Sum
	}
	t.Must(out.Err(), "Export")
	if started == 0 || sum.GetDigest() == "" {
		t.Fatalf("Export sent started_at_ms %d and the sum %v, want both", started, sum)
	}
	end := &volumev1.ImportEnd{Complete: complete, Sum: sum}
	if broken != nil {
		end = broken(end)
	}
	if end != nil {
		_ = in.Send(&volumev1.ImportRequest{Msg: &volumev1.ImportRequest_End{End: end}})
	}
	_, err = in.CloseAndReceive()
	return started, err
}

func volumeTransfer(t *T) {
	c, ctx := volumeClient(t), t.Context()
	caps := volumeCaps(t)
	src := createVolume(t, "transfer").VolumeId
	if !caps.GetTransfer() {
		out, err := c.Export(ctx, connect.NewRequest(&volumev1.ExportRequest{VolumeId: src}))
		if err == nil {
			for out.Receive() {
			}
			err = out.Err()
			_ = out.Close()
		}
		wantCode(t, err, connect.CodeUnimplemented, "Export without the capability")
		t.Skipf("no transfer capability")
	}
	put := func(name, content string) {
		if !caps.GetFiles() {
			return // the volumes are empty then: states, streams and sums are the same
		}
		s := c.WriteFile(ctx)
		_ = s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Start{Start: &filesv1.WriteStart{Target: src, Path: name, Truncate: true}}})
		_ = s.Send(&filesv1.WriteFileRequest{Msg: &filesv1.WriteFileRequest_Data{Data: []byte(content)}})
		_, err := s.CloseAndReceive()
		t.Must(err, "WriteFile "+name)
	}
	size := func(id, name string) int64 {
		res, err := c.Files(ctx, connect.NewRequest(&filesv1.FilesRequest{Target: id, Op: &filesv1.FilesRequest_Stat{Stat: &filesv1.StatOp{Path: name}}}))
		if err != nil {
			return -1
		}
		return int64(res.Msg.GetInfo().GetSize()) //nolint:gosec // a small file
	}
	put("/a", strings.Repeat("a", 300_000))
	put("/b", "before")
	t.Must(fencedAttach(t, src, 1, false), "Attach the source")

	dst := "conf-arrived-" + randID()
	t.Cleanup(func() {
		_, _ = c.Detach(ctx, connect.NewRequest(&volumev1.DetachRequest{VolumeId: dst, WorkloadId: "w-fence"}))
		_, _ = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: dst}))
	})
	arriving := func(what string) {
		if v := getVolume(t, dst); !v.Closed || !v.Arriving {
			t.Errorf("%s: %v, want closed and arriving", what, v)
		}
		wantCode(t, fencedAttach(t, dst, 1000, true), connect.CodeFailedPrecondition, "Attach after "+what)
	}
	_, err := copyVolume(t, src, dst, 0, 1, true, func(*volumev1.ImportEnd) *volumev1.ImportEnd { return nil })
	if err == nil {
		t.Errorf("an import without an end message succeeded")
	}
	arriving("an import without an end")
	_, err = copyVolume(t, src, dst, 0, 1, true, func(e *volumev1.ImportEnd) *volumev1.ImportEnd {
		return &volumev1.ImportEnd{Complete: true, Sum: &volumev1.TreeSum{Digest: strings.Repeat("0", 64), Files: e.Sum.Files, Bytes: e.Sum.Bytes}}
	})
	wantCode(t, err, connect.CodeDataLoss, "an import whose sum differs")
	arriving("a wrong sum")
	started, err := copyVolume(t, src, dst, 0, 1, false, nil)
	t.Must(err, "first pass")
	arriving("the first pass")
	t.Restart()
	c = volumeClient(t)
	arriving("a restart")

	put("/b", "after, and longer")
	t.Must(fencedDetach(t, src, 2), "close the source")
	_, err = copyVolume(t, src, dst, started, 2, true, nil)
	t.Must(err, "last pass")
	if v := getVolume(t, dst); !v.Closed || v.Arriving || v.Fence != 2 || v.CreatedAtMs != longAgo {
		t.Errorf("after the last pass: %v, want closed, not arriving, fence 2, and as old as the volume it is", v)
	}
	if caps.GetFiles() && (size(dst, "/a") != 300_000 || size(dst, "/b") != int64(len("after, and longer"))) {
		t.Errorf("the copy has files of %d and %d bytes", size(dst, "/a"), size(dst, "/b"))
	}
	t.Must(fencedAttach(t, dst, 3, true), "open the copy")
	wantCode(t, fencedAttach(t, src, 1, true), connect.CodeFailedPrecondition, "Attach of the old copy")
	_, err = copyVolume(t, src, dst, 0, 9, true, nil)
	wantCode(t, err, connect.CodeFailedPrecondition, "an import into an open volume")
	_, err = c.Delete(ctx, connect.NewRequest(&volumev1.DeleteRequest{VolumeId: src}))
	t.Must(err, "Delete of the closed old copy")
}
