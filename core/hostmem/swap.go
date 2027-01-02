package hostmem

import (
	"cmp"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
)

// Swap is what a machine's swap is made of.
type Swap struct {
	Areas      []SwapArea `json:"areas" nullable:"false" doc:"What is in use now, the first used first. Empty: this machine has no swap."`
	Zswap      bool       `json:"zswap" doc:"The kernel compresses in memory first (zswap)."`
	Swappiness int        `json:"swappiness" doc:"How readily the kernel moves memory out (vm.swappiness)."`
	RootFS     string     `json:"rootFilesystem,omitempty" example:"ext4"`
	RootFree   uint64     `json:"-"`
	Container  string     `json:"container,omitempty" enum:"lxc,wsl" doc:"This machine gets its swap from the one around it."`
}

// SwapArea is a partition or a file with swap.
type SwapArea struct {
	Name      string `json:"name" example:"/swapfile"`
	Kind      string `json:"kind" enum:"partition,file,zram"`
	SizeBytes uint64 `json:"sizeBytes"`
	UsedBytes uint64 `json:"usedBytes"`
	Priority  int    `json:"priority" doc:"The kernel fills the area with the highest first."`
	Device    string `json:"device,omitempty" enum:"nvme,ssd,hdd,card,network,virtual,memory" doc:"What it is on. virtual: a virtual machine's disk, which does not say. Missing: not known."`
	Speed     string `json:"speed" enum:"fast,slow,memory" doc:"memory: compressed in memory (zram), so it makes room but takes some."`
	Encrypted bool   `json:"encrypted" doc:"What services hold in memory can be read from the disk when it is not."`
	ZFS       bool   `json:"zfs,omitempty" doc:"On a ZFS volume, where the kernel can lock up when memory is short."`
}

// How fast a kind of device is as swap. A virtual disk is taken for fast: most
// say that they rotate and do not (bugzilla.redhat.com 1857515), and where it is
// slow programs wait, which is seen (PSI).
var speeds = map[string]string{"nvme": "fast", "ssd": "fast", "virtual": "fast", "hdd": "slow", "card": "slow", "network": "slow", "memory": "memory"}

// NewArea is an area with its speed.
func NewArea(a SwapArea) SwapArea {
	a.Speed = cmp.Or(speeds[a.Device], "slow")
	return a
}

// Percent is how much of this swap counts as room (memory.swap.discount.*), by the size of
// its areas. One in memory takes as it gives, so it counts for nothing.
func (s Swap) Percent(fast, slow int) int {
	var all, worth uint64
	for _, a := range s.Areas {
		all += a.SizeBytes >> 20
		worth += a.SizeBytes >> 20 * uint64(max(0, map[string]int{"fast": fast, "slow": slow}[a.Speed])) //nolint:gosec // not negative
	}
	if all == 0 {
		return 0
	}
	return int(worth / all) //nolint:gosec // a percentage
}

// Slow says whether most of it is on a slow device.
func (s Swap) Slow() bool {
	var all, slow uint64
	for _, a := range s.Areas {
		if all += a.SizeBytes; a.Speed == "slow" {
			slow += a.SizeBytes
		}
	}
	return slow > all/2
}

// ReadSwap finds out what a machine's swap is made of. root is the machine's /.
func ReadSwap(root fs.FS) Swap { return machine{FS: root}.swap() }

// SwapDisks are the disks a machine's swap is on, as /proc/diskstats names them. Compressed memory is on
// none. nil: one of the others is on something that is no disk of this machine, or is not known.
func SwapDisks(root fs.FS) (out []string) {
	on := map[string]bool{}
	for _, a := range (machine{root, on}).swap().Areas {
		if a.Device != "memory" && (a.Device == "" || a.Device == "network" || a.ZFS) {
			return nil
		}
	}
	return slices.Sorted(maps.Keys(on))
}

func (m machine) swap() Swap {
	s := Swap{Zswap: strings.HasPrefix(m.read("sys/module/zswap/parameters/enabled"), "Y"), Container: m.container(), Areas: []SwapArea{}}
	s.Swappiness, _ = strconv.Atoi(m.read("proc/sys/vm/swappiness"))
	_, s.RootFS, _ = m.mount("/")
	for i, line := range strings.Split(m.read("proc/swaps"), "\n") {
		w := strings.Fields(line)
		if i == 0 || len(w) < 5 { // the names of the columns
			continue
		}
		a := SwapArea{Name: strings.TrimSuffix(unescape(w[0]), " (deleted)"), Kind: w[1]}
		size, _ := strconv.ParseUint(w[2], 10, 64)
		used, _ := strconv.ParseUint(w[3], 10, 64)
		a.SizeBytes, a.UsedBytes = size*1024, used*1024
		a.Priority, _ = strconv.Atoi(w[4])
		if a.Kind == "file" {
			m.file(&a)
		} else {
			m.device(m.named(a.Name), &a, 0)
			if a.Device == "memory" {
				a.Kind = "zram"
			}
		}
		s.Areas = append(s.Areas, NewArea(a))
	}
	slices.SortStableFunc(s.Areas, func(a, b SwapArea) int { return cmp.Compare(b.Priority, a.Priority) })
	return s
}

