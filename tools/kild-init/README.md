# kild-init

The first process (PID 1) of a Kild microVM, and the agent its host talks to over vsock. `c/microvm` is the host's side; [`proto/kild/guest/v1/guest.proto`](../../proto/kild/guest/v1/guest.proto) is what they say. A workload must not be able to tell that it runs in a VM and not in a container of `c/container`, so its process, its volumes, exec, files and port forwarding follow `plugins/container/container` and `sdk/go/fsroot`.

One static binary, threads and blocking I/O. It runs no other program and needs nothing in the image.

## How it boots

It is `/init`, the only file of the initramfs. The kernel needs overlayfs, ext4, cgroup v2, vsock and virtio built in, and `reboot=k` on the x86_64 command line.

1. Mounts proc, sysfs, devtmpfs, cgroup v2 and a tmpfs, makes the tmpfs its root (`pivot_root` does not work from an initramfs), and listens on vsock port 1024. Only the host (CID 2) is answered.
2. **Configure** and **FileData**: kept until the next step.
3. **Prepare**: sysctls and network (rtnetlink), `/dev/vda` (the image, read-only) under `/dev/vdb` (writable) as an overlay, `/dev/vdc` onwards as the volumes, the user out of the image, new volumes filled, file mounts, the workload's cgroup.
4. **Start**: kild-init runs itself again in a new pid namespace and in the workload's cgroup. That process makes the other namespaces and the mounts, pivots into the overlay, drops its rights and becomes the workload. An error before that is the answer to Start.
5. The workload ends: exec sessions end, volumes are synced and unmounted, the output is drained (the host has read its end and hung up), **Exited** is sent, the host hangs up (2 s at most), the VM turns itself off.

Prepare and Start can be sent again by a host that was replaced: they are answered again and do nothing twice.

| File | What is in it |
|---|---|
| `boot.rs` | the first steps, and `--serve` |
| `server.rs`, `conn.rs`, `frame.rs` | connections, one thread each; messages and their limits |
| `vm.rs` | the control connection and the VM's life |
| `setup.rs`, `fill.rs`, `net.rs`, `users.rs`, `mounts.rs`, `cgroup.rs` | Prepare |
| `spawn.rs`, `child.rs` | starting and reaping processes; the process that becomes a program |
| `exec.rs`, `dial.rs`, `files.rs`, `output.rs` | the other connections |
| `sys.rs` | every system call std has no name for |

## Build and test

```sh
cargo build --release --target x86_64-unknown-linux-musl    # and aarch64-unknown-linux-musl
cargo test --target x86_64-unknown-linux-musl               # on Linux: everything
cargo test                                                  # elsewhere: what needs no kernel
```

On a system without a musl linker, `CARGO_TARGET_X86_64_UNKNOWN_LINUX_MUSL_LINKER=rust-lld` (and the same with `AARCH64`) links with the one Rust brings.

`guest.binpb` is the contract as a descriptor set; `just gen` writes it, and `build.rs` turns it into Rust without protoc. `testdata/golden.json` holds the bytes of a few messages (protobuf only, without the length in front); the host's Go tests read the same file.

`kild-init --serve <socket> [--root <directory>]` is the same server on a unix socket, with the workload as an ordinary child process, for tests of the host's side. There are no mounts, namespaces, volumes, users or cgroups, file mounts are written below the directory, and the program ends when the VM would. PID 1 never reads its arguments, so a VM cannot get there.

## Threat model, from the inside

1. The boundary is the VM. A workload that takes over kild-init has its own VM and nothing more; the host believes nothing that comes out of it.
2. The host is trusted, and still every length is checked before memory is taken: 4 MiB a message, 64 MiB of file mounts, 64 requests at once. The host trusts nothing here and takes less: one chunk and a little for data, 64 KiB for every other answer, 3 MiB and 20,000 entries for a listing (`plugins/container/microvm/wire.go`). An answer that grows has to stay below that.
3. The workload is not trusted: it cannot reach the vsock port, use up kild-init's memory, write to its program, or lead a file call out of its root with a link.
4. A bad request ends in an answer. A panic stays in its thread; PID 1 goes on.
5. Variables and file contents are never logged or put into an error.
