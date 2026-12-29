package kvm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"golang.org/x/crypto/ssh"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
)

// What Kild says to Incus about a machine. Whoever writes an instance's
// configuration can have QEMU do anything on this server as root (raw.qemu, a
// disk device with a path of the host), so config and devices below are the
// only functions of this package that make it. Their keys are the constants
// here; what a person gave is only ever a value.

const (
	keyWorkload  = "user.kild.workload" // the workload id: an instance without it is not a machine of Kild
	keyImage     = "user.kild.image"
	keyLabel     = "user.kild.label."
	keyNetwork   = "user.kild.network"
	keyStatic    = "user.kild.static"    // its address was written into it
	keyReady     = "user.kild.ready"     // it was made to its end; without it nothing on the disk is the user's yet
	keyStop      = "user.kild.stop"      // why it is off: stopAsked or stopGuest
	keyRetired   = "user.kild.retired"   // when its resource was gone, in Unix milliseconds
	keyRestoring = "user.kild.restoring" // the snapshot that is being put back: until that has worked, its disk may be half of each
	keyClean     = "user.kild.clean"     // the names of its clean snapshots
	keyApplied   = "user.kild.applied"   // what Kild set, to see what somebody else changed since
	keyTemporary = "user.kild.temporary" // a copy for a backup, or an archive that is still being read

	keyUserData   = "cloud-init.user-data"
	keyVendorData = "cloud-init.vendor-data"
	keyNetConfig  = "cloud-init.network-config"

	stopAsked  = "asked"
	stopForced = "forced" // asked too, but its disk is as after a power cut
	stopGuest  = "guest"
)

// Everything here can be read inside the machine through Incus' guest API, so
// no secret may ever be in a user.kild key.

var (
	aliasPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*){1,3}$`)
	labelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	workloadPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	hostPattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	snapPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{1,62}$`)
)

// handleOf is the instance's name: the same for a workload on every try.
func handleOf(workload string) string { return "kild-" + sum(workload)[:16] }

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// tapPrefix begins the name of every machine's network device on this server.
// Not "kild-": net/bridge removes devices of that name which it does not know.
const tapPrefix = "kildvm-"

func tapOf(handle string) string { return tapPrefix + sum(handle)[:8] } // 15 characters, the most Linux takes

// macOf stays the same as long as the machine exists: its system ties its
// network settings to it. The network's own interface has a MAC that goes with
// its address, which can be another after the server started again, so it takes
// this one (net_linux.go).
func macOf(handle string) string {
	h := sum(handle)
	return "02:" + h[0:2] + ":" + h[2:4] + ":" + h[4:6] + ":" + h[6:8] + ":" + h[8:10]
}

// netJoin is NetworkJoin as it is kept with the machine.
type netJoin struct {
	Netns    string   `json:"netns"`
	DNS      []string `json:"dns,omitempty"`
	Hostname string   `json:"hostname,omitempty"`
}

// machine is all that Kild decides about an instance.
type machine struct {
	Handle   string
	Workload string
	Image    string
	Labels   map[string]string
	CPUs     uint64
	Memory   uint64 // bytes
	Disk     uint64 // bytes; 0: its size cannot be read
	Pool     string
	MTU      int
	Net      *netJoin
	Static   bool
	Ready    bool
	Stop     string
	Retired  int64
	Clean    []string
	// Restoring is the snapshot that was being put back and is not, or "".
	Restoring string
	Applied   string // see settings; "" on a machine that is only being put together

	Pristine bool // never started: what cloud-init reads becomes what is said here, and nothing where that is empty

	NoSecureBoot bool // the image's own requirements
	AgentDrive   bool

	// Read by cloud-init on the first start, and only in the request that makes
	// the machine: setting them later would have cloud-init run again.
	UserData, VendorData, NetConfig string
}