// On is what a file is on, whether it exists or not: the filesystem, and the kind of disk
// as SwapArea.Device names it. root is the machine's /.
func On(root fs.FS, file string) (filesystem, device string) {
	a := SwapArea{Name: file}
	return machine{FS: root}.file(&a), a.Device
}

// file finds out what a file with swap is on.
func (m machine) file(a *SwapArea) (filesystem string) {
	block, kind, source := m.mount(a.Name)
	switch {
	case strings.HasPrefix(kind, "nfs"), kind == "cifs", kind == "ceph":
		a.Device = "network"
	case kind == "zfs":
		a.ZFS = true
	default:
		m.device(cmp.Or(m.numbered(block), m.named(source)), a, 0)
	}
	return kind
}

type machine struct {
	fs.FS
	disks map[string]bool // those that device found, if it is to remember them
}

func (m machine) read(name string) string {
	b, _ := fs.ReadFile(m.FS, name) // one that is missing says nothing
	return strings.TrimSpace(string(b))
}

func (m machine) container() string {
	switch {
	case strings.Contains(strings.ToLower(m.read("proc/sys/kernel/osrelease")), "microsoft"):
		return "wsl"
	case strings.Contains(m.read("proc/1/environ"), "container=lxc"):
		return "lxc"
	}
	return ""
}

// unescape reads the \040 for a space of the files in /proc.
func unescape(s string) string {
	for _, c := range []string{"\\040", "\\011", "\\012", "\\134"} {
		n, _ := strconv.ParseUint(c[1:], 8, 8)
		s = strings.ReplaceAll(s, c, string(rune(n)))
	}
	return s
}

// mount is what a file is on: its device's numbers ("8:2"), its filesystem and where that comes from.
func (m machine) mount(file string) (block, kind, source string) {
	at := ""
	for _, line := range strings.Split(m.read("proc/self/mountinfo"), "\n") {
		w := strings.Fields(line)
		i := slices.Index(w, "-")
		if len(w) < 5 || i < 0 || len(w) < i+3 {
			continue
		}
		p := unescape(w[4])
		if in := p == "/" || file == p || strings.HasPrefix(file, p+"/"); in && len(p) >= len(at) { // the last one on a place is the one that is seen
			at, block, kind, source = p, w[2], w[i+1], unescape(w[i+2])
		}
	}
	return block, kind, source
}

const blocks = "sys/class/block/"

// numbered is the block device with these numbers, "" when there is none (btrfs has its own).
func (m machine) numbered(n string) string {
	found, _ := fs.Glob(m.FS, blocks+"*/dev")
	for _, f := range found {
		if m.read(f) == n {
			return path.Base(path.Dir(f))
		}
	}
	return ""
}

// named is the block device behind a path such as /dev/sda2 or /dev/mapper/swap.
func (m machine) named(dev string) string {
	name, ok := strings.CutPrefix(dev, "/dev/")
	if !ok {
		return ""
	}
	if mapped, ok := strings.CutPrefix(name, "mapper/"); ok {
		found, _ := fs.Glob(m.FS, blocks+"dm-*/dm/name")
		for _, f := range found {
			if m.read(f) == mapped {
				return path.Base(path.Dir(path.Dir(f)))
			}
		}
	}
	return path.Base(name)
}

// virtual are the makers whose disks do not say what they are on.
var virtual = []string{"QEMU", "VMware", "Msft", "VBOX", "Google", "HC", "DO"}

// device finds out what a block device is on, through what is layered on it.
func (m machine) device(name string, a *SwapArea, depth int) {
	if name == "" || depth > 8 {
		return
	}
	has := func(prefix ...string) bool {
		return slices.ContainsFunc(prefix, func(p string) bool { return strings.HasPrefix(name, p) })
	}
	switch {
	case has("zram"):
		a.Device = "memory"
		return
	case has("zd"):
		a.ZFS = true
		return
	case has("nbd", "rbd", "drbd"):
		a.Device = "network"
		return
	}
	a.Encrypted = a.Encrypted || strings.HasPrefix(m.read(blocks+name+"/dm/uuid"), "CRYPT-")
	if below, _ := fs.ReadDir(m.FS, blocks+name+"/slaves"); len(below) > 0 {
		for _, d := range below { // the slowest of them counts
			b := SwapArea{Encrypted: a.Encrypted}
			m.device(d.Name(), &b, depth+1)
			if a.Device == "" || NewArea(b).Speed == "slow" {
				a.Device = b.Device
			}
			a.Encrypted, a.ZFS = a.Encrypted || b.Encrypted, a.ZFS || b.ZFS
		}
		return
	}
	disk := name
	if in, _ := fs.Glob(m.FS, blocks+"*/"+name+"/partition"); len(in) > 0 {
		disk = strings.Split(in[0], "/")[3]
	}
	if m.disks != nil {
		m.disks[disk] = true
	}
	switch {
	case has("mmcblk"):
		a.Device = "card"
		return
	case has("nvme"):
		a.Device = "nvme"
		return
	}
	maker := m.read(blocks + disk + "/device/vendor")
	switch m.read(blocks + disk + "/queue/rotational") {
	case "0":
		a.Device = "ssd"
	case "1":
		a.Device = "hdd"
		if has("vd", "xvd") || slices.ContainsFunc(virtual, func(v string) bool { return strings.HasPrefix(maker, v) }) {
			a.Device = "virtual"
		}
	}
}

