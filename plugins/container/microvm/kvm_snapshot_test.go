//go:build linux

package microvm

// Snapshots of real VMs (D359): `just test-kvm snapshots`. See kvm_test.go.

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

const (
	cold     = containerv1.StartSource_START_SOURCE_COLD
	snapshot = containerv1.StartSource_START_SOURCE_SNAPSHOT
	held     = containerv1.StartSource_START_SOURCE_HELD
)

// ownSpec is a workload that belongs to an environment, as all of the core's do.
func ownSpec(name string, command ...string) *containerv1.WorkloadSpec {
	s := probeSpec(name, command...)
	s.Labels = map[string]string{"kild.sandbox.environment": "kvm"}
	return s
}

// from makes a spec start from a snapshot.
func from(s *containerv1.WorkloadSpec, id string) *containerv1.WorkloadSpec {
	s.RestoreFrom = id
	return s
}

func (v vmTest) save(handle string, leaveRunning bool) string {
	id := fmt.Sprintf("kvm-%d", time.Now().UnixNano())
	res, err := v.c().Checkpoint(v.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: handle, CheckpointId: id, LeaveRunning: leaveRunning}))
	v.Must(err, "Checkpoint")
	v.Cleanup(func() {
		_, _ = v.c().DeleteCheckpoint(v.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: id}))
	})
	v.Logf("saved %s in %d ms, %d MiB", handle, res.Msg.Checkpoint.DurationMs, res.Msg.Checkpoint.SizeBytes>>20)
	return id
}

func (v vmTest) resume(handle, id string) {
	_, err := v.c().Restore(v.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: handle, CheckpointId: id}))
	v.Must(err, "Restore")
	v.until(handle, running)
}

// template is a snapshot taken before the workload started. Nothing of its VM is left but that.
func (v vmTest) template(s *containerv1.WorkloadSpec) string {
	s.Snapshot = &containerv1.SnapshotUse{Hold: true, Warmup: []string{"/probe", "write", "/warm", "made by the warm-up"}}
	h := v.apply(s)
	v.until(h, running)
	id := v.save(h, false)
	v.remove(h)
	return id
}

// timed applies a spec and waits until its workload runs, looking often.
func (v vmTest) timed(s *containerv1.WorkloadSpec) (handle string, took time.Duration, w *containerv1.Workload) {
	start := time.Now()
	handle = v.apply(s)
	for time.Since(start) < 45*time.Second {
		if w = v.find(handle); w != nil && w.State == running {
			return handle, time.Since(start), w
		}
		if w != nil && w.State == broken {
			v.Fatalf("it failed: %s", w.Message)
		}
		time.Sleep(2 * time.Millisecond)
	}
	v.Fatalf("the VM never ran: %v", w)
	return handle, 0, nil
}

// get asks the workload's server, which may not listen yet when its VM is running.
func (v vmTest) get(handle, path string) string {
	out, code := v.run(handle, "get", "http://127.0.0.1:8080"+path)
	for end := time.Now().Add(10 * time.Second); code != 0 && strings.Contains(out, "connection refused") && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
		out, code = v.run(handle, "get", "http://127.0.0.1:8080"+path)
	}
	if code != 0 {
		v.Errorf("get %s: %d %s", path, code, out)
	}
	return out
}

func (v vmTest) dir(id string) string {
	m, _ := filepath.Glob(filepath.Join(v.state(), "checkpoints", id))
	if len(m) != 1 {
		v.Fatalf("the snapshot %s is not there: %v", id, m)
	}
	return m[0]
}

// state is the component's directory: a VM's files are in it.
func (v vmTest) state() string {
	h := v.apply(probeSpec("where", "serve"))
	defer v.remove(h)
	v.until(h, running)
	_, f := v.host(h)
	return filepath.Dir(filepath.Dir(f.Disk))
}