func (m *machine) config() map[string]string {
	c := map[string]string{
		"limits.cpu":     strconv.FormatUint(m.CPUs, 10),
		"limits.memory":  strconv.FormatUint(m.Memory, 10),
		"boot.autostart": "false", // Kild starts it, once its network is there
		keyWorkload:      m.Workload,
		keyImage:         m.Image,
	}
	for k, v := range m.Labels {
		c[keyLabel+k] = v
	}
	set := func(key, v string, on bool) {
		if on {
			c[key] = v
		}
	}
	if m.Net != nil {
		b, _ := json.Marshal(m.Net)
		c[keyNetwork] = string(b)
	}
	set(keyStatic, "true", m.Static)
	set(keyReady, "true", m.Ready)
	set(keyStop, m.Stop, m.Stop != "")
	set(keyRetired, strconv.FormatInt(m.Retired, 10), m.Retired > 0)
	set(keyRestoring, m.Restoring, m.Restoring != "")
	set(keyClean, strings.Join(m.Clean, ","), len(m.Clean) > 0)
	set(keyApplied, m.Applied, m.Applied != "")
	set("security.secureboot", "false", m.NoSecureBoot)
	set(keyUserData, m.UserData, m.UserData != "")
	set(keyVendorData, m.VendorData, m.VendorData != "")
	set(keyNetConfig, m.NetConfig, m.NetConfig != "")
	return c
}

func (m *machine) devices() map[string]map[string]string {
	root := map[string]string{"type": "disk", "path": "/", "pool": m.Pool}
	if m.Disk > 0 {
		root["size"] = strconv.FormatUint(m.Disk, 10)
	}
	nic := map[string]string{"type": "nic", "nictype": "p2p", "name": "eth0", "host_name": tapOf(m.Handle), "hwaddr": macOf(m.Handle)}
	if m.MTU > 0 {
		nic["mtu"] = strconv.Itoa(m.MTU)
	}
	d := map[string]map[string]string{"root": root, "eth0": nic}
	if m.AgentDrive {
		d["agent"] = map[string]string{"type": "disk", "source": "agent:config"}
	}
	return d
}

// settings are the parts of an instance that decide how it runs, by one name
// each. Incus' own notes, Kild's and what cloud-init reads are not.
func settings(config map[string]string, devices map[string]map[string]string) map[string]string {
	s := map[string]string{}
	for k, v := range config {
		if v != "" && !strings.HasPrefix(k, "user.") && !strings.HasPrefix(k, "volatile.") && !strings.HasPrefix(k, "image.") && !strings.HasPrefix(k, "cloud-init.") {
			s[k] = v
		}
	}
	for name, d := range devices {
		if d["type"] == "none" { // nothing: see temporaryCopy
			continue
		}
		for k, v := range d {
			s[name+" "+k] = v
		}
	}
	return s
}

// applied notes m's settings as those that Kild set.
func (m *machine) applied() *machine {
	b, _ := json.Marshal(settings(m.config(), m.devices()))
	m.Applied = string(b)
	return m
}

