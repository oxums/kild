# MicroVMs: security

Decision D357 ([01-decisions.md](01-decisions.md)), built 2026-12-22, with saved memory added by D359. How `c/microvm` works is in [05-runtime-backends.md](05-runtime-backends.md#cmicrovm-p4). This page is the threat model: what a VM protects, how it can be attacked, what stops each attack and which test shows it, and what stays open.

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
| A changed Firecracker, jailer, kernel or `kild-init` | Each is pinned by its checksum in Kild's own list, and kept in a folder only root can write to. A file that an admin puts beside `kild` or names in a setting is used as it is: whoever can do that is root already | `TestHelpersOffline`, `TestGuestFiles` |
| A process number that belongs to another program by now | A process is known by its number and start time, and ended through its cgroup | `TestPidReuse`, `TestCgroupEnd` (root) |
| The component, the agent or the start is killed in the middle | The VM belongs to its monitor alone. What was half made is found by its name and removed at the next start, and so are the files of a VM whose container is gone; a VM that nobody waits for ends itself, at the latest after `prepareTimeoutMs` | `TestSweep`, `TestMicrovmReattach` (KVM), `TestBootCheck` (KVM) |
| The machine shuts down while VMs run | Firecracker ignores the signal that ends every process then. The monitor ends the workload and lets the VM write its volumes first | `TestJailedFirecracker` (KVM) |
| A volume of directories in a VM, or a disk image in a container | Refused when the change is staged, and when the VM starts | `TestVolumeKindMismatch` |

### Saved memory and its copies (D359)

A sandbox starts from a **template**: a VM that booted before, was saved, and whose memory many sandboxes then map. A paused sandbox and a snapshot that a person takes are saved memory too. A copy of a running machine is a copy of all it knows and of all its luck, so the rule is: a template is saved before its workload's first program exists, and everything that makes a sandbox somebody's (variables, files, secrets, name, addresses, identity) reaches the VM after the resume and before that first program.

| Attack or accident | What stops it | Test |
|---|---|---|
| Two copies draw the same random numbers, and with them the same keys, tokens and nonces | Firecracker gives each copy a new VM generation number, which reseeds the kernel. The kernel does that a moment later, so `kild-init` also mixes in 64 random bytes from the machine and has the kernel reseed, before a program of the copy runs. No program of the workload is in a template, so none carries a random state of its own | `TestCloneUniqueness` (KVM): copies started at the same time are asked for random numbers, UUIDs and keys |
| Two copies are one machine to others: the same machine id, boot id, host name, MAC, addresses | The machine makes new ones for each copy; `kild-init` writes them before the workload starts. Each copy has a network namespace of its own, and the network rules take their addresses from there | `TestCloneUniqueness` (KVM), `TestIdentities` |
| A secret of one sandbox in a template that others start from | Nothing of anybody is in the VM a template is made from: no variable, file, secret or name, only the image, the network's kind and the preset's warm-up command, which an admin or the project wrote. Every program the warm-up started is ended before the save | `TestSnapshotHasNoSecrets` (KVM) looks for the bytes in the saved memory and disk; `TestPoolHasNoSecrets` |
| A sandbox starts from another project's snapshot, through a wrong id or a mistake in the core | Each environment has templates of its own. The component does not rely on that: a snapshot names the environment it is from, and a workload of another one, or one that names none, is refused before a file is opened. The same for a VM that waits | `TestSnapshotFits`, `TestPauseAndResume` (KVM), `TestPoolHasNoSecrets` |
| A copy changes the memory the others start from | Each maps the file privately, may only read it, and it belongs to root | `TestSnapshotHasNoSecrets` (KVM) compares the files' checksums after a copy ran, `TestJailedFirecracker` (KVM) |
| A saved file is damaged, cut off or changed | A checksum of every file of a template, looked at before the first start after each start of the machine and whenever its size or times changed. Then it is deleted and the sandbox starts cold. Firecracker reads the file with its devices' state with a checksum of its own. The folder is root's alone: whoever can change these files is root already | `TestSnapshotCorrupt`, `TestRealSnapshotCorrupt` (KVM) |
| Memory goes on under another processor, kernel or Firecracker and crashes, or runs without a protection that the new kernel has | The key of a snapshot is the processor with its flags, the machine's kernel and Firecracker's version. Another key means a cold start and a new template | `TestSnapshotHostKeyChange`, `TestSnapshotFormat` |
| A template keeps an old guest kernel or an old `kild-init` alive after an update | Their checksums are the template's second key: a template with another one is replaced in the background | `TestSnapshotHostKeyChange` in `core/sandbox` |
| A paused sandbox is resumed twice, or its memory with files that changed meanwhile, so that its kernel writes nonsense | A pause is used up by its resume: the moment before the workload goes on, the snapshot is marked as used, and without that mark it does not go on. Volumes are compared (file, size, time) with what they were at the pause. Memory that does not fit its files any more is refused with the way out: start from the files alone | `TestPauseAndResume` (KVM), `TestResumeRefused`, `TestResumeMark` |
| The machine stops in the middle of a pause or a resume | The disk of a paused sandbox exists once and is moved, so at every step it is in the snapshot or on its way back there. Memory of which nobody knows whether all of it reached the disk is not used, the files are | `TestResumeKeepsTheDisk`, `TestFinishAfterRestart`, `TestPauseTrouble` (KVM) |
| After hours a copy believes it is yesterday: certificates, tokens and timers are wrong | The clock is set before the workload goes on | `TestClockAfterResume` (KVM) |
| A connection from before a pause hangs for minutes, or a copy speaks into another one's | The network is unplugged while the VM is saved. When it goes on under another address its open connections are ended, and both sides hear of it | `TestStaleConnectionsReset` (KVM) |
| A command that was running in the middle of a pause loses its end | It stands still with the rest, and goes on | `TestPauseDuringExec` (KVM) |
| A guest that never says it is ready to be saved, or that dies while it is | Every step has an end (`saveTimeoutMs`). It goes on, or it is ended and says so; a half-written snapshot is never used, because its description is written last | `TestSessionSaveFails`, `TestKillDuringSave`, `TestSaveFailed` |
| Whoever asked for a pause stops waiting while it is still being written, takes the sandbox for running, and deletes what is being written | The save is given up within the time it was given, and the VM goes on as soon as Firecracker has finished writing, which nothing can stop. While it is unclear, the sandbox stays "pausing" and nothing of it is deleted | `TestSaveLimit`, `TestSaveGivenUp`, `TestPauseStillBeingSaved`, `TestPauseTrouble` (KVM) |
| A command, a file read or a port in a VM that waits and belongs to nobody yet | Refused until a sandbox has it | `TestHeldVM` (KVM) |

### A build in a microVM (D359)

With `builder.isolation` or `builder.isolation.untrusted` set to `microvm`, BuildKit runs in a VM made for one build. A step of a Dockerfile is a stranger's program with root in BuildKit's hands, so what counts is what that VM can reach, not what BuildKit forbids. Every build goes through one place (`Engine.Isolate`): a deployment's, a dev box's and a function's.

| Attack or accident | What stops it | Test |
|---|---|---|
| Reading or replacing another project's image in Kild's registry, which has one login for everything or none | The VM never learns the login and cannot reach the registry. It reaches a gate on its own loopback that lets through an allow-list: this build's image, its caches, the project's other images for reading. The gate sends a new request of its own, so an odd path, host or header goes no further | `TestRegistryGateRules`, `TestRegistryGateRequest`, `TestBuildInMicrovm` (KVM) |
| Taking over another project's layer by its digest ("mount this blob from that repository") | The gate takes the request for it out, so the layer has to be uploaded | `TestRegistryGateMount` |
| Code from a fork reads private base images through the pull-through cache, which may have logins of its own, and with the logins of the project (D372) | A fork's build has no pull-through cache, no registry login and no key of a build cache. It gets base images itself, as anybody could. (Outside a microVM a fork's build gets no login either, but it does read through the cache, which uses the logins for all of Kild.) | `TestRegistryGateRules`, `TestIsolatedSecrets`, `TestCacheSecretsIsolated` |
| A fork's build leaves something in a cache that the team's builds read | A preview's services have ids of their own, and the cache's repository has the id in its name. The gate lets a build write only there | `TestRegistryGateRules` |
| Kild builds beside the others after all, because there is no KVM, the builder cannot do it, or it is not known whose code it is | It never does. The build fails and names the setting and the way out | `TestBuildIsolation`, `TestIsolatedRefusals`, `TestDevboxBuildForNode`; `build.microvm` in the parity list |
| Whoever manages a project turns the rule off | What the whole server asks for holds. A project can ask for more, not for less | `TestBuildIsolation` |
| Going around the project's egress rules | The VM's network is one of its own with the project's policy. A policy the network cannot enforce fails the build | `TestIsolatedRefusals` |
| VMs, networks or sockets of a build stay after a crash | They carry the build's name, and what this process does not own is removed at its start and every minute | `TestIsolatedSweep`, `TestIsolatedCancel` |
| A build takes all of the machine's memory | `builder.microvm.memory` is the VM's. A build over it ends and the message names the setting | `TestBuildMicrovmOom`, `TestRealBuildMicrovmOom` (KVM) |
| Many builds at once, or a project that asks for more than the machine has | `builder.microvm.max_memory` is the whole server's: builds that do not fit wait, first come, first served, and one that asks for more than all may have is refused | `TestIsolatedQueue`, `TestIsolatedMemory` |
| A link in the repository that leads to a file of the machine, which the planner then copies into the image. In every build, not only in a VM | Links that lead out of the source are hidden while it is planned, a Dockerfile and a root directory are opened without following one, and an archive is unpacked through a folder it cannot leave | `TestClosedHidesTheHost`, `TestDockerfileLinkOutside`, `TestUntarRefusesChainedLinks` |
| It cannot be told whether the build needs a VM: the database does not answer, or the setting has a value this Kild does not know, also in `instance.yaml` | The build fails and says so | `TestCheckIsolation` |
| A build fills the disk through the registry, or holds its connections open | A limit on what one build sends (`builder.microvm.max_upload`), on its connections, their headers and how long one may be idle | `TestRegistryGateBudget` |

