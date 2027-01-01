package hostmem

import (
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const gib = 1 << 30

// files is a machine's / with these files.
func files(of ...map[string]string) fstest.MapFS {
	out := fstest.MapFS{}
	for _, m := range of {
		for name, text := range m {
			out[name] = &fstest.MapFile{Data: []byte(text)}
		}
	}
	return out
}

func swaps(lines ...string) map[string]string {
	return map[string]string{"proc/swaps": "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n" + strings.Join(lines, "\n") + "\n"}
}

// disk is a block device as /sys/class/block shows it.
func disk(name, rotational, vendor string) map[string]string {
	at := "sys/class/block/" + name
	return map[string]string{at + "/queue/rotational": rotational + "\n", at + "/device/vendor": vendor + "\n"}
}

// TestSwapKinds: what each kind of swap is on, and how fast that is (edge case 2).
func TestSwapKinds(t *testing.T) {
	root := func(fs string) map[string]string {
		return map[string]string{"proc/self/mountinfo": "22 1 8:2 / / rw,relatime shared:1 - " + fs + " /dev/sda2 rw\n" +
			"40 22 0:35 / /mnt/n\\040as rw - nfs4 nas:/x rw\n41 22 0:36 / /tank rw - zfs tank rw\n42 22 0:37 / /pool rw - btrfs /dev/nvme0n1p1 rw\n"}
	}
	sda := map[string]string{"sys/class/block/sda/sda2/partition": "2\n", "sys/class/block/sda2/dev": "8:2\n"}
	for _, c := range []struct {
		name string
		fs   fstest.MapFS
		want SwapArea
	}{
		{"zram", files(swaps("/dev/zram0 partition 8388604 1024 100")), SwapArea{Name: "/dev/zram0", Kind: "zram", SizeBytes: 8388604 * 1024, UsedBytes: 1024 * 1024, Priority: 100, Device: "memory", Speed: "memory"}},
		{"a file on an SSD", files(swaps("/swapfile file 4194300 0 -2"), root("ext4"), sda, disk("sda", "0", "ATA")), SwapArea{Name: "/swapfile", Kind: "file", SizeBytes: 4194300 * 1024, Priority: -2, Device: "ssd", Speed: "fast"}},
		{"a file on a hard disk", files(swaps("/swapfile file 4 0 -2"), root("ext4"), sda, disk("sda", "1", "ATA")), SwapArea{Name: "/swapfile", Kind: "file", SizeBytes: 4096, Priority: -2, Device: "hdd", Speed: "slow"}},
		{"a virtual disk says that it rotates", files(swaps("/swapfile file 4 0 -2"), root("ext4"), sda, disk("sda", "1", "QEMU")), SwapArea{Name: "/swapfile", Kind: "file", SizeBytes: 4096, Priority: -2, Device: "virtual", Speed: "fast"}},
		{"virtio", files(swaps("/dev/vda3 partition 4 0 -2"), disk("vda", "1", ""), map[string]string{"sys/class/block/vda/vda3/partition": "3"}), SwapArea{Name: "/dev/vda3", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "virtual", Speed: "fast"}},
		{"NVMe", files(swaps("/dev/nvme0n1p3 partition 4 0 -2")), SwapArea{Name: "/dev/nvme0n1p3", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "nvme", Speed: "fast"}},
		{"an SD card", files(swaps("/dev/mmcblk0p2 partition 4 0 -2")), SwapArea{Name: "/dev/mmcblk0p2", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "card", Speed: "slow"}},
		{"a network disk", files(swaps("/dev/nbd0 partition 4 0 -2")), SwapArea{Name: "/dev/nbd0", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "network", Speed: "slow"}},
		{"a file on NFS, in a folder with a space", files(swaps("/mnt/n\\040as/swap file 4 0 -2"), root("ext4")), SwapArea{Name: "/mnt/n as/swap", Kind: "file", SizeBytes: 4096, Priority: -2, Device: "network", Speed: "slow"}},
		{"a ZFS volume", files(swaps("/dev/zd0 partition 4 0 -2")), SwapArea{Name: "/dev/zd0", Kind: "partition", SizeBytes: 4096, Priority: -2, Speed: "slow", ZFS: true}},
		{"a file on ZFS", files(swaps("/tank/swap file 4 0 -2"), root("ext4")), SwapArea{Name: "/tank/swap", Kind: "file", SizeBytes: 4096, Priority: -2, Speed: "slow", ZFS: true}},
		{"a file on btrfs, which has numbers of its own", files(swaps("/pool/swap file 4 0 -2"), root("ext4")), SwapArea{Name: "/pool/swap", Kind: "file", SizeBytes: 4096, Priority: -2, Device: "nvme", Speed: "fast"}},
		{"encrypted, on LVM, on an SSD", files(swaps("/dev/dm-1 partition 4 0 -2"), disk("sda", "0", "ATA"), sda, map[string]string{
			"sys/class/block/dm-1/dm/uuid": "CRYPT-PLAIN-swap\n", "sys/class/block/dm-1/slaves/dm-0/x": "", "sys/class/block/dm-0/dm/uuid": "LVM-abc", "sys/class/block/dm-0/slaves/sda2/x": "",
		}), SwapArea{Name: "/dev/dm-1", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "ssd", Speed: "fast", Encrypted: true}},
		{"a RAID of two kinds is as slow as the slower one", files(swaps("/dev/md0 partition 4 0 -2"), disk("sda", "0", "ATA"), disk("sdb", "1", "ATA"), map[string]string{
			"sys/class/block/md0/slaves/sda/x": "", "sys/class/block/md0/slaves/sdb/x": "",
		}), SwapArea{Name: "/dev/md0", Kind: "partition", SizeBytes: 4096, Priority: -2, Device: "hdd", Speed: "slow"}},
		{"nothing is known", files(swaps("/dev/sdq1 partition 4 0 -2")), SwapArea{Name: "/dev/sdq1", Kind: "partition", SizeBytes: 4096, Priority: -2, Speed: "slow"}},
	} {
		if s := ReadSwap(c.fs); len(s.Areas) != 1 || s.Areas[0] != c.want {
			t.Errorf("%s: %+v\nwant %+v", c.name, s.Areas, c.want)
		}
	}
}

// TestReadSwap: what else is read, and that the area the kernel fills first comes first.
func TestReadSwap(t *testing.T) {
	s := ReadSwap(files(swaps("/dev/nvme0n1p3 partition 4 0 -2", "/dev/zram0 partition 8 4 100"), map[string]string{
		"sys/module/zswap/parameters/enabled": "Y\n", "proc/sys/vm/swappiness": "60\n", "proc/sys/kernel/osrelease": "6.6.87.2-microsoft-standard-WSL2\n",
		"proc/self/mountinfo": "1 0 8:32 / / rw - ext4 /dev/sdc rw\n",
	}))
	if len(s.Areas) != 2 || s.Areas[0].Kind != "zram" || !s.Zswap || s.Swappiness != 60 || s.Container != "wsl" || s.RootFS != "ext4" {
		t.Errorf("%+v", s)
	}
	if s = ReadSwap(files()); s.Areas == nil || len(s.Areas) != 0 || s.Zswap || s.Container != "" {
		t.Errorf("no swap and no files at all: %+v", s)
	}
	if s = ReadSwap(files(map[string]string{"proc/1/environ": "TERM=x\x00container=lxc\x00"})); s.Container != "lxc" {
		t.Errorf("%+v", s)
	}
}

// TestSwapOfAContainer: in LXC /proc shows the host's swap. The group's own limit counts (edge case 24).
func TestSwapOfAContainer(t *testing.T) {
	for _, c := range []struct {
		most, used  string
		total, free uint64
	}{
		{"max\n", "5\n", 8 * gib, 6 * gib}, {"", "", 8 * gib, 6 * gib}, {"0\n", "0\n", 0, 0},
		{"1073741824\n", "536870912\n", gib, gib / 2}, {"1073741824\n", "2147483648\n", gib, 0}, {"17179869184\n", "0\n", 8 * gib, 6 * gib},
	} {
		h := HostMemory{SwapTotalBytes: 8 * gib, SwapFreeBytes: 6 * gib}
		if h.swapLimit(c.most, c.used); h.SwapTotalBytes != c.total || h.SwapFreeBytes != c.free {
			t.Errorf("%q of %q: %d of %d are free", c.used, c.most, h.SwapFreeBytes, h.SwapTotalBytes)
		}
	}
}

func area(device string, size uint64) SwapArea {
	return NewArea(SwapArea{Device: device, SizeBytes: size})
}

// TestShare: what a service gets by itself.
func TestShare(t *testing.T) {
	r := ShareRules{KeepPercent: 10, MinShare: 64 << 20, SlowPercent: 25}
	fast, slow := Swap{Areas: []SwapArea{area("nvme", 8*gib)}}, Swap{Areas: []SwapArea{area("hdd", 8*gib)}}
	h := HostMemory{TotalBytes: 16 * gib, SwapTotalBytes: 8 * gib}
	for _, c := range []struct {
		name    string
		limit   uint64
		percent int
		h       HostMemory
		s       Swap
		want    uint64 // MiB
	}{
		{"its part of the machine's memory is its part of the swap that is given out", 2 * gib, 50, h, fast, 921},
		{"never more than its priority says", 2 * gib, 10, h, fast, 204},
		{"critical", 2 * gib, 0, h, fast, 0},
		{"a slow disk", 2 * gib, 50, h, slow, 230},
		{"most of it is slow", 2 * gib, 50, h, Swap{Areas: []SwapArea{area("nvme", gib), area("hdd", 7*gib)}}, 230},
		{"small on a large machine: the least that is of use", 256 << 20, 50, HostMemory{TotalBytes: 512 * gib, SwapTotalBytes: 8 * gib}, fast, 64},
		{"smaller still: not more than its priority says", 64 << 20, 50, HostMemory{TotalBytes: 512 * gib, SwapTotalBytes: 8 * gib}, fast, 32},
		{"a limit over what the machine has", 64 * gib, 100, h, fast, 7372},
		{"the least is more than there is", 2 * gib, 50, HostMemory{TotalBytes: 16 * gib, SwapTotalBytes: 32 << 20}, fast, 28},
		{"no swap", 2 * gib, 50, HostMemory{TotalBytes: 16 * gib}, Swap{}, 0},
		{"nothing is known of the service", 0, 50, h, fast, 0},
	} {
		if n := r.Share(c.limit, c.percent, c.h, c.s) >> 20; n != c.want {
			t.Errorf("%s: %d MiB, want %d", c.name, n, c.want)
		}
	}
}

// TestSharesAddUp: services whose limits together are the machine's memory get no more
// than what is given out, however many there are (edge case 20). Beyond that they share more
// than there is, as they do with the memory itself.
func TestSharesAddUp(t *testing.T) {
	r := ShareRules{KeepPercent: 10, SlowPercent: 25}
	h, s := HostMemory{TotalBytes: 16 * gib, SwapTotalBytes: 8 * gib}, Swap{Areas: []SwapArea{area("nvme", 8*gib)}}
	for _, n := range []uint64{1, 3, 16, 200} {
		if sum := n * r.Share(h.TotalBytes/n, 100, h, s); sum > h.SwapTotalBytes/10*9 {
			t.Errorf("%d services get %s", n, Size(sum))
		}
	}
}

// TestSwapPercent: how much of the free swap counts as room.
func TestSwapPercent(t *testing.T) {
	for _, c := range []struct {
		areas []SwapArea
		want  int
	}{
		{nil, 0},
		{[]SwapArea{area("nvme", gib)}, 50},
		{[]SwapArea{area("card", gib)}, 10},
		{[]SwapArea{area("memory", 8*gib)}, 0},
		{[]SwapArea{area("ssd", gib), area("hdd", 3*gib)}, 20},
		{[]SwapArea{area("memory", gib), area("ssd", gib)}, 25},
	} {
		if n := (Swap{Areas: c.areas}).Percent(50, 10); n != c.want {
			t.Errorf("%+v: %d%%, want %d", c.areas, n, c.want)
		}
	}
}

// TestSwapIsRoom: with swap to move to, a little waiting on a machine with little memory is
// what moving looks like, and puts nobody to sleep. Nothing else changes: when everybody waits, when it
// runs out, or when the swap is left to the system, it is short as before.
func TestSwapIsRoom(t *testing.T) {
	r := Rules{LowPercent: 8, CriticalPercent: 2, CriticalBytes: 128 << 20, SomePercent: 10, FullPercent: 20, Hold: 30 * time.Second, HoldFast: 10 * time.Second, StallHold: time.Minute, Lookahead: 10 * time.Minute}
	at := time.Now()
	series := func(some, full float64, free uint64) (hs []HostMemory) {
		for i := range 40 {
			hs = append(hs, HostMemory{At: at.Add(time.Duration(i) * 2 * time.Second), TotalBytes: 16 * gib, AvailableBytes: 700 << 20, AnonBytes: 12 * gib, SwapTotalBytes: 8 * gib, SwapFreeBytes: free, PSI: true, PressureSome: some, PressureFull: full})
		}
		return hs
	}
	for _, c := range []struct {
		name       string
		some, full float64
		free       uint64
		percent    int
		system     bool
		want       State
	}{
		{"some wait, and there is swap to move to", 15, 0, 6 * gib, 50, false, Tight},
		{"the swap is slow, so little of it counts", 15, 0, 6 * gib, 5, false, Short},
		{"it counts for nothing (zram)", 15, 0, 6 * gib, 0, false, Short},
		{"the swap is nearly full", 15, 0, gib / 4, 50, false, Short},
		{"the system manages it", 15, 0, 6 * gib, 50, true, Short},
		{"everybody waits", 60, 40, 6 * gib, 50, false, Short},
	} {
		r.SwapPercent, r.NoSwap = c.percent, c.system
		if v := Decide(series(c.some, c.full, c.free), "", r); v.State != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, v.State, v.Reason, c.want)
		}
	}
	r.SwapPercent, r.NoSwap, r.FullPercent = 50, false, 0
	if v := Decide(series(80, 60, 6*gib), "", r); v.State != Short {
		t.Errorf("nobody watches whether all wait, so some waiting counts as before: %s (%s)", v.State, v.Reason)
	}
}

