# The guest kernel

The Linux kernel that Kild's microVMs boot (`c/microvm`, D357 in [docs/33-p4-build.md](../../docs/33-p4-build.md)). Unmodified sources from kernel.org, Firecracker's configuration, and ours on top.

| File | What it is |
|---|---|
| `build.sh` | Downloads the pinned source, checks it, merges the configurations, checks the result against ours, builds |
| `base-amd64.config`, `base-arm64.config`, `base-ci.config` | Firecracker v1.19.0's own: `resources/guest_configs/microvm-kernel-ci-x86_64-6.18.config`, `microvm-kernel-ci-aarch64-6.18.config` and `ci.config`, byte for byte |
| `kild.config` | What Kild changes, with the reasons |
| `kild-amd64.config`, `kild-arm64.config` | The few changes that exist on one architecture only |

```sh
sh tools/guest-kernel/build.sh amd64 out                       # on an x86_64 Linux machine
sh tools/guest-kernel/build.sh arm64 out linux-6.18.70.tar.xz  # on an aarch64 one, without internet
```

`.github/workflows/microvm-guest.yml` builds it on every change, and publishes it with `kild-init` on a tag `microvm-guest-v<version>`.

## Why this version

Firecracker tests guests on 5.10, 6.1 and 6.18. The support it promises for 6.1 ended on 2026-09-02, for 6.18 it lasts until 2028-06-01 ([kernel policy](https://github.com/firecracker-microvm/firecracker/blob/v1.19.0/docs/kernel-policy.md)). 6.18 is also a long-term kernel, so fixes keep coming.

Firecracker's configurations are written for Amazon Linux's kernel, and it does not promise that they work with sources from kernel.org. That is one reason why `build.sh` compares the result with what we asked for, and why the container conformance suite has to pass on a new kernel before it is released.

## What Kild changes

- **No modules.** Firecracker's configuration has nothing built as a module, so nothing is lost. `build.sh` stops if a new one has: with modules off, Kconfig would build it in without a word.
- **vsock loopback stays off.** With it a workload could connect to `kild-init` through CID 1.
- **More nftables** and the matches that `iptables` in images uses most; cgroup v2 only; pressure information (PSI) on.
- **Less to attack.** No `/dev/mem`, `/proc/kcore`, kexec, hibernation, debugfs, SysRq, NFS, XFS, squashfs or erofs. BPF is for root only and always compiled. Memory is cleared when it is allocated. Most of it comes from the kernel's own [`hardening.config`](https://github.com/gregkh/linux/blob/v6.18.70/kernel/configs/hardening.config), without the parts that cost much speed.
- **Address randomisation** (KASLR) works on arm64 when the processor has random number instructions. On amd64 it is on but does nothing: the offset is chosen by the loader inside a compressed kernel, and Firecracker starts an uncompressed one.

Compared with: [Kata's fragments](https://github.com/kata-containers/kata-containers/tree/main/tools/packaging/kernel/configs/fragments) (one file per topic, checked after merging, Landlock, stack protection) and [E2B's kernels](https://github.com/e2b-dev/fc-kernels) (no modules, no vsock loopback, nftables, TUN).

## Updating

1. A new 6.18.x: take the version from [kernel.org](https://www.kernel.org) and its checksum from [sha256sums.asc](https://cdn.kernel.org/pub/linux/kernel/v6.x/sha256sums.asc), and change `VERSION` and `SHA256` in `build.sh`.
2. A new Firecracker: copy the three base files from its tag, and correct the tag in this file.
3. Push. If a setting did not end up as asked, the build stops and names it.
4. Push a tag `microvm-guest-v<version>`, then put the new addresses and checksums into `core/helpers/manifest.json`.

Two builds with the same gcc give the same file: date, user and host are fixed. Another gcc gives another file, because its version is part of the kernel.

## Licences

- **Linux** is GPL-2.0 (with the system call exception). Whoever gives the kernel away has to give its source too, so each release holds the exact source archive, the final configuration and a link to this folder at the commit it was built from. Keep all three when you mirror a release.
- **The base configurations** come from [Firecracker](https://github.com/firecracker-microvm/firecracker), Copyright Amazon.com, Inc. or its affiliates, under the [Apache License 2.0](https://www.apache.org/licenses/LICENSE-2.0). They are unchanged here.
