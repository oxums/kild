package fixes

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// samples are real error texts (from the runc, containerd, Docker, BuildKit,
// SQLite and Go sources and the issue threads cited in D146) and the code they
// must get; "" means no hint (generic text must not false-match). The
// dashboard runs the same table against the same patterns in JavaScript
// (web/src/fixes/logic.test.ts reads samples.gen.json).
var samples = []struct{ text, code string }{
	// OCI runtime
	{`failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: error during container init: error mounting "sysfs" to rootfs at "/sys": mount sysfs:/sys (via /proc/self/fd/7), flags: 0xf: operation not permitted: unknown`, "sysfs_mount_denied"},
	{`OCI runtime create failed: runc create failed: unable to start container process: error during container init: error mounting "proc" to rootfs at "/proc": mount proc:/proc (via /proc/self/fd/6), flags: 0xe: permission denied`, "proc_mount_denied"},
	{`Build failed: [2/2] RUN sleep 1: process "/bin/sh -c sleep 1" did not complete successfully: exit code: 1. runc run failed: unable to start container process: error during container init: error mounting "proc" to rootfs at "/proc": mount src=proc, dst=/proc, dstFd=/proc/thread-self/fd/15, flags=MS_NOSUID|MS_NODEV|MS_NOEXEC: operation not permitted`, "proc_mount_denied"},
	{`exec: "runc": executable file not found in $PATH`, "oci_runtime_missing"},
	{`Error response from daemon: unknown or invalid runtime name: runsc`, "oci_runtime_missing"},
	{`failed to start shim: start failed: containerd-shim-runsc-v1: exec: "containerd-shim-runsc-v1": executable file not found in $PATH: unknown`, "oci_runtime_missing"},
	{`containerd is not running at /run/containerd/containerd.sock: dial unix /run/containerd/containerd.sock: connect: connection refused`, "containerd_down"},
	{`Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?`, "docker_down"},
	{`failed to kill task: unknown error after kill: /var/lib/kild/agent/c/gvisor/bin/runsc-kild did not terminate successfully: exit status 128: sandbox is not running`, "gvisor_sandbox_dead"},
	{`newuidmap: write to uid_map failed: Operation not permitted`, "userns_down_alias"},
	{`audit: type=1400 apparmor="DENIED" operation="userns_create" class="namespace" profile="unprivileged_userns"`, "userns_denied"},
	{`cannot clone: Operation not permitted: user namespaces are not enabled in /proc/sys/user/max_user_namespaces`, "userns_denied"},
	{`Error: cannot find mappings for user kild: no subuid ranges found for user "kild" in /etc/subuid`, "subuid_missing"},
	{`apparmor failed to apply profile: write /proc/self/attr/apparmor/exec: no such file or directory`, "lsm_denied"},
	{`error loading seccomp filter into kernel: error loading seccomp filter: errno 22`, "lsm_denied"},
	{`runc run failed: cgroup mountpoint does not exist`, "cgroup_v1"},
	{`unable to apply cgroup configuration: failed to write 536870912: write /sys/fs/cgroup/kild/x/memory.max: no such file or directory`, "cgroup_controller"},
	{`Your kernel does not support memory limit capabilities or the cgroup is not mounted. Limitation discarded.`, "cgroup_controller"},

	// the workload's start
	{`Build failed: [build 3/4] RUN npm ci: process "/bin/sh -c npm ci" did not complete successfully: exit code: 132. A program crashed under emulation (exit code 132): this step ran for arm64 on this amd64 machine.`, "emulator_crash"},
	{`Build failed: [build 3/4] RUN npm ci: process "/bin/sh -c npm ci" did not complete successfully: exit code: 132`, "illegal_instruction"},
	{`Nothing was built: the image is for arm64 and this server is amd64, and building for another processor is turned off (build.nodes.emulate).`, "build_emulation_off"},
	{`exec /usr/local/bin/docker-entrypoint.sh: exec format error`, "exec_format"},
	{`standard_init_linux.go:228: exec user process caused: exec format error`, "exec_format"},
	{`Exited with code 132 while starting. Check the deploy logs above; a start command or missing variable is the usual cause.`, "illegal_instruction"},
	{`Illegal instruction (core dumped)`, "illegal_instruction"},
	{`Exited with code 1 while starting. Its last output: “listening on 132”.`, ""},
	{`failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: exec: "nodee": executable file not found in $PATH: unknown`, "exec_not_found"},
	{`crun: executable file ` + "`nodee`" + ` not found in $PATH: No such file or directory: OCI runtime attempted to invoke a command that was not found`, "exec_not_found_crun"},
	{`exec /app/start.sh: no such file or directory`, "interpreter_missing"},
	{`/usr/bin/env: 'bash\r': No such file or directory: bad interpreter`, "interpreter_missing"},
	{`runc create failed: unable to start container process: exec: "/app/run.sh": permission denied: unknown`, "exec_permission"},
	{`it exited with exit code 126`, "exec_permission"},
	{`/bin/sh: 1: yarnn: not found`, "command_not_found"},
	{`it crashed (exit code 127)`, "command_not_found"},
	{`it was killed by the kernel for using too much memory (OOMKilled)`, "oom_killed"},
	{`container exited with exit code 137`, "oom_killed"},
	{`process "/bin/sh -c npm run build" did not complete successfully: exit code: 137. The build ran out of memory, and the kernel ended one of its processes. It may have 1 GiB (builder.limits.memory, set for the project prj_a)`, "build_out_of_memory"},
	{`exit code: 137. The build's microVM ran out of memory, and its kernel ended a process to free some. It has 4 GiB (builder.microvm.memory)`, "build_out_of_memory"},
	{`exit code: 137. This machine ran out of memory, and the kernel ended one of the build's processes to free some. No limit of the build was the reason.`, "build_machine_out_of_memory"},
	{`the kild agent did not put this build under its limits within 15s (builder.limits.stop_timeout), so nothing was built. See what it does: kild doctor`, "build_limit_not_held"},
	{`this build may have at most 1 GiB of memory (builder.limits.memory), and nothing here can hold it to that, so nothing was built: the builder runs on another machine`, "build_limit_not_held"},
	{`this build was not put under its limits within 30s (daemonStartSeconds), so nothing was built. Is the kild agent running? kild doctor says`, "build_limit_not_held"},
	{`fork: retry: Resource temporarily unavailable`, "pids_limit"},
	{`RuntimeError: can't start new thread`, "pids_limit"},

	// disks and limits
	{`Error: ENOSPC: System limit for number of file watchers reached, watch '/app/src'`, "inotify_limit"},
	{`failed to create fsnotify watcher: too many open files`, "too_many_files"},
	{`failed to register layer: write /var/lib/containerd/x: no space left on device`, "disk_full"},
	{`open /var/log/app.log: read-only file system`, "read_only_fs"},
	{`Error response from daemon: invalid mount config for type "bind": bind source path does not exist: /srv/data`, "mount_source_missing"},
	{`failed to mount /tmp/containerd-mount123: mount source: "overlay", target: "/tmp/containerd-mount123", fstype: overlay, flags: 0, data: "workdir=…": invalid argument`, "overlay_unsupported"},
	{`failed to register layer: max depth exceeded`, "too_many_layers"},

	// images
	{`toomanyrequests: You have reached your pull rate limit. You may increase the limit by authenticating and upgrading: https://www.docker.com/increase-rate-limit`, "registry_rate_limited"},
	{`no matching manifest for linux/arm64/v8 in the manifest list entries`, "image_platform_missing"},
	{`pull docker.io/library/foo:latest: no match for platform in manifest: not found`, "image_platform_missing"},
	{`Dockerfile line 2, FROM node:24 AS build: node:24 has no riscv64 build. Start FROM an image that has one, or set the service's architecture to one that this image has`, "image_platform_missing"},
	{`Error response from daemon: pull access denied for kild/private, repository does not exist or may require 'docker login': denied: requested access to the resource is denied`, "registry_unauthorized"},
	{`the registry refused access to ghcr.io/acme/api:1.2. Add a login for ghcr.io in Settings → Registries, and check that it can read this repository: denied`, "registry_unauthorized"},
	{`Error response from daemon: Head "https://ghcr.io/v2/acme/api/manifests/1.2": denied`, "registry_unauthorized"},
	{`Head "https://123456789012.dkr.ecr.eu-central-1.amazonaws.com/v2/app/manifests/1": no basic auth credentials`, "registry_unauthorized"},
	{`failed to resolve reference "ghcr.io/acme/api:1.2": failed to authorize: failed to fetch anonymous token: unexpected status from GET request to https://ghcr.io/token: 401 Unauthorized`, "registry_unauthorized"},
	{`failed to resolve reference "docker.io/library/nginx:1.99": docker.io/library/nginx:1.99: not found`, "image_not_found"},
	{`manifest for nginx:1.99 not found: manifest unknown: manifest unknown`, "image_not_found"},
	{`http: server gave HTTP response to HTTPS client`, "registry_plain_http"},
	{`x509: certificate has expired or is not yet valid: current time 2019-01-01T00:00:00Z is before 2026-01-01T00:00:00Z`, "clock_skew"},
	{`tls: failed to verify certificate: x509: certificate signed by unknown authority`, "tls_untrusted"},
	{`dial tcp: lookup registry-1.docker.io on 127.0.0.53:53: no such host`, "dns_failure"},
	{`dial tcp: lookup ghcr.io: Temporary failure in name resolution`, "dns_failure"},
	{`Get "https://registry-1.docker.io/v2/": dial tcp 54.1.2.3:443: i/o timeout`, "network_unreachable"},
	{`net/http: TLS handshake timeout`, "network_unreachable"},
	{`failed to copy: httpReadSeeker: failed open: failed to do request: Get "https://production.cloudflare.docker.com/registry-v2/docker/registry/v2/blobs/sha256/ab/abc/data": unexpected EOF`, "image_corrupt"},
	{`failed to extract layer sha256:abc: archive/tar: invalid tar header`, "image_corrupt"},

	// networking
	{`listen tcp 0.0.0.0:8080: bind: address already in use`, "port_in_use"},
	{`Error starting userland proxy: Bind for 0.0.0.0:5432 failed: port is already allocated`, "port_in_use"},
	{`Error: listen EADDRINUSE: address already in use :::3000`, "port_in_use"},
	{`iptables v1.8.7 (legacy): can't initialize iptables table ` + "`nat'" + `: Table does not exist (do you need to insmod?)`, "firewall_unavailable"},
	{`failed to create veth pair: operation not supported`, "bridge_failed"},
	{`Could not access KVM kernel module: No such file or directory; open /dev/kvm: no such file or directory`, "kvm_unavailable"},

	// Virtual machines (plugins/container/kvm, core/deploy/vm_seam.go)
	{`Incus is not installed on this server, or too old (dial unix /run/incus/unix.socket: connect: no such file or directory), and virtual machines run on it.`, "incus_missing"},
	{`Incus is version 6.0.4 here, and Kild needs 6.0.6, or 6.22 or newer: others cannot limit a project to one image server.`, "incus_missing"},
	{`Incus does not answer on /run/incus/unix.socket (dial unix /run/incus/unix.socket: connect: connection refused). Machines that run go on running meanwhile.`, "incus_down"},
	{`This server cannot run virtual machines yet: KVM is missing (KVM support is missing (no /dev/kvm)). Virtualization has to be on in the machine's firmware`, "vm_kvm_missing"},
	{`Incus' storage is full (Failed creating instance from image: write /var/lib/incus/storage-pools/default/root.img: no space left on device). Free space on it, or make it larger`, "vm_storage_full"},
	{`The machine cannot start: there is not enough room in the storage pool default: 0.5 GiB are free, and 1.0 GiB have to stay free (minFreeGiB in Settings → Components → kvm). Nothing was changed.`, "vm_storage_full"},
	{`This machine ran before, and Incus on this server has no machine of it any more, so Kild does not start an empty one in its place.`, "vm_gone"},

	// microVMs (plugins/container/microvm, tools/kild-init)
	{`the processor can run VMs, but the kernel's module for it is not loaded (/dev/kvm is missing). Load it now and at every start: sudo modprobe kvm_intel`, "kvm_unavailable"},
	{`this machine is a virtual one, and its host does not let it run VMs of its own (nested virtualization). Turn that on where the machine is managed.`, "kvm_unavailable"},
	{`another program holds the processor's virtualization (device or resource busy): VirtualBox and VMware do while one of their VMs runs. Stop it, or its module: sudo modprobe -r vboxnetadp vboxnetflt vboxdrv`, "kvm_busy"},
	{`a file that every microVM starts with is not on this machine, and this version of Kild cannot download it: /var/lib/kild-agent/components/agent-microvm/helpers/kild-init-amd64.`, "microvm_guest_missing"},
	{`the disk is full: this image's disk could not be made in /var/lib/kild-agent/components/agent-microvm/images (1.0 GiB compressed): write: no space left on device`, "microvm_disk_full"},
	{`connect the VM to its network: nft: exit status 1. It needs the kernel module nft_fwd_netdev: sudo modprobe nft_fwd_netdev`, "microvm_network"},
	{`web was not deployed, and what runs now goes on: its volume data would start empty. Its data is in the directories of agent:dir, and this deployment would use the disk images of agent:image, because the setting deploy.instance.v is agent:image for this project.`, "volumes_would_be_empty"},
	{`volume env_1-data has no disk image under /var/lib/kild-agent/block-volumes. A microVM mounts volumes of the v/image driver only, not directories (v/dir).`, "microvm_volume_driver"},
	{`the filesystem of the volume data is damaged (there is no ext4 on its disk), so it was not mounted and nothing in it was changed.`, "microvm_volume_damaged"},
	{`the VM did not answer within 10s (bootTimeoutMs in the c/microvm settings). A machine that is very busy, or that is a virtual machine itself, may need longer`, "microvm_start_failed"},
	{`the VM needed more memory on this machine than it may use: 304 MiB for the guest and 130 MiB for Firecracker. Raise Host memory per VM (hostMemoryMiB) in Settings → Components → microvm`, "microvm_start_failed"},

	{`there is no MicroVMs component (c/microvm) on this server. Add it in Settings, Components. It needs a machine with KVM (/dev/kvm). To build without one: kild config set builder.isolation.untrusted container (or where the project sets it). Builds then share this machine's kernel with everything on it`, "build_isolation_refused"},
	{`builder.isolation is "microVM" in instance.yaml, and this version of Kild knows container and microvm only. It could ask for a microVM, so nothing was built. Correct it there and restart kild`, "build_isolation_refused"},

	// builds
	{`Build failed: process "/bin/sh -c npm ci" did not complete successfully: exit code: 1` + StaleNote(StaleCache("npm error code EINTEGRITY")), "stale_cache"},
	{`ERROR: failed to solve: failed to read dockerfile: open Dockerfile: no such file or directory`, "dockerfile_missing"},
	{`ERROR: failed to solve: failed to compute cache key: failed to calculate checksum of ref abc::def: "/package.json": not found`, "build_copy_missing"},
	{`ERROR: failed to solve: process "/bin/sh -c npm ci" did not complete successfully: exit code: 1`, "build_step_failed"},
	{`fatal: could not read Username for 'https://github.com': terminal prompts disabled`, "git_auth"},
	{`git@github.com: Permission denied (publickey).`, "git_auth"},

	// Kild's server
	{`database is locked (5) (SQLITE_BUSY)`, "db_locked"},
	{`attempt to write a readonly database (8)`, "db_readonly"},
	{`database disk image is malformed (11)`, "db_corrupt"},
	{`FATAL: password authentication failed for user "kild" (SQLSTATE 28P01)`, "db_auth"},
	{`FATAL: sorry, too many clients already (SQLSTATE 53300)`, "db_too_many_connections"},
	{`Dirty database version 12. Fix and force version.`, "migration_failed"},
	{`fatal error: runtime: out of memory`, "host_out_of_memory"},
	{`open /var/lib/kild/kild.db: permission denied`, "state_dir_permission"},

	// services and volumes on several nodes (core/deploy, core/placement)
	{`Volume pgdata is on server and on berlin-1, and Kild does not know which copy is the right one. Choose it: kild volumes move pgdata --to <node> --use-copy`, "volume_copy_unclear"},
	{`Kild forgot which machine writes volume pgdata (its database may be from an older backup). server has it, but berlin-1 does not answer and may have newer data.`, "volume_copy_unclear"},
	{`berlin-1 does not answer, so the data of volume pgdata cannot be copied from it.`, "volume_node_lost"},
	{`berlin-1 has a copy of volume pgdata that may hold data nothing else has, so nothing is copied over it.`, "volume_old_copy"},
	{`Copy failed: write /x: no space left on this machine for the volume`, "volume_copy_stopped"},
	{`nothing went from server to berlin-1 for 15m0s`, "volume_copy_stopped"},
	{`No machine can run it now, so it waits and starts by itself once one can. server: 1 RTX 4090 needed, and it has 0 of 2 free (used by Ollama)`, "no_gpu_fits"},
	{`No machine in eu can run it now, so it waits and starts by itself once one can. server: Not enough memory`, "no_node_fits"},
	{`node berlin-1 has been unreachable since 14:02 UTC. What runs there keeps running.`, "node_unreachable"},
	{`berlin-1 has not answered for 3m0s and its agent is not connected, so it is switched off or has no network. Start it, or check its network, then look again: kild nodes mesh test server berlin-1`, "node_no_path"},

	// generic text that must not get a hint
	{`Not found`, ""},
	{`The service was deleted.`, ""},
	{`Sign in, or send a token as Authorization: Bearer kild_pat_….`, ""},
	{`webhook answered 429 Too Many Requests`, ""},
	{`the process exited with code 1`, ""},
	{`permission denied: you may not edit this project`, ""},
	{`containerd: task abc not found`, ""},
	{`unexpected EOF`, ""},
	{`it stopped (exit code 0)`, ""},
	{`connection reset by peer`, ""},
	{`12:34:56 started; listening on :8080`, ""},
	{`the executable was updated`, ""},
}