## What stays open

- **Some of a build is not in the VM.** Kild gets the source and plans the build (which language, which commands) on the machine, as for every build, and runs nothing of the code for it. What reads the source there sees no file outside of it (see the table). Images for the toolchains that compile functions are Kild's own recipe and build in the shared BuildKit. A builder that is a CI (GitHub Actions, GitLab) runs elsewhere, and this setting does not touch it.
- **The team's own builds** in a VM still get the logins and cache keys the build needs. Whoever may change the code may use them, as before.
- **An environment that somebody on the team duplicated from a fork's preview** counts as the team's own: a person chose to run that code. Its builds follow `builder.isolation` and not `builder.isolation.untrusted`.
- **Uploads that a build began and did not finish** stay in the registry for a day. Each build may send `builder.microvm.max_upload` (20 GiB), so many builds of forks in one day can still fill a small disk. Lower the setting there.
- **Programs in a snapshot that a person took** (or in two sandboxes made from one) go on with the same inner state. The kernel's random numbers are new; a program that made a key, a session or its own random generator's state before the snapshot has the same one in every copy. The same is true of a file that a warm-up wrote, such as an SSH server's keys. `sandbox.snapshot.resume_hook` runs a command after each resume and before anything can reach the sandbox, for exactly that: it can make new keys and restart the program. AWS says the same about SnapStart.
- **Addresses in a copy's kernel** (KASLR) are those of its template until the template is made again. A hole in the guest's kernel that needs them is easier to use against the copies of one template. Templates are per environment, so these are copies of one owner.
- **A paused sandbox keeps its guest kernel** until it ends, also when Kild's guest was updated meanwhile. Start it from its files to get the new one.
- **Saved memory is as secret as the sandbox was.** Pauses and snapshots lie on the machine's disk, readable by root only, and are not encrypted by Kild.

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

