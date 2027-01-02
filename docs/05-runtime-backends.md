# Runtime backends and volumes

## Workload spec

Kild converts every input (a Docker image, a Compose file, a `docker run` command, a builder's output) into one platform-level spec. Backends receive only this.

| Field | Notes |
|---|---|
| `image` | Reference plus digest |
| `architecture` | `amd64`, `arm64` or `riscv64`. See "Architectures" below |
| `process` | `command`, `entrypoint`, `user`, `workdir`, `tty` |
| `env`, `secrets` | Resolved values; secrets by reference until the last hop |
| `files` | Single files mounted at a path: content, mode, owner. See "File mounts" in [17-adopted-features.md](17-adopted-features.md) |
| `resources` | CPU, memory, pids, IO, optional GPU |
| `mounts` | Volume references only. Users can never name a host path |
| `ports` | Name, port, protocol |
| `health` | Command or HTTP probe, intervals, deploy-time or continuous |
| `stop` | Signal and grace period |
| `runtimeHints` | Backend-specific knobs under a namespaced key |
| `labels` | Deployment id, resource id, environment id |

It is deliberately not the OCI runtime spec, which is shaped around Linux namespaces on one host and cannot be honoured by a VM or Kubernetes. Each backend generates whatever its runtime needs internally.

The spec is an **allowlist**. Anything not in it cannot be expressed: privileged mode, added capabilities, devices, host networking or PID namespace, bind mounts, `volumes_from`, `security_opt` and the Docker socket are simply absent for non-admins. See [13-security.md](13-security.md).

### Compose import

Compose is an input format only. `compose-go` parses it fully (interpolation, profiles, `extends`, includes), then a one-way conversion maps services to resources, `depends_on` conditions to deploy ordering, `build` to a builder binding named volumes to platform volumes, and `configs`, `secrets` and single-file bind mounts to file mounts. The import screen shows a per-field report of what mapped, what was dropped and why.

## Backend contract (`kild.container.v1`)

The contract is declarative at the top and streaming underneath:

| Call | Purpose |
|---|---|
| `GetInfo`, `Fingerprint` | Capabilities, available runtimes, node resources, kernel and architecture |
| `Validate(spec)` | Errors, warnings, ignored fields. Runs before deploy |
| `Apply(spec) → handle` | Make this workload exist and run |
| `Watch() → stream` | State changes: started, exited with code, out of memory, unhealthy |
| `Stop`, `Signal`, `Delete` | |
| `Update(handle, resources)` | Live limit changes where supported |
| `Recover`, `List` | Reattach after a restart |
| `Exec`, `Attach` | Bidirectional stream with resize, for terminals |
| `Logs`, `Stats` | Streams |
| `Files` | List, stat, read, write, make directory, rename and remove inside the workload or a volume, streamed. Used by the file browser, SFTP and the sandbox file API |
| `PortForward` | A byte stream into the workload's network; used for TCP ports, the database explorer and SSH forwarding |
| `NetworkAttach` | Join a platform network (see [06-networking.md](06-networking.md)) |
| `VolumeAttach`, `VolumeDetach` | |
| `Checkpoint`, `Restore` | Optional; filesystem or memory |
| `Pause`, `Unpause` | Optional (`capabilities.pause`, or `pause_reason`): the workload stands still with its memory, its address and its connections, for a service that sleeps (D466). `Pause` refuses with FailedPrecondition while somebody waits for an answer, a command runs in it or data moves, `List` with `paused` names those that are paused and whether somebody wants them now, and `Stop`, `Signal` and `Apply` let one go on first |

Declarative `Apply` and `Watch` are what let Kubernetes and Incus fit. Imperative runtimes implement them with a helper in the Go SDK that turns `Apply` into create and start calls and keeps a small reconcile loop.

Restart policy is enforced by the agent from `Watch` events, so it is identical on every backend.

## Host image service

The agent owns one image and layer store per node, built on containerd's content store. Every backend on the node gets images from it:

- container and gVisor backends unpack to an overlay snapshot;
- microVM and VM backends convert layers into a block image (ext4) once and cache it by digest.

Images always come from a registry (the embedded one or an external one), never from a builder's private store. That is what lets any backend on any node run any build.

Pulls report progress per layer (D83): a backend sets `Workload.pull` while an apply pulls its image (phase, per-layer status and bytes, cached, error) and keeps it until the workload is deleted. The deploy engine folds it into the deployment's pull state (bytes, smoothed speed, time left), sent live as `deployment.pull` on `env.<id>` and returned by `GET /v1/deployments/{id}`. A starting sandbox's pull goes through the same tracker: `sandbox.pull` on `env.<id>` and `pull` on `GET /v1/sandboxes/{id}` (D150).

## Backends

### `c/container` (P1, default)

containerd 2 with crun as the runtime binary, runc as a fallback. crun is executed as a separate program, never linked, which keeps its GPL licence at arm's length.

Defaults: a user namespace per workload, all capabilities dropped and a minimal set added back, no-new-privileges, default seccomp profile, cgroup v2 limits for CPU, memory, pids and IO. cgroup v2 is a hard requirement.

It accepts other OCI runtime handlers generically (any runtime containerd can launch), on a best-effort basis. Tuned support for gVisor lives in `c/gvisor`.

containerd does not keep logs for us. A small logging binary attached to each shim writes rotated files and forwards to the telemetry pipeline.

**GPUs** (D381; NVIDIA, AMD and Intel). Off until an admin turns on `gpu`. A spec says how many cards and which maker or model, never which device. `core/gpu` picks cards that no container of the machine has, and adds their devices after every rule that Kild writes itself. AMD's and Intel's cards need nothing else, only the driver in Linux (D460). For NVIDIA's it checks what the toolkit wrote about them, and adds the driver's files (read-only) and the toolkit's hooks. Test connection is the checklist: the driver, for NVIDIA the toolkit and the device file, and a container that opens a card. A workload with a GPU cannot be paused, saved or restored, and keeps its cards until it ends. Which machine has one free is decided by the server (`core/deploy/gpu.go`), and which card it is by the backend alone. How busy a card is comes from `nvidia-smi`, from AMD's files in `/sys`, and for Intel from what the kernel says about each program's open files (`core/gpu/usage.go`). Variables that ask NVIDIA's toolkit for cards are answered with `void`, whether GPUs are on or off (D448). Never tried on a real card.

### `c/gvisor` (P3)

A separate component (D11) that shares a runtime library with `c/container` and adds what is specific to gVisor:

- **Platform selection**: systrap by default, the KVM platform on bare metal.
- **Checkpoint and restore** by driving `runsc` directly, since the containerd shim does not expose it. This gives sandboxes pause, resume and snapshots on hosts without KVM.
- **Compatibility preflight**: `Validate` warns about features gVisor does not support (io_uring, some syscalls, KVM inside the sandbox).
- **Tuning**: root filesystem overlay mode, direct filesystem access, network stack mode.
- **GPUs**: as `c/container`, through gVisor's own filter for NVIDIA's driver. From release 20261116.0 on, the first that limits a sandbox to its own card by its cgroup, only with a driver version that `runsc nvproxy list-supported-drivers` names, only for calculating, and no parts of a card (MIG). It cannot pass on the cards of AMD or Intel. Runsc flags that open a way around Kild's choice are refused while GPUs are on.
- **Its own pinned `runsc` release and patch set**, independent of `c/container`'s release cadence.

It is the recommended backend for anything marked untrusted on hosts without `/dev/kvm`.

As built (P3, D90): `c/gvisor` is c/container's runtime run with gVisor as the OCI runtime. The runc v2 shim runs a generated `runsc-kild` wrapper that adds the platform (`platform`, systrap by default, so no KVM is needed) and the other runsc flags. Checkpoint and restore go through containerd's task checkpoint with an image path (`Checkpoint`, `Restore`, `DeleteCheckpoint` in `kild.container.v1`, capability `checkpoint: MEMORY`); `WorkloadSpec.restore_from` starts a workload from a saved checkpoint. File reads and writes go through exec (`cat`, `tee`), because gVisor's root filesystem is not visible from the host. Backends that cannot checkpoint report `checkpoint: NONE` and refuse those calls with `Unimplemented`.

Failed starts (D139): runsc keeps its logs in the instance's state directory (`runsc-logs/`, settings `debugLogs`, `debugLogCommands`, `debugLogKeep`, `startLogLines`). When a workload does not start, the sandbox process's last log lines go into the workload's log and the error names the cause, the fix and the boot check's command (below). A sandbox that dies while it boots otherwise only shows as runsc's first call to it failing (`containerManager.SetNetworkArgs … connection reset by peer`), which says nothing about the cause. The runtime library deletes a task whose sandbox is already gone through the shim, so such a workload can always be deleted.

Boot check (D143): c/gvisor writes `<state dir>/bin/kild-gvisor-check`, a script that boots throwaway sandboxes with this instance's flags one step at a time (`boot`: an empty sandbox; `rootfs`: an OCI bundle with the instance's overlay; `network`: the same in a throwaway network namespace with an addressed interface; `limits`: the same in a cgroup with limits) and says which step fails. Everything it makes is named `kild-diag-*` and removed; the host's interfaces, routes and firewall are untouched. It runs when the component starts (a warning in its log, never an error), a failed start quotes its verdict, the Doctor shows it (the `kild.selftest` fingerprint attribute), and the owner can run it: `sudo sh <state dir>/bin/kild-gvisor-check`. Settings: `bootCheck` (full, boot, off), `bootCheckTimeoutMs`, `bootCheckCacheSeconds`, `bootCheckMemoryMiB`, and `doctor.selftest.timeout` for the Doctor's wait.