// TestSuggest: the command for a machine without swap, or why there is none.
func TestSuggest(t *testing.T) {
	for _, c := range []struct {
		name    string
		s       Swap
		memory  uint64
		size    uint64 // MiB
		command string
		text    string
	}{
		{"ext4", Swap{RootFS: "ext4", RootFree: 100 * gib}, 8 * gib, 4096, "sudo dd if=/dev/zero of=/swapfile bs=1M count=4096 && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap defaults 0 0' | sudo tee -a /etc/fstab", ""},
		{"btrfs", Swap{RootFS: "btrfs", RootFree: 100 * gib}, 2 * gib, 2048, "sudo btrfs filesystem mkswapfile --size 2048m /swapfile && sudo swapon /swapfile", ""},
		{"a small machine gets half a GiB", Swap{RootFS: "ext4", RootFree: 100 * gib}, 256 << 20, 512, "count=512 ", ""},
		{"never more than a quarter of what is free", Swap{RootFS: "xfs", RootFree: 4 * gib}, 8 * gib, 1024, "count=1024 ", ""},
		{"no room", Swap{RootFS: "ext4", RootFree: gib / 2}, 8 * gib, 0, "", "only 512 MiB are free"},
		{"ZFS", Swap{RootFS: "zfs", RootFree: 100 * gib}, 8 * gib, 0, "", "can lock the machine up"},
		{"a disk in memory", Swap{RootFS: "tmpfs", RootFree: 100 * gib}, 8 * gib, 0, "", "its disk is tmpfs"},
		{"no answer", Swap{RootFree: 100 * gib}, 8 * gib, 0, "", "its disk is not known"},
		{"LXC", Swap{RootFS: "ext4", RootFree: 100 * gib, Container: "lxc"}, 8 * gib, 0, "", "set it there"},
		{"WSL", Swap{RootFS: "ext4", RootFree: 100 * gib, Container: "wsl"}, 8 * gib, 0, "", ".wslconfig"},
	} {
		h := c.s.Suggest(4*gib, c.memory)
		if h.SizeBytes>>20 != c.size || !strings.Contains(h.Command, c.command) || (h.Command == "") != (c.command == "") || !strings.Contains(h.Text, c.text) {
			t.Errorf("%s: %+v", c.name, h)
		}
	}
}
