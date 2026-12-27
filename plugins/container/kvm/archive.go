package kvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// Backups. An archive is Incus' own backup of a temporary copy, so that it has
// neither the machine's labels nor what cloud-init was given, and the machine
// can go on meanwhile. It is read as it is made (Incus' direct_backup), so it
// needs no space for itself.
//
// Putting one back does: Incus writes it to its own directory first.
//
// An archive is read by a program that runs as root, and holds a
// configuration. Only archives that Kild wrote are read (core/backup encrypts
// and authenticates them), and what comes out of one is looked at before it
// gets the configuration of a machine and can be started.

const chunk = 256 << 10

func randomName() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return tempPrefix + hex.EncodeToString(b)
}

// use keeps sync from deleting a temporary instance.
func (b *backend) use(name string) (done func()) {
	b.mu.Lock()
	b.busy[name] = true
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.busy, name)
		b.mu.Unlock()
	}
}

func (b *backend) ExportVm(ctx context.Context, req *connect.Request[containerv1.ExportVmRequest], stream *connect.ServerStream[containerv1.ExportVmResponse]) error {
	cl, err := b.conn()
	if err != nil {
		return err
	}
	if err := b.export(ctx, cl, req.Msg.Handle, stream.Send); err != nil {
		return answer(err)
	}
	return nil
}

func (b *backend) export(ctx context.Context, cl *client, handle string, send func(*containerv1.ExportVmResponse) error) (err error) {
	if !handlePattern.MatchString(handle) {
		return noMachine(handle)
	}
	name := randomName()
	defer b.use(name)()
	in, m, clean, err := func() (*instance, *machine, bool, error) {
		unlock, err := b.lock(ctx, handle)
		if err != nil {
			return nil, nil, false, err
		}
		defer unlock()
		ctx, cancel := b.detached(ctx)
		defer cancel()
		in, m, err := b.steady(ctx, cl, handle)
		if err != nil {
			return nil, nil, false, err
		}
		clean, err := b.snapshot(ctx, cl, in, m, name)
		return in, m, clean, err
	}()
	if err != nil {
		return err
	}
	b.log(handle, "A backup is made of it")
	defer func() { // whatever happened
		ctx, cancel := b.detached(ctx)
		defer cancel()
		for _, u := range []string{cl.instanceURL(nil, name), cl.instanceURL(nil, handle, "snapshots", name)} {
			if derr := cl.run(ctx, http.MethodDelete, u, nil); derr != nil && !isCode(derr, http.StatusNotFound) {
				b.env.Logger.Warn("delete what a backup was read from", "url", u, "err", text(derr))
			}
		}
		if err != nil {
			b.log(handle, "The backup was not made: "+text(err))
		}
	}()

	config, devices := temporaryCopy(name, m, in)
	var others []string
	for d, v := range devices {
		if v["type"] == "none" {
			others = append(others, d)
		}
	}
	if slices.Sort(others); len(others) > 0 {
		b.log(handle, "Not in this backup, because they were added in Incus and not by Kild: the devices "+strings.Join(others, ", "))
	}
	op, err := cl.call(ctx, http.MethodPost, cl.url(nil, "instances"), map[string]any{"name": name, "type": typeVM, "profiles": []string{}, "start": false, "config": config, "devices": devices,
		"source": map[string]any{"type": "copy", "source": handle + "/" + name, "project": cl.project, "instance_only": true}}, nil)
	if err != nil {
		return err
	}
	if op != nil {
		if _, err := cl.wait(ctx, op.ID, nil); err != nil {
			if ctx.Err() != nil { // the caller left: what goes on in Incus could not be deleted
				stop, cancel := b.detached(ctx)
				defer cancel()
				_, _ = cl.call(stop, http.MethodDelete, cl.url(nil, "operations", op.ID), nil, nil)
				_, _ = cl.wait(stop, op.ID, nil)
			}
			return err
		}
	}
	if made, err := cl.instance(ctx, name); err != nil {
		return err
	} else if err := allowed(made); err != nil { // better now than when it is needed
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("a backup of this machine could not be put back (%w), so none was made. That was set in Incus and not by Kild: take it out there, with sudo incus config edit --project %s %s, and back up again", err, cl.project, handle))
	}
	if err := send(&containerv1.ExportVmResponse{Msg: &containerv1.ExportVmResponse_Archive{Archive: &containerv1.VmArchive{Image: m.Image, DiskBytes: m.Disk, Clean: clean}}}); err != nil {
		return err
	}

	body, _ := json.Marshal(map[string]any{"instance_only": true, "optimized_storage": false, "compression_algorithm": "zstd"})
	res, err := cl.send(ctx, http.MethodPost, cl.instanceURL(nil, name, "backups"), bytes.NewReader(body), map[string]string{"Content-Type": "application/json", "Accept": "application/octet-stream"})
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	// The stream ends the same way when Incus fails in the middle of it. Only
	// its operation knows, and Incus forgets that five seconds after its end.
	bop, err := cl.find(ctx, name, "backing up")
	if err != nil {
		return err
	}
	if bop == nil {
		return errors.New("Incus does not say whether the archive is complete, so it is not kept. Try again. If this stays, update Incus") //nolint:staticcheck // a name
	}
	ended := make(chan error, 1)
	go func() { _, err := cl.wait(ctx, bop.ID, nil); ended <- err }()
	buf := make([]byte, chunk)
	for {
		n, rerr := io.ReadFull(res.Body, buf)
		if n > 0 {
			if err := send(&containerv1.ExportVmResponse{Msg: &containerv1.ExportVmResponse_Data{Data: append([]byte(nil), buf[:n]...)}}); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) && n > 0 && atEnd(res.Body) {
			break
		}
		if rerr != nil {
			return &downError{cl.where, fmt.Errorf("the archive broke off: %w", rerr)}
		}
	}
	return <-ended
}