// ShareRules are the lines for what a service gets by itself (memory.swap.*).
type ShareRules struct {
	KeepPercent int    // stays with the system
	MinShare    uint64 // less is of no use to a small service
	SlowPercent int    // on a slow disk everybody gets this part of it
}

// Share is how much of its memory one replica may have in swap (D409): percent of its limit
// (or, without one, of the most it used), and no more than its part of the machine's memory is
// of the swap that is shared out, as Kubernetes counts it (LimitedSwap), but at least MinShare.
func (r ShareRules) Share(limit uint64, percent int, h HostMemory, s Swap) uint64 {
	out := share(h.SwapTotalBytes, 100-r.KeepPercent)
	if percent <= 0 || limit == 0 || out == 0 || h.TotalBytes == 0 {
		return 0
	}
	fair := uint64(float64(out) * min(1, float64(limit)/float64(h.TotalBytes)))
	n := min(share(limit, percent), max(fair, r.MinShare), out)
	if s.Slow() {
		n = share(n, r.SlowPercent)
	}
	return (n + 64<<10) >> 20 << 20 // whole MiB are easier to read, and what share cut off does not cost one
}

// SwapHint is what to do about a machine without swap.
type SwapHint struct {
	SizeBytes uint64 `json:"sizeBytes,omitempty"`
	Command   string `json:"command,omitempty" doc:"Makes a swap file of that size there and keeps it after a restart."`
	Text      string `json:"text" doc:"What to know about it."`
}

// LeastSwapFile is the smallest swap file worth making.
const LeastSwapFile = 256 << 20

// Suggest is how to add swap of about size to a machine that has none, or why not.
func (s Swap) Suggest(size, memory uint64) *SwapHint {
	switch s.Container {
	case "lxc":
		return &SwapHint{Text: "This machine is a container, so the host around it gives it swap: set it there."}
	case "wsl":
		return &SwapHint{Text: "WSL makes the swap itself: set swap=4GB under [wsl2] in .wslconfig on Windows, then run wsl --shutdown."}
	}
	size = min(size, max(memory, 512<<20), s.RootFree/4) >> 20 << 20
	switch s.RootFS {
	case "ext4", "xfs", "btrfs":
	case "zfs":
		return &SwapHint{Text: "Its disk is ZFS, where swap can lock the machine up. Use a partition of its own, or compressed memory (zram)."}
	default: // on tmpfs the file would take the memory it is for, and overlayfs refuses it
		return &SwapHint{Text: "Kild knows how to make a swap file on ext4, XFS and Btrfs, and its disk is " + cmp.Or(s.RootFS, "not known") + ". Use a partition of its own, or compressed memory (zram)."}
	}
	if size < LeastSwapFile {
		return &SwapHint{Text: "There is too little room on its disk for a swap file: only " + Size(s.RootFree) + " are free."}
	}
	mib := strconv.FormatUint(size>>20, 10)
	h := &SwapHint{SizeBytes: size, Text: "Services can move memory there that they rarely use. It helps in bad moments and is no replacement for memory."}
	switch s.RootFS {
	case "btrfs":
		h.Command = "sudo btrfs filesystem mkswapfile --size " + mib + "m /swapfile"
	default: // dd and not fallocate: some filesystems leave holes, which swapon refuses (swapon(8))
		h.Command = "sudo dd if=/dev/zero of=/swapfile bs=1M count=" + mib + " && sudo chmod 600 /swapfile && sudo mkswap /swapfile"
	}
	h.Command += fmt.Sprintf(" && sudo swapon /swapfile && echo '%s' | sudo tee -a /etc/fstab", "/swapfile none swap defaults 0 0")
	return h
}

// Disks are the whole disks a file is on, as /proc/diskstats names them, and their kind as
// SwapArea.Device names it. None when it is on something that is no disk of this machine.
func Disks(root fs.FS, file string) (disks []string, device string) {
	a := SwapArea{Name: file}
	m := machine{FS: root, disks: map[string]bool{}}
	m.file(&a)
	return slices.Sorted(maps.Keys(m.disks)), a.Device
}
