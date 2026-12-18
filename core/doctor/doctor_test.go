package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lu2000luk/kild/core/component"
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

func TestPortPermissionDenied(t *testing.T) {
	p := fakeProbe(nil)
	p.Listen = func(string, string) (net.Listener, error) {
		return nil, fmt.Errorf("listen tcp :80: bind: %w", syscall.EACCES)
	}
	got := p.portChecks(Limits{Ports: []int{80}})
	if got[0].Status != Skip || !strings.Contains(got[0].Fix, "CAP_NET_BIND_SERVICE") || !strings.HasPrefix(got[0].Command, "sudo setcap") {
		t.Fatalf("%+v", got[0])
	}
}

func TestOfflinePublicIP(t *testing.T) {
	p := fakeProbe(nil)
	p.HTTPGet = func(context.Context, string) (string, error) { return "", errors.New("dial tcp: no route to host") }
	ip, c := p.publicIP(context.Background(), Limits{IPURLs: []string{"https://a", "https://b"}, Timeout: time.Second})
	if ip != "" || c.Status != Warn || !strings.Contains(c.Fix, "HTTPS_PROXY") || c.Command != "sudo systemctl edit kild" || strings.Count(c.Detail, "no route") != 2 {
		t.Fatalf("%q %+v", ip, c)
	}
}

func TestNonLinuxSkipsLinuxChecks(t *testing.T) {
	p := fakeProbe(nil)
	p.GOOS = "windows"
	c := byID(Report{Checks: p.hostChecks(p.Host(""), LimitsFrom(nil))})
	if c["host.os"].Status != Warn || c["host.memory"].Status != Skip {
		t.Fatalf("%+v", c)
	}
	if _, ok := c["host.cgroup"]; ok {
		t.Fatal("cgroup checked on windows")
	}
}

func TestComponentChecks(t *testing.T) {
	got := ComponentChecks([]component.Snapshot{
		{ID: "c1", Name: "Caddy", State: component.StateServing, Healthy: true, Enabled: true},
		{ID: "c2", Name: "BuildKit", State: component.StateDegraded, Reason: "crash loop", Enabled: true},
		{ID: "c3", Name: "Off", State: component.StateStopped},
	})
	if got[0].Status != OK || got[1].Status != Fail || got[1].Detail != "crash loop" || got[2].Status != Skip {
		t.Fatalf("%+v", got)
	}
}