// aliases: samples whose expected code is spelled for readability above.
var aliases = map[string]string{"userns_down_alias": "userns_denied", "exec_not_found_crun": "exec_not_found"}

func TestSamples(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range samples {
		want := s.code
		if a, ok := aliases[want]; ok {
			want = a
		}
		got := ""
		if h := Explain(s.text); h != nil {
			got = h.Code
		}
		if got != want {
			t.Errorf("%q\n got %q, want %q", s.text, got, want)
		}
		seen[want] = true
	}
	for _, p := range Catalog() {
		if !seen[p.Code] {
			t.Errorf("pattern %s has no sample", p.Code)
		}
	}
}

func TestFill(t *testing.T) {
	h := Explain(`listen tcp 0.0.0.0:8080: bind: address already in use`)
	if h.Title != "Port 8080 is already in use" || !strings.Contains(h.Steps[0].Command, ":8080") {
		t.Fatalf("captures not filled: %+v", h)
	}
	h = Explain(`dial tcp [::1]:5432: connect: connection refused`)
	if h == nil || h.Steps[0].Command != "curl -v --max-time 5 telnet://[::1]:5432" {
		t.Fatalf("host and port not filled: %+v", h)
	}
	// The catalog itself is never changed by a fill.
	for _, p := range Catalog() {
		if p.Code == "port_in_use" && !strings.Contains(p.Title, "{1}") {
			return
		}
	}
	t.Fatal("the first port_in_use pattern lost its {1}")
}