// drift says what somebody changed in Incus since Kild set the machine, also
// what was taken out. "": nothing.
func (m *machine) drift(in *instance) string {
	var set map[string]string
	if m.Applied == "" || json.Unmarshal([]byte(m.Applied), &set) != nil {
		return ""
	}
	var all []string
	now := settings(in.Config, in.Devices)
	for _, k := range slices.Sorted(maps.Keys(set)) {
		if v, ok := now[k]; !ok {
			all = append(all, fmt.Sprintf("%s was taken out (it was %s)", k, plainly(k, set[k])))
		} else if v != set[k] {
			all = append(all, fmt.Sprintf("%s is %s and was %s", k, plainly(k, v), plainly(k, set[k])))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(now)) {
		if _, ok := set[k]; !ok {
			all = append(all, fmt.Sprintf("%s was added (%s)", k, plainly(k, now[k])))
		}
	}
	if len(all) == 0 {
		return ""
	}
	return "Changed in Incus, outside Kild: " + strings.Join(all, "; ") + ". Deploying again puts back what its settings here say, and leaves what was added."
}

// plainly is a setting's value for a person: Kild writes sizes in bytes.
func plainly(k, v string) string {
	if n, err := strconv.ParseUint(v, 10, 64); err == nil && (k == "limits.memory" || strings.HasSuffix(k, " size")) {
		return humanize.IBytes(n)
	}
	return vmnet.Printable(v, 80)
}

// temporaryCopy is what the copy that a backup is read from has: nothing by
// which it could be taken for the machine, or connect to anything, nothing of
// what cloud-init was given, which may be secret, and nothing that somebody
// added in Incus, which allowed would refuse when the backup is put back. Incus
// gives a copy everything that the request does not name, so all of it is named.
func temporaryCopy(name string, of *machine, in *instance) (map[string]string, map[string]map[string]string) {
	c := map[string]string{}
	for k := range in.Config {
		if strings.HasPrefix(k, "user.kild.") || strings.HasPrefix(k, "cloud-init.") || !allowedKey(k) {
			c[k] = ""
		}
	}
	c[keyTemporary], c[keyImage], c["boot.autostart"] = "true", of.Image, "false"
	m := machine{Handle: name, Pool: of.Pool, Disk: of.Disk, MTU: of.MTU, AgentDrive: of.AgentDrive}
	d := m.devices()
	for name := range in.Devices {
		if d[name] == nil {
			d[name] = map[string]string{"type": "none"}
		}
	}
	return c, d
}

// importHeader is the configuration an archive gets while it is read: Incus
// splits this header at spaces, so it is a fixed text and nothing else.
const importHeader = keyTemporary + "=true"

// instancePatch is the body of PATCH /1.0/instances/<name>: what it does not name stays.
type instancePatch struct {
	Config  map[string]string            `json:"config,omitempty"`
	Devices map[string]map[string]string `json:"devices,omitempty"`
}

// change is what makes the instance in into m; nil: it is that already.
func (m *machine) change(in *instance) *instancePatch {
	p := instancePatch{Config: map[string]string{}, Devices: map[string]map[string]string{}}
	want := m.config()
	for k, v := range want {
		if in.Config[k] != v {
			p.Config[k] = v
		}
	}
	for k, v := range in.Config {
		if _, ok := want[k]; !ok && v != "" && strings.HasPrefix(k, "user.kild.") {
			p.Config[k] = "" // Incus drops a key without a value
		}
	}
	if m.Pristine {
		for _, k := range []string{keyUserData, keyVendorData, keyNetConfig} {
			if in.Config[k] != "" && want[k] == "" {
				p.Config[k] = ""
			}
		}
	}
	for name, d := range m.devices() {
		if !maps.Equal(d, in.Devices[name]) {
			p.Devices[name] = d
		}
	}
	if len(p.Config)+len(p.Devices) == 0 {
		return nil
	}
	return &p
}

// marks is change without the settings: only Kild's own notes.
func (m *machine) marks(in *instance) *instancePatch {
	p := m.change(in)
	if p == nil {
		return nil
	}
	p.Devices = nil
	maps.DeleteFunc(p.Config, func(k, _ string) bool { return !strings.HasPrefix(k, "user.kild.") })
	if len(p.Config) == 0 {
		return nil
	}
	return p
}

// instance is an instance as Incus shows it.
type instance struct {
	Name       string                       `json:"name"`
	Type       string                       `json:"type"`
	StatusCode int                          `json:"status_code"`
	Config     map[string]string            `json:"config"`
	Devices    map[string]map[string]string `json:"devices"`
	Profiles   []string                     `json:"profiles"`
	CreatedAt  time.Time                    `json:"created_at"`
	LastUsedAt time.Time                    `json:"last_used_at"`
	State      *instanceState               `json:"state"`
	Snapshots  []instanceSnapshot           `json:"snapshots"`

	unread string // why Incus could not say everything about it: State and Snapshots are missing
}

type instanceState struct {
	StatusCode int   `json:"status_code"`
	Pid        int64 `json:"pid"`
	Processes  int64 `json:"processes"` // -1: no guest agent answers
	Memory     struct {
		Usage int64 `json:"usage"`
	} `json:"memory"`
	Disk map[string]struct {
		Usage int64 `json:"usage"`
		Total int64 `json:"total"`
	} `json:"disk"`
	StartedAt time.Time `json:"started_at"`
}

type instanceSnapshot struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Size      int64     `json:"size"`
}