// ns is a network namespace with one cable to this machine, as a network component makes it.
func (v vmTest) ns(i int) *containerv1.NetworkJoin {
	name, host := fmt.Sprintf("kild-kvm-%d", i), fmt.Sprintf("kild-kvm-h%d", i)
	drop := func() {
		_, _ = tool(context.Background(), "", "ip", "netns", "del", name) // the cable goes with it
		_, _ = tool(context.Background(), "", "ip", "link", "del", host)
	}
	drop()
	v.Cleanup(drop)
	for _, args := range []string{
		"netns add " + name, "link add " + host + " type veth peer name eth0 netns " + name,
		fmt.Sprintf("addr add 10.97.%d.1/24 dev %s", i, host), "link set " + host + " up",
		fmt.Sprintf("-n %s addr add 10.97.%d.2/24 dev eth0", name, i), "-n " + name + " link set eth0 up", "-n " + name + " link set lo up",
		fmt.Sprintf("-n %s route add default via 10.97.%d.1", name, i),
	} {
		_, err := tool(v.Context(), "", "ip", strings.Fields(args)...)
		v.Must(err, args)
	}
	return &containerv1.NetworkJoin{NetnsPath: "/run/netns/" + name, Hostname: fmt.Sprintf("box-%d", i)}
}

// TestTenStarts: what the package is for. Ten starts from a template, one after
// the other, and how long each took; then ten at once with disks ready for three.
// The numbers are a VM's inside a VM. How long it takes on a machine of its own is not known here.
func TestTenStarts(t *testing.T) {
	onVMs(t, map[string]any{"consoleVerbose": false}, func(v vmTest) {
		show := func(what string, all []time.Duration) {
			var each []string
			for _, d := range all {
				each = append(each, strconv.FormatInt(d.Milliseconds(), 10))
			}
			sorted := slices.Sorted(slices.Values(all))
			fmt.Printf("::notice title=%s::%s ms (median %d, slowest %d)\n", what, strings.Join(each, " "), sorted[len(sorted)/2].Milliseconds(), sorted[len(sorted)-1].Milliseconds())
		}
		var colds, warms, first []time.Duration
		for range 3 {
			h, took, w := v.timed(ownSpec("cold", "serve"))
			if w.Start.GetSource() != cold {
				v.Errorf("a start from the image says %v", w.Start)
			}
			colds = append(colds, took)
			v.remove(h)
		}
		id := v.template(ownSpec("template", "serve"))
		tend := func() *containerv1.TemplateState {
			res, err := v.c().TendTemplates(v.Context(), connect.NewRequest(&containerv1.TendTemplatesRequest{Templates: []*containerv1.TemplateWish{{CheckpointId: id, Copies: 3}}}))
			v.Must(err, "TendTemplates")
			if len(res.Msg.Templates) != 1 || res.Msg.Templates[0].Error != "" {
				v.Fatalf("the template: %v", res.Msg.Templates)
			}
			return res.Msg.Templates[0]
		}
		full := func() {
			v.Eventually(20*time.Second, "its disks are not made ready", func() bool { return tend().Copies == 3 })
		}
		for range 10 {
			full()
			start := time.Now()
			h, took, w := v.timed(from(ownSpec("warm", "serve"), id))
			if w.Start.GetSource() != snapshot {
				v.Errorf("a start from the template says %v", w.Start)
			}
			warms = append(warms, took)
			if out, code := v.run(h, "read", "/warm"); code != 0 || out != "made by the warm-up" {
				v.Errorf("what the warm-up made: %d %q", code, out)
			}
			first = append(first, time.Since(start))
			v.remove(h)
		}
		show("Cold starts", colds)
		show("Ten starts from a snapshot", warms)
		show("Ten starts from a snapshot, until a command ran in it", first)

		full()
		var hs []string
		for i := range 10 {
			s := from(ownSpec(fmt.Sprintf("burst-%d", i), "serve"), id)
			s.Snapshot = &containerv1.SnapshotUse{OrCold: true}
			hs = append(hs, v.apply(s))
		}
		for _, h := range hs {
			if w := v.until(h, running); w.Start.GetSource() != snapshot {
				v.Errorf("one of ten at once says %v", w.Start)
			}
		}
		if n := tend().InUse; n != 10 {
			v.Errorf("%d VMs run on the template, want 10", n)
		}
		for _, h := range hs {
			if out, code := v.run(h, "facts"); code != 0 {
				v.Errorf("%s: %d %s", h, code, out)
			}
		}
	})
}

