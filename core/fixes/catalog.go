package fixes

import "github.com/oxums/kild/core/initsys"

// The built-in catalog. Order matters: the first match wins, so specific
// patterns come before generic ones (inotify before disk full, a missing OCI
// runtime before a missing entrypoint). Sources for the messages and fixes are
// in docs/01-decisions.md (D146); the samples each pattern must match, and the
// texts it must not, are in fixes_test.go.

// Commands follow this host's init system (D194): systemctl and journalctl
// under systemd, rc-service, sv or service and a log file elsewhere.
var (
	host         = initsys.Host()
	restartKild  = host.Restart("kild")
	restartAgent = host.Restart("kild-agent")
	_, agentEnv  = host.SetEnv("kild-agent", "HTTPS_PROXY=http://<proxy>:<port>")
)

// microvms is the guide about c/microvm; its Troubleshooting has every message.
const microvms = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/microvms.mdx"

// buildLimits is the guide about what a build may use; its Troubleshooting has every message.
const buildLimits = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/build-limits.mdx"

// buildMachines is the guide about other processors; its Troubleshooting has every message.
const buildMachines = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/build-machines.mdx"

const warm = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/warm-sandboxes.mdx"

// platformGuide says how to find an image for this CPU, and what else to do.
const platformGuide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/riscv64.mdx#images-without-a-build-for-your-processor"

// buildCache is the guide about the build cache; its Troubleshooting has every message.
const buildCache = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/build-cache.mdx"

const registryGuide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/private-registries.mdx"

const troubleshooting = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/troubleshooting.mdx"

// distro is one command per distribution family.
func distro(deb, rpm string) []Step {
	return []Step{{Text: "Debian / Ubuntu", Command: deb}, {Text: "Fedora / RHEL", Command: rpm}}
}

func steps(s ...[]Step) []Step {
	var out []Step
	for _, x := range s {
		out = append(out, x...)
	}
	return out
}

func do(text string, command ...string) []Step {
	if len(command) == 0 {
		return []Step{{Text: text}}
	}
	out := []Step{{Text: text, Command: command[0]}}
	for _, c := range command[1:] {
		out = append(out, Step{Command: c})
	}
	return out
}

// nodesGuide is the user guide's page on nodes; its Troubleshooting section
// lists the messages below and more.
const gpusGuide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/gpus.mdx"
const nodesGuide = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/nodes.mdx"

// machines is the guide about virtual machines; its Troubleshooting has every message.
const machines = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx"

