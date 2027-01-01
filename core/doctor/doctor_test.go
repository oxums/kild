package doctor

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lu2000luk/kild/core/secrets"
)

func fakeProbe(files map[string]string) *Probe {
	fsys := fstest.MapFS{}
	for k, v := range files {
		fsys[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return &Probe{FS: fsys, GOOS: "linux", GOARCH: "amd64", NumCPU: 4,
		DiskUsage: func(string) (uint64, uint64, error) { return 100 << 30, 500 << 20, nil },
		Listen:    func(string, string) (net.Listener, error) { return nil, syscall.EADDRINUSE },
		LookPath: func(f string) (string, error) {
			if f == "nft" || f == "ufw" {
				return "/usr/sbin/" + f, nil
			}
			return "", errors.New("not found")
		},
		HTTPGet: func(context.Context, string) (string, error) { return "203.0.113.7", nil },
		LookupHost: func(_ context.Context, h string) ([]string, error) {
			if h == "example.com" {
				return []string{"198.51.100.1"}, nil
			}
			return nil, errors.New("no such host")
		},
	}
}

func byID(r Report) map[string]Check {
	m := map[string]Check{}
	for _, c := range r.Checks {
		m[c.ID] = c
	}
	return m
}

func TestRunReportsEachProblemWithAFix(t *testing.T) {
	p := fakeProbe(map[string]string{
		"etc/os-release":            `PRETTY_NAME="Ubuntu 24.04.3 LTS"`,
		"proc/sys/kernel/osrelease": "5.15.167.4-microsoft-standard-WSL2",
		"proc/meminfo":              "MemTotal:  400000 kB\nMemAvailable: 100000 kB\n",
		"proc/cpuinfo":              "model name\t: Test CPU\n",
		"etc/ufw/ufw.conf":          "ENABLED=yes\n",
		// nginx (pid 812) listens on :80 (0x0050), inode 4242.
		"proc/net/tcp":                     "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n   0: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 4242 1\n",
		"proc/812/comm":                    "nginx",
		"proc/812/fd/6":                    "socket:[4242]",
		"sys/fs/cgroup/cgroup.controllers": "cpu memory",
	})
	l := LimitsFrom(nil)
	r := p.Run(context.Background(), Options{DataDir: "/var/lib/kild", Domain: "example.com", Limits: l})
	c := byID(r)

	if r.Host.Distro != "Ubuntu 24.04.3 LTS" || r.Host.Container != "wsl" || r.Host.CPUModel != "Test CPU" || !r.Host.CgroupV2 {
		t.Fatalf("host facts: %+v", r.Host)
	}
	if r.Worst() != Fail {
		t.Fatalf("worst = %s", r.Worst())
	}
	for id, want := range map[string]Status{
		"host.memory": Fail, "host.disk": Fail, "host.cgroup": OK, "host.kvm": Warn, "host.systemd": Warn,
		"host.firewall": Warn, "network.port.80": Warn, "network.public_ip": OK, "network.dns": Fail, "network.dns.wildcard": Warn,
	} {
		if c[id].Status != want {
			t.Errorf("%s = %s, want %s (%+v)", id, c[id].Status, want, c[id])
		}
	}
	for _, ch := range r.Checks {
		if (ch.Status == Fail || ch.Status == Warn) && ch.Fix == "" {
			t.Errorf("%s is %s without a fix", ch.ID, ch.Status)
		}
	}
	if !strings.Contains(c["network.port.80"].Value, "nginx (pid 812)") || c["network.port.80"].Command != "sudo systemctl disable --now nginx" {
		t.Errorf("port owner not named: %+v", c["network.port.80"])
	}
	if !strings.Contains(c["host.systemd"].Fix, "wsl --shutdown") || !strings.Contains(c["host.systemd"].Command, "/etc/wsl.conf") {
		t.Errorf("WSL systemd fix: %+v", c["host.systemd"])
	}
	if !strings.Contains(c["network.dns"].Fix, "203.0.113.7") {
		t.Errorf("DNS fix should name the public IP: %q", c["network.dns"].Fix)
	}
}

func TestPortHeldByIngressIsFine(t *testing.T) {
	p := fakeProbe(map[string]string{
		"proc/net/tcp6": "header\n 0: 00000000000000000000000000000000:01BB 00000000000000000000000000000000:0000 0A 0:0 0:0 0 0 0 99 1\n",
		"proc/7/comm":   "caddy",
		"proc/7/fd/3":   "socket:[99]",
	})
	got := p.portChecks(Limits{Ports: []int{443}, IngressProcs: []string{"kild", "caddy"}})
	if got[0].Status != OK {
		t.Fatalf("%+v", got[0])
	}
}

func TestRedact(t *testing.T) {
	code := secrets.RecoveryCode(make([]byte, 32))
	in := strings.Join([]string{
		"token kild_pat_AbCdEf123456_x9",
		"Authorization: Bearer abcdefghijkl.mnop",
		"db: postgres://kild:hunter2@db:5432/kild",
		"link http://x/setup?token=kild_setup_zzzzzzzzzz&a=1",
		"recovery " + code,
		`{"password": "pw1", "apiKey":"k-123", "name":"ok"}`,
		"SMTP_PASSWORD=pw2 OTHER=fine",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY-----",
	}, "\n")
	out := Redact(in)
	for _, leak := range []string{"AbCdEf123456", "abcdefghijkl", "hunter2", "zzzzzzzzzz", code, "pw1", "k-123", "pw2", "MIIabc"} {
		if strings.Contains(out, leak) {
			t.Errorf("leaked %q in:\n%s", leak, out)
		}
	}
	for _, keep := range []string{`"name":"ok"`, "OTHER=fine", "kild_pat_", "db:5432/kild"} {
		if !strings.Contains(out, keep) {
			t.Errorf("lost %q in:\n%s", keep, out)
		}
	}
}

func TestBundleIsRedacted(t *testing.T) {
	r := Report{At: time.Unix(0, 0), Checks: []Check{{ID: "host.disk", Status: Warn, Value: "1 GB", Detail: "low", Fix: "free space", Command: "sudo journalctl --vacuum-size=200M"}}}
	b := string(Bundle("v1", r, Section{Title: "settings", Body: "smtp.password = s3cret"}))
	if strings.Contains(b, "s3cret") || !strings.Contains(b, "fix: free space") || !strings.Contains(b, "run: sudo journalctl --vacuum-size=200M") || !strings.Contains(b, "== settings ==") {
		t.Fatal(b)
	}
}

// TestWSLNetworkingAndPoolFirewall: NAT mode warns that UDP doesn't reach
// Windows (with the fix), mirrored is fine, and the ufw hint opens the port pool too.
func TestWSLNetworkingAndPoolFirewall(t *testing.T) {
	p := fakeProbe(map[string]string{"etc/ufw/ufw.conf": "ENABLED=yes\n"})
	mode := "nat\n"
	p.Command = func(_ context.Context, name string, _ ...string) (string, error) {
		if name == "hostname" {
			return "172.28.1.5 fd00::5\n", nil
		}
		return mode, nil
	}
	c := p.wslNet()[0]
	if c.Status != Warn || !strings.Contains(c.Detail, "172.28.1.5") || !strings.Contains(c.Fix, "networkingMode=mirrored") {
		t.Errorf("NAT: %+v", c)
	}
	mode = "mirrored"
	if c := p.wslNet()[0]; c.Status != OK {
		t.Errorf("mirrored: %+v", c)
	}
	p.Command = nil
	if c := p.wslNet()[0]; c.Status != Skip {
		t.Errorf("no wslinfo: %+v", c)
	}
	l := LimitsFrom(nil)
	l.ProxyLo, l.ProxyHi = 20000, 32767
	found := false
	for _, c := range p.hostChecks(Host{OS: "linux", Arch: "amd64", Firewall: []string{"ufw"}}, l) {
		if c.ID == "host.firewall" {
			found = true
			if !strings.Contains(c.Command, "sudo ufw allow 20000:32767/udp") {
				t.Errorf("ufw hint misses the port pool: %q", c.Command)
			}
		}
	}
	if !found {
		t.Error("no ufw check")
	}
}