// atEnd tells the short last piece of a stream from one that was cut: ReadFull says the same for both.
func atEnd(r io.Reader) bool {
	_, err := r.Read(make([]byte, 1))
	return errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF)
}

func (b *backend) ImportVm(ctx context.Context, stream *connect.ClientStream[containerv1.ImportVmRequest]) (*connect.Response[containerv1.ImportVmResponse], error) {
	cl, err := b.conn()
	if err != nil {
		return nil, err
	}
	if !stream.Receive() || stream.Msg().GetStart() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be start"))
	}
	start := stream.Msg().GetStart()
	r, w := io.Pipe()
	go func() {
		for stream.Receive() {
			if _, err := w.Write(stream.Msg().GetData()); err != nil {
				return
			}
		}
		err := stream.Err()
		if err == nil {
			err = io.EOF
		}
		_ = w.CloseWithError(err)
	}()
	defer func() { _ = r.CloseWithError(errors.New("the import has ended")) }()
	res, err := b.importVM(ctx, cl, start, r)
	if err != nil {
		return nil, answer(err)
	}
	return connect.NewResponse(&containerv1.ImportVmResponse{Workload: res}), nil
}

// importVM makes a machine from an archive, and leaves it off.
func (b *backend) importVM(ctx context.Context, cl *client, start *containerv1.ImportVmStart, data io.Reader) (_ *containerv1.Workload, err error) {
	if _, errs := b.check(ctx, &containerv1.WorkloadSpec{WorkloadId: start.WorkloadId, Labels: start.Labels, Vm: &containerv1.VmSpec{}}, true); len(errs) > 0 {
		return nil, refusal(errs)
	}
	if s := b.server(); s.oldImport() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("Incus %s cannot put a machine back from a backup in a project that is restricted, as Kild's is. %s: %s#what-the-machine-needs", s.Version, importFix, guide)) //nolint:staticcheck // a name
	}
	handle := handleOf(start.WorkloadId)
	unlock, err := b.lock(ctx, handle)
	if err != nil {
		return nil, err
	}
	defer unlock()
	defer b.use(handle)()
	b.mu.Lock()
	mk := b.making[handle]
	b.mu.Unlock()
	if in, _, err := b.get(ctx, cl, handle); mk != nil || in != nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("there is a machine %s already, and a backup is never put over one", handle))
	} else if !isMissing(err) {
		return nil, err
	}
	if err := b.ensureProject(ctx, cl); err != nil {
		return nil, err
	}
	pool, err := findPool(ctx, cl, b.cfg.Get().StoragePool)
	if err != nil {
		return nil, err
	}
	if err := b.room(ctx, cl, pool.Name, pool.Driver, 0, ""); err != nil { // how much it unpacks to, nobody says
		return nil, err
	}
	defer func() {
		if err == nil {
			return
		}
		ctx, cancel := b.detached(ctx)
		defer cancel()
		// An import that ends halfway removes what it made; what is still there is only this one.
		if in, _, _ := b.get(ctx, cl, handle); in != nil && in.temporary() {
			if derr := cl.run(ctx, http.MethodDelete, cl.instanceURL(nil, handle), nil); derr != nil {
				b.env.Logger.Warn("delete a machine that could not be put back", "machine", handle, "err", text(derr))
			}
		}
	}()
	counted := &counter{r: data, room: func() error {
		floor := uint64(b.cfg.Get().MinFreeGiB * gib)
		if _, free, ok := b.net.Space(incusDir + "/backups"); ok && free < floor {
			return noRoom("on the disk with "+incusDir+"/backups", free, floor, "Incus puts the whole backup there before it unpacks it. Free space there, then restore the backup again")
		}
		return nil
	}}
	res, err := cl.send(ctx, http.MethodPost, cl.url(nil, "instances"), counted, map[string]string{"Content-Type": "application/octet-stream",
		"X-Incus-name": handle, "X-Incus-pool": pool.Name, "X-Incus-config": importHeader})
	if cut := counted.err.Load(); cut != nil {
		if res != nil {
			_ = res.Body.Close()
		}
		if connect.CodeOf(*cut) == connect.CodeResourceExhausted {
			return nil, *cut
		}
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("the archive broke off after %d bytes (%w). Nothing of it was kept. Restore the backup again", counted.n.Load(), *cut))
	}
	if err != nil {
		return nil, err
	}
	var rep reply
	err = json.NewDecoder(res.Body).Decode(&rep)
	_ = res.Body.Close()
	var op operation
	if err == nil {
		err = json.Unmarshal(rep.Metadata, &op)
	}
	if err != nil || op.ID == "" {
		return nil, fmt.Errorf("incus did not say how it takes the archive: %w", errors.Join(err, errors.New("its answer has no operation")))
	}
	if _, err := cl.wait(ctx, op.ID, nil); err != nil {
		if ctx.Err() != nil {
			stop, cancel := b.detached(ctx)
			defer cancel()
			_, _ = cl.wait(stop, op.ID, nil) // to have it deleted
		}
		return nil, err
	}

	in, _, err := b.get(ctx, cl, handle)
	if in == nil {
		return nil, err
	}
	if !in.temporary() || in.StatusCode != statusStopped {
		return nil, errors.New("what Incus made of the archive is not what Kild asked for, so it is not used. See it with sudo incus list --project " + cl.project)
	}
	if err := allowed(in); err != nil {
		b.env.Logger.Warn("refused an archive", "machine", handle, "why", err)
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("this archive is not one that Kild made (%w), and it could reach more of this server than a machine may. It was deleted again. Restore a backup that Kild made", err))
	}
	root := in.Devices["root"]
	m := &machine{Handle: handle, Workload: start.WorkloadId, Labels: start.Labels, Pool: root["pool"], Ready: true, Stop: stopAsked, Pristine: true,
		NoSecureBoot: in.Config["security.secureboot"] == "false"}
	if i := in.Config[keyImage]; aliasPattern.MatchString(i) {
		m.Image = i
	}
	if m.Pool == "" {
		m.Pool = pool.Name
	}
	_, m.AgentDrive = in.Devices["agent"]
	m.Disk, _ = parseSize(root["size"])
	c := b.cfg.Get()
	m.CPUs, m.Memory = c.Processors, c.MemoryMiB<<20
	if n, err := parseSize(in.Config["limits.cpu"]); err == nil && n > 0 {
		m.CPUs = n
	}
	if n, err := parseSize(in.Config["limits.memory"]); err == nil && n > 0 {
		m.Memory = n
	}
	if err := b.save(ctx, cl, in, m); err != nil {
		return nil, err
	}
	b.log(handle, "Made from a backup")
	in, m, err = b.get(ctx, cl, handle)
	if err != nil {
		return nil, err
	}
	res2 := b.describe(in, m)
	b.tell(res2, true)
	return res2, nil
}

// counter remembers how reading the archive ended: the HTTP client hides it.
type counter struct {
	r     io.Reader
	room  func() error // asked at the start, and each time that roomStep more were read
	asked int64
	n     atomic.Int64
	err   atomic.Pointer[error] // nil: none, or its proper end
}

const roomStep = 64 << 20

func (c *counter) Read(p []byte) (int, error) {
	if c.n.Load() >= c.asked {
		c.asked += roomStep
		if err := c.room(); err != nil {
			c.err.Store(&err)
			return 0, err
		}
	}
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	if err != nil && !errors.Is(err, io.EOF) {
		c.err.Store(&err)
	}
	return n, err
}