func TestSelfTest(t *testing.T) {
	c, ok := SelfTest("agent:gvisor", "gvisor", `{"status":"warn","value":"gVisor does not boot with a network interface on this host","detail":"why","fix":"how","command":"sudo sh /state/bin/kild-gvisor-check","step":"network"}`)
	if !ok || c.ID != "component.agent:gvisor.selftest" || c.Group != GroupComponents || c.Title != "gvisor: boot check" || c.Status != Warn || c.Detail != "why" || c.Fix != "how" || c.Command != "sudo sh /state/bin/kild-gvisor-check" {
		t.Fatalf("%+v %v", c, ok)
	}
	if c, _ := SelfTest("i", "n", `{"status":"ok","value":"boots a sandbox"}`); c.Status != OK {
		t.Errorf("ok: %+v", c)
	}
	if c, _ := SelfTest("i", "n", `{"status":"fail"}`); c.Status != Warn { // never worse than a warning
		t.Errorf("fail: %+v", c)
	}
	for _, none := range []string{"", "not json"} {
		if _, ok := SelfTest("i", "n", none); ok {
			t.Errorf("%q gave a check", none)
		}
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

func TestNetChecks(t *testing.T) {
	p := fakeProbe(map[string]string{
		"proc/sys/net/ipv4/ip_forward":                "0",
		"proc/sys/net/ipv6/conf/all/forwarding":       "0",
		"proc/sys/net/bridge/bridge-nf-call-iptables": "1",
	})
	var calls []string
	p.Command = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if args[0] == "-S" {
			return "-P FORWARD DROP\n-A FORWARD -j DOCKER-USER\n", nil
		}
		return "", errors.New("exit status 1") // -C: rule missing
	}
	p.User = "kild"
	c := byID(Report{Checks: p.netChecks(Host{Docker: true})})
	if c["host.subid"].Status != Fail || !strings.HasSuffix(c["host.subid"].Command, "--add-subgids 100000-165535 kild") {
		t.Errorf("subid: %+v", c["host.subid"])
	}
	p.FS.(fstest.MapFS)["etc/subuid"] = &fstest.MapFile{Data: []byte("ada:100000:65536\nkild:165536:65536\n")}
	p.FS.(fstest.MapFS)["etc/subgid"] = &fstest.MapFile{Data: []byte("kild:165536:65536\n")}
	if got := byID(Report{Checks: p.netChecks(Host{})})["host.subid"]; got.Status != OK {
		t.Errorf("subid with ranges: %+v", got)
	}
	for id, want := range map[string]Status{"host.net.tools": Fail, "host.net.ip_forward": Warn, "host.net.br_netfilter": OK,
		"host.net.ipv6_forward": Skip, "host.net.docker_forward": Warn} {
		if c[id].Status != want {
			t.Errorf("%s = %s, want %s", id, c[id].Status, want)
		}
	}
	if !strings.Contains(c["host.net.tools"].Value, "iproute2") || strings.Contains(c["host.net.tools"].Value, "nftables") {
		t.Errorf("tools: %+v", c["host.net.tools"])
	}
	if !strings.Contains(c["host.net.ipv6_forward"].Command, `\n`) || !strings.Contains(c["host.net.ipv6_forward"].Command, "accept_ra=2") {
		t.Errorf("ipv6 fix: %+v", c["host.net.ipv6_forward"])
	}
	if got := c["host.net.tools"].Command; got != "sudo apt-get install -y iproute2" {
		t.Errorf("tools command installs only what is missing: %q", got)
	}
	if len(calls) != 2 {
		t.Errorf("calls: %v", calls)
	}
}

// proseInCommand: a Command must be only the command. Prose shows up as a
// leading "Word:" label ("Stop it: sudo …"), a closing full stop, or an
// explanation in parentheses.
var proseInCommand = regexp.MustCompile(`^[A-Z][a-z]+( [a-z]+)*:|\.$|\((or|then|persist|pick|replace|the|kild-)\b`)

// everyCheck runs every branch that can carry a command.
func everyCheck(t *testing.T) []Check {
	t.Helper()
	files := map[string]string{
		"proc/sys/kernel/osrelease":                   "5.15-microsoft-standard-WSL2",
		"proc/meminfo":                                "MemTotal:  400000 kB\n",
		"etc/ufw/ufw.conf":                            "ENABLED=yes\n",
		"proc/sys/net/ipv4/ip_forward":                "0",
		"proc/sys/net/ipv6/conf/all/forwarding":       "0",
		"proc/sys/net/bridge/bridge-nf-call-iptables": "0",
		"proc/net/tcp":                                "h\n 0: 00000000:0050 00000000:0000 0A 0:0 0:0 0 0 0 4242 1\n",
		"proc/812/comm":                               "nginx",
		"proc/812/fd/6":                               "socket:[4242]",
	}
	p := fakeProbe(files)
	p.User = "kild"
	p.Command = func(_ context.Context, _ string, args ...string) (string, error) {
		if args[0] == "-S" {
			return "-P FORWARD DROP\n", nil
		}
		return "", errors.New("exit status 1")
	}
	p.Lstat = func(string) (fs.FileMode, int, error) { return fs.ModeDir | 0o755, 1000, nil }
	l := LimitsFrom(nil)
	l.Ports = []int{80, 443}
	all := p.Run(context.Background(), Options{DataDir: "/var/lib/kild", Domain: "example.com", Limits: l, AgentStateDir: "/var/lib/kild-agent"}).Checks
	all = append(all, p.netChecks(Host{Docker: true})...)
	p.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	all = append(all, p.hostChecks(p.Host(""), l)...) // no firewall tools
	p.Listen = func(string, string) (net.Listener, error) { return nil, syscall.EACCES }
	all = append(all, p.portChecks(Limits{Ports: []int{80}})...)
	p.FS = fstest.MapFS{}
	p.Listen = func(string, string) (net.Listener, error) { return nil, syscall.EADDRINUSE }
	all = append(all, p.portChecks(Limits{Ports: []int{80}})...) // owner unknown
	p.HTTPGet = func(context.Context, string) (string, error) { return "", errors.New("offline") }
	_, c := p.publicIP(context.Background(), Limits{IPURLs: []string{"https://a"}, Timeout: time.Second})
	all = append(all, c)
	p.DiskUsage = func(string) (uint64, uint64, error) { return 100 << 30, 5 << 30, nil }
	return append(all, p.hostChecks(p.Host("/var/lib/kild"), l)...)
}

func TestCommandsAreOnlyCommands(t *testing.T) {
	n := 0
	for _, c := range everyCheck(t) {
		if c.Command == "" {
			continue
		}
		n++
		if proseInCommand.MatchString(c.Command) || strings.TrimSpace(c.Command) != c.Command {
			t.Errorf("%s: command carries prose: %q", c.ID, c.Command)
		}
		if c.Fix == "" {
			t.Errorf("%s: a command without the prose fix", c.ID)
		}
		if strings.Contains(c.Fix, c.Command) {
			t.Errorf("%s: fix repeats the command: %q", c.ID, c.Fix)
		}
	}
	if n < 12 {
		t.Fatalf("only %d checks had a command; the fixture lost coverage", n)
	}
	for _, bad := range []string{"Stop it: sudo systemctl stop nginx", "sudo ufw allow 80/tcp.", "sudo modprobe x (persist: y)"} {
		if !proseInCommand.MatchString(bad) {
			t.Errorf("prose detector missed %q", bad)
		}
	}
}

func TestAgentStateDir(t *testing.T) {
	const dir = "/var/lib/kild-agent"
	for _, tc := range []struct {
		name   string
		mode   fs.FileMode
		uid    int
		err    error
		status Status
		cmd    string
	}{
		{"missing", 0, 0, &fs.PathError{Op: "lstat", Path: dir, Err: fs.ErrNotExist}, Skip, ""},
		{"symlink", fs.ModeSymlink | 0o777, 0, nil, Fail, "sudo rm /var/lib/kild-agent && sudo systemctl restart kild-agent"},
		{"file", 0o600, 0, nil, Fail, "sudo rm /var/lib/kild-agent && sudo systemctl restart kild-agent"},
		{"not root", fs.ModeDir | 0o700, 999, nil, Fail, "sudo chown root:root /var/lib/kild-agent && sudo chmod 0700 /var/lib/kild-agent"},
		{"group bits", fs.ModeDir | 0o750, 0, nil, Fail, "sudo chown root:root /var/lib/kild-agent && sudo chmod 0700 /var/lib/kild-agent"},
		{"ok", fs.ModeDir | 0o700, 0, nil, OK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeProbe(nil)
			p.Lstat = func(path string) (fs.FileMode, int, error) {
				if path != dir {
					t.Fatalf("lstat %q", path)
				}
				return tc.mode, tc.uid, tc.err
			}
			got := byID(p.Run(context.Background(), Options{Groups: []string{GroupHost}, AgentStateDir: dir}))["host.agent_state"]
			if got.Status != tc.status || got.Command != tc.cmd || got.Group != GroupHost {
				t.Fatalf("%+v", got)
			}
		})
	}
	p := fakeProbe(nil)
	p.GOOS = "windows"
	p.Lstat = func(string) (fs.FileMode, int, error) { t.Fatal("lstat on windows"); return 0, 0, nil }
	if _, ok := byID(p.Run(context.Background(), Options{Groups: []string{GroupHost}, AgentStateDir: dir}))["host.agent_state"]; ok {
		t.Fatal("checked on windows")
	}
	if got := shellQuote("/srv/my agent's"); got != `'/srv/my agent'\''s'` {
		t.Fatalf("quote: %s", got)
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