Network addresses (D143): with `network: sandbox`, runsc moves the addresses of the workload's network namespace into its own stack on every start and restore and never puts them back, so a second start in the same namespace (a retry, a resume, a restore) would come up with loopback only. c/gvisor remembers a namespace's addresses and routes when it first sees them (`<state dir>/netns/`) and puts them back before any later start (settings `keepNetworkAddresses`, `networkRestoreTimeoutMs`).

Deleting (D147): a workload whose runtime is gone (a sandbox that never booted, exited, or was paused with a checkpoint) cannot be signalled: `runsc kill` answers `sandbox is not running`, which containerd's shim does not read as already finished. Delete therefore goes down a ladder in the runtime library: containerd's kill and delete; the shim's own delete, which runs `<runtime> delete` and refuses a running task; and, only for a task the shim reports as not running, the runtime's `delete --force` in the shim's state directory (`/run/containerd/runc/<namespace>`), run only when the runtime has state for exactly that id (runsc reads ids as abbreviations). What still runs is never forced; the error then names the `ctr` command. Setting: `cleanupTimeoutMs`. A sandbox its backend still cannot delete can be removed from Kild anyway (`DELETE /v1/sandboxes/{id}?force=true`, "Remove anyway" in the UI), which records what is left on the host.

### `c/microvm` (P4)