// TestCloneUniqueness: threat model, copies of one memory (docs/35). Whoever starts
// from a snapshot is somebody else: another machine id, boot id, name, address and
// other random numbers, also in a process that was in the middle of its life.
func TestCloneUniqueness(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		s := ownSpec("template", "serve")
		s.Network = v.ns(1)
		id := v.template(s)
		clone := func(name string, i int, id string) string {
			s := from(ownSpec(name, "serve"), id)
			s.Network = v.ns(i)
			h := v.apply(s)
			if w := v.until(h, running); w.Start.GetSource() != snapshot {
				v.Errorf("%s started as %v", name, w.Start)
			}
			return h
		}
		who := map[string]string{}
		for i, name := range []string{"a", "b"} {
			who[name] = clone(name, 2+i, id)
		}
		live := v.save(who["a"], true) // of a workload that runs
		who["c"], who["d"] = clone("c", 4, live), clone("d", 5, live)

		seen := map[string]string{} // no two of them have anything of these
		once := func(name, what, value string) {
			if value == "" || seen[what+value] != "" {
				v.Errorf("%s: its %s is %q, as %q", name, what, value, seen[what+value])
			}
			seen[what+value] = name
		}
		for _, name := range []string{"a", "b", "c", "d"} {
			h := who[name]
			for range 2 { // random numbers twice
				out := v.get(h, "/random")
				once(name, "random number of a running process", out)
			}
			out, code := v.run(h, "id")
			if code != 0 {
				v.Fatalf("%s: %s", name, out)
			}
			for _, k := range []string{"Host", "Machine", "Boot", "Uuid", "Urandom", "Getrandom", "eth0"} {
				once(name, k, fact(out, k))
			}
		}
		if born := v.get(who["a"], "/born"); born == v.get(who["b"], "/born") || born != v.get(who["c"], "/born") || born != v.get(who["d"], "/born") {
			v.Errorf("a template's copies start a process each, and those of a running workload go on with it")
		}
		for i, name := range map[int]string{2: "a", 3: "b", 4: "c", 5: "d"} { // each at its own address, from outside
			c, err := net.DialTimeout("tcp", fmt.Sprintf("10.97.%d.2:8080", i), 5*time.Second)
			if err != nil {
				v.Errorf("%s does not answer at its address: %v", name, err)
				continue
			}
			_ = c.Close()
		}
		// The same machine as before, for the one that only stopped for it.
		if out, _ := v.run(who["a"], "id"); fact(out, "Host") != "box-2" {
			v.Errorf("the one that was saved has another name now: %s", out)
		}
	})
}

// TestSnapshotHasNoSecrets: threat model (docs/35). What a sandbox is given comes
// after the resume, and nothing it does gets back into the template.
func TestSnapshotHasNoSecrets(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		state := v.state()
		id := v.template(ownSpec("template", "serve"))
		dir := filepath.Join(state, "checkpoints", id)
		var raw [12]byte
		_, _ = rand.Read(raw[:])
		secret := fmt.Sprintf("kild-secret-%x", raw)
		s := from(ownSpec("copy", "serve"), id)
		s.Env = map[string]string{"TOKEN": secret}
		s.Files = []*containerv1.FileMount{{Path: "/run/token", Content: []byte(secret), Mode: 0o400}}
		h := v.apply(s)
		v.until(h, running)
		if out, _ := v.run(h, "id"); fact(out, "Env") == "" || !strings.Contains(fact(out, "Env"), secret) {
			v.Errorf("the workload has not got its secret: %s", out)
		}
		if out, _ := v.run(h, "read", "/run/token"); out != secret {
			v.Errorf("its file is %q", out)
		}
		if out, code := v.run(h, "write", "/kept", secret); code != 0 {
			v.Errorf("write: %s", out)
		}
		v.save(h, true) // so that all of it was on a disk once
		var meta snapMeta
		v.Must(readJSON(filepath.Join(dir, snapMetaF), &meta), "the template")
		marker := false
		for _, name := range []string{snapMemory, snapState, snapDisk} {
			if sum, err := sumFile(v.Context(), filepath.Join(dir, name), false); err != nil || sum != meta.Sums[name] {
				v.Errorf("%s of the template changed: %s, was %s (%v)", name, sum, meta.Sums[name], err)
			}
			b, err := os.ReadFile(filepath.Join(dir, name))
			v.Must(err, name)
			if bytes.Contains(b, []byte(secret)) {
				v.Errorf("the secret is in the template's %s", name)
			}
			marker = marker || bytes.Contains(b, []byte("made by the warm-up"))
		}
		if !marker {
			v.Errorf("the warm-up's text is not in the template either: this test would not find a secret")
		}
	})
}