// Incus' status codes of an instance.
const (
	statusStopped  = 102
	statusRunning  = 103
	statusStarting = 106
	statusStopping = 107
	statusFrozen   = 110
	statusError    = 112
	statusReady    = 113
)

func (in *instance) on() bool {
	switch in.StatusCode {
	case statusRunning, statusReady, statusFrozen, statusStarting, statusStopping:
		return true
	}
	return false
}

// off: nothing of it runs. Not the same as !on(): with statusError its QEMU does
// not answer Incus and may still write to the disk, and Incus itself would
// delete or restore it all the same.
func (in *instance) off() bool { return in.StatusCode == statusStopped }

// neverRan: it was never started, so nothing on its disk is anybody's work.
func (in *instance) neverRan() bool {
	return in.StatusCode == statusStopped && in.LastUsedAt.Unix() <= 0 && in.Config["volatile.last_state.power"] == "" && len(in.Snapshots) == 0
}

// temporary: a copy for a backup or a half-read archive. Never a machine in use.
func (in *instance) temporary() bool {
	return in.Config[keyTemporary] == "true" && in.Config[keyWorkload] == "" && strings.HasPrefix(in.Name, "kild-") && in.Type == typeVM
}

const (
	typeVM     = "virtual-machine"
	tempPrefix = "kild-tmp-"
)

// read is the machine that in is; false for an instance that Kild did not make.
func read(in *instance) (*machine, bool) {
	w := in.Config[keyWorkload]
	if in.Type != typeVM || w == "" || in.Name != handleOf(w) {
		return nil, false
	}
	m := &machine{Handle: in.Name, Workload: w, Image: in.Config[keyImage], Labels: map[string]string{}, Static: in.Config[keyStatic] == "true",
		Ready: in.Config[keyReady] == "true", Stop: in.Config[keyStop], Restoring: in.Config[keyRestoring], Applied: in.Config[keyApplied], NoSecureBoot: in.Config["security.secureboot"] == "false"}
	for k, v := range in.Config {
		if l, ok := strings.CutPrefix(k, keyLabel); ok {
			m.Labels[l] = v
		}
	}
	m.CPUs, _ = strconv.ParseUint(in.Config["limits.cpu"], 10, 64)
	m.Memory, _ = parseSize(in.Config["limits.memory"])
	m.Retired, _ = strconv.ParseInt(in.Config[keyRetired], 10, 64)
	if s := in.Config[keyNetwork]; s != "" {
		var n netJoin
		if json.Unmarshal([]byte(s), &n) == nil {
			m.Net = &n
		}
	}
	if s := in.Config[keyClean]; s != "" {
		m.Clean = strings.Split(s, ",")
	}
	root := in.Devices["root"]
	m.Pool = root["pool"]
	m.Disk, _ = parseSize(root["size"])
	m.MTU, _ = strconv.Atoi(in.Devices["eth0"]["mtu"])
	_, m.AgentDrive = in.Devices["agent"]
	return m, true
}

func (m *machine) clone() *machine {
	c := *m
	c.Labels, c.Clean = maps.Clone(m.Labels), slices.Clone(m.Clean)
	return &c
}