Upstream Firecracker behind containerd. Built (D357), and off until an admin adds it. What it protects and what it does not: [35-microvm-security.md](35-microvm-security.md).

- **How it hangs together**: `c/microvm` is c/container with another OCI runtime, as c/gvisor is. containerd calls `kild microvm-runtime`, which starts one **monitor** per VM. The monitor is the "container's" process: it starts Firecracker through the jailer, talks to `kild-init`, writes the workload's output into containerd's pipes, and ends with the workload's exit code. So pulls, logs, restarts, re-attaching and deleting are the code that containers already use, and a restart of the agent does not touch a VM.
- **Root filesystem**: a read-only ext4 disk made from the image once and shared by all its VMs (`<state dir>/images/`, by the image's digest, within `maxImageGiB` and `maxImageFiles`), plus a sparse writable disk (`writableDiskGiB`), joined in the guest with overlayfs. The disk is written without mounting anything.
- **Guest init and agent** (`kild-init`, Rust, `tools/kild-init/`): PID 1 in the guest. It answers the host over vsock (`proto/kild/guest/v1`) and does exec with a terminal, output, statistics, probes, files, the clock and shutdown. It starts from a small initramfs, not from the image, so an image needs nothing of Kild's. The same agent serves sandboxes.
- **Network**: a tap in the namespace the platform prepared, tied to the veth by two nftables rules. The VM has the veth's MAC and addresses, and can send from those only.
- **Jailer** for every VM, with a user of its own.
- **Memory**: the VM gets the service's limit plus `overheadMemoryMiB` (48) and 1/56 of the limit for its kernel (`struct page` is 1/64 of a machine's memory, and some hash tables grow with it), and Firecracker may use `hostMemoryMiB` (128) and 1/256 of the VM (second-level page tables and Firecracker's own) more on the machine. Without a limit a VM gets `defaultMemoryMiB` (512), because a VM's memory has an end. Free memory goes back to the machine through the balloon device. The statistics show the workload's memory, not the VM's.
- **Volumes**: disks from `v/image` only. A directory would have to be shared with the guest by a file server on the host, which Firecracker does not have on purpose. Kild refuses `v/dir` when the change is staged, and adds `v/image` together with `c/microvm`; a service on it gets that volume driver by itself. The pairing is part of staging a change: a project file that names the backend has to name `bindings.volumeDriver` too, and data never moves from one driver to the other.
- **Guest kernel**: Kild ships and updates one (`tools/guest-kernel/`), 6.18 with Firecracker's configuration. This is a standing maintenance cost.
- **Checks**: before it offers itself, the component checks `/dev/kvm` and the right to it, the processor's flags, the kernel, cgroup v2, nftables, mkfs, disk and memory, and then starts a small VM (`bootCheck`). Each failure says what, why and the command. A machine without KVM keeps working as it did.
- **When a VM does not start**: the service's log has the last `crashLines` lines of its console. For more, set `consoleDir`, which keeps each VM's whole console and Firecracker's log in a file (the newest `consoleFiles` of VMs that are gone stay), and `consoleVerbose`, with which the kernel, `kild-init` and Firecracker write every step and not only errors. The tests do the same, and print those files when they fail.
- **Not in it**: live changes of the limits (a VM restarts with new ones), GPUs, other architectures.

**Saved memory** (D359): a sandbox on it pauses and resumes with its memory, and starts from a **template** instead of booting.

- **Template**: a VM that booted, ran the preset's warm-up command and was saved before the workload's first program exists. `core/sandbox/pool.go` has one per environment, image and size, and makes it in the background after the first cold start. What makes a sandbox somebody's comes after the resume: variables, files, secrets, name, addresses, machine id, clock and random numbers.
- **Fit**: saved memory goes on only under the same processor (with its flags), machine kernel and Firecracker version. Another one means a cold start with the reason beside it, and a new template. A paused sandbox that no longer fits starts from its files (`filesOnly`).
- **A pause is used once**: its disk moves to the VM that goes on, and back when that fails. A mark is written right before the workload goes on; after it the memory is older than the disk and only the files are used. A pause that takes longer than its caller waits is given up by the VM's monitor, and the VM goes on.
- **Memory** is mapped from the file and loaded when it is touched. The pages of the first second are written down once and read ahead the next time (`sandbox.snapshot.prefetch`). Disks are copied as reflinks where the filesystem has them (XFS, btrfs), else as sparse copies.
- **Pool**: `sandbox.pool.snapshots` copies wait on disk and cost no memory. `sandbox.pool.running` keeps VMs that already run, within `sandbox.pool.max_memory`, and they are the first to go when the machine is short of memory. Disk space has an end (`sandbox.snapshot.max_bytes`); the least used go first and never one in use. Templates are made beside the regular passes, so a slow one holds nothing up; one that fails is tried again after `sandbox.pool.retry_after`, twice as long after each failure, up to `sandbox.pool.retry_max`.
- **Contract**: `container.v1` has `warm_pool` in the capabilities and `TendTemplates`; the core decides what there should be, the backend makes it. Any backend can offer it; `c/fake` does for the tests.
- **Builds**: `builder.isolation: microvm` starts BuildKit in a VM of its own for each build (`core/build/isolation.go`). It reaches Kild's registry through a gate that knows only this build's images. For forks alone: `builder.isolation.untrusted`.

### `c/kvm` (P4c)

Regular virtual machines on the Incus that the admin installed. Built (D368), and off until an admin adds it. "Run an OCI image inside a VM for isolation" is `c/microvm`, not this.

- **A kind of its own**: `vm`, with a system (an image of the image server), processors, memory, a disk, SSH keys, cloud-init, domains and rules for outgoing connections. No variables, volumes, mounted files or replicas.
- **One machine for one resource** (`core/deploy/vm_seam.go`). Its workload is `<resource id>-vm` with the label `kild.vm`, whatever the deployment. A deployment changes it in place. No sweep of leftovers sees it. `VmSpec.must_exist` keeps a deployment from making an empty machine where there was one with data.
- **What a change does**: name, domains and rules at once; a larger disk while it runs; processors and memory shut it down and start it again; system, keys, cloud-init and static address are refused once it exists.
- **Stop, start, crash**: stopping pauses the deployment. `StopRequest.force` cuts the power, and is never sent without asking after the system ignored a shutdown (`Aborted`). Shut down from inside: stopped. Its process died, it went off with the whole server, or Incus broke off its restart ([4698](https://github.com/lxc/incus/issues/4698)): started again up to `vm.max_restarts` times.
- **Deleting**: shut down at once (`StopRequest.retire`), deleted by `sweepVMs` after `vm.delete_grace`. Reverting the deletion before that brings it back.
- **Snapshots** are Incus', on the same disk. With the guest agent the file systems are held still for that moment (`clean`), without it the disk is as after a power cut. **Backups** stream one snapshot as an archive (`ExportVm`), and a restore makes a second, stopped machine (`ImportVm`). Work that would leave less than `minFreeGiB` in the pool is refused before it starts, because a full pool stops the machines on it. For a new machine the need is an estimate (four times the download). For an archive it is not known, so only the pool as it is counts, and the disk where Incus stores the archive first is watched while it arrives.
- **Incus**: 6.0.6, or 6.22 or newer (7.0.2 or 7.6 to restore backups) over its unix socket, by the agent only, in the restricted project `kild`. Requirements with commands: `plugins/container/kvm/`. Security: [13-security.md](13-security.md#virtual-machines).
- **Not in it**: other nodes, previews, templates, copies with their disk, a graphical console, other architectures.

### `c/kubernetes` (P4c)

Built as D365. A whole cluster is one target. Mapping:

| Kild | Kubernetes |
|---|---|
| Project environment | Namespace with ownership labels |
| Replica of a deployment | A Job with one pod. Kild's engine starts, checks and restarts replicas, so a Deployment would be a second one with an opinion |
| Private name | The pod's host name behind one headless Service, `internal`, which lists the pods that are ready |
| Variables and mounted files | A Secret for each replica, which goes with its Job |
| Health | Readiness and startup probes. No liveness probe: Kild decides restarts |
| Volumes | PersistentVolumeClaim from an admin-chosen StorageClass |
| Private network | Default-deny NetworkPolicy allowing same-namespace traffic |

Objects are written with server-side apply under one field manager, so edits made with kubectl show up as drift in Test connection and the log, and are put back only with `onDrift: overwrite`. A field that somebody takes out has no owner any more, and the API would let the next apply set it again without a conflict; so an environment's network policy and its Service carry a hash of what Kild applied (`kild.dev/spec-hash`), and a field that is missing is drift too. Status comes back through informers with a resync. Networking uses the `foreign` attachment (see [06-networking.md](06-networking.md)). It is a component of its own Go module, installed as a package, so client-go is not in `kild`. What it cannot do, and how to connect a cluster, is in the guide [Kubernetes](../site/src/content/docs/guides/kubernetes.mdx).

GPUs come with D383. Until then a service's variables that ask NVIDIA's toolkit for cards are replaced (D448). Those that are built into an image cannot be seen from here: on a cluster whose nodes have NVIDIA's runtime as the default, set `accept-nvidia-visible-devices-envvar-when-unprivileged = false` in their `/etc/nvidia-container-runtime/config.toml`.

### `c/docker` (optional, P2; Docker and Podman, D49)

For hosts that already run Docker or Podman and want workloads there. Instead of driving crun or runc itself like `c/container`, it talks to the daemon's API over its socket. Not required by anything; `c/container` stays the default.

- **One component, two engines.** It speaks the Docker Engine API (no `docker` CLI). Podman is reached through its Docker-compatible API (`podman.socket`). The engine is detected from `/version` and reported in capabilities, so differences show up as capabilities, never as surprises.
- **Endpoints**: `unix:///var/run/docker.sock`, rootful Podman `unix:///run/podman/podman.sock`, rootless Podman `unix://$XDG_RUNTIME_DIR/podman/podman.sock`, `tcp://` with TLS client certificates, and `ssh://`. Auto-detected in that order; the admin can pin one.
- **Same spec, same allowlist.** The platform spec is translated into a container create request; nothing outside the allowlist can be expressed, exactly as with `c/container`. Access to the socket is root-equivalent on the host: the setup screen says so, and Kild never mounts the socket into a workload.
- **Ownership and adoption.** Every object carries `kild.*` labels (instance, resource, deployment). The daemon owns the containers, so they keep running while Kild restarts or upgrades; Kild re-adopts them by label on start. Objects without Kild's labels are never touched.
- **Images** live in the daemon's own image store, pulled from Kild's embedded registry or the source registry with the stored credentials. The host image service is not used.
- **Networking**: one user-defined bridge network per environment, with each service's hostname as a network alias so `<hostname>.internal` resolves through the daemon's DNS. It uses the `foreign` attachment (see [06-networking.md](06-networking.md)). Docker rewrites the host firewall on its own, which is why it is not the default (see the rejected-options table in [01-decisions.md](01-decisions.md)). Kild's isolation rules hold only between environments' networks, and the UI says so.
- **Volumes**: daemon named volumes (`local` driver), labelled like containers. Size limits and size groups (D48) are reported as unsupported unless the daemon's storage supports quotas (XFS with `pquota`).
- **Limits**: CPU, memory and PIDs map to the create request. Network speed limits and quotas (D47) are unsupported through capabilities.
- **Logs, metrics, shell and files** use the daemon's logs, stats, exec (with a TTY for the Shell tab) and archive APIs.
- **Rootless Podman**: ports below 1024 and cgroup limits need host setup (`net.ipv4.ip_unprivileged_port_start`, cgroup delegation). The component detects both and explains the fix instead of failing a deploy.
- **Architectures**: the daemon's registered platforms; emulation only where `binfmt_misc` handlers are installed.
- **No host ports.** Workloads publish nothing on the host. Kild's router reaches them by joining their networks (`attachNetworks`). On Docker Desktop, where the daemon runs in its own VM, put the router on the daemon too and list its network there; Kild's own process cannot reach container addresses from outside that VM.
- **Volumes are never deleted** by `c/docker`, not even when the last workload using one is removed: their data outlives deployments, as with `v/dir`. Removing them, quotas and snapshots belong to a later `v/docker` volume driver; until then remove one with `docker volume rm <name>` once nothing needs it.
- **Restart policy** defaults to `no`: Kild decides restarts, as with `c/container`. `unless-stopped` is a setting for hosts where workloads must come back after a reboot before Kild is up.
- **Files** go through the archive API, so they also work on stopped workloads and on remote daemons. Listing uses `find` and `stat` inside the workload when it has them and falls back to the archive (much slower for large trees, capped by `filesListScanMiB`). Rename, remove and chmod need `mv`, `rm` and `chmod` (or busybox) in the image, and say so when the image lacks them. `/proc`, `/sys` and `/dev` are listed but never opened, as with `c/container`.
- **Port forwarding** dials from inside the workload's network namespace: first with a relay the image already has (`nc`, `busybox nc`, `socat`; no extra image), otherwise in a helper container (`portForwardImage`, busybox by default) that shares the workload's network namespace, runs as `nobody` with no capabilities and is removed with the workload. With the helper off and no relay in the image, the error names both fixes.
- **No GPUs** (D381): it runs in the server, which cannot see the machine's driver. Where NVIDIA's or AMD's runtime is the daemon's default, a variable would give a container every card, so `NVIDIA_VISIBLE_DEVICES`, its relatives and `AMD_VISIBLE_DEVICES` are answered with `void`, those of the image too (D448).
- Passes the container conformance suite, with capability-gated cases skipped where the engine reports them unsupported.

## Architectures (D12)

Workloads can be `amd64`, `arm64` or `riscv64`.

- Each backend reports, per node, which architectures it runs natively and which it can emulate.
- Two admin switches per backend instance: "projects may choose an architecture" and "allow emulation", the second with the list of architectures to emulate. Both are off by default, so a fresh install runs everything on the host's own architecture.
- `architecture` is a binding like the others: the instance default is the host's architecture, and a project, environment or resource can override it. The picker offers only what a bound backend can actually run.
- **Placement**: a node with that CPU first. If there is none, emulation, but only on a backend where the admin allowed it. If neither is possible, the change is rejected before deploy with a message naming the missing node or switch.
- Emulated workloads carry an "emulated, slow" label on the canvas and the deployment page, and their health-check timeouts are multiplied.

| Backend | Native | Emulation |
|---|---|---|
| `c/container` | The node's architecture | User-mode emulation, any of the three |
| `c/kvm` | The node's architecture | Full-system emulation, any of the three. Slowest, most compatible |
| `c/gvisor` | amd64 and arm64 nodes | None |
| `c/microvm` | amd64 and arm64 nodes | None |
| `c/kubernetes` | Whatever the cluster's nodes offer, selected by node label | None |
| `c/docker` | The node's architecture | Whatever the daemon has registered |

As built (P3, D91), single node: the switches are c/container's `emulation` (off by default) and `emulatedArchitectures` settings; the architecture is the service's `architecture` setting, else the project's `runtime.architecture`, else the host's. c/container reads `/proc/sys/fs/binfmt_misc` (`binfmtDir`) and reports as emulated only architectures with an enabled `qemu-<arch>` handler with the F flag; `Apply` of another architecture fails with what, why and the fix. Since D410 one click on the machine's page (Settings, Nodes) registers QEMU and turns the switches on, on the server and on every node (36).

What follows from the choice:

- **Images**: the image service pulls the manifest for the workload's architecture and refuses an image that does not have one.
- **Builds** target the service's architecture: natively on a build node of that architecture when one exists, otherwise by cross-compiling or under emulation. See [07-build-and-source.md](07-build-and-source.md).
- **Functions**: isolate runners run on the node's own architecture only. Process-tier functions follow the rules above.
- **GPUs** are only offered on native placements.

Phases: the field, native placement and arm64 hosts in P1; emulation on `c/container` and in builds in P3; with several nodes, placement leaves out those whose processor the image or the field does not fit (P4, D356); Kild itself on riscv64, and a warning before the deploy of an image that has no build for its architecture, in P4b (D378); `c/kvm` emulation in P4c.

## Volumes (`v/*`)

Volumes are their own kind. Each backend declares which volume kinds it accepts (a directory, a block device, a claim).

| Driver | Backing | Snapshots | Phase |
|---|---|---|---|
| `v/dir` | Host directory | No | P1 |
| `v/btrfs`, `v/zfs` | Subvolume or dataset | Yes, cheap clones and quotas | P2 |
| `v/image` | One sparse file with an ext4 disk per volume, for microVMs. The size is enforced and grows while the service runs | No | P4, built (D357) |
| `v/nfs` | Shared mount | No | P3 (D92): v/dir's layout on an NFS export the node mounts (`server`, `export`, `version`, `options`); `mode: existing` uses an NFS mount you already manage at `mountPoint` |
| `v/csi` | A claim from a storage class, for `c/kubernetes` | With a snapshot class, inside one environment | P4c, built (D365) |
| `v/bucket` | A volume stored in a bucket | Experimental | Not scheduled |

Contract: create, resize (grow only), attach, detach, snapshot, clone, restore, usage.

Rules:

- **Single writer.** A volume attaches to one workload at a time, enforced with a lease and a generation number. A resource with a volume cannot have more than one replica; replicas that need shared data use a bucket or `v/nfs`.
- **Mounted at start only**, never during build or pre-deploy, matching Railway.
- **Moving a volume between nodes** is snapshot, transfer, restore, with downtime. The UI shows this plainly.
- **Restore is staged.** Restoring a backup creates a new volume and stages the swap; the old volume is kept unmounted until the user removes it.
- **Size groups (D48)** are the contract's `shared_quota` capability (`PutGroup`, `GetGroup`, `DeleteGroup`, `SetVolumeGroup`). `v/dir` gives each group a filesystem project id (from `projectIdBase`), tags member data directories with it (`FS_IOC_FSSETXATTR` + `PROJINHERIT`, as `xfs_quota project -s` does) and sets the group's max as a project block limit with `quotactl(2)`. That needs the volume directory on XFS mounted with `prjquota`, or on ext4 with the `project,quota` features and a kernel built with `CONFIG_QFMT_V2` (WSL's isn't). Otherwise `Group.enforced` is false, `enforcement_detail` gives the fix, usage is measured by walking the members, and writes are not blocked. A full XFS project returns `ENOSPC`; ext4 returns `EDQUOT`.
- **Usage is measured, never simulated (D84).** `Usage` is answered from the cheapest source the driver has: `v/zfs` the dataset's `used`, `v/btrfs` its qgroup, `v/dir` a walk of the data (apparent sizes, links not followed) cached for `usageCacheSeconds`; a group with a project quota is read from the quota. A volume the driver does not know (`NotFound`) has no data yet: it is created on its service's first deployment. The core keeps the answers per environment, refreshes them in the background every `volumes.usage.interval` while someone watches (never inside a request), sends changes as `volumes.usage` on `env.<id>`, and shows "Not deployed yet" or "Measuring…" instead of a number it does not have.