// TestPauseAndResume: the same workload goes on where it was, on a machine that had
// nothing of it running meanwhile; and starts again from its files alone.
func TestPauseAndResume(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(ownSpec("pause", "serve"))
		v.until(h, running)
		born, before := v.get(h, "/born"), ""
		if out, code := v.run(h, "write", "/kept", "still here"); code != 0 {
			v.Errorf("write: %s", out)
		}
		before, _ = v.run(h, "id")
		_, f := v.host(h)
		id := v.save(h, false)
		if w := v.until(h, exited); !strings.Contains(w.Message, "paused") {
			v.Errorf("a paused workload says %q", w.Message)
		}
		v.Eventually(5*time.Second, "its VM still runs", func() bool { return cgroupOf(f.Cgroup).read("cgroup.procs") == "" })
		v.Restart() // the component is gone and back while it is paused
		_, err := v.c().Recover(v.Context(), connect.NewRequest(&containerv1.RecoverRequest{}))
		v.Must(err, "Recover")
		start := time.Now()
		v.resume(h, id)
		fmt.Printf("::notice title=Resume of a paused workload::%d ms\n", time.Since(start).Milliseconds())
		if now := v.get(h, "/born"); now != born {
			v.Errorf("another process answers: %s, was %s", now, born)
		}
		after, _ := v.run(h, "id")
		for _, k := range []string{"Host", "Machine", "Boot"} {
			if fact(after, k) != fact(before, k) {
				v.Errorf("its %s changed from %q to %q", k, fact(before, k), fact(after, k))
			}
		}
		if fact(after, "Getrandom") == fact(before, "Getrandom") {
			v.Errorf("the same random numbers again")
		}
		_, err = v.c().Stop(v.Context(), connect.NewRequest(&containerv1.StopRequest{Handle: h}))
		v.Must(err, "Stop")
		if w := v.until(h, exited); w.ExitCode != 0 || !strings.Contains(v.logs(h), "told to stop") {
			v.Errorf("it does not stop like any other: exit code %d, %s", w.ExitCode, v.logs(h))
		}

		// From the files of a workload whose memory cannot go on.
		h2 := v.apply(ownSpec("files", "serve"))
		v.until(h2, running)
		_, _ = v.run(h2, "write", "/kept", "in the files")
		s := from(ownSpec("again", "serve"), v.save(h2, true))
		s.Snapshot = &containerv1.SnapshotUse{FilesOnly: true}
		h3 := v.apply(s)
		if w := v.until(h3, running); w.Start.GetSource() != cold {
			v.Errorf("a start from files says %v", w.Start)
		}
		if out, _ := v.run(h3, "read", "/kept"); out != "in the files" {
			v.Errorf("the file has %q", out)
		}
		if v.get(h3, "/born") == v.get(h2, "/born") {
			v.Errorf("it went on from memory")
		}
		other := from(ownSpec("thief", "serve"), s.RestoreFrom) // another environment's
		other.Labels["kild.sandbox.environment"] = "other"
		if w := v.until(v.apply(other), broken); !strings.Contains(w.Message, "another environment") {
			v.Errorf("another environment's snapshot: %s", w.Message)
		}
	})
}

