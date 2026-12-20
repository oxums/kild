package update

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/initsys"
)

// The same update under OpenRC, runit and SysVinit: start, stop and restart go
// through the init system's own command and nothing asks systemctl.
func TestApplyOtherInits(t *testing.T) {
	for k, want := range map[initsys.Kind]string{
		initsys.OpenRC: "rc-service kild-t stop|rc-service kild-t start|rc-service kild-t-agent restart",
		initsys.Runit:  "sv -w 30 stop /svc/kild-t|sv -w 30 start /svc/kild-t|sv -w 30 restart /svc/kild-t-agent",
		initsys.SysV:   "/svc/kild-t stop|/svc/kild-t start|/svc/kild-t-agent restart",
	} {
		t.Run(string(k), func(t *testing.T) {
			srv, _ := releaseServer(t, "0.3.0", "0.3.0")
			u, h := newTestUpdater(t, srv.URL, "0.2.0")
			u.In.Init, u.In.SvcDir = k, "/svc"
			st, err := u.Apply(context.Background(), Plan{Channel: "stable"})
			if err != nil || st.Phase != PhaseDone || h.content(u.In.Bin) != "kild 0.3.0\n" || h.running_() != "0.3.0" || !st.AgentRestart {
				t.Fatalf("apply: %v %+v", err, st)
			}
			if got := strings.Join(h.ran, "|"); got != want {
				t.Errorf("commands:\n got %s\nwant %s", got, want)
			}
			for _, c := range h.calls {
				if v, _, _ := strings.Cut(c, " "); v == "is-active" || v == "show" || v == "reset-failed" {
					t.Errorf("asked systemctl %q under %s", c, k)
				}
			}
		})
	}
}

// Without systemd's restart counter, an agent whose pid changes while it
// settles is crash-looping: the update rolls back.
func TestApplyOtherInitAgentCrashLoopRollsBack(t *testing.T) {
	srv, _ := releaseServer(t, "0.3.0", "0.3.0")
	u, h := newTestUpdater(t, srv.URL, "0.2.0")
	u.In.Init, u.In.SvcDir = initsys.OpenRC, "/etc/init.d"
	h.badAgent["0.3.0"] = true
	_, err := u.Apply(context.Background(), Plan{Channel: "stable"})
	if !IsCode(err, CodeRolledBack) || h.content(u.In.Bin) != "kild 0.2.0\n" || h.running_() != "0.2.0" {
		t.Fatalf("want rolled back to 0.2.0, got %v (binary %q)", err, h.content(u.In.Bin))
	}
	if e := AsError(err); !strings.Contains(e.Why, "restarted by OpenRC") || !strings.Contains(e.Fix, "/var/log/kild-t.log") {
		t.Errorf("message: %+v", e)
	}
}

func TestDiscoverFromMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KILD_INSTANCE_MARKER_DIR", dir)
	t.Setenv("KILD_UPDATE_BASE_URL", "") // restored after the test: Discover adopts it into the process
	t.Setenv("KILD_UPDATE_WORK_DIR", "")
	launcher, env := filepath.Join(dir, "ops.run"), filepath.Join(dir, "ops.env")
	_ = os.WriteFile(launcher, []byte("#!/bin/sh\nexport KILD_PORT='9000'\nexport KILD_UPDATE_BASE_URL='https://old.example'\nexec kild server\n"), 0o755)
	_ = os.WriteFile(env, []byte("# local changes\nKILD_UPDATE_BASE_URL=https://mirror.example/kild\n"), 0o644)
	marker := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	js := func(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }
	marker("ops", `{"name":"ops","bin":"/usr/local/bin/kild","dataDir":"/var/lib/ops","port":7680,"version":"0.2.0","init":"runit","user":"ops","agent":true,"svcDir":"/var/service","envFiles":["`+js(launcher)+`","`+js(env)+`"]}`)
	in, err := Discover(context.Background(), &fakeHost{}, "ops")
	if err != nil {
		t.Fatal(err)
	}
	if in.Init != initsys.Runit || in.SvcDir != "/var/service" || in.Bin != "/usr/local/bin/kild" || in.DataDir != "/var/lib/ops" || in.User != "ops" || !in.Agent {
		t.Errorf("install %+v", in)
	}
	if in.Port != 9000 || in.Env["KILD_UPDATE_BASE_URL"] != "https://mirror.example/kild" || os.Getenv("KILD_UPDATE_BASE_URL") != "https://mirror.example/kild" {
		t.Errorf("environment: port %d, env %v, process %q (the env file wins over the launcher)", in.Port, in.Env, os.Getenv("KILD_UPDATE_BASE_URL"))
	}
	if in.WorkDir != "/var/lib/ops-update" {
		t.Errorf("work dir %q", in.WorkDir)
	}

	marker("box", `{"name":"box","bin":"/usr/local/bin/kild","dataDir":"/var/lib/box","port":7680,"version":"0.2.0","init":"none"}`)
	_, err = Discover(context.Background(), &fakeHost{}, "box")
	if e := AsError(err); !IsCode(err, CodeNoSystemd) || !strings.Contains(e.Fix, "--init none --force --name box") {
		t.Errorf("--init none: %v", err)
	}
	marker("half", `{"name":"half","init":"openrc"}`)
	if _, err := Discover(context.Background(), &fakeHost{}, "half"); !IsCode(err, CodeNotInstalled) {
		t.Errorf("incomplete marker: %v", err)
	}
	// A marker without "init" (written before D194) is a systemd install: the unit is asked.
	marker("old", `{"name":"old","bin":"/b","dataDir":"/d","port":1,"version":"0.1.0"}`)
	h := &fakeHost{}
	_, _ = Discover(context.Background(), h, "old")
	if !h.called("show old.service") {
		t.Errorf("systemd install not read from its unit: %v", h.calls)
	}
}

// One-click updates under another init system: on when the watcher's pid file names a live kild.
func TestCapabilityWatcher(t *testing.T) {
	dir, data := t.TempDir(), t.TempDir()
	t.Setenv("KILD_INSTANCE_MARKER_DIR", dir)
	body := `{"name":"ops","bin":"/usr/local/bin/kild","dataDir":"` + strings.ReplaceAll(data, `\`, `\\`) + `","port":7680,"version":"0.2.0","init":"openrc"}`
	if err := os.WriteFile(filepath.Join(dir, "ops.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Checker{Cfg: runConfig(nil), DataDir: data, Version: "0.2.0", Source: &Source{Client: http.DefaultClient}, Sys: &fakeHost{}}
	got := c.capability(context.Background())
	if got.Enabled || got.Unit != "ops-update" || got.Reason == nil || !strings.Contains(got.Reason.Fix, "sudo rc-service ops-update start") {
		t.Errorf("watcher not running: %+v %+v", got, got.Reason)
	}
}

func TestWatch(t *testing.T) {
	t.Setenv("KILD_UPDATE_WATCH_INTERVAL", "200ms")
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "update"), 0o750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var runs atomic.Int32
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, data, func() { runs.Add(1) }) }()
	time.Sleep(300 * time.Millisecond)
	if runs.Load() != 0 {
		t.Fatal("applied with no request waiting")
	}
	if err := os.WriteFile(RequestPath(data), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(450 * time.Millisecond) // two more polls: the request must be gone, not applied again
	cancel()
	if err := <-done; err != context.Canceled {
		t.Errorf("watch ended with %v, want context.Canceled", err)
	}
	if runs.Load() != 1 {
		t.Errorf("applied %d times, want once", runs.Load())
	}
	if _, err := os.Stat(RequestPath(data)); err == nil {
		t.Error("the request file was left behind: it would be applied forever")
	}
}
