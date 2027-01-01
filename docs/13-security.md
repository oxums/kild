# Security

## Threat model

Users are friends and a small team (D4): semi-trusted people running arbitrary code and arbitrary builds on a host that also runs the control plane. The goals are:

- one user cannot read another workspace's secrets, data or logs;
- a user cannot take over the host through an option they are allowed to set;
- a compromised or buggy app cannot reach the control plane;
- a compromised component cannot weaken the rules the core enforces.

Strangers running hostile code are out of scope for the default configuration, but the levers to handle them exist: a per-project **trust level** that forces `c/gvisor` or `c/microvm`, and isolated builders.

## Lessons from comparable tools

The security advisories reviewed for Coolify, Dokploy and Portainer fall into a few groups, and each one maps to a rule here.

| What went wrong elsewhere | Kild's rule |
|---|---|
| Shell commands built by joining strings, leading to command injection | Typed RPC with argument arrays everywhere. No `sh -c` with user input, in the core or in components |
| Compose options filtered with a blocklist that kept being bypassed (`volumes_from`, includes, profiles, the Docker socket) | The workload spec is an allowlist. Compose is parsed fully first, then converted; anything the spec cannot express is dropped and reported |
| Missing per-team checks, so one team could read or change another's resources | One `can()` function at the data-access layer, keyed by workspace and project |
| Server-side request forgery through webhook, git and registry URLs | One outbound client for all user-supplied URLs: resolve, pin the address, refuse private and metadata ranges unless an admin allows them, never follow redirects into them, never send stored credentials to a host the user typed |
| Password reset over a forgeable request; reset links built from a request header | State changes need a CSRF token; a link in a mail is built from `server.public_url` only, and without it none is sent. It works once, its secret is stored as a hash, and the answer is the same for every address (D435, `TestForgottenPassword`) |
| "First to register becomes admin" | A one-time setup token printed by the installer |
| Secrets in build logs and failure notifications | Redaction in the log pipeline and in notifications |
| A world-writable config directory left by the installer | The installer sets ownership and modes explicitly, and the doctor page checks them |

## Workload defaults (`c/container`)

- A user namespace per workload.
- All capabilities dropped, then a small set added back.
- No new privileges; the default seccomp profile; AppArmor or SELinux where present.
- cgroup v2 limits for CPU, memory (with swap capped), pids and IO.
- A tmpfs `/tmp`. A read-only root filesystem as an option.
- No Docker socket anywhere.

What a non-admin can never set, because the spec has no field for it: privileged mode, extra capabilities, devices (a number of GPUs is the one exception, see below), host network, PID, IPC or user namespaces, host-path mounts, `volumes_from`, security profile overrides, arbitrary sysctls.

Runtimes need prompt patching: container runtimes have had escape bugs in each of the last two years. Kild pins runtime versions per release and the update channel carries runtime fixes.

## Network

See [06-networking.md](06-networking.md). In short: one network per environment, default-deny to the host, control plane, component sockets, metadata addresses and other environments. These rules are in the core's own nftables table, not in any component.

The one opening is the per-project flag "Reachable from other environments" (D14). It only ever joins environments of the same project, never includes environments created from fork pull requests, and is audited. With it on, a staging or PR workload can reach production services, so a compromised preview is a path to production data; the toggle says this before it is confirmed.

## Builds

- Builds run through a shared BuildKit daemon with cache scopes that never cross workspaces.
- Secrets reach builds only as secret mounts.
- Builds have no access to project private networks.
- Fork pull requests build without secrets and without a cache.
- For a higher trust level, a builder can run inside `c/gvisor` or `c/microvm` (P4).

## Privilege separation

| Process | Runs as | Notes |
|---|---|---|
| `kild server` | An unprivileged user | systemd sandboxing: no new privileges, read-only system, private temp, empty capability set, restricted address families, a system call filter |
| `kild agent` | root | A narrow typed API on a unix socket with mode 0600 and peer credentials checked. It has no "run this command" call. A check of "How to fix" is named by its id, and the agent's own code says what that starts (D399) |
| Components | Their own user each | systemd sandboxing and a per-component token. Extra privileges are declared in the manifest and approved by an admin at install |
| Remote agents | root on their node | Mutual TLS with short-lived certificates issued by the server at join time (D350). The node opens the connection, to the node port or through the dashboard's HTTPS address (D425), and can only join, renew, answer on it, say that TCP does not get through, have WireGuard's packets carried and pull the images it runs; what it says is treated as untrusted, and so is whatever carries the connection |

## Component trust

- Native libraries are never loaded into the server or the agent (D2). They load in a shim host process with the privileges of an ordinary component.
- Components are verified by signature and digest before they run. Unsigned components need an explicit admin setting.
- A component cannot remove the core's network rules, read another component's configuration, or see secrets it was not handed in `Configure`.
- External components receive only the secrets their instance config contains.

## Dashboard