// TestPauseTrouble: a pause that nobody waits for any more, and a machine that
// stopped in the middle of a resume. Either the workload runs on, or its files are there.
func TestPauseTrouble(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		s := ownSpec("trouble", "serve")
		s.Resources.MemoryBytes = 2 << 30
		h := v.apply(s)
		v.until(h, running)
		born := v.get(h, "/born")
		_, _ = v.run(h, "write", "/kept", "still here")
		st, f := v.host(h)

		ctx, cancel := context.WithTimeout(v.Context(), 100*time.Millisecond) // not enough to write 2 GiB
		_, err := v.c().Checkpoint(ctx, connect.NewRequest(&containerv1.CheckpointRequest{Handle: h, CheckpointId: "kvm-short"}))
		cancel()
		if err == nil {
			v.Errorf("2 GiB were saved in 100 ms")
		}
		// It may be written for a while yet. Then the same can be asked again, of a workload that ran on.
		v.Eventually(2*time.Minute, "it is still being saved", func() bool {
			_, err = v.c().Checkpoint(v.Context(), connect.NewRequest(&containerv1.CheckpointRequest{Handle: h, CheckpointId: "kvm-short", LeaveRunning: true}))
			return connect.CodeOf(err) != connect.CodeAborted
		})
		v.Must(err, "Checkpoint, asked again")
		_, err = v.c().DeleteCheckpoint(v.Context(), connect.NewRequest(&containerv1.DeleteCheckpointRequest{CheckpointId: "kvm-short"}))
		v.Must(err, "DeleteCheckpoint")
		if es, err := os.ReadDir(f.SnapDir); err != nil || len(es) != 0 {
			v.Errorf("what was written stays: %v %v", es, err)
		}
		if w := v.find(h); w == nil || w.State != running {
			v.Errorf("whoever asked was told nothing, and it ended: %v", w)
		}
		if now := v.get(h, "/born"); now != born {
			v.Errorf("another process answers: %s, was %s", now, born)
		}

		id := v.save(h, false)
		v.until(h, exited)
		v.resume(h, id)
		if now := v.get(h, "/born"); now != born {
			v.Errorf("after a resume another process answers: %s, was %s", now, born)
		}

		// The next pause's disk was taken, the workload went on, and the machine stopped.
		id = v.save(h, false)
		v.until(h, exited)
		var c vmFile
		dir := v.dir(id)
		mark := filepath.Join(dir, snapBegun)
		v.Must(readJSON(st.Config, &c), "the VM's settings")
		c.Load = &load{Mark: mark}
		v.Must(errors.Join(writeJSON(st.Config, c), os.Rename(filepath.Join(dir, snapDisk), c.Disk), os.WriteFile(mark, nil, 0o600)), "stop in the middle")
		_, err = v.c().Restore(v.Context(), connect.NewRequest(&containerv1.RestoreRequest{Handle: h, CheckpointId: id}))
		if err == nil || !strings.Contains(err.Error(), "from its files instead") {
			v.Errorf("old memory with a newer disk: %v", err)
		}
		again := from(ownSpec("trouble", "serve"), id)
		again.Snapshot = &containerv1.SnapshotUse{FilesOnly: true}
		h = v.apply(again)
		v.until(h, running)
		if out, _ := v.run(h, "read", "/kept"); out != "still here" {
			v.Errorf("the file has %q", out)
		}
	})
}

// TestPauseDuringExec: the command goes on after the resume. Who ran it is told that the connection was cut.
func TestPauseDuringExec(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(ownSpec("exec", "serve"))
		v.until(h, running)
		s := v.c().Exec(v.Context())
		v.Must(s.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Command: []string{"/probe", "count", "/n"}}}}), "Exec")
		defer func() { _ = s.CloseRequest(); _ = s.CloseResponse() }()
		told := make(chan error, 1)
		go func() {
			for {
				res, err := s.Receive()
				if err != nil {
					told <- err
					return
				}
				if x, ok := res.Msg.(*containerv1.ExecResponse_ExitCode); ok {
					told <- fmt.Errorf("it exited with %d", x.ExitCode)
					return
				}
			}
		}()
		n := func() int {
			out, _ := v.run(h, "read", "/n")
			i, _ := strconv.Atoi(out)
			return i
		}
		v.Eventually(10*time.Second, "the command does not count", func() bool { return n() > 5 })
		last := n()
		id := v.save(h, false)
		select {
		case err := <-told:
			if errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "paused") {
				v.Errorf("whoever ran the command is told: %v", err)
			}
		case <-time.After(10 * time.Second):
			v.Errorf("whoever ran the command is told nothing")
		}
		v.resume(h, id)
		one := n()
		time.Sleep(time.Second)
		if two := n(); one < last || two < one+3 || two > one+40 {
			v.Errorf("it had counted to %d, after the resume to %d, and a second later to %d", last, one, two)
		}
	})
}

// TestClockAfterResume: time passed while the workload was paused, and it knows.
func TestClockAfterResume(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		h := v.apply(ownSpec("clock", "serve"))
		v.until(h, running)
		id := v.save(h, false)
		time.Sleep(8 * time.Second)
		v.resume(h, id)
		before := time.Now().UnixMilli()
		out, _ := v.run(h, "facts")
		after := time.Now().UnixMilli()
		if at, _ := strconv.ParseInt(fact(out, "Time"), 10, 64); at < before-1000 || at > after+1000 {
			v.Errorf("its clock says %d, this machine's %d to %d", at, before, after)
		}
	})
}