// parseSize reads a size as Incus writes it, also one that an admin set by hand ("30GiB").
func parseSize(s string) (uint64, error) {
	i := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' })
	if i < 0 {
		i = len(s)
	}
	n, err := strconv.ParseUint(s[:i], 10, 64)
	unit, ok := map[string]uint64{"": 1, "B": 1, "kB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}[strings.TrimSpace(s[i:])]
	if err != nil || !ok || n > 1<<62/unit {
		return 0, fmt.Errorf("%q is not a size", s)
	}
	return n * unit, nil
}

// allowed lists what an instance that came from an archive may have. The
// archive is one that Kild wrote, and is still looked at as if it was not.
func allowed(in *instance) error {
	if in.Type != typeVM {
		return fmt.Errorf("it holds a %s and not a virtual machine", in.Type)
	}
	for _, k := range slices.Sorted(maps.Keys(in.Config)) {
		if in.Config[k] != "" && !allowedKey(k) {
			return fmt.Errorf("it sets %s", k)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(in.Devices)) {
		d := in.Devices[name]
		if len(d) == 1 && d["type"] == "none" {
			continue
		}
		keys := map[string][]string{"root": {"type", "path", "pool", "size"}, "eth0": {"type", "nictype", "name", "host_name", "hwaddr", "mtu"}, "agent": {"type", "source"}}[name]
		for k := range d {
			if !slices.Contains(keys, k) {
				return fmt.Errorf("it has the device %s with %s", name, k)
			}
		}
		if name == "root" && (d["type"] != "disk" || d["path"] != "/") || name == "eth0" && (d["type"] != "nic" || d["nictype"] != "p2p") || name == "agent" && (d["type"] != "disk" || d["source"] != "agent:config") {
			return fmt.Errorf("it has another device in place of %s", name)
		}
	}
	if len(in.Profiles) > 0 && !slices.Equal(in.Profiles, []string{"default"}) {
		return fmt.Errorf("it uses the profiles %s", strings.Join(in.Profiles, ", "))
	}
	return nil
}

func allowedKey(k string) bool {
	switch k {
	case "limits.cpu", "limits.memory", "boot.autostart", "security.secureboot", keyUserData, keyVendorData, keyNetConfig:
		return true
	}
	return strings.HasPrefix(k, "user.kild.") || strings.HasPrefix(k, "volatile.") || strings.HasPrefix(k, "image.") // the last two are Incus' own notes
}

// vendorData is Kild's own part of what cloud-init reads: the keys and the
// name. As JSON, which is YAML too, so nothing in them can become a directive.
//
// shortcut: a user document with an ssh_authorized_keys of its own replaces
// this list (cloud-init's merge order), when somebody asks for both.
func vendorData(keys []string, hostname string) string {
	doc := map[string]any{}
	if len(keys) > 0 {
		doc["ssh_authorized_keys"] = keys
	}
	if hostname != "" {
		doc["hostname"] = hostname
	}
	if len(doc) == 0 {
		return ""
	}
	b, _ := json.Marshal(doc)
	return "#cloud-config\n" + string(b) + "\n"
}

// networkConfig writes the address into the system, in cloud-init's first
// format, which it can turn into the settings of every system.
func networkConfig(mac string, l *link, dns []string) string {
	a := l.address()
	subnet := map[string]any{"type": "static", "address": a.String()}
	if l.Gateway.IsValid() {
		subnet["gateway"] = l.Gateway.String()
	}
	if len(dns) > 0 {
		subnet["dns_nameservers"] = dns
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "config": []any{
		map[string]any{"type": "physical", "name": "eth0", "mac_address": mac, "mtu": l.MTU, "subnets": []any{subnet}}}})
	return string(b) + "\n"
}

// sshKey checks one authorized_keys line.
func sshKey(line string) error {
	if strings.ContainsAny(line, "\r\n") {
		return fmt.Errorf("a key is one line")
	}
	_, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)) //nolint:dogsled // only whether it is one
	return err
}

// joinOf is the network of a spec, checked. nil: it has none.
func joinOf(n *containerv1.NetworkJoin) (*netJoin, error) {
	if n.GetNetnsPath() == "" {
		return nil, nil
	}
	j := &netJoin{Netns: n.NetnsPath}
	for _, d := range n.DnsServers {
		a, err := netip.ParseAddr(d)
		if err != nil {
			return nil, fmt.Errorf("%q is not the address of a DNS server", d)
		}
		j.DNS = append(j.DNS, a.String())
	}
	if h := strings.ToLower(n.Hostname); hostPattern.MatchString(h) {
		j.Hostname = h
	}
	return j, nil
}