- The dashboard should be served on a different registrable domain from user apps, or at minimum use host-only cookies. The setup wizard checks this and warns.
- A strict content security policy with no inline script.
- Log output is rendered as text, with colour codes handled by a safe parser.
- Sessions use SameSite cookies plus CSRF tokens on every state change.
- Rate limits per address and per account on sign-in and token use.
- PR preview domains use a wildcard zone that shares no cookies with production.

## Shell access

See the SSH gateway in [06-networking.md](06-networking.md). Access is checked per session and per channel, every session is audited, and agent forwarding is off.

## Superuser setup

A service's superuser setup (D77, [templates.md](templates.md#superuser-setup)) reads an admin login or a setup link from its variables, its logs or a command. Those values open the whole app, so:

- reading them needs **edit** on the environment, as the database explorer and the shell do; a viewer gets a 403 that says so;
- the values travel only in the answer to `GET /v1/resources/{id}/superuser?reveal=true` or `POST …/superuser/run`: never in live events, activity, notifications, URLs or the browser's storage; without `reveal` the answer says only which fields were found;
- every reveal and every run is in the audit log (`superuser.revealed`, `superuser.command_run`) with the source, the fields and the command, never the values or the output;
- sealed variables are never shown, here as everywhere;
- stored logs stay redacted: a log source matches the raw lines in memory as they arrive, before redaction, and keeps only the matched values of the newest deployments, in memory;
- a command runs only when a person clicks Run (or `kild superuser --run`), with `superuser.command.timeout` and `superuser.command.max_bytes`; lookups and runs are rate limited per user (`superuser.rate.*`).

## Virtual machines

Whoever may talk to Incus' socket is root on the host: Incus gives an instance any directory or device of the host that is asked for. So (D368):

- Only `c/kvm` in the agent opens the socket. The server never does, and no API passes anything through to it.
- It works in a project of its own that is restricted: no host directories, no raw configuration, images from one server only. It lists and touches only instances with Kild's labels.
- Configuration keys and devices come from a fixed list in one function. What a person gives (cloud-init, keys, names, sizes) is a value there and never a key; tests send hostile input in every field and compare the whole request.
- An archive is imported with Kild's own configuration, and the machine is checked before it can start.
- The guest may send from its own address only, as every workload.
- A person who may deploy in an environment may open the console and is on the machine's own login prompt. Kild knows no password of it.
- `cloudInit` is part of the environment's document and is not sealed: put no secrets in it.

**Its screen** (D396) goes from the machine's display server to one browser, and the machine is taken for hostile there:

- The server passes on four kinds of connection (control, picture, input, pointer) and closes every other one: no sound, no USB, no folders. A connection says what it is in its first bytes, before anything of it reaches the machine.
- The browser's viewer leaves out clipboard, sound and files, and has a limit for the memory of the screen itself (`ui.vm_display.max_pixels`), checked before the memory is taken. The pictures that are drawn on it are not counted: a machine that broke out of its own QEMU could still freeze this one tab, and nothing outside it.
- It needs the role that the terminal needs, is checked again every `vm.display.check_interval`, and ends when the role, the sign-in or the terminal switch goes. Only the person who opened it can connect to it, from Kild's own page. Opening, closing and pictures are in the audit log; what was typed is not.
- Everything waits for the slower side, and a viewer that takes nothing for `vm.display.write_timeout` is disconnected. The server keeps no picture.

## GPUs

A card's driver runs in the host's kernel, and a container that has the card talks to it directly. No namespace closes a hole in it, and gVisor filters the calls without taking them away. So GPUs are for projects whose code you trust (D381):