func TestRegisterGoesFirst(t *testing.T) {
	mu.Lock()
	saved := patterns
	mu.Unlock()
	defer func() { mu.Lock(); patterns = saved; mu.Unlock() }()
	Register(Pattern{Match: `no space left on device: my plugin`, Hint: Hint{Code: "plugin_disk", Title: "t", Why: "w", Steps: []Step{{Text: "s"}}}})
	if h := Explain("write x: no space left on device: my plugin"); h == nil || h.Code != "plugin_disk" {
		t.Fatalf("a registered pattern must win over the built-in one, got %+v", h)
	}
	for _, bad := range []string{`(?i)x`, `(?P<n>x)`, `a(?=b)`, `[[:alpha:]]`, `(`} {
		if check(Pattern{Match: bad, Hint: Hint{Code: "c", Title: "t", Steps: []Step{{Text: "s"}}}}) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// The dashboard bundles the catalog (and the samples, for its own test):
// refresh with KILD_UPDATE_MOCK=1 go test ./core/fixes -run TestWebMirror.
const (
	webCatalog = "../../web/src/fixes/catalog.gen.json"
	webSamples = "../../web/src/fixes/samples.gen.json"
)

func TestWebMirror(t *testing.T) {
	type sample struct {
		Text string `json:"text"`
		Code string `json:"code"`
	}
	ss := make([]sample, len(samples))
	for i, s := range samples {
		c := s.code
		if a, ok := aliases[c]; ok {
			c = a
		}
		ss[i] = sample{s.text, c}
	}
	for path, v := range map[string]any{webCatalog: Catalog(), webSamples: ss} {
		want, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, '\n')
		if os.Getenv("KILD_UPDATE_MOCK") == "1" {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run KILD_UPDATE_MOCK=1 go test ./core/fixes -run TestWebMirror)", err)
		}
		var a, b any
		_ = json.Unmarshal(got, &a)
		_ = json.Unmarshal(want, &b)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("%s is stale: run KILD_UPDATE_MOCK=1 go test ./core/fixes -run TestWebMirror", path)
		}
	}
}
