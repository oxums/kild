package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Virtual machines (D368): a backup is the machine's whole disk, taken from a
// snapshot while it runs on. A machine's disk is never written over, so a
// restore makes a second, stopped machine from the archive, and Swap stages it
// as a resource of its own beside the one it is a copy of.

// MethodMachine is the only method for a virtual machine.
const MethodMachine = "machine"

func isMachine(r *domain.Resource) bool { return r != nil && r.Kind == domain.KindVM }

func planMachine(method string) (Plan, *Problem) {
	if method != "auto" && method != MethodMachine {
		return Plan{}, problemf("bad_method", "Virtual machines have one backup method", "Method "+method+" is for databases and volumes.", "Set the method to auto: it copies the machine's whole disk from a snapshot.", nil)
	}
	return Plan{Method: MethodMachine, Reason: "A virtual machine: its whole disk, from a snapshot, while it runs on."}, nil
}

// machine streams t's machine into dst.
func (s *Service) machine(ctx context.Context, t *target, dst Destination, b *store.Backup, h *Header, logf func(string, ...any)) (WriteResult, error) {
	c, _, err := s.container(t)
	if err != nil {
		return WriteResult{}, err
	}
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelVM: "1", deploy.LabelResource: t.resID}}))
	if err != nil {
		return WriteResult{}, problemf("machine_unreachable", "What runs this machine does not answer", connectMsg(err), "See Settings → Components → Virtual machines for what is wrong, then run the backup again.", err)
	}
	handle := ""
	for _, w := range res.Msg.Workloads {
		if w.WorkloadId == deploy.VMWorkload(t.resID) {
			handle = w.Handle
		}
	}
	if handle == "" {
		return WriteResult{}, problemf("not_deployed", t.res.Name+" has no machine yet", "It was never deployed, so there is no disk to back up.", "Deploy it (Review → Deploy, or `kild up`), then run the backup again.", nil)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := c.ExportVm(ctx, connect.NewRequest(&containerv1.ExportVmRequest{Handle: handle}))
	if err != nil {
		return WriteResult{}, machineFailed("back up", err)
	}
	defer func() { _ = st.Close() }()
	if !st.Receive() || st.Msg().GetArchive() == nil {
		return WriteResult{}, machineFailed("back up", firstErr(st.Err(), errors.New("it answered with no archive")))
	}
	a := st.Msg().GetArchive()
	t.image = a.Image
	h.Image, h.Meta["image"], h.Meta["diskBytes"], h.Meta["clean"] = a.Image, a.Image, strconv.FormatUint(a.DiskBytes, 10), strconv.FormatBool(a.Clean)
	if a.Clean {
		logf("The guest agent held the file systems still for the snapshot")
	} else {
		logf("No guest agent answered, so the disk is as after a power cut. Systems and databases recover from that; for more, dump a database inside the machine as well")
	}
	sink, err := s.NewSink(ctx, dst, b.ObjectKey, h, false) // the archive is compressed already
	if err != nil {
		return WriteResult{}, err
	}
	for st.Receive() {
		if _, err := sink.Write(st.Msg().GetData()); err != nil {
			sink.Abort(err)
			return WriteResult{}, err
		}
	}
	if err := st.Err(); err != nil {
		err = machineFailed("back up", err)
		sink.Abort(err)
		return WriteResult{}, err
	}
	return sink.Close()
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func machineFailed(what string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	switch connect.CodeOf(err) {
	case connect.CodeResourceExhausted:
		return problemf("disk_full", "Not enough disk space to "+what+" the machine", connectMsg(err), "Free space where the reason says, or make that disk or pool larger, then try again.", err)
	case connect.CodeDataLoss: // Incus cannot unpack what passed the checksum: it was written like that
		return problemf("backup_corrupt", "The backup object is damaged", connectMsg(err), damagedFix, err)
	}
	return problemf("machine_failed", "Could not "+what+" the machine", connectMsg(err), "See Settings → Components → Virtual machines, and `journalctl -u incus` on the server, then try again.", err)
}

// machineCompatible is compatible for a backup or a target that is a machine.
func machineCompatible(b *store.Backup, t *target) *Problem {
	if b.Method == MethodMachine && isMachine(t.res) {
		return nil
	}
	return problemf("engine_mismatch", "A machine and a "+string(t.res.Kind)+" cannot take each other's backups", fmt.Sprintf("The backup is a %s backup of %s, and %s is a %s.", b.Method, b.ResourceName, t.res.Name, t.res.Kind),
		"A machine's backup restores into an environment that has a virtual machine: pick one with --resource (add one first if there is none; it is not touched).", nil)
}

// machineStep is restoreStep for a machine's backup.
func (s *Service) machineStep(ctx context.Context, name string, r *store.Restore, b *store.Backup, t *target, w *restoreWork) (string, error) {
	switch name {
	case stepCheck:
		if p := machineCompatible(b, t); p != nil {
			return "", p
		}
		if w.VolResID == "" {
			w.VolResID = domain.NewID(domain.PrefixResource)
		}
		w.WorkloadID, w.Image, w.Bindings = deploy.VMWorkload(w.VolResID), firstOf(b.Meta["image"], b.Image), t.bindings
		if _, err := s.st.GetBackupDestination(ctx, b.DestinationID); err != nil {
			return "", problemf("destination_gone", "The backup's destination is gone", "Destination "+b.DestinationID+" was removed from Kild.",
				"Add it back with the same settings (kild backup destinations add), then resume.", err)
		}
		return fmt.Sprintf("Backup of %s (%s) → a new machine beside %s in %s", b.ResourceName, humanBytes(b.SizeBytes), t.res.Name, t.env.Name), nil
	case stepPreBackup:
		return "Not needed: " + t.res.Name + " and its disk are not touched", nil
	case stepVolume, stepWorkload:
		return "Not needed: a machine brings its own disk", nil
	case stepRestore:
		return s.importMachine(ctx, r, b, t, w)
	case stepVerify:
		c, _, err := s.container(t)
		if err != nil {
			return "", err
		}
		ws, err := workloadsOf(ctx, c, r.ID)
		if err != nil {
			return "", err
		}
		for _, x := range ws {
			if x.WorkloadId == w.WorkloadID {
				return "The machine is there, turned off, with a disk of " + humanBytes(int64(min(x.GetVm().GetDiskBytes(), 1<<62))), nil //nolint:gosec // capped
			}
		}
		return "", problemf("verify_failed", "The restored machine is not there", "It was made and is gone again: somebody deleted it with Incus' own tools.", "Abort this restore, and start it again.", nil)
	case stepCleanup:
		if r.Purpose == PurposeTest {
			s.dropArtifacts(ctx, r, t, w, true)
			return "The test machine was removed", nil
		}
		return "The new machine stays off until you deploy the change that adds it", nil
	}
	return "", fmt.Errorf("unknown restore step %q", name)
}

func (s *Service) importMachine(ctx context.Context, r *store.Restore, b *store.Backup, t *target, w *restoreWork) (string, error) {
	c, _, err := s.container(t)
	if err != nil {
		return "", err
	}
	dst, _, err := s.OpenDestination(ctx, b.DestinationID)
	if err != nil {
		return "", err
	}
	src, err := s.Open(ctx, dst, b.ObjectKey)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	// Cancelling is how the other side learns that the archive is damaged: it
	// only ever sees the end of one that was read to its checksum.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st := c.ImportVm(ctx)
	err = st.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Start{Start: &containerv1.ImportVmStart{WorkloadId: w.WorkloadID,
		Labels: map[string]string{deploy.LabelVM: "1", deploy.LabelProject: t.env.ProjectID, deploy.LabelEnvironment: t.env.ID, deploy.LabelResource: w.VolResID, LabelBackup: r.ID}}}})
	for buf := make([]byte, 256<<10); err == nil; {
		n, rerr := src.Read(buf) // not io.ReadFull, whose ErrUnexpectedEOF looks like that of an archive that was cut short
		if n > 0 {
			err = st.Send(&containerv1.ImportVmRequest{Msg: &containerv1.ImportVmRequest_Data{Data: buf[:n]}})
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", rerr
		}
		if rerr != nil {
			break
		}
	}
	if err != nil && !errors.Is(err, io.EOF) { // io.EOF: it stopped listening, and says why below
		return "", machineFailed("restore", err)
	}
	res, err := st.CloseAndReceive()
	if err != nil {
		return "", machineFailed("restore", err)
	}
	w.Handle = res.Msg.GetWorkload().GetHandle()
	return humanBytes(b.SizeBytes) + " restored and checksum verified", nil
}