- Off for every backend and every project until an admin turns them on.
- A spec has a number of cards and a model, never a device. Which devices that means is decided on the machine, by `core/gpu`, and the container's cgroup refuses all others, whatever rights a program in it may win.
- One card, one container, over all backends of the machine. A card is free when the last process of its container is gone, and not before (D447). The kernel says so by the whole path of the container's cgroup, so nobody else can keep a card taken with a process of their own.
- From NVIDIA's device file only known things are taken: the card's own devices, the driver's files (read-only), and hooks that run in the container's namespaces with a clean environment. The file, those programs and every folder on the way to them have to belong to root and be closed to everybody else (D446).
- AMD's and Intel's cards need no file and no program of the machine, so nothing of the kind is taken from there (D460). A container gets its card's render node, never the one that drives a screen. AMD's cards share a second device, `/dev/kfd`, which only lets a process use a card whose render node it may open. Kild's own nodes for this are in `/dev/kild-gpus`, a folder that only root may enter.
- NVIDIA's container toolkit before 1.19.1 is refused, because a prepared image can take over the host through it (D445). Keep it and the driver up to date; NVIDIA's bulletins are at [github.com/NVIDIA/product-security](https://github.com/NVIDIA/product-security).
- No variable of a service or an image gives anybody a card (D448).
- No build gets a card or another device of the machine (D448): Kild starts its BuildKit with `--cdi-disabled`, and only an admin can take that back, in `daemonExtraArgs`. Whoever sets `buildkitAddress` to a BuildKit of their own decides it there: that one needs `[cdi] disabled = true` in its `buildkitd.toml`, because this part of BuildKit is on by default.
- What a service leaves in a card's memory is cleared by the driver before the next one gets it. NVIDIA's open kernel module, `i915` and `xe` do so by default, and `amdgpu` does from Linux 6.10 on, read in their source ([36-p4b-build.md](36-p4b-build.md), [nvidia-scrub] and [linux-gpu]) and not tried.
- **An older `amdgpu` leaves a part of it**: what a service drew, or calculated with Vulkan or OpenCL. What ROCm had is cleared, and from 5.18 on everything is on cards with error correction. The newest kernels of RHEL 9 and 10 have the newer driver, read in CentOS Stream. Where memory is left, the card's line in Test connection warns and has the command for a newer kernel. Until then give such a card only to services that may see each other's data.
- AMD's old driver `radeon` clears nothing, so Kild does not give out its cards. NVIDIA's closed driver, which cards up to Volta need, cannot be read, so nobody here knows what it does.
- A container with a card can read the names of the machine's other cards. It cannot open them.

## AI surfaces

- Logs, variables and file contents returned to a model are untrusted data and are marked as such.
- Secrets are redacted before they reach a model.
- The assistant cannot apply changes; it can only stage them. What has no draft (projects, environments, dashboards, monitors, saved queries, deleting errors and volume snapshots) needs the user's click on a card with exactly those arguments.
- A mention gives no rights: it is looked up as the person who asks, and what they may not see reaches the model as gone, like what was deleted. Names and summaries go to the model as JSON data in the context block, never as text of their own (D453).
- MCP sessions carry scopes, and destructive tools need confirmation.
- Coding workspaces have a restricted egress allow-list and a token scoped to one project. A person can open one more host for one task (D386): one exact name, public addresses only, checked by the network at every answer of the name server. It closes when the task ends, and the next sandbox with the same address inherits nothing. When the network component does not answer at that moment or the disk is full, Kild repeats it until both do (the sandboxes' reaper). Each start of Kild compares what a sandbox was granted with what was answered, and tells the network once more. When the project's way out cannot be had at such a moment, the sandbox reaches nothing until it can. A host that the project takes off its own list (`egress.allow`) closes as well, within seconds. An allowed host opens a limited number of addresses (`egressGrantMaxAddresses` of `net/bridge`), since all workloads share the room for them. After a restart the component no longer knows which name led where: the next thing that is taken back then closes all that names opened for that sandbox, and it asks for them again. What runs in the sandbox can cause the question and cannot answer it, and no tool of the MCP server answers one. Whoever may change `coding.egress.allow` opens a host that way too, also over MCP with an admin's token: the audit log then has the change of the setting. The run of an automation asks in the same way, for a limited time and then does without (D486); when it goes on after an answer, its budget and the rights of whoever it runs as are looked at once more.
- A model may open hosts for a coding task before a person is asked (D387), when an instance admin sets `coding.access.mode` to `model`. That is a convenience with limits and no border: a text that the model reads (the command, the task, a repository's name) can talk it into a yes, and then whatever runs in the sandbox can send the repository to that one host until the task ends or somebody takes it back. What holds without the model being right: it is never asked about addresses, names of the inside or hosts where anybody can leave something (D483), it gives one exact name for one task, at most five per task, and the network still refuses private addresses. What does not hold: the lists of D483 are never whole; a well-known host may have a form that takes text from anybody; and two names behind one CDN share their addresses, so code that knows an opened address may reach another customer of that CDN there. The last one is so for a person's yes as well, since the network compares addresses.
- Sandboxes of one environment share a network and reach each other. So a limited one gets as far as another one beside it lets it, when a program in that one helps. Who needs a wall between two tasks runs them in two environments.
- What a limited sandbox can still give away: anything to a host on the list that takes uploads, and a little in the names that it looks up, since the resolver asks the name servers of the internet for every name.

## Supply chain

- Releases are signed, with a software bill of materials and build provenance.
- Self-update verifies the signature before replacing the binary.
- Helper binaries and component packages are pinned by digest.
- Templates pin image digests on import where possible, and the gallery shows the source of every template.

## Known limits, stated honestly

- Hardened containers are not a strong boundary against a determined attacker with a kernel exploit. That is what `c/gvisor` and `c/microvm` are for ([35-microvm-security.md](35-microvm-security.md) says what a microVM stops and what stays open).
- Isolates in the function tier are not a security boundary.
- "High availability" on one node survives a crashed process, not a dead host.
- Redaction cannot catch a secret an app transforms before printing.
- PVM is weaker isolation than hardware virtualisation.
