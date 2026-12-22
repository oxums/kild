package wasm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// host makes this server look like another one, with find as its runsc.
func host(t *testing.T, goos, arch string, find func() (string, error)) {
	t.Helper()
	o, a, f := hostOS, hostArch, findRunsc
	t.Cleanup(func() { hostOS, hostArch, findRunsc = o, a, f }) // after the bench is closed
	hostOS, hostArch, findRunsc = goos, arch, find
}

func TestGvisorWrapMissing(t *testing.T) {
	host(t, "linux", "arm64", func() (string, error) { return "", errors.New("runsc (gVisor) is not installed") })
	b := newBench(t, `{"gvisor":"on"}`)
	b.eventually("a start without gVisor", func() bool { return b.caps().UnavailableReason != "" })
	for _, part := range []string{"the setting gvisor is on", "runsc (gVisor) is not installed", "auto or off"} {
		if why := b.caps().UnavailableReason; !strings.Contains(why, part) {
			t.Errorf("%q does not say %q", why, part)
		}
	}
	if strings.Contains(b.journal(), "start") {
		t.Error("the runner started without the wall it was told to have")
	}
	// Without insisting, functions run.
	if err := b.r.configure(b.Context(), b.config(`{"gvisor":"auto"}`)); err != nil {
		t.Fatal(err)
	}
	b.deploy("f", "v1", "ok")
	if c := b.caps(); !c.Available || strings.Contains(c.Isolation, "gVisor") {
		t.Errorf("capabilities %v", c)
	}
	// The card of the component has a row for it that does not block.
	p, err := New(&sdk.Env{StateDir: t.TempDir(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(p.Info.Requirements, func(q require.Requirement) bool { return slices.Contains(q.Binaries, "runsc") }); i < 0 || !p.Info.Requirements[i].Optional {
		t.Errorf("requirements %v, want an optional runsc", p.Info.Requirements)
	}
	if res := p.Test(context.Background(), json.RawMessage(`{"gvisor":"on","binary":`+quote(filepath.Join(b.bin, exeName("f-wasm")))+`}`)); res.Ok || !strings.Contains(res.Message, "runsc") {
		t.Errorf("Test says %v", res)
	}
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestGvisorWrap(t *testing.T) {
	for _, c := range []struct {
		mode, os, arch string
		want           bool
	}{
		{"auto", "linux", "arm64", true}, {"auto", "linux", "amd64", false}, {"auto", "windows", "arm64", false},
		{"on", "linux", "amd64", true}, {"off", "linux", "arm64", false},
	} {
		host(t, c.os, c.arch, func() (string, error) { return "/usr/bin/runsc", nil })
		if p, err := gvisorFor(c.mode); err != nil || (p != "") != c.want {
			t.Errorf("%+v: %q, %v", c, p, err)
		}
	}
	host(t, "windows", "amd64", nil)
	if _, err := gvisorFor("on"); err == nil || !strings.Contains(err.Error(), "Linux only") {
		t.Errorf("on Windows: %v", err)
	}

	// The fake runner takes any arguments, so it can stand in for runsc and
	// what runs in it.
	dir := t.TempDir()
	host(t, "linux", "arm64", func() (string, error) { return fakeBinary(t, dir), nil })
	b := newBench(t, `{"gvisor":"on"}`)
	b.deploy("f", "v1", "ok")
	b.echo("f")
	if c := b.caps(); !strings.Contains(c.Isolation, "inside gVisor") {
		t.Errorf("isolation %q", c.Isolation)
	}
	bundles, _ := filepath.Glob(filepath.Join(b.r.gvisorDir(), "*", "config.json"))
	if len(bundles) != 1 {
		t.Fatalf("bundles %v", bundles)
	}
	raw, err := os.ReadFile(bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Root   struct{ Readonly bool }
		Mounts []struct {
			Destination, Source string
			Options             []string
		}
	}
	if err := json.Unmarshal(raw, &spec); err != nil || !spec.Root.Readonly {
		t.Fatalf("%v in %s", err, raw)
	}
	for _, m := range spec.Mounts { // the only place it may write to that outlives it
		if slices.Contains(m.Options, "rw") != (m.Source == b.r.processDir()) {
			t.Errorf("mount %+v", m)
		}
		if m.Source == "/" || strings.HasPrefix(b.r.gvisorDir(), m.Source) {
			t.Errorf("it sees %s", m.Source)
		}
	}
	b.r.close()
	if _, err := os.Stat(filepath.Dir(bundles[0])); !os.IsNotExist(err) {
		t.Errorf("the bundle is left behind: %v", err)
	}

	// A runsc that does not work: auto goes on without, on does not.
	host(t, "linux", "arm64", func() (string, error) { return filepath.Join(dir, "no-such-runsc"), nil })
	b = newBench(t, `{"gvisor":"auto"}`)
	b.deploy("f", "v1", "ok")
	if c := b.caps(); strings.Contains(c.Isolation, "gVisor") {
		t.Errorf("isolation %q", c.Isolation)
	}
	b.r.close()
	b = newBench(t, `{"gvisor":"on"}`)
	b.eventually("the reason", func() bool { return strings.Contains(b.caps().UnavailableReason, "did not start inside gVisor") })
}

func TestLimitsReachTheRunner(t *testing.T) {
	b := newBench(t, `{"fuelDefault":7000,"poolWaitMs":1500}`)
	if d := b.deploy("f", "v1", "ok"); !slices.Equal(d.Exports, []string{"http", "queue"}) {
		t.Errorf("exports %v", d.Exports)
	}
	if s := b.echo("f").Spec; s.Fuel != 7000 || s.Reuse || s.Precompiled {
		t.Errorf("spec %+v", s)
	}
	m := manifestOf("f", "v2", "ok")
	m.Limits = &functionv1.Limits{Fuel: 1 << 60, Reuse: true, Concurrency: 1, TimeoutMs: 1_800_000}
	m.Artifact.Native = true
	if _, err := b.tryDeploy(m); err != nil {
		t.Fatal(err)
	}
	if s := b.echo("f").Spec; s.Fuel != 1<<60 || !s.Reuse || !s.Precompiled || s.TimeoutMs != 1_800_000 {
		t.Errorf("spec %+v", s)
	}
	if d := b.state1("f"); !slices.Equal(d.Exports, []string{"http", "queue"}) {
		t.Errorf("the list says %v", d.Exports)
	}
	c := b.caps()
	if !c.Fuel || !c.WarmReuse || c.MaxWaitMs != 1500 || c.MaxTimeoutMs != 1_800_000 || !slices.Contains(c.Interfaces, "kild-function@0.1") {
		t.Errorf("capabilities %v", c)
	}
	// Who was refused for want of a place is told when to come back.
	b.eventually("a refusal", func() bool {
		first := make(chan error, 1)
		go func() { _, err := b.invoke("f", "/wait?n=600"); first <- err }()
		for {
			select {
			case err := <-first: // it was the one refused, or over before anybody else came
				if err != nil {
					t.Error(err)
				}
				return false
			default:
			}
			if res, err := b.invoke("f", "/"); err == nil && res.Status == 429 && res.RetryAfterMs == 3000 {
				if err := <-first; err != nil {
					t.Error(err)
				}
				return true
			}
		}
	})
	if res, err := b.invoke("f", "/"); err != nil || res.RetryAfterMs != 0 {
		t.Errorf("afterwards %v, %v", res, err)
	}
	_, err := b.c.Remove(b.Context(), connect.NewRequest(&functionv1.RemoveRequest{FunctionId: "f"}))
	if err != nil || b.state1("f") != nil {
		t.Error(err)
	}
}