// swapMachine stages the restored machine as a new resource beside the target,
// with the target's settings but none of its public names.
func (s *Service) swapMachine(ctx context.Context, r *store.Restore, w *restoreWork, author string) (*store.Restore, error) {
	head, err := s.st.GetRevision(ctx, r.TargetEnvironmentID, 0)
	if err != nil {
		return nil, err
	}
	b, err := s.st.GetBackup(ctx, r.BackupID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	doc := head.Document
	if doc == nil || !isMachine(doc.Resources[r.TargetResourceID]) {
		return nil, problemf("target_gone", "The restore target no longer exists", "Resource "+r.TargetResourceID+" was removed from the environment.", "Abort this restore, and start it again into another machine's environment.", nil)
	}
	var nv domain.Resource
	raw, _ := json.Marshal(doc.Resources[r.TargetResourceID])
	_ = json.Unmarshal(raw, &nv)
	nv.Hostname = ""
	nv.Name = uniqueName(doc, fmt.Sprintf("%s (restored %s)", nv.Name, ShortID(r.BackupID)))
	spec := map[string]any{}
	_ = json.Unmarshal(nv.Spec, &spec)
	cfg, _ := spec["config"].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	delete(cfg, "domains")
	spec["config"], spec["source"] = cfg, map[string]any{"image": w.Image}
	if b != nil {
		if n, err := strconv.ParseInt(b.Meta["diskBytes"], 10, 64); err == nil && n > 0 {
			cfg["sizeBytes"] = n
		}
	}
	if nv.Spec, err = json.Marshal(spec); err != nil {
		return nil, err
	}
	if err := s.st.Tx(ctx, func(tx store.Tx) error {
		if _, err := readyRestore(ctx, tx, r.ID); err != nil {
			return err
		}
		cs, err := tx.OpenChangeset(ctx, r.TargetEnvironmentID, author)
		if err != nil {
			return err
		}
		val, _ := json.Marshal(nv)
		if _, err := tx.AddPatch(ctx, cs.ID, domain.Patch{ResourceID: w.VolResID, Op: domain.PatchPut, Value: val}); err != nil {
			return err
		}
		r.State, r.ChangesetID = store.RestoreSwapped, cs.ID
		if err := tx.UpdateRestore(ctx, r); err != nil {
			return err
		}
		env, err := tx.GetEnvironment(ctx, r.TargetEnvironmentID)
		if err != nil {
			return err
		}
		return record(ctx, s.cfg, tx, audit.Entry{Action: "backup.restore.swap", ProjectID: env.ProjectID, TargetKind: "restore", TargetID: r.ID, TargetName: r.TargetResourceName,
			Meta: map[string]string{"changesetId": cs.ID, "machine": nv.Name, "environmentId": env.ID}})
	}); err != nil {
		return nil, err
	}
	s.logs.Printf(r.ID, "Added: changeset %s adds the restored machine as %s. Review and deploy it to start it.", r.ChangesetID, strings.TrimSpace(nv.Name))
	return r, nil
}