// TestStaleConnectionsReset: a connection from before the pause ends at once, on
// both sides, and does not hang until some timeout. New ones work.
func TestStaleConnectionsReset(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		s := ownSpec("stale", "serve")
		s.Network = v.ns(1)
		h := v.apply(s)
		v.until(h, running)
		l, err := net.Listen("tcp", "10.97.1.1:0") //nolint:noctx // a test's
		v.Must(err, "listen")
		defer func() { _ = l.Close() }()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				defer func() { _ = c.Close() }() // when the test is over: until then it waits, as a database would
			}
		}()
		v.Eventually(10*time.Second, "the VM does not reach this machine", func() bool {
			out, _ := v.run(h, "get", "http://127.0.0.1:8080/dial?"+l.Addr().String())
			return out == "connected"
		})
		var in net.Conn
		v.Eventually(10*time.Second, "this machine does not reach the VM", func() bool {
			in, err = net.DialTimeout("tcp", "10.97.1.2:8080", time.Second)
			return err == nil
		})
		defer func() { _ = in.Close() }()
		id := v.save(h, false)
		if strings.Contains(v.logs(h), "the connection ended") {
			v.Errorf("the connection ended before the pause: %s", v.logs(h))
		}
		v.resume(h, id)
		v.Eventually(3*time.Second, "the workload's connection hangs", func() bool { return strings.Contains(v.logs(h), "the connection ended") })
		_ = in.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(in, "GET / HTTP/1.0\r\n\r\n"); err == nil {
			_, err = in.Read(make([]byte, 1))
			if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				v.Errorf("this machine's connection to it hangs: %v", err)
			}
		}
		if out := v.get(h, "/dial?"+l.Addr().String()); out != "connected" {
			v.Errorf("a new connection: %s", out)
		}
		c, err := net.DialTimeout("tcp", "10.97.1.2:8080", 5*time.Second)
		if err != nil {
			v.Errorf("a new connection to it: %v", err)
			return
		}
		_ = c.Close()
	})
}

// TestRealSnapshotCorrupt: a changed template is not started from. The workload starts
// cold and says why, and the template is gone.
func TestRealSnapshotCorrupt(t *testing.T) {
	onVMs(t, nil, func(v vmTest) {
		state := v.state()
		id := v.template(ownSpec("template", "serve"))
		p := filepath.Join(state, "checkpoints", id, snapMemory)
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		v.Must(err, "open the memory")
		_, err = f.WriteAt([]byte("not what was saved"), 40<<20)
		v.Must(errors.Join(err, f.Close()), "damage it")
		s := from(ownSpec("copy", "serve"), id)
		s.Snapshot = &containerv1.SnapshotUse{OrCold: true}
		w := v.until(v.apply(s), running)
		if w.Start.GetSource() != cold || !strings.Contains(w.Start.GetNote(), "damaged") {
			v.Errorf("it started as %v", w.Start)
		}
		if exists(p) {
			v.Errorf("the damaged template is still there")
		}
	})
}

// TestHeldVM: one that was resumed before anybody asked is there at once. What it is comes with its workload.
func TestHeldVM(t *testing.T) {
	onVMs(t, map[string]any{"consoleVerbose": false}, func(v vmTest) {
		tpl := ownSpec("template", "serve")
		tpl.Network = v.ns(1)
		id := v.template(tpl)
		s := ownSpec("held", "serve")
		s.Network = v.ns(2)
		wait := proto.Clone(s).(*containerv1.WorkloadSpec)
		wait.Snapshot = &containerv1.SnapshotUse{Hold: true}
		h := v.apply(from(wait, id))
		w := v.until(h, running)
		if w.Start.GetSource() != snapshot {
			v.Errorf("the one that waits started as %v", w.Start)
		}
		x := v.c().Exec(v.Context())
		_ = x.Send(&containerv1.ExecRequest{Msg: &containerv1.ExecRequest_Start{Start: &containerv1.ExecStart{Handle: h, Command: []string{"/probe", "facts"}}}})
		if _, err := x.Receive(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			v.Errorf("a command in a VM nobody has yet: %v", err)
		}
		_, _ = x.CloseRequest(), x.CloseResponse()
		_, f := v.host(h)
		s.Env = map[string]string{"TOKEN": "come-later"}
		again, took, w := v.timed(s)
		fmt.Printf("::notice title=A VM that waited::%d ms\n", took.Milliseconds())
		if _, now := v.host(h); again != h || w.Start.GetSource() != held || now.Disk != f.Disk {
			v.Errorf("it started as %v in %s, and %s waited", w.Start, again, h)
		}
		if out, _ := v.run(h, "id"); fact(out, "Host") != "box-2" || !strings.Contains(fact(out, "Env"), "come-later") {
			v.Errorf("its workload did not get what is its own: %s", out)
		}
	})
}