For saved memory: Firecracker's [snapshot support](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/snapshotting/snapshot-support.md), [random numbers for clones](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/snapshotting/random-for-clones.md), [network for clones](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/snapshotting/network-for-clones.md) and [versioning](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/snapshotting/versioning.md); Linux's [random.c](https://github.com/torvalds/linux/blob/v6.18/drivers/char/random.c) and [vmgenid.c](https://github.com/torvalds/linux/blob/v6.18/drivers/virt/vmgenid.c); [AWS SnapStart on uniqueness](https://docs.aws.amazon.com/lambda/latest/dg/snapstart-uniqueness.html); [machine-id(5)](https://www.freedesktop.org/software/systemd/man/latest/machine-id.html).

For builds: BuildKit's [cgroup setup](https://github.com/moby/buildkit/blob/v0.35.2/hack/buildkitd-entrypoint) and [memory watch](https://github.com/moby/buildkit/blob/v0.35.2/executor/resources/monitor.go), Docker's [dind script](https://github.com/moby/moby/blob/master/hack/dind), the [OCI distribution spec](https://github.com/opencontainers/distribution-spec/blob/main/spec.md) for what a push asks for (cross-repository mounts above all), and [Depot](https://depot.dev/docs/container-builds/overview), which gives each project a builder machine of its own.

Firecracker's [design](https://github.com/firecracker-microvm/firecracker/blob/main/docs/design.md), [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md) and [production host setup](https://github.com/firecracker-microvm/firecracker/blob/main/docs/prod-host-setup.md); [Kata Containers' threat model](https://github.com/kata-containers/documentation/blob/master/design/threat-model/threat-model.md) and [networking](https://github.com/kata-containers/kata-containers/blob/main/docs/design/architecture/networking.md); [AWS Fargate](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/AWS_Fargate.html) for how isolation is explained; [CVE-2026-64676](https://nvd.nist.gov/vuln/detail/CVE-2026-64676) and [CVE-2020-27151](https://nvd.nist.gov/vuln/detail/CVE-2020-27151) for what went wrong elsewhere.
