package initsys

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// host is a fake root filesystem: files maps a path to its content ("" = a directory).
func host(files map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for p, body := range files {
		if body == "" {
			m[p] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
			continue
		}
		m[p] = &fstest.MapFile{Data: []byte(body)}
	}
	return m
}

func TestDetect(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  Kind
	}{
		{"systemd (Debian, Fedora)", map[string]string{"run/systemd/system": "", "proc/1/comm": "systemd\n", "etc/init.d": ""}, Systemd},
		{"systemd wins over a leftover inittab", map[string]string{"run/systemd/system": "", "proc/1/comm": "init\n", "etc/inittab": "x", "etc/init.d": ""}, Systemd},
		{"OpenRC on Alpine (busybox init is PID 1)", map[string]string{"run/openrc/softlevel": "default", "proc/1/comm": "init\n", "etc/inittab": "x", "etc/init.d": ""}, OpenRC},
		{"OpenRC on Gentoo (openrc-init)", map[string]string{"run/openrc/softlevel": "default", "proc/1/comm": "openrc-init\n"}, OpenRC},
		{"runit on Void and Artix", map[string]string{"proc/1/comm": "runit\n", "etc/sv": ""}, Runit},
		{"runsvdir as a container's PID 1", map[string]string{"proc/1/comm": "runsvdir\n"}, Runit},
		{"SysVinit on Devuan", map[string]string{"proc/1/comm": "init\n", "etc/inittab": "id:2:initdefault:", "etc/init.d": ""}, SysV},
		{"WSL without systemd: its own init, no inittab", map[string]string{"proc/1/comm": "init\n", "etc/init.d": ""}, None},
		{"an Alpine container: the openrc package but nothing booted", map[string]string{"proc/1/comm": "sh\n", "etc/inittab": "x", "etc/init.d": ""}, None},
		{"a container", map[string]string{"proc/1/comm": "kild\n"}, None},
		{"nothing readable", nil, None},
	} {
		if got := Detect(host(tc.files)); got != tc.want {
			t.Errorf("%s: Detect = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestHostInTests(t *testing.T) {
	if Host() != Systemd {
		t.Errorf("Host() = %q in a test: messages must not depend on the machine", Host())
	}
}

func TestHints(t *testing.T) {
	for _, tc := range []struct {
		k                          Kind
		restart, enable, logs, env string
	}{
		{Systemd, "sudo systemctl restart kild", "sudo systemctl enable --now kild", "sudo journalctl -u kild -n 50 --no-pager", ""},
		{OpenRC, "sudo rc-service kild restart", "sudo rc-update add kild default && sudo rc-service kild start", "sudo tail -n 50 /var/log/kild.log", "/etc/kild/kild.env"},
		{Runit, "sudo sv restart kild", "sudo ln -s /etc/sv/kild /var/service/", "sudo tail -n 50 /var/log/kild/current", "/etc/kild/kild.env"},
		{SysV, "sudo service kild restart", "sudo update-rc.d kild defaults && sudo service kild start", "sudo tail -n 50 /var/log/kild.log", "/etc/kild/kild.env"},
		{None, "sudo systemctl restart kild", "sudo systemctl enable --now kild", "sudo journalctl -u kild -n 50 --no-pager", ""},
	} {
		if got := tc.k.Restart("kild"); got != tc.restart {
			t.Errorf("%s restart: %q", tc.k, got)
		}
		if got := tc.k.Hint("enable", "kild"); got != tc.enable {
			t.Errorf("%s enable: %q", tc.k, got)
		}
		if got := tc.k.Logs("kild", 50); got != tc.logs {
			t.Errorf("%s logs: %q", tc.k, got)
		}
		if got := tc.k.EnvFile("kild"); got != tc.env {
			t.Errorf("%s env file: %q", tc.k, got)
		}
		for _, verb := range []string{"start", "stop", "restart", "status", "enable", "disable"} {
			if h := tc.k.Hint(verb, "kild-agent"); !strings.Contains(h, "kild-agent") || strings.Contains(h, "%!") {
				t.Errorf("%s %s: %q", tc.k, verb, h)
			}
		}
	}
	if got := OpenRC.EnvFile("kild2-agent"); got != "/etc/kild2/kild2-agent.env" {
		t.Errorf("agent env file: %q", got)
	}
	if fix, cmd := Systemd.SetEnv("kild", "HTTPS_PROXY=http://p:1"); cmd != "sudo systemctl edit kild" || !strings.Contains(fix, "Environment=HTTPS_PROXY=http://p:1") {
		t.Errorf("systemd SetEnv: %q %q", fix, cmd)
	}
	if fix, cmd := Runit.SetEnv("kild", "HTTPS_PROXY=http://p:1"); cmd != "sudoedit /etc/kild/kild.env" || !strings.Contains(fix, "sudo sv restart kild") {
		t.Errorf("runit SetEnv: %q %q", fix, cmd)
	}
}

func TestArgv(t *testing.T) {
	for _, tc := range []struct {
		k    Kind
		dir  string
		want []string
	}{
		{Systemd, "", []string{"systemctl", "restart", "kild"}},
		{OpenRC, "/etc/init.d", []string{"rc-service", "kild", "restart"}},
		{Runit, "/var/service", []string{"sv", "-w", "30", "restart", "/var/service/kild"}},
		{SysV, "/etc/init.d", []string{"/etc/init.d/kild", "restart"}},
	} {
		if got := tc.k.Argv("restart", "kild", tc.dir); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %v", tc.k, got)
		}
	}
}

func TestMarker(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KILD_INSTANCE_MARKER_DIR", dir)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("kild.json", `{"name":"kild","bin":"/usr/local/bin/kild","dataDir":"/var/lib/kild","port":7680,"version":"0.2.0"}`)
	write("ops.json", `{"name":"ops","bin":"/usr/local/bin/kild","dataDir":"/srv/ops/","port":9000,"version":"0.3.0","init":"runit","user":"ops","agent":true,"svcDir":"/var/service","envFiles":["/usr/local/lib/kild/ops.run","/etc/ops/ops.env"]}`)
	m, err := ReadMarker("kild")
	if err != nil || m.Init != Systemd || m.Port != 7680 {
		t.Errorf("a marker from before D194 is systemd: %+v %v", m, err)
	}
	m, err = ReadMarker("ops")
	if err != nil || m.Init != Runit || m.User != "ops" || !m.Agent || m.SvcDir != "/var/service" || len(m.EnvFiles) != 2 {
		t.Errorf("ops: %+v %v", m, err)
	}
	if _, err := ReadMarker("nope"); err == nil {
		t.Error("a missing marker is an error")
	}
	if m, ok := MarkerFor("/srv/ops"); !ok || m.Name != "ops" {
		t.Errorf("MarkerFor: %+v %v", m, ok)
	}
	if _, ok := MarkerFor("/elsewhere"); ok {
		t.Error("MarkerFor matched a data dir no install has")
	}
}

func TestParseEnv(t *testing.T) {
	got := ParseEnv([]byte(`#!/bin/sh
# a launcher
export KILD_PORT='7680'
export KILD_UPDATE_BASE_URL='https://mirror.example/kild'
HTTPS_PROXY="http://proxy:3128"
GITHUB_TOKEN=ghp_x=y
  NO_PROXY=localhost
[ -r /etc/kild/kild.env ] && . /etc/kild/kild.env
umask 0027
exec /usr/local/bin/kild server --data=/var/lib/kild
`))
	want := map[string]string{"KILD_PORT": "7680", "KILD_UPDATE_BASE_URL": "https://mirror.example/kild", "HTTPS_PROXY": "http://proxy:3128",
		"GITHUB_TOKEN": "ghp_x=y", "NO_PROXY": "localhost"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseEnv = %v\nwant %v", got, want)
	}
}

func TestAlive(t *testing.T) {
	if _, ok := Alive(filepath.Join(t.TempDir(), "none.pid")); ok {
		t.Error("no pid file: not alive")
	}
	p := filepath.Join(t.TempDir(), "x.pid")
	_ = os.WriteFile(p, []byte("not a pid\n"), 0o644)
	if _, ok := Alive(p); ok {
		t.Error("garbage pid file: not alive")
	}
	_ = os.WriteFile(p, []byte("1\n"), 0o644) // PID 1 is never called kild
	if pid, ok := Alive(p); ok || pid != 1 {
		t.Errorf("pid 1: %d %v", pid, ok)
	}
}