var builtin = []Pattern{
	// ---- virtual machines (D368). Their texts quote Incus, whose words the
	// generic patterns (disk full, KVM) would take for something else ----
	{Match: `Incus is not installed on this server|Incus is version \S+ here, and Kild needs`, Hint: Hint{
		Code: "incus_missing", Title: "This server needs a newer Incus", Docs: machines + "#what-the-machine-needs",
		Why:   "Virtual machines run on Incus. The packages of Debian and Ubuntu are older than what Kild needs, so take the ones of the Incus project.",
		Steps: do("Install it as the guide shows, then look again with Test connection in Settings, Components, kvm", "incus version"),
	}},
	{Match: `Incus does not answer on `, Hint: Hint{
		Code: "incus_down", Title: "Incus does not answer", Docs: machines + "#the-server-cannot-run-machines",
		Why:   "It is stopped, or listens on another socket. Virtual machines that run go on running meanwhile.",
		Steps: do("Start it, and see what it says", host.Hint("start", "incus"), "sudo journalctl -u incus -n 50 --no-pager"),
	}},
	{Match: `cannot run virtual machines yet: KVM is missing`, Hint: Hint{
		Code: "vm_kvm_missing", Title: "This server has no KVM", Docs: machines + "#the-server-cannot-run-machines",
		Why: "Virtual machines need the processor's virtualization. It is off in the firmware, or this is a cloud server whose provider allows no VMs inside.",
		Steps: steps(
			do("Load the module, and have Incus look again: it looks only when it starts", "sudo modprobe -a kvm kvm_intel kvm_amd; ls -l /dev/kvm", host.Restart("incus")),
			do("If /dev/kvm is still missing, turn virtualization on in the firmware, or ask the provider for nested virtualization"),
		),
	}},
	{Match: `Incus' storage is full|there is not enough room in the storage pool`, Hint: Hint{
		Code: "vm_storage_full", Title: "The storage pool of the virtual machines is full", Docs: machines + "#a-machine-does-not-start",
		Why:   "The disks of machines, their snapshots and the downloaded systems share one pool.",
		Steps: do("See what is left, then delete snapshots or machines you do not need, or make the pool larger", "sudo incus storage list", "sudo incus storage info default"),
	}},
	{Match: `This machine ran before, and Incus on this server has no machine of it any more`, Hint: Hint{
		Code: "vm_gone", Title: "The virtual machine is not there any more", Docs: machines + "#a-machine-does-not-start",
		Why:   "It ran before, so Kild does not start an empty one in its place. It was deleted with Incus' own tools, or the component now uses another project.",
		Steps: do("See whether it is in another project. If it is gone, restore a backup of it (Backups, Restore)", "sudo incus list --all-projects"),
	}},
	// ---- services and volumes on several nodes (D356). Their texts name what
	// happened and may quote a generic error, so they come first ----
	{Match: `which copy is the right one|Kild forgot which machine writes volume|Kild does not know which machine has the current data|ever used the volume, so its word alone`, Hint: Hint{
		Code: "volume_copy_unclear", Title: "Kild does not know which copy of the volume to use",
		Why: "Two machines have the volume, or the only one that answers may have an older copy. This happens when Kild's own database was restored from an older backup. Nothing starts with the volume until you choose, so no data is lost.",
		Steps: steps(
			do("Start every machine that may have it, and see which copies there are", "kild volumes move <volume> --plan"),
			do("Go on with the copy that has the right data", "kild volumes move <volume> --to <node> --use-copy"),
		),
		Docs: nodesGuide + "#a-lost-node",
	}},
	{Match: `so the data of volume [^\n]+ cannot be copied from it|was used before and is on no machine that answers`, Hint: Hint{
		Code: "volume_node_lost", Title: "The machine with this volume's data does not answer",
		Why: "The newest data is on that machine only. Its service waits for it, because with an empty volume it would look like its data is gone.",
		Steps: steps(
			do("Start that machine. On it, see whether Kild's agent runs", "sudo kild agent status"),
			do("If it is gone for good, start from the last backup on another machine", "kild volumes move <volume> --to <node> --from-backup"),
		),
		Docs: nodesGuide + "#a-lost-node",
	}},
	{Match: `has a copy of volume [^\n]+ that may hold data nothing else has`, Hint: Hint{
		Code: "volume_old_copy", Title: "That machine still has a copy of its own",
		Why: "The copy was left there when the volume went on elsewhere without it. It may hold changes that are nowhere else, so Kild never writes over it by itself.",
		Steps: steps(
			do("If its data is the right one, go on with it", "kild volumes move <volume> --to <node> --use-copy"),
			do("If you do not need it, delete it for good", "kild volumes delete-copy <volume> <node>"),
		),
		Docs: nodesGuide + "#moving-a-volume",
	}},
	{Match: `nothing went from [^\n]+ to [^\n]+ for |no space left on this machine for the volume`, Hint: Hint{
		Code: "volume_copy_stopped", Title: "The volume could not be copied to the other machine",
		Why: "The other machine's disk is full, or a disk or the network between the two hangs. The volume is where it was, with all of its data.",
		Steps: steps(
			do("On the other machine: is there room?", "df -h /var/lib/kild-agent"),
			do("Free what unused images take there", "sudo kild agent images prune"),
			do("Do the machines reach each other?", "kild nodes mesh"),
			do("Then start the move again", "kild volumes move <volume> --to <node>"),
		),
		Docs: nodesGuide + "#moving-a-volume",
	}},
	{Match: `No machine[^\n]* can run it now[^\n]* needed, and it (only )?has `, Hint: Hint{
		Code: "no_gpu_fits", Title: "No machine has a GPU free for it",
		Why: "Each GPU belongs to one service at a time, and those that fit have one. The deployment waits and starts by itself once one is free.",
		Steps: steps(
			do("See every GPU and who has it", "kild gpus"),
			do("Stop or delete a service that has one, or choose another GPU, or fewer, in this service's Settings, Resources"),
		),
		Docs: gpusGuide + "#a-service-waits-for-a-gpu",
	}},
	{Match: `No machine[^\n]* can run it now`, Hint: Hint{
		Code: "no_node_fits", Title: "No machine fits this service",
		Why: "Every machine was ruled out, each for the reason beside its name. The deployment waits and starts by itself once one fits.",
		Steps: steps(
			do("See the reason for each machine", "kild nodes where"),
			do("Free memory on one, or change Where it runs in the service's Settings, Resources"),
		),
		Docs: nodesGuide + "#where-services-run",
	}},
	// ---- nodes and the network between them ----
	{Match: `\bnode [^\n]+ (has been unreachable since|has never connected)`, Hint: Hint{
		Code: "node_unreachable", Title: "The server does not hear from this node",
		Why: "The machine is off or offline, Kild's agent on it does not run, or a firewall keeps it from the server's node address. What runs there keeps running.",
		Steps: steps(
			do("Start the machine. On it, see whether the agent is connected, and why not", "sudo kild agent status"),
			do("If the machine is gone for good, see what only it has before you remove it", "kild nodes show <node>"),
		),
		Docs: nodesGuide + "#a-lost-node",
	}},
	{Match: `kild nodes mesh test server `, Hint: Hint{
		Code: "node_no_path", Title: "The server and this node do not reach each other",
		Why: "They talk over WireGuard, usually on UDP port 51871. A firewall in between, a missing WireGuard or a machine that is off stops it.",
		Steps: steps(
			do("See every path, and the fix beside each broken one", "kild nodes mesh"),
			do("Open the port on both machines, and in your provider's firewall", "sudo ufw allow 51871/udp"),
		),
		Docs: nodesGuide + "#the-network-between-machines",
	}},
	// ---- the OCI runtime (runc, crun) creating the container ----
	{Match: `mounting "?sysfs"? to rootfs at "?/sys"?[^\n]*(operation not permitted|permission denied)`, Hint: Hint{
		Code: "sysfs_mount_denied", Title: "The container runtime could not mount /sys",
		Why: "runc may only mount a fresh sysfs when the container owns its network namespace. A workload with a user namespace in a network namespace the host made (net/bridge) is refused. Kild binds the host's /sys read-only there since D135; an older Kild, or runc inside an unprivileged LXC/Incus container, still hits it.",
		Steps: steps(
			do("Update Kild, then deploy again", "sudo kild update"),
			do("Or switch to crun, which Kild prefers when it is installed, and restart the agent"),
			distro("sudo apt-get install -y crun && "+restartAgent, "sudo dnf install -y crun && "+restartAgent),
		),
		Docs: "https://github.com/opencontainers/runc/issues/2826",
	}},
	{Match: `mounting "?proc"? to rootfs at "?/proc"?[^\n]*(operation not permitted|permission denied)`, Hint: Hint{
		Code: "proc_mount_denied", Title: "The container runtime could not mount /proc",
		Why: "A container gets a new /proc only where the /proc around it has no covered parts. For a build on the server, Kild's service covered some when an older installer wrote it. Otherwise Kild's agent runs inside a container (LXC, Incus, Docker) that does not allow nesting.",
		Steps: steps(
			do("A build on the server: take the two lines that cover parts of /proc out of Kild's service, and restart it. What they protect is root's, and the server is not root", `sudo sed -i '/^ProtectKernel\(Tunables\|Logs\)=/d' /etc/systemd/system/kild.service && sudo systemctl daemon-reload && `+restartKild),
			do("Incus/LXD host: allow nesting for the container Kild runs in, then restart it", "incus config set <container> security.nesting=true && incus restart <container>"),
			do("Proxmox: turn on Options › Features › Nesting for the CT and restart it. Or run Kild's agent on the host or a VM."),
		),
	}},
	{Match: `exec: "(runc|crun|runsc)": executable file not found|\b(runc|crun|runsc): (executable file not found|not found|no such file)|unknown or invalid runtime name|(containerd-shim-[a-z0-9-]+|failed to start shim)[^\n]*(executable file not found|not found|no such file)`, Hint: Hint{
		Code: "oci_runtime_missing", Title: "The container runtime is not installed",
		Why: "containerd (or Docker) was told to start containers with an OCI runtime or shim that is not on this node.",
		Steps: steps(
			do("Install runc and crun, then restart the agent"),
			distro("sudo apt-get update && sudo apt-get install -y runc crun && "+restartAgent, "sudo dnf install -y runc crun && "+restartAgent),
			do("Using gVisor? Install runsc from gvisor.dev/docs/user_guide/install and run Settings › Doctor again."),
		),
	}},
	{Match: `(containerd\.sock|/run/containerd/)[^\n]*(connection refused|no such file or directory)|failed to dial "?/run/containerd`, Hint: Hint{
		Code: "containerd_down", Title: "containerd is not running",
		Why: "The container backend talks to containerd over its socket and nothing answers there: containerd is stopped, crashed, or not installed.",
		Steps: steps(
			do("Start it and keep it on at boot", host.Hint("enable", "containerd")),
			do("If it does not stay up, read why", host.Logs("containerd", 100)),
		),
	}},
	{Match: `sandbox is not running`, Hint: Hint{
		Code: "gvisor_sandbox_dead", Title: "This gVisor sandbox's process is already gone",
		Why: "gVisor's sandbox process died (a failed start or a crash), so runsc can no longer signal it and the stop-then-delete fails. Kild before 0.1.2 gave up there instead of deleting the task as it is (D147).",
		Steps: steps(
			do("Update Kild: it then deletes dead gVisor tasks by itself", "sudo kild update"),
			do("Or remove the dead tasks of starts that never ran, then delete again in Kild", `sudo sh -c 'ns=kild-gvisor; for id in $(ctr -n "$ns" tasks ls | awk "NR>1 && \$3==\"STOPPED\" {print \$1}"); do ctr -n "$ns" containers info "$id" | grep -q "\"kild.started-ms\"" && continue; ctr -n "$ns" tasks delete "$id"; done'`),
		),
	}},
	{Match: `Cannot connect to the Docker daemon|(docker|podman)\.sock[^\n]*(connection refused|no such file|permission denied)`, Hint: Hint{
		Code: "docker_down", Title: "Docker or Podman is not reachable",
		Why: "The c/docker backend cannot reach the daemon's socket: the daemon is stopped, or Kild's user may not use the socket.",
		Steps: steps(
			do("Docker: start it", host.Hint("enable", "docker")),
			do("Podman: start its API socket", "sudo systemctl enable --now podman.socket"),
			do("Permission denied: let Kild's user use the socket, then restart Kild", "sudo usermod -aG docker kild && "+restartKild),
		),
		Docs: "https://docs.docker.com/engine/install/linux-postinstall/",
	}},
	{Match: `(newuidmap|newgidmap|uid_map|gid_map|setgroups)[^\n]*(operation not permitted|permission denied)|userns_create|unshare[^\n]*operation not permitted|user namespaces? (are|is) (not (permitted|allowed|enabled|supported)|disabled)|max_user_namespaces`, Hint: Hint{
		Code: "userns_denied", Title: "User namespaces are blocked on this host",
		Why: "Kild runs workloads in user namespaces (root in the container is not root on the host). Ubuntu 23.10+ blocks unprivileged user namespaces through AppArmor (kernel.apparmor_restrict_unprivileged_userns=1), some hosts set user.max_user_namespaces=0, and nested containers often forbid them.",
		Steps: steps(
			do("See which one applies", "sysctl kernel.apparmor_restrict_unprivileged_userns user.max_user_namespaces; sudo dmesg | grep -i userns | tail -n 5"),
			do("Allow user namespaces again (the setting is kept across reboots)", "printf 'user.max_user_namespaces=15000\\nkernel.apparmor_restrict_unprivileged_userns=0\\n' | sudo tee /etc/sysctl.d/60-kild-userns.conf && sudo sysctl --system"),
			do("Then restart the agent", restartAgent),
		),
		Docs: "https://discourse.ubuntu.com/t/understanding-apparmor-user-namespace-restriction/58007",
	}},
	{Match: `no subuid ranges|cannot find mappings for user|not enough (uids|gids)|insufficient (uids|gids)|/etc/sub[ug]id`, Hint: Hint{
		Code: "subuid_missing", Title: "No subordinate user IDs for the container user",
		Why: "Rootless containers map their users onto a range of the host's user IDs listed in /etc/subuid and /etc/subgid. The user running them has no range, or one too small.",
		Steps: steps(
			do("Give the user a 65536-ID range (replace USER)", "sudo usermod --add-subuids 100000-165535 --add-subgids 100000-165535 USER"),
			do("Podman: then apply it", "podman system migrate"),
		),
		Docs: "https://docs.docker.com/engine/security/rootless/troubleshoot/",
	}},
	{Match: `apparmor="?DENIED|apparmor failed to apply profile|error loading seccomp filter|seccomp[^\n]*(not supported|invalid argument|failed)`, Hint: Hint{
		Code: "lsm_denied", Title: "AppArmor or seccomp blocked the container",
		Why: "The runtime could not apply the container's security profile, or the profile denied what the workload did. Common in nested containers, where the outer one hides /proc/self/attr, and on kernels built without seccomp.",
		Steps: steps(
			do("Read the denial", "sudo dmesg | grep -iE 'apparmor|seccomp' | tail -n 20"),
			do("Make sure AppArmor runs on the host", host.Hint("enable", "apparmor")),
			do("Nested container: run Kild's agent on the host or in a VM, or allow nesting in the outer container."),
		),
	}},
	{Match: `cgroup mountpoint does not exist|no cgroup mount found|cgroups? v1[^\n]*not supported|requires cgroup v2|cgroup2[^\n]*not mounted`, Hint: Hint{
		Code: "cgroup_v1", Title: "This host uses cgroup v1",
		Why: "Kild's resource limits need the unified cgroup v2 hierarchy, which every current distribution uses by default. This host boots with cgroup v1 (or a hybrid layout).",
		Steps: steps(
			do("Check: this prints cgroup2fs on a v2 host", "stat -fc %T /sys/fs/cgroup"),
			do("Fedora / RHEL: switch to v2 and reboot", "sudo grubby --update-kernel=ALL --args=systemd.unified_cgroup_hierarchy=1 && sudo reboot"),
			do("Debian / Ubuntu: add systemd.unified_cgroup_hierarchy=1 to GRUB_CMDLINE_LINUX in /etc/default/grub, then", "sudo update-grub && sudo reboot"),
		),
		Docs: "https://docs.kernel.org/admin-guide/cgroup-v2.html",
	}},
	{Match: `(memory\.max|memory\.limit_in_bytes|pids\.max|cpu\.max|cgroup\.subtree_control)[^\n]*(no such file|permission denied|operation not permitted|invalid argument|device or resource busy)|cannot set (memory|pids|cpu) limit|controller "?(memory|cpu|pids|io|cpuset)"?[^\n]*not (available|enabled|supported)|kernel does not support (memory|swap|cpu)`, Hint: Hint{
		Code: "cgroup_controller", Title: "A cgroup controller Kild needs is off",
		Why: "Kild sets memory, CPU and process limits through cgroup controllers. One is not enabled on this kernel (Raspberry Pi OS turns the memory controller off by default) or not delegated to the cgroup Kild's agent runs in.",
		Steps: steps(
			do("See which controllers are on (memory, cpu and pids are needed)", "cat /sys/fs/cgroup/cgroup.controllers"),
			do("Raspberry Pi: turn the memory controller on and reboot", "sudo sed -i '1 s/$/ cgroup_enable=memory cgroup_memory=1/' /boot/firmware/cmdline.txt && sudo reboot"),
			do("Inside a container or a systemd slice: delegate the controllers to it (Delegate=yes), or run the agent on the host."),
		),
		Docs: "https://docs.kernel.org/admin-guide/cgroup-v2.html#controllers",
	}},

	// ---- the workload's own start ----
	{Match: `A program crashed under emulation`, Hint: Hint{
		Code: "emulator_crash", Title: "The emulator crashed, probably not your code", Docs: buildMachines + "#let-the-build-run-on-the-machines-own-processor",
		Why: "The image is for another processor than this server's, so its build steps run in QEMU. Some compilers and runtimes crash there and work on a real machine.",
		Steps: steps(
			do("Let the stage that compiles run on the server's own processor", "FROM --platform=$BUILDPLATFORM <image> AS build"),
			do("Or build the image on a machine with the right processor, for example with GitHub Actions, and deploy it from a registry"),
		),
	}},
	{Match: `building for another processor is turned off`, Hint: Hint{
		Code: "build_emulation_off", Title: "Builds for other processors are off", Docs: buildMachines + "#build-for-another-processor",
		Why:   "The service runs on another processor than this server's, and this server may only build for its own.",
		Steps: do("Turn it on where it was turned off, with the command in the message: for the server, or for this workspace, project or environment"),
	}},
	{Match: `exec format error`, Hint: Hint{
		Code: "exec_format", Title: "The image is for another CPU architecture",
		Why: "The start command is a program built for a different CPU (an amd64 image on an arm64 server, or the reverse), or a script without a #! line.",
		Steps: steps(
			do("Compare the server's CPU with the image's", "uname -m"),
			do("Pick an image (or tag) built for this CPU, set the service's architecture to one the image has and turn on emulation for it on a machine: Settings, Nodes, the machine, Processors"),
			do("A script? Its first line must be an interpreter, such as #!/bin/sh"),
		),
		Docs: "https://forums.docker.com/t/standard-init-linux-go-190-exec-user-process-caused-exec-format-error/49368",
	}},
	{Match: `illegal instruction|\bSIGILL\b|exit(ed with)? (code|status):? 132\b`, Hint: Hint{
		Code: "illegal_instruction", Title: "The program needs a newer processor",
		Why: "Exit code 132 is an illegal instruction. Usually the program was built for newer CPUs than this machine's: with AVX on an old or virtual x86-64 CPU, or for the RVA23 profile on an RVA20 board.",
		Steps: steps(
			do("See what this machine's CPU can do", "lscpu"),
			do("Use an image or a tag built for older CPUs of the same kind (x86-64-v2, RVA20 or rv64gc)"),
			do("Is this a virtual machine? Set its CPU type to host, so that it gets everything the real CPU can do"),
		),
	}},
	{Match: `executable file [^\n]*not found in \$PATH|exec: "[^"]+": stat [^\n]*no such file or directory|starting container process caused: exec: `, Hint: Hint{
		Code: "exec_not_found", Title: "The start command is not in the image",
		Why: "The image has no program by that name: a typo in the custom start command, a program the image does not install, or a PATH that does not include it.",
		Steps: steps(
			do("Check the service's start command (Settings › Deploy) or the image's entrypoint and command"),
			do("Use the program's full path, or install it in the image (RUN apt-get install …)"),
		),
	}},
	{Match: `exec [^\s:]+: no such file or directory|exec user process caused: no such file or directory|/bin/sh\^M|bad interpreter`, Hint: Hint{
		Code: "interpreter_missing", Title: "The start command's interpreter or loader is missing",
		Why: "The file exists but what it needs to run does not: a script saved with Windows line endings (its #! line ends in \\r), a #! naming a shell the image lacks (bash on Alpine), or a binary built for glibc on a musl image.",
		Steps: steps(
			do("Windows line endings: convert the script (or add a .gitattributes with *.sh text eol=lf)", "sed -i 's/\\r$//' path/to/script.sh"),
			do("Check what the binary needs", "file path/to/binary"),
			do("Build Go binaries static (CGO_ENABLED=0), or use a glibc base image such as debian:stable-slim"),
		),
	}},
	{Match: `\bexec\b[^\n]*permission denied|permission denied[^\n]*\bexec\b|exit (code|status):? 126\b`, Hint: Hint{
		Code: "exec_permission", Title: "The start command may not be run",
		Why: "The file is not executable for the workload's user, or it lives on a volume mounted with noexec.",
		Steps: steps(
			do("Make it executable in the Dockerfile", "RUN chmod +x /path/to/entrypoint.sh"),
			do("Or start it through its interpreter in the start command, e.g. sh /path/to/entrypoint.sh"),
		),
	}},
	{Match: `exit (code|status):? 127\b|: command not found|\bsh: (\d+: )?[^\n]*: not found`, Hint: Hint{
		Code: "command_not_found", Title: "A command the workload runs was not found",
		Why: "The shell started but a command it was told to run is not installed in the image (exit code 127).",
		Steps: steps(
			do("Read the line above in the logs: it names the command"),
			do("Install it in the image, or fix its name in the start command"),
		),
	}},
	{Match: `The build(?:'s microVM)? ran out of memory`, Hint: Hint{
		Code: "build_out_of_memory", Title: "The build needed more memory than it may have", Docs: buildLimits + "#the-build-ran-out-of-memory",
		Why: "All steps of a build have one limit together. When they reach it, the kernel ends the process that uses the most, instead of making everything else on this machine slow.",
		Steps: steps(
			do("Raise the limit for the project: the message has the command, and Settings › Builds has the slider"),
			do("Or make the build use less: fewer parallel jobs (make -j2, GOMAXPROCS=2, cargo build -j 2) or a smaller heap (NODE_OPTIONS=--max-old-space-size=1024)"),
		),
	}},
	{Match: `This machine ran out of memory, and the kernel ended one of the build's processes`, Hint: Hint{
		Code: "build_machine_out_of_memory", Title: "The server ran out of memory during a build", Docs: buildLimits + "#this-machine-ran-out-of-memory",
		Why: "The build was within its limit, or had none, but all programs on this machine together needed more than there is. The kernel ended one of the build's.",
		Steps: steps(
			do("See what uses the memory", "free -h && ps -eo pid,comm,rss --sort=-rss | head -n 15"),
			do("Let fewer builds run at the same time: Parallel builds of the builder in Settings › Components"),
			do("Give builds a limit below what is free, so that a build ends before the machine is full: Settings › Builds"),
		),
	}},
	{Match: `nothing here can hold it to that, so nothing was built|not put (?:this build )?under its limits within|the agent only limits builds of a server`, Hint: Hint{
		Code: "build_limit_not_held", Title: "This server cannot hold a build to its limit", Docs: buildLimits + "#nothing-here-can-hold-it-to-that",
		Why: "A limit needs a cgroup of the build's own, which the kild agent makes, and a BuildKit that Kild starts itself. Without them Kild does not build at all, because a limit that does nothing is worse than none.",
		Steps: steps(
			do("Fix what the message names. Is the agent running and as new as the server?", "kild doctor"),
			do("Or build without a limit: the message ends with the command"),
		),
	}},
	{Match: `OOMKilled|oom[- ]?kill|killed by the kernel for using too much memory|exit (code|status):? 137\b|out of memory: kill`, Hint: Hint{
		Code: "oom_killed", Title: "The workload ran out of memory",
		Why: "It used more memory than its limit and the kernel killed it (exit code 137). A leak, a cache with no bound, or a limit too small for the work.",
		Steps: steps(
			do("Raise Memory limit in the service's Settings › Resources, then deploy"),
			do("Or make it use less: cap caches and heaps (Node --max-old-space-size, JVM -Xmx, Go GOMEMLIMIT) below the limit"),
		),
	}},
	{Match: `fork[^\n]*resource temporarily unavailable|cannot fork|pthread_create[^\n]*(resource temporarily unavailable|EAGAIN)|can't start new thread`, Hint: Hint{
		Code: "pids_limit", Title: "The workload hit its process limit",
		Why: "It started more processes or threads than its limit allows (or the host's kernel.pid_max/threads-max is reached).",
		Steps: steps(
			do("Look for a process or thread leak in the workload's logs"),
			do("Check the host's limits", "sysctl kernel.pid_max kernel.threads-max"),
		),
	}},

	// ---- files, disks and kernel limits ----
	{Match: `inotify[^\n]*(limit|watch|instances|no space left)|too many (inotify|watches)|ENOSPC[^\n]*watch|fs\.inotify`, Hint: Hint{
		Code: "inotify_limit", Title: "The host ran out of file watches",
		Why: "Programs that watch files (dev servers, log shippers, builders) share a per-user inotify limit; the kernel's default is low for a server running many of them. The kernel reports it as \"no space left on device\" even with free disk.",
		Steps: steps(
			do("Raise the limits now and at every boot", "printf 'fs.inotify.max_user_watches=524288\\nfs.inotify.max_user_instances=1024\\n' | sudo tee /etc/sysctl.d/60-kild-inotify.conf && sudo sysctl --system"),
		),
		Docs: "https://man7.org/linux/man-pages/man7/inotify.7.html",
	}},
	{Match: `the disk is full: this image's disk could not be made`, Hint: Hint{
		Code: "microvm_disk_full", Title: "No room to make the image's disk", Docs: microvms + "#disk-space",
		Why: "A microVM starts from its image written as a disk. Making it takes about twice the unpacked size for a moment, and this machine has less than that free.",
		Steps: steps(
			do("See what is full (space and inodes)", "df -h / /var/lib && df -i / /var/lib"),
			do("Remove every image no workload uses, those of today included", "sudo kild agent images prune --min-age 1s"),
			do("Then deploy again"),
		),
	}},
	{Match: `no space left on device|\bENOSPC\b|disk quota exceeded|not enough (free )?disk space`, Hint: Hint{
		Code: "disk_full", Title: "The disk is full",
		Why: "Images, build caches, logs or volumes filled the disk (or its inodes), so nothing new can be written.",
		Steps: steps(
			do("See what is full (space and inodes)", "df -h / /var/lib && df -i / /var/lib"),
			do("Remove images no workload uses", "sudo kild agent images prune"),
			do("Trim the system journal", "sudo journalctl --vacuum-size=200M"),
			do("Docker backend: remove unused data", "docker system prune"),
		),
	}},
	{Match: `too many open files|\bEMFILE\b|\bENFILE\b`, Hint: Hint{
		Code: "too_many_files", Title: "Too many open files",
		Why: "A process reached its open-file limit (ulimit -n). The default 1024 is too low for busy servers and for Kild's agent with many workloads.",
		Steps: steps(
			do("Raise it for Kild's agent and server", "sudo mkdir -p /etc/systemd/system/kild-agent.service.d && printf '[Service]\\nLimitNOFILE=1048576\\n' | sudo tee /etc/systemd/system/kild-agent.service.d/nofile.conf && sudo systemctl daemon-reload && "+restartAgent),
			do("A workload: look for a leak of connections or files in it"),
		),
	}},
	{Match: `read-only file system|\bEROFS\b`, Hint: Hint{
		Code: "read_only_fs", Title: "Writing to a read-only file system",
		Why: "The workload wrote to a path that is read-only: the image's files when its root is read-only, a file mount (always read-only), or a host disk the kernel remounted read-only after errors.",
		Steps: steps(
			do("In the workload: write data under a volume's mount path (add a volume in Settings › Volumes)"),
			do("On the host: check whether a disk was remounted read-only", "sudo dmesg | grep -iE 'remount|EXT4-fs error|I/O error' | tail -n 20"),
		),
	}},
	{Match: `bind source path does not exist|mount source path[^\n]*does not exist|special device [^\n]* does not exist|error mounting "[^"]+" to rootfs at "[^"]+"[^\n]*no such file or directory`, Hint: Hint{
		Code: "mount_source_missing", Title: "A volume's folder is missing on the host",
		Why: "The container was to mount a host folder that is not there: a volume deleted outside Kild, a network share (v/nfs) not mounted, or a disk not attached after a reboot.",
		Steps: steps(
			do("Check that network shares and disks are mounted", "findmnt -t nfs,nfs4,ext4,xfs"),
			do("Deploy again: Kild recreates missing local volume folders (empty)"),
		),
	}},
	{Match: `(overlay|overlayfs)[^\n]*(not supported|invalid argument|no such device)|unknown filesystem type '?overlay|failed to mount overlay|upperdir[^\n]*not supported`, Hint: Hint{
		Code: "overlay_unsupported", Title: "OverlayFS is not available here",
		Why: "Image layers are stacked with OverlayFS. The overlay kernel module is not loaded, or Kild's data sits on a file system that cannot hold an overlay (an overlay inside another one, as in a nested container, NFS, some ZFS setups).",
		Steps: steps(
			do("Load the module now and at boot", "sudo modprobe overlay && echo overlay | sudo tee /etc/modules-load.d/kild-overlay.conf"),
			do("Nested container or unusual file system: set Snapshotter to native in the container backend's settings (slower, uses more disk), then restart the agent"),
		),
		Docs: "https://github.com/containerd/containerd/discussions/6140",
	}},
	{Match: `max depth exceeded|(too many|maximum) (image )?layers`, Hint: Hint{
		Code: "too_many_layers", Title: "The image has too many layers",
		Why: "OverlayFS stacks at most about 125 layers; this image has more.",
		Steps: steps(
			do("Merge RUN steps in the Dockerfile, or use a multi-stage build that copies the result into a fresh base image"),
		),
	}},

	// ---- images and registries ----
	{Match: `toomanyrequests|pull rate limit`, Hint: Hint{
		Code: "registry_rate_limited", Title: "The registry rate-limited pulls",
		Why: "Docker Hub limits pulls without a login (per address, over 6 hours); other registries limit too.",
		Steps: steps(
			do("Add a login for the registry in Settings › Registries (a free Docker Hub account raises the limit)", "kild registry add docker.io"),
			do("Or pull through Kild's pull-through cache (Settings › Cache), or wait and deploy again"),
		),
		Docs: "https://docs.docker.com/docker-hub/usage/pulls/",
	}},
	{Match: `no matching manifest for|no match for platform|does not match the specified platform|image with reference [^\n]* was found but does not match|has no \w+ build\. Start FROM`, Hint: Hint{
		Code: "image_platform_missing", Title: "The image has no build for this CPU",
		Why: "The registry has the image, but not for this server's architecture (for example amd64 only, on an arm64 server).",
		Steps: steps(
			do("See this server's CPU", "uname -m"),
			do("See which CPUs the image has builds for", "kild platforms <image>"),
			do("Pick a tag built for it, set the service's architecture to one the image has, or turn on emulation for it on a machine: Settings, Nodes, the machine, Processors"),
			do("Nothing of yours names the image? A static site has it in Settings › Build › Build image, a function in Settings › Components › Source functions"),
		),
		Docs: platformGuide,
	}},
	{Match: `pull access denied|no basic auth credentials|the registry refused access to|requested access to the resource is denied|insufficient_scope|(from registry|/v2/)[^\n]*: denied|(pull|fetch|resolv|registry|manifest|token)[^\n]*(401 Unauthorized|403 Forbidden|unauthorized|authentication required)`, Hint: Hint{
		Code: "registry_unauthorized", Title: "The registry refused the pull",
		Why: "The image is private and no login for its registry is set, the login cannot read this repository, or the name is wrong (Docker Hub answers \"access denied\" for images that do not exist).",
		Steps: steps(
			do("Check the image name and tag for typos"),
			do("Add a login in Settings › Registries (a read-only token is enough), then deploy again", "kild registry add <host>"),
			do("There is a login already? See what the registry says about it", "kild registry check <host>"),
		),
		Docs: registryGuide,
	}},
	{Match: `manifest unknown|manifest for [^\n]* not found|repository does not exist|name unknown|not found: not found|failed to resolve reference[^\n]*not found`, Hint: Hint{
		Code: "image_not_found", Title: "The image or tag does not exist",
		Why: "The registry has no image by that name, or no such tag (tags get deleted, and latest is not always published).",
		Steps: steps(
			do("Check the name and tag on the registry's page, then change the service's image and deploy"),
		),
	}},
	{Match: `server gave HTTP response to HTTPS client`, Hint: Hint{
		Code: "registry_plain_http", Title: "The registry speaks plain HTTP",
		Why: "Kild pulls over HTTPS by default, and this registry answered without TLS.",
		Steps: steps(
			do("Add its host to Registries (plain HTTP) in the container backend's settings, or put TLS in front of the registry"),
		),
	}},
	{Match: `certificate has expired or is not yet valid|not yet valid|clock skew|issued in the future|token used before issued`, Hint: Hint{
		Code: "clock_skew", Title: "A certificate or token is outside its dates",
		Why: "Certificates and tokens are only valid between two dates. Usually this server's clock is off, so valid ones look expired or not yet valid; otherwise the other side's certificate really expired.",
		Steps: steps(
			do("Check the clock and whether it syncs", "timedatectl status"),
			do("Turn time sync on", "sudo timedatectl set-ntp true"),
		),
	}},
	{Match: `x509: |tls: failed to verify certificate|certificate verify failed|certificate signed by unknown authority`, Hint: Hint{
		Code: "tls_untrusted", Title: "A TLS certificate is not trusted",
		Why: "The other side's certificate is self-signed or from a private CA this server does not trust, a proxy inspects TLS, or the CA bundle is missing.",
		Steps: steps(
			distro("sudo apt-get install -y ca-certificates && sudo update-ca-certificates", "sudo dnf install -y ca-certificates && sudo update-ca-trust"),
			do("A private CA: copy it to /usr/local/share/ca-certificates/ (Debian / Ubuntu) or /etc/pki/ca-trust/source/anchors/ (Fedora / RHEL), run the command above again, and restart the agent", restartAgent),
		),
	}},
	{Match: `no such host|temporary failure in name resolution|server misbehaving|could not resolve host|\bEAI_AGAIN\b|getaddrinfo ENOTFOUND`, Hint: Hint{
		Code: "dns_failure", Title: "A host name could not be looked up",
		Why: "DNS did not answer: this server has no internet or no working DNS server, or the name is misspelled.",
		Steps: steps(
			do("See which DNS servers are used and try a lookup", "resolvectl status; getent hosts registry-1.docker.io"),
			do("Check that the server reaches the internet", "ping -c 3 1.1.1.1"),
		),
	}},
	// The host goes into a command people paste into a shell, and anybody can write a log line: only what an address may hold.
	{Match: `dial tcp ([\w.:%\[\]-]+):(\d+): [^\n]*(i/o timeout|connection refused|no route to host|network is unreachable)`, Hint: Hint{
		Code: "network_unreachable", Title: "Could not connect to {1} port {2}",
		Why: "Nothing answered at {1}:{2}: the program there is down or listens on another port, a firewall drops the traffic, this server has no internet, or it needs a proxy that is not set.",
		Steps: steps(
			do("Test the connection from this server", "curl -v --max-time 5 telnet://{1}:{2}"),
			do("Behind a proxy: give it to the agent (HTTPS_PROXY), then restart it", agentEnv),
		),
	}},
	{Match: `TLS handshake timeout|network is unreachable|no route to host`, Hint: Hint{
		Code: "network_unreachable", Title: "The server could not connect",
		Why: "The other host did not answer: no internet, a firewall dropping the traffic, a proxy that is needed but not set, or the other side is down.",
		Steps: steps(
			do("Test the connection", "curl -sSI https://registry-1.docker.io/v2/"),
			do("Behind a proxy: give it to the agent (HTTPS_PROXY), then restart it", agentEnv),
		),
	}},
	{Match: `(layer|blob|pull|fetch|copy|extract)[^\n]*unexpected EOF|failed to (extract|register) layer|archive/tar: invalid tar header|digest mismatch|failed size validation|unexpected commit digest`, Hint: Hint{
		Code: "image_corrupt", Title: "An image download broke off or is corrupt",
		Why: "A layer arrived incomplete or does not match its checksum: a dropped connection, a proxy that cut the download, or a damaged local copy.",
		Steps: steps(
			do("Remove the partial images and deploy again", "sudo kild agent images prune"),
		),
	}},

	// ---- networking ----
	{Match: `:(\d{2,5})(: bind: address already in use| failed: port is already allocated)`, Hint: Hint{
		Code: "port_in_use", Title: "Port {1} is already in use",
		Why: "Another program on this server listens on port {1}: another workload, a leftover process, or Kild itself started twice.",
		Steps: steps(
			do("See what listens on it", "sudo ss -ltnup 'sport = :{1}'"),
			do("Stop that program, or pick another port (for Kild's own address: server.http.listen)"),
		),
	}},
	{Match: `address already in use|port is already allocated|\bEADDRINUSE\b`, Hint: Hint{
		Code: "port_in_use", Title: "A port is already in use",
		Why: "Another program on this server listens on the port this needs.",
		Steps: steps(
			do("See what listens on which port", "sudo ss -ltnup"),
			do("Stop that program, or pick another port (for Kild's own address: server.http.listen)"),
		),
	}},
	{Match: `connect the VM to its network|nft_fwd_netdev|make the VM's network device`, Hint: Hint{
		Code: "microvm_network", Title: "The microVM could not be connected to its network", Docs: microvms + "#a-service-does-not-start",
		Why: "The kernel's modules for a VM's network are not loaded. Reduced cloud kernels sometimes lack them.",
		Steps: steps(
			do("Load them now and at every start", "sudo modprobe -a tun nft_fwd_netdev && printf 'tun\\nnft_fwd_netdev\\n' | sudo tee /etc/modules-load.d/kild-vm.conf"),
			do("If a module does not exist, install your system's full kernel package and restart the machine. On Ubuntu:", "sudo apt-get install -y linux-generic"),
			do("Then deploy again"),
		),
	}},
	{Match: `(iptables|ip6tables|nftables|\bnft\b)[^\n]*(not found|No chain/target/match|can't initialize|Protocol not supported|Table does not exist|Could not fetch rule set|failed)`, Hint: Hint{
		Code: "firewall_unavailable", Title: "The packet filter (iptables/nftables) could not be set up",
		Why: "Kild's networking writes firewall rules. The iptables tools are missing, or the kernel modules for nftables and bridge filtering are not loaded (minimal kernels, some VPS and WSL kernels).",
		Steps: steps(
			distro("sudo apt-get install -y iptables nftables", "sudo dnf install -y iptables-nft nftables"),
			do("Load the modules now and at boot", "sudo modprobe -a nf_tables br_netfilter && printf 'nf_tables\\nbr_netfilter\\n' | sudo tee /etc/modules-load.d/kild-net.conf"),
			do("Then restart the agent", restartAgent),
		),
	}},
	{Match: `failed to (create|set up|add) (bridge|veth)|veth[^\n]*(operation not supported|file exists)|bridge[^\n]*(operation not supported|no such device)|RTNETLINK answers: (operation not supported|file exists)`, Hint: Hint{
		Code: "bridge_failed", Title: "The workload's network could not be created",
		Why: "Making the bridge or veth pair failed: the kernel lacks the veth or bridge module, or a leftover interface with the same name exists from a crash.",
		Steps: steps(
			do("Load the modules", "sudo modprobe -a veth bridge br_netfilter"),
			do("Restart the agent: it removes interfaces left from a crash", restartAgent),
		),
	}},
	{Match: `(open )?/dev/kvm[^\n]*(no such file|permission denied)|kvm[^\n]*not available|KVM is not supported|has no /dev/kvm|/dev/kvm is missing|not given /dev/kvm|may not use /dev/kvm|does not let it run VMs of its own|does not offer virtualization|making a VM with it failed`, Hint: Hint{
		Code: "kvm_unavailable", Title: "Hardware virtualisation (KVM) is not available", Docs: microvms + "#the-component-does-not-start",
		Why: "This needs /dev/kvm: virtualisation is off in the BIOS, the host is a VM without nested virtualisation, or the user may not open /dev/kvm.",
		Steps: steps(
			do("Check that the CPU offers it (more than 0)", "grep -cE '^flags.*(vmx|svm)' /proc/cpuinfo"),
			do("Load the module", "sudo modprobe -a kvm kvm_intel kvm_amd; ls -l /dev/kvm"),
			do("A VM: turn on nested virtualisation for it. gVisor works without KVM on its default systrap platform."),
		),
	}},

	// ---- microVMs (D357): their messages say what to do, the docs say more ----
	{Match: `another program holds the processor's virtualization`, Hint: Hint{
		Code: "kvm_busy", Title: "Another program holds the processor's virtualization", Docs: microvms + "#the-component-does-not-start",
		Why: "Only one program can run VMs with the processor at a time, and VirtualBox or VMware has one running.",
		Steps: steps(
			do("Shut down their VMs"),
			do("VirtualBox: unload its modules", "sudo modprobe -r vboxnetadp vboxnetflt vboxdrv"),
			do("Restart the agent. Running services go on", restartAgent),
		),
	}},
	{Match: `every microVM starts with (is|are) not on this machine`, Hint: Hint{
		Code: "microvm_guest_missing", Title: "The microVMs' kernel or kild-init is missing", Docs: microvms + "#the-kernel-and-kild-init",
		Why: "Every microVM starts with a kernel and a small first program, kild-init. This version of Kild cannot download them yet, so they have to be put on this machine by hand.",
		Steps: steps(
			do("Build both, or get them from a machine that has them: the docs have each command"),
			do("Put them where the message says, under exactly those names"),
			do("Restart the agent. Running services go on", restartAgent),
		),
	}},
	{Match: `its volume [^\n]* would start empty|the volume [^\n]* could start empty`, Hint: Hint{
		Code: "volumes_would_be_empty", Title: "The service would start without the data of its volumes", Docs: troubleshooting + "#a-deployment-is-refused-because-a-volume-would-start-empty",
		Why: "Its container backend or volume driver is not the one that has the data, because a setting, the environment's binding or the default changed. Nothing was stopped and no data was touched.",
		Steps: steps(
			do("Go back: set the setting to what it was, as the message says, and deploy again"),
			do("Or leave only this service where it is: in its Settings › Deploy, choose the backend it had under Container backend, by name and not Default. Then deploy"),
			do("Or move it: make a backup, choose the new backend there, deploy, and restore the backup into the volume"),
		),
	}},
	{Match: `has no disk image under [^\n]*microVM`, Hint: Hint{
		Code: "microvm_volume_driver", Title: "This volume is not one a microVM can mount", Docs: microvms + "#a-service-cannot-be-moved-to-microvms",
		Why: "A microVM mounts disk images (v/image). This volume is a directory of the driver for containers: the backend was changed without the volume driver.",
		Steps: steps(
			do("Make a backup of the volume: it starts empty on the other driver"),
			do("In the service's Settings › Deploy, set Container backend to container and then to microvm again, which picks the driver too. In a project file, set bindings.volumeDriver"),
			do("Deploy, and restore the backup into the volume"),
		),
	}},
	{Match: `the filesystem of the volume [^\n]* is damaged`, Hint: Hint{
		Code: "microvm_volume_damaged", Title: "The volume's filesystem is damaged", Docs: microvms + "#repair-a-damaged-volume",
		Why: "The VM found errors on the volume's disk and did not mount it, so that nothing gets worse. A broken disk of the machine is the usual cause.",
		Steps: steps(
			do("Restore a backup into the volume (the volume's Backups tab)"),
			do("Without a backup: repair a copy of the disk on another machine, as the docs describe. Never on the server itself"),
			do("Look for disk errors", "sudo dmesg | grep -iE 'i/o error|ext4|nvme|ata' | tail -20"),
		),
	}},
	{Match: `bootTimeoutMs in the|VM ended while it booted|prepareTimeoutMs|hostMemoryMiB\) in|VM's monitor ended`, Hint: Hint{
		Code: "microvm_start_failed", Title: "The service's VM did not start", Docs: microvms + "#a-service-does-not-start",
		Why: "The VM ended or took too long before the service could start. A very busy machine, too little free memory, or a kernel or kild-init of another release are the usual causes.",
		Steps: steps(
			do("See whether the machine is out of memory or the kernel complains", "free -h; sudo dmesg | tail -30"),
			do("Raise the setting the message names (Settings › Components › microvm, Configure…), then deploy again"),
			do("Still failing: turn on Keep consoles in there, which writes down all the VM says"),
		),
	}},
	{Match: `To build without one: kild config set builder\.isolation|It could ask for a microVM, so nothing was built`, Hint: Hint{
		Code: "build_isolation_refused", Title: "The build could not get a microVM of its own", Docs: warm + "#a-build-fails-before-its-first-step",
		Why: "The setting builder.isolation, or builder.isolation.untrusted for code from a fork, asks for a microVM for this build. Without one Kild does not build at all, because the code would run beside everything else.",
		Steps: steps(
			do("Fix what the message names. Can this machine run VMs, and is c/microvm well?", "kild doctor --remote"),
			do("Or build it like other builds, on this machine's kernel: the message ends with the command"),
		),
	}},

	// ---- builds ----
	{Match: `An old build cache can cause this: ([^\n.]+)`, Hint: Hint{ // StaleNote
		Code: "stale_cache", Title: "Something old in the build cache may be why", Docs: buildCache + "#a-build-fails-because-of-the-cache",
		Why: "The build log says that {1}. That happens when a step is taken from the cache although what it once downloaded has changed since.",
		Steps: steps(
			do("Deploy again without the build cache. Other services keep theirs", "kild redeploy --no-cache"),
			do("Fails again? Then it is not the cache: read the failed step in the build log"),
		),
	}},
	{Match: `failed to (read|solve)[^\n]*dockerfile[^\n]*(no such file|not found)|open Dockerfile: no such file|Dockerfile[^\n]*: no such file or directory`, Hint: Hint{
		Code: "dockerfile_missing", Title: "No Dockerfile where the build looked",
		Why: "The build looked for a Dockerfile in the service's root directory and found none: the root directory or Dockerfile path is wrong, or the file is not committed.",
		Steps: steps(
			do("Set Root directory and Dockerfile path in the service's Settings › Build, or commit the Dockerfile"),
		),
	}},
	{Match: `failed to compute cache key[^\n]*not found|"/[^"]+": not found`, Hint: Hint{
		Code: "build_copy_missing", Title: "A file the Dockerfile copies is missing",
		Why: "COPY or ADD names a path that is not in the build context: it is listed in .dockerignore, not committed, or outside the root directory.",
		Steps: steps(
			do("Check .dockerignore and the service's Root directory (Settings › Build); paths in COPY are relative to it"),
		),
	}},
	{Match: `did not complete successfully: exit code: (\d+)`, Hint: Hint{
		Code: "build_step_failed", Title: "A build step failed (exit code {1})",
		Why: "A command in the Dockerfile (a RUN step) exited with code {1}. Its own output, just above this line in the build log, says why.",
		Steps: steps(
			do("Read the step's output in the build log above"),
			do("Try the build on your machine to fix it faster", "docker build ."),
		),
	}},
	{Match: `could not read Username|Authentication failed for '|Permission denied \(publickey\)|Host key verification failed|Repository not found`, Hint: Hint{
		Code: "git_auth", Title: "Git could not read the repository",
		Why: "The repository is private and Kild has no access to it: the GitHub App is not installed on it, a deploy key is missing, or a token expired.",
		Steps: steps(
			do("Connect the repository's forge in Settings: GitHub for the GitHub App, or GitLab, Gitea & git for a sign-in or a g/git deploy key. Then build again"),
		),
	}},

	// ---- Kild's own server ----
	{Match: `database is locked|SQLITE_BUSY|database table is locked`, Hint: Hint{
		Code: "db_locked", Title: "Kild's database is locked",
		Why: "Another process holds Kild's SQLite file: a second Kild server on the same data directory, a backup tool, or a sqlite3 shell left open.",
		Steps: steps(
			do("See who has it open", "sudo lsof /var/lib/kild/kild.db*"),
			do("Stop the other process (only one Kild server may use a data directory), then restart Kild", restartKild),
		),
	}},
	{Match: `attempt to write a readonly database|SQLITE_READONLY|readonly database`, Hint: Hint{
		Code: "db_readonly", Title: "Kild may not write its database",
		Why: "The database file or its folder belongs to another user (often root, after running kild with sudo), or the disk is read-only.",
		Steps: steps(
			do("Give the data directory back to Kild's user", "sudo chown -R kild:kild /var/lib/kild && "+restartKild),
		),
	}},
	{Match: `database disk image is malformed|SQLITE_CORRUPT|file is not a database`, Hint: Hint{
		Code: "db_corrupt", Title: "Kild's database file is damaged",
		Why: "The SQLite file was cut short or overwritten: a full disk, a power loss without a journal, or a copy taken while Kild was writing.",
		Steps: steps(
			do("Check it (with Kild stopped)", host.Hint("stop", "kild")+" && sudo sqlite3 /var/lib/kild/kild.db 'PRAGMA integrity_check'"),
			do("Restore the latest instance backup (Settings › Backups), or ask for help with the output above"),
		),
	}},
	{Match: `password authentication failed for user|Access denied for user '`, Hint: Hint{
		Code: "db_auth", Title: "The database refused the login",
		Why: "The user name or password in the database address is wrong, or the user may not connect from this host.",
		Steps: steps(
			do("Check the user and password in the connection address (Kild's own database: server.database.url), and the server's pg_hba.conf or GRANTs"),
		),
	}},
	{Match: `too many clients already|Too many connections|remaining connection slots are reserved`, Hint: Hint{
		Code: "db_too_many_connections", Title: "The database has no free connections",
		Why: "Every connection slot is in use: a pool set larger than the server's max_connections, or connections leaked by an app.",
		Steps: steps(
			do("Lower the app's pool size, or raise max_connections on the database (Settings › Resources for a Kild database) and restart it"),
		),
	}},
	{Match: `Dirty database version|migration[^\n]*(failed|dirty)|failed to (run|apply) migrations?`, Hint: Hint{
		Code: "migration_failed", Title: "A database migration did not finish",
		Why: "Changing the database's schema stopped halfway, or the database was changed by a newer version of the program than the one running now.",
		Steps: steps(
			do("Read the first error above: it names the migration and the statement"),
			do("Do not downgrade after an upgrade: run the newer version again, or restore the backup taken before the update (Settings › Backups)"),
		),
	}},
	{Match: `cannot allocate memory|\bENOMEM\b|runtime: out of memory|fatal error: out of memory`, Hint: Hint{
		Code: "host_out_of_memory", Title: "The server is out of memory",
		Why: "The host itself has no free memory left (not only one workload's limit).",
		Steps: steps(
			do("See what uses it", "free -h && ps -eo pid,comm,rss --sort=-rss | head -n 15"),
			do("Stop or put to sleep services you don't need, lower their memory limits, or add swap", "sudo fallocate -l 2G /swapfile && sudo chmod 600 /swapfile && sudo mkswap /swapfile && sudo swapon /swapfile && echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab"),
		),
	}},
	{Match: `(open|mkdir|create|write|remove|rename)[^\n]*(/var/lib/kild|/etc/kild|/run/kild)[^\n]*permission denied`, Hint: Hint{
		Code: "state_dir_permission", Title: "Kild may not write its own files",
		Why: "Files in Kild's data directory belong to another user, usually root after running a kild command with sudo.",
		Steps: steps(
			do("Give them back to Kild's user", "sudo chown -R kild:kild /var/lib/kild && "+restartKild),
		),
	}},
}
