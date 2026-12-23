# MicroVMs: security

Decision D357 ([01-decisions.md](01-decisions.md)), built 2026-12-22. How `c/microvm` works is in [05-runtime-backends.md](05-runtime-backends.md#cmicrovm-p4). This page is the threat model: what a VM protects, how it can be attacked, what stops each attack and which test shows it, and what stays open.

The claim, in the words AWS uses for Fargate: a service on `c/microvm` does not share its kernel, its processor time, its memory or its network interface with another one. What it shares is the machine's KVM, a Firecracker process of its own, and the disk.

## What is protected from whom

| Who | Has | Must not |
|---|---|---|
| A workload, also one that is root in its VM and one that took over the VM's kernel or `kild-init` | Its VM: the processors, memory, disks, one network interface and the vsock it was given | Run anything on the machine, read or change another VM or container, use an address that is not its own, use more of the machine than its limits |
| The same, after a hole in Firecracker let it out | A process of a user of its own, in a jail | Reach files, processes, sockets or networks outside of the jail |
| The author of an image | Files and settings that the machine unpacks | Write outside of the image's own disk, fill the machine's disk |
| Whoever could write to a volume, also earlier and with another backend | The bytes of that disk | Make the machine mount or repair them, or put a link in the disk's place that leads to another file |
| Whoever stands between the machine and the places Firecracker, the kernel and `kild-init` come from | The download | Change one of them |

`kild-init` is the workload's equal here, not Kild's: it lives in the VM, so everything it says is input from a stranger. The other way round the workload is not trusted by `kild-init` either, so that a service without root cannot become root in its own VM; that is written down in [tools/kild-init/README.md](../tools/kild-init/README.md#threat-model-from-the-inside).

## Attacks and tests

Tests whose names start with `TestReal`, and those marked KVM, start real VMs (`just test-kvm`, CI job `linux-kvm`). Root means a Linux machine without KVM is enough. The rest run everywhere.

### A hostile guest kernel

| Attack | What stops it | Test |
|---|---|---|
| Breaking out through a virtual device into Firecracker | Firecracker is always started by its jailer, never as root and never without it: a user and group of this VM's own, no capability, no new privileges, its own filter on system calls, and namespaces for mounts, processes and network. Its root holds the VM's files, from which nothing can be executed, and what the jailer puts there: Firecracker's own program and its process number, `/dev/kvm`, `/dev/net/tun`, `/dev/urandom` and, on machines that have them, `/dev/userfaultfd` and `/dev/nitro_enclaves` | `TestJailedFirecracker` (KVM), `TestJailMounts` (root) |
| Then: putting a link in place of its sockets, so that the machine's side connects to another service of the machine | The folder with the sockets belongs to root from the moment before the guest runs | `TestJailedFirecracker` (KVM) |
| Another machine's address or MAC, ARP and neighbour answers for the gateway or a neighbour, router adverts, redirects, VLAN tags, other protocols | nftables rules on the tap in the workload's own network namespace: only frames with the VM's own addresses leave it, everything else is dropped. A container cannot send these because it has no rights over its namespace; a VM's root can | `TestHostileGuestNetwork` (root), `TestNetRules` |
| Everything the network component forbids (another environment, the machine's ports, egress outside the policy) | The same rules as for a container: they are on the other end of the interface | `TestReachByName` (KVM) for what is allowed; the rest is `net/bridge`'s own suite |
| Using all of the machine's memory, processors or processes | One cgroup for the VM's Firecracker and monitor, with limits before the first instruction, and no swap | `TestHostLimits` (root), `TestRealGuestOom` (KVM) |
| Then: making its disks' files longer than they are, to fill the machine's disk | A limit on how long a file it writes may be: that of its largest disk | `TestJailedFirecracker`, `TestRealVolume` (KVM) |
| Hanging, crashing, never being ready or never answering, to keep the machine waiting | Every wait has an end; a VM that is silent is switched off, and one that does not end is killed. A stop is taken at once also while a VM hides, and one VM that does not answer delays no other's numbers | `TestVsockTimeout`, `TestPrepareTimeout`, `TestKillWhileBroken`, `TestGuestPanic`, `TestStuckShutdown`, `TestRealGuestPanic` (KVM) |
| Reading another VM's memory through the processor | Not something a program can stop alone: see "What stays open". The Doctor says what is wrong with the machine | `TestHostSetupWarnings` |

### A hostile image

| Attack | What stops it | Test |
|---|---|---|
| Paths with `..`, absolute paths, links that lead out, a deletion through a link | containerd's own unpacking, as for containers, into a private folder; and the disk is written by a library that opens no path of the image | `TestHostileImage` |
| An image that unpacks to more than the disk has, also from a few bytes: files that are one large hole, a million empty files, one path of a thousand folders | `maxImageGiB` and `maxImageFiles`, counted for each entry before it is made, holes and unnamed folders included; a full disk is cleaned up | `TestImageBudget`, `TestHostileImage`, `TestConversionDiskFull` |
| Device nodes, set-user-id programs, file capabilities | They are bytes in a file until the VM mounts it, and the machine never does | `TestImageConversion` (root) |
| Changing the image's disk for the other VMs that share it | Read-only three times: for Firecracker's device, for its file, and it does not belong to the VM's user | `TestFirecrackerCalls`, `TestJailMounts` (root) |

### A full or hostile vsock

| Attack | What stops it | Test |
|---|---|---|
| Connecting to the machine, to `kild-init` or to another VM | A VM's vsock ends in a socket in its own jail, where nothing listens for the guest; `kild-init` answers the host only | `TestVsockIsolation` (KVM), `TestVsockApart` |
| Messages that are too long, cut off, malformed, of the wrong kind or never end; small ones that take a lot of memory once they are read | A limit per message before memory is taken, small where little was asked for, a limit for a listing's entries, and an error for anything that was not asked for | `TestHostileGuestWire` |
| Not reading, so that the machine's side blocks; stopping in the middle of a file; opening and dropping connections | Deadlines on both directions and for each piece of a file; one goroutine owns the VM's state and waits for no reader | `TestHostileGuestWire`, `TestVsockTimeout`, `TestGuestReconnect` |
| Text with control characters, or a megabyte of it, in an error or a log line of Kild's | Cut and made printable before it is shown | `TestHostileGuestWire`, `TestConsoleFlood` |

### A hostile block device

| Attack | What stops it | Test |
|---|---|---|
| A filesystem made to break the kernel that mounts it, or the program that repairs it | The machine never mounts, checks or grows a filesystem that a guest wrote to. All of that happens in the VM, and the message about a damaged volume says not to repair it on the machine. The machine only makes new ones and copies bytes | By construction: `mkfs.ext4` on a new file is the only program that touches a disk (`plugins/volume/image`, `makeDisk`) |
| A symbolic link, a second name of another file, a device or a pipe where the volume's disk should be | Opened without following links; only a plain file with one name is given to a VM | `TestHostileBlockDevice`, `TestSymlinkRefused` in `plugins/volume/image` |
| Two VMs on one disk | The lease of `volume.v1`, as for directories | `TestLeaseSingleWriter`, `TestFence` |
| Filling the machine's disk through a sparse file | A volume has its size and the writable disk `writableDiskGiB`; together they can still be more than the machine has | See "What stays open" |

### A guest that floods the serial console

| Attack | What stops it | Test |
|---|---|---|
| Writing to the console without end | Firecracker drops what is over `consoleKiBPerSecond`; the monitor keeps the last `consoleKiB` in memory. On disk goes nothing, unless an admin sets `consoleDir` to find a fault: then the first `consoleFileMiB` of each VM, readable by root only, and the newest `consoleFiles` of VMs that are gone | `TestConsoleFlood`, `TestFirecrackerCalls`, `TestSweepConsoles` |
| The same with the workload's ordinary output | It is slowed down to what the log takes, and the log rotates as a container's | `TestGuestLogBackpressure`, `TestRealLogFlood` (KVM) |

### The machine's own side

| Attack or accident | What stops it | Test |
|---|---|---|
| A changed Firecracker, jailer, kernel or `kild-init` | Each is pinned by its checksum in Kild's own list, and kept in a folder only root can write to. The kernel and `kild-init` are in that list from their first release (`microvm-guest-v…`) on. A file that an admin puts beside `kild` or names in a setting is used as it is: whoever can do that is root already | `TestHelpersOffline`, `TestGuestFiles` |
| A process number that belongs to another program by now | A process is known by its number and start time, and ended through its cgroup | `TestPidReuse`, `TestCgroupEnd` (root) |
| The component, the agent or the start is killed in the middle | The VM belongs to its monitor alone. What was half made is found by its name and removed at the next start, and so are the files of a VM whose container is gone; a VM that nobody waits for ends itself, at the latest after `prepareTimeoutMs` | `TestSweep`, `TestMicrovmReattach` (KVM), `TestBootCheck` (KVM) |
| The machine shuts down while VMs run | Firecracker ignores the signal that ends every process then. The monitor ends the workload and lets the VM write its volumes first | `TestJailedFirecracker` (KVM) |
| A volume of directories in a VM, or a disk image in a container | Refused when the change is staged, and when the VM starts | `TestVolumeKindMismatch` |

## What stays open

- **The processor.** Flaws like L1TF, MDS and their successors let one VM read what another left in a shared core. The kernel's and the microcode's updates close the known ones; two threads of one core remain a risk between people who do not trust each other. The Doctor warns about missing protection and about KSM, and mentions SMT with the command that turns it off. Kild changes none of these by itself: they slow down everything else on the machine.
- **KVM.** A hole in the machine's KVM is a way out that no jail closes. Keep the machine's kernel updated.
- **The guest's kernel** is Kild's to update. Until a new one is released, a hole in it lets a service become root in its own VM, and no further.
- **Disk space** is not reserved: many VMs that fill their writable disks can fill the machine's, as many containers can. The Doctor's disk check is the warning: it turns yellow, then red, before the disk is full.
- **Disk speed.** A VM has a weight and no limit, as a container.
- **Many starts at once,** as after a power cut, have no limit of their own either. One that takes longer than `bootTimeoutMs` on a machine that is busy with the others is tried again.
- **Which driver has a volume.** A volume belongs to the driver of the service that mounts it. One that no service mounts is asked of the default driver, so the disk image of a microVM's volume shows no use, and is not found, until a service on `c/microvm` mounts it again.
- **Memory that was freed** goes back to the machine through the balloon, and the kernel clears it before anyone else gets it. With `balloon` off a VM keeps it.
- **arm64.** The host's side is tested on arm64 in CI. No VM has ever been started on one there, because GitHub's arm64 machines have no KVM.

## Before strangers run code on it

1. Keep the machine's kernel and microcode updated, and read what the Doctor says about `c/microvm`.
2. Turn SMT off if the VMs' owners do not trust each other: `echo off | sudo tee /sys/devices/system/cpu/smt/control`.
3. Give every service a memory and a processor limit.
4. Restrict who may use other backends (Settings → Components → Access), or the VMs protect nobody from a container next to them.

## Sources

Firecracker's [design](https://github.com/firecracker-microvm/firecracker/blob/main/docs/design.md), [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md) and [production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md); [Kata Containers' threat model](https://github.com/kata-containers/documentation/blob/master/design/threat-model/threat-model.md) and [networking](https://github.com/kata-containers/kata-containers/blob/main/docs/design/architecture/networking.md); [AWS Fargate](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/AWS_Fargate.html) for how isolation is explained; [CVE-2026-64676](https://nvd.nist.gov/vuln/detail/CVE-2026-64676) and [CVE-2020-27151](https://nvd.nist.gov/vuln/detail/CVE-2020-27151) for what went wrong elsewhere.
