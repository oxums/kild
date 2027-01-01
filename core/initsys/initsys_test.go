package initsys

import (
	"io/fs"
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
