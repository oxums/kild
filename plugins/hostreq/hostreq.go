// Package hostreq declares the host programs Kild's own components need (D114),
// once each: the components list them in sdk.Info.Requirements and end their
// errors with Requirement.Fix(), so the add form, a degraded instance and the
// error show the same complete command.
//
// Every command was checked against the project's official install page or
// the distribution's package index on 2026-12-17 (sources in DocsURL and in
// docs/04-component-system.md). Order matters: the first recipe that fits the
// host wins, so RHEL-family recipes come before Fedora ones (Rocky and Alma
// list fedora in ID_LIKE) and Ubuntu ones before Debian ones (ID_LIKE=debian).
package hostreq

import "github.com/lu2000luk/kild/sdk/go/require"

var (
	linux  = []string{"linux"}
	darwin = []string{"darwin"}
	unixes = []string{"linux", "darwin"}
	el     = []string{"rhel", "centos", "rocky", "almalinux"}
)

// apt, dnf, apk, pacman and brew are the plain distribution-package recipes.
func apt(pkgs string) require.Recipe {
	return require.Recipe{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
		Command: "sudo apt-get update && sudo apt-get install -y " + pkgs}
}

func dnf(pkgs string) require.Recipe {
	return require.Recipe{ID: "dnf", Label: "Fedora / RHEL", OS: append([]string{"fedora"}, el...), GOOS: linux, Manager: "dnf", NeedsRoot: true,
		Command: "sudo dnf install -y " + pkgs}
}

// apk runs as root: minimal Alpine has no sudo.
func apk(pkgs string) require.Recipe {
	return require.Recipe{ID: "apk", Label: "Alpine (as root)", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true, Command: "apk add " + pkgs}
}

func pacman(pkgs string) require.Recipe {
	return require.Recipe{ID: "pacman", Label: "Arch", OS: []string{"arch"}, GOOS: linux, Manager: "pacman", NeedsRoot: true,
		Command: "sudo pacman -S --needed --noconfirm " + pkgs}
}

func brew(pkgs string) require.Recipe {
	return require.Recipe{ID: "brew", Label: "macOS (Homebrew)", GOOS: darwin, Manager: "brew", Command: "brew install " + pkgs}
}

// distro is the same package name on every distribution.
func distro(pkg string, withBrew bool) []require.Recipe {
	out := []require.Recipe{apt(pkg), dnf(pkg), apk(pkg), pacman(pkg)}
	if withBrew {
		out = append(out, brew(pkg))
	}
	return out
}

// Package is a program with the package it comes from on each family of
// distributions; "" where there is none.
func Package(program, deb, rpm, alpine, arch string) require.Requirement {
	r := require.Requirement{Name: program, Binaries: []string{program}}
	for _, x := range []struct {
		pkg    string
		recipe func(string) require.Recipe
	}{{deb, apt}, {rpm, dnf}, {alpine, apk}, {arch, pacman}} {
		if x.pkg != "" {
			r.Recipes = append(r.Recipes, x.recipe(x.pkg))
		}
	}
	return r
}

// uname is the release-asset architecture name: x86_64 → amd64, aarch64 → arm64.
const uname = `$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')`

// ---- container runtimes (the kild agent, root) ----

// KVM is the processor's virtualization, offered by the kernel. The command
// loads its module now and at every start.
var KVM = require.Requirement{
	Name: "KVM", DocsURL: "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/microvms.mdx#what-the-machine-needs",
	Why: "Every microVM runs on it. If the command fails, virtualization is turned off in the machine's firmware, or this is a virtual server " +
		"whose provider allows no VMs inside: take one with nested virtualization, or a dedicated server.",
	Paths: []string{"/dev/kvm"},
	Recipes: []require.Recipe{
		{ID: "modprobe", Label: "Load the kernel module", GOOS: linux, NeedsRoot: true,
			Command: "for m in kvm_intel kvm_amd; do sudo modprobe $m && echo $m | sudo tee /etc/modules-load.d/kvm.conf && break; done; ls /dev/kvm"},
	},
}

// Incus runs c/kvm's virtual machines. Debian and Ubuntu ship versions before
// 6.0.6, so their recipe takes the Incus project's own packages (Zabbly, the
// long-term version 7.0). Each command also makes the place for the disks, when
// there is none: `incus admin init --minimal`.
var Incus = require.Requirement{
	Name: "Incus", DocsURL: "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx#what-the-machine-needs",
	Why:         "Runs the virtual machines and keeps their disks. Kild works in a project of its own in it, and leaves everything else there alone.",
	Binaries:    []string{"incus"},
	VersionArgs: []string{"--version"},
	MinVersion:  "6.0.6",
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu (Zabbly's repository)", OS: []string{"debian", "ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			DocsURL: "https://github.com/zabbly/incus",
			Command: `sudo apt-get update && sudo apt-get install -y ca-certificates curl && sudo install -m 0755 -d /etc/apt/keyrings && . /etc/os-release && ` +
				`sudo curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc && ` +
				`printf 'Types: deb\nURIs: https://pkgs.zabbly.com/incus/lts-7.0\nSuites: %s\nComponents: main\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/zabbly.asc\n' "${UBUNTU_CODENAME:-$VERSION_CODENAME}" "$(dpkg --print-architecture)" | sudo tee /etc/apt/sources.list.d/zabbly-incus-lts-7.0.sources >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y incus && ` + incusInit},
		{ID: "dnf-rhel", Label: "RHEL / Rocky / Alma (a community repository)", OS: el, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://linuxcontainers.org/incus/docs/main/installing/",
			Command: `sudo dnf install -y epel-release dnf-plugins-core && sudo dnf config-manager --enable crb && ` +
				`{ sudo dnf copr enable -y neelc/incus || sudo curl -fsSL "https://copr.fedorainfracloud.org/coprs/neelc/incus/repo/rhel+epel-$(rpm -E %rhel)/neelc-incus-rhel+epel-$(rpm -E %rhel).repo" -o /etc/yum.repos.d/neelc-incus.repo; } && ` +
				`sudo dnf install -y incus && sudo systemctl enable --now incus && ` + incusInit},
		{ID: "dnf", Label: "Fedora", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://linuxcontainers.org/incus/docs/main/installing/",
			Command: "sudo dnf install -y incus && sudo systemctl enable --now incus && " + incusInit},
		{ID: "pacman", Label: "Arch", OS: []string{"arch"}, GOOS: linux, Manager: "pacman", NeedsRoot: true,
			DocsURL: "https://linuxcontainers.org/incus/docs/main/installing/",
			Command: "sudo pacman -S --needed --noconfirm incus qemu-base edk2-ovmf && sudo systemctl enable --now incus && " + incusInit},
	},
}

// incusInit leaves an Incus alone that was set up before.
const incusInit = `{ sudo incus storage show default >/dev/null 2>&1 || sudo incus admin init --minimal; }`

var Containerd = require.Requirement{
	Name: "containerd", DocsURL: "https://github.com/containerd/containerd/blob/main/docs/getting-started.md",
	Why:      "c/container and c/gvisor run workloads through this node's containerd and its runc v2 shim (containerd-shim-runc-v2, part of the package).",
	Binaries: []string{"containerd-shim-runc-v2"},
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: "sudo apt-get update && sudo apt-get install -y containerd && sudo systemctl enable --now containerd"},
		{ID: "apt-docker", Label: "Debian / Ubuntu, Docker's repository (newer)", OS: []string{"debian", "ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			DocsURL: "https://docs.docker.com/engine/install/debian/",
			Command: `sudo apt-get update && sudo apt-get install -y ca-certificates curl && sudo install -m 0755 -d /etc/apt/keyrings && . /etc/os-release && ` +
				`sudo curl -fsSL https://download.docker.com/linux/$ID/gpg -o /etc/apt/keyrings/docker.asc && sudo chmod a+r /etc/apt/keyrings/docker.asc && ` +
				`printf 'Types: deb\nURIs: https://download.docker.com/linux/%s\nSuites: %s\nComponents: stable\nArchitectures: %s\nSigned-By: /etc/apt/keyrings/docker.asc\n' "$ID" "${UBUNTU_CODENAME:-$VERSION_CODENAME}" "$(dpkg --print-architecture)" | sudo tee /etc/apt/sources.list.d/docker.sources >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y containerd.io && sudo systemctl enable --now containerd`},
		{ID: "dnf-rhel", Label: "RHEL / Rocky / Alma (Docker's repository)", OS: el, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://docs.docker.com/engine/install/rhel/",
			Command: "sudo dnf install -y dnf-plugins-core && sudo dnf config-manager --add-repo https://download.docker.com/linux/rhel/docker-ce.repo && " +
				"sudo dnf install -y containerd.io && sudo systemctl enable --now containerd"},
		{ID: "dnf", Label: "Fedora", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			Command: "sudo dnf install -y containerd && sudo systemctl enable --now containerd"},
		{ID: "apk", Label: "Alpine (as root)", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true,
			Command: "apk add containerd containerd-openrc && rc-update add containerd default && rc-service containerd start"},
		{ID: "pacman", Label: "Arch", OS: []string{"arch"}, GOOS: linux, Manager: "pacman", NeedsRoot: true,
			Command: "sudo pacman -S --needed --noconfirm containerd && sudo systemctl enable --now containerd"},
	},
}

var OCIRuntime = require.Requirement{
	Name: "crun (or runc)", DocsURL: "https://github.com/containers/crun",
	Why:      "The OCI runtime c/container starts workload processes with; runtime auto prefers crun and falls back to runc.",
	Binaries: []string{"crun", "runc"},
	Recipes:  distro("crun", false),
}

var Runsc = require.Requirement{
	Name: "runsc (gVisor)", DocsURL: "https://gvisor.dev/docs/user_guide/install/",
	Why:      "gVisor's runtime: c/gvisor runs every workload and sandbox inside it. Or set runsc to its absolute path.",
	Binaries: []string{"runsc"},
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu (gVisor's repository)", OS: []string{"debian", "ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			Command: `sudo apt-get update && sudo apt-get install -y apt-transport-https ca-certificates curl gnupg && ` +
				`curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor --yes -o /usr/share/keyrings/gvisor-archive-keyring.gpg && ` +
				`echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" | sudo tee /etc/apt/sources.list.d/gvisor.list >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y runsc`},
		{ID: "binary", Label: "Release binary (any Linux, needs zstd)", GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "curl", NeedsRoot: true,
			Command: `ARCH=$(uname -m) && URL=https://storage.googleapis.com/gvisor/releases/release/latest/$ARCH && cd "$(mktemp -d)" && ` +
				`curl -fsSLO "$URL/gvisor.tar.zstd" -O "$URL/gvisor.tar.zstd.sha512" && sha512sum -c gvisor.tar.zstd.sha512 && sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin`},
	},
}

var Qemu = require.Requirement{
	Name: "QEMU user emulation", Optional: true, DocsURL: "https://github.com/tonistiigi/binfmt",
	Why:      "Only to run images built for another CPU architecture: registers qemu-<arch> with the kernel's binfmt_misc.",
	Binaries: []string{"qemu-aarch64-static", "qemu-x86_64-static", "qemu-riscv64-static", "qemu-aarch64", "qemu-x86_64", "qemu-riscv64"},
	Paths:    []string{"/proc/sys/fs/binfmt_misc/qemu-aarch64", "/proc/sys/fs/binfmt_misc/qemu-x86_64", "/proc/sys/fs/binfmt_misc/qemu-riscv64"},
	Recipes: []require.Recipe{
		// Debian 13 / Ubuntu 26.04 renamed it qemu-user-binfmt; on 26.04 qemu-user-static is ambiguous, so the fallback.
		{ID: "apt", Label: "Debian / Ubuntu", OS: []string{"debian", "ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: "sudo apt-get update && { sudo apt-get install -y qemu-user-static || sudo apt-get install -y qemu-user-binfmt; }"},
		{ID: "docker", Label: "Docker (until the next reboot)", GOOS: linux, Manager: "docker", NeedsRoot: true,
			Command: "sudo docker run --privileged --rm tonistiigi/binfmt --install all"},
		{ID: "dnf", Label: "Fedora", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			Command: "sudo dnf install -y qemu-user-static && sudo systemctl restart systemd-binfmt"},
		{ID: "apk", Label: "Alpine (as root)", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true,
			Command: "apk add qemu-openrc qemu-aarch64 qemu-x86_64 qemu-riscv64 && rc-update add qemu-binfmt && rc-service qemu-binfmt start"},
	},
}

// ---- builders (the server, as its own user) ----

var Nixpacks = require.Requirement{
	Name: "nixpacks", DocsURL: "https://nixpacks.com/docs/install",
	Why:      "b/nixpacks plans builds with the nixpacks program, which Kild does not ship (Nixpacks is in maintenance mode; Railpack is its successor).",
	Binaries: []string{"nixpacks"},
	Paths:    []string{"~/.local/bin/nixpacks"},
	Recipes: []require.Recipe{
		brew("nixpacks"),
		{ID: "script-user", Label: "Install script, for Kild's user (~/.local/bin)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "curl",
			Command: "mkdir -p ~/.local/bin && curl -sSL https://nixpacks.com/install.sh | bash -s -- -y -b ~/.local/bin"},
		{ID: "script", Label: "Install script, system-wide (/usr/local/bin)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "curl", NeedsRoot: true,
			Command: "curl -sSL https://nixpacks.com/install.sh | sudo bash -s -- -y"},
	},
}

var Git = require.Requirement{
	Name: "git", DocsURL: "https://git-scm.com/downloads/linux",
	Why:      "Clones the repositories Kild builds.",
	Binaries: []string{"git"},
	Recipes:  distro("git", true),
}

var GitLFS = require.Requirement{
	Name: "git-lfs", Optional: true, DocsURL: "https://git-lfs.com",
	Why:      "Only when gitLfs is on: fetches Git LFS files after cloning.",
	Binaries: []string{"git-lfs"},
	Recipes:  distro("git-lfs", true),
}

var SSH = require.Requirement{
	Name: "OpenSSH client", Optional: true, DocsURL: "https://www.openssh.com",
	Why:      "Only for repositories cloned over SSH with a deploy key.",
	Binaries: []string{"ssh"},
	Recipes:  []require.Recipe{apt("openssh-client"), dnf("openssh-clients"), apk("openssh-client"), pacman("openssh")},
}

var UIDMap = require.Requirement{
	Name: "newuidmap and newgidmap", Optional: true, DocsURL: "https://github.com/moby/buildkit/blob/master/docs/rootless.md",
	Why:      "Only for rootless BuildKit (Kild not running as root): they map the build's user namespace.",
	Binaries: []string{"newuidmap"},
	Recipes:  []require.Recipe{apt("uidmap"), dnf("shadow-utils"), apk("shadow-uidmap")},
}

// BuildKit is what every BuildKit builder (b/dockerfile, b/railpack, b/nixpacks) needs; BuildKit itself is downloaded by Kild.
var BuildKit = []require.Requirement{Git, GitLFS, SSH, UIDMap}

// ---- network, volumes (the kild agent, root) ----

var IPRoute = require.Requirement{
	Name: "ip (iproute2)", DocsURL: "https://wiki.linuxfoundation.org/networking/iproute2",
	Why:      "Creates the bridges, veth pairs and network namespaces of net/bridge.",
	Binaries: []string{"ip"},
	Recipes:  []require.Recipe{apt("iproute2"), dnf("iproute"), apk("iproute2"), pacman("iproute2")},
}

var NFTables = require.Requirement{
	Name: "nft (nftables)", DocsURL: "https://wiki.nftables.org",
	Why:      "net/bridge's firewall, NAT and port forwards.",
	Binaries: []string{"nft"},
	Recipes:  distro("nftables", false),
}

var WireGuard = require.Requirement{
	Name: "wg (wireguard-tools)", Optional: true, DocsURL: "https://www.wireguard.com/install/",
	Why:      "For the network between nodes, and for WireGuard egress paths (through an egress gateway).",
	Binaries: []string{"wg"},
	Recipes:  distro("wireguard-tools", false),
}

var NFS = require.Requirement{
	Name: "NFS client (mount.nfs)", DocsURL: "https://linux-nfs.org",
	Why:      "v/nfs mounts NFS exports with mount(8), whose mount.nfs helper negotiates the protocol.",
	Binaries: []string{"mount.nfs"},
	Paths:    []string{"/sbin/mount.nfs", "/usr/sbin/mount.nfs"},
	Recipes:  []require.Recipe{apt("nfs-common"), dnf("nfs-utils"), apk("nfs-utils"), pacman("nfs-utils")},
}

var ZFS = require.Requirement{
	Name: "OpenZFS tools (zfs, zpool)", DocsURL: "https://openzfs.github.io/openzfs-docs/Getting%20Started/",
	Why:      "v/zfs makes each volume a dataset and snapshots it. The kernel module comes with them.",
	Binaries: []string{"zfs"},
	Recipes: []require.Recipe{
		{ID: "apt-ubuntu", Label: "Ubuntu", OS: []string{"ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: "sudo apt-get update && sudo apt-get install -y zfsutils-linux"},
		{ID: "apt", Label: "Debian (backports, contrib)", OS: []string{"debian"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			DocsURL: "https://openzfs.github.io/openzfs-docs/Getting%20Started/Debian/index.html",
			Command: `CN=$(. /etc/os-release && echo $VERSION_CODENAME) && echo "deb http://deb.debian.org/debian $CN-backports main contrib non-free-firmware" | sudo tee /etc/apt/sources.list.d/zfs-backports.list >/dev/null && ` +
				`printf 'Package: src:zfs-linux\nPin: release n=%s-backports\nPin-Priority: 990\n' "$CN" | sudo tee /etc/apt/preferences.d/90_zfs >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y linux-headers-$(dpkg --print-architecture) && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y zfs-dkms zfsutils-linux`},
		{ID: "dnf-rhel", Label: "RHEL / Rocky / Alma (OpenZFS repository, kmod)", OS: el, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://openzfs.github.io/openzfs-docs/Getting%20Started/RHEL-based%20distro/index.html",
			Command: `sudo dnf install -y https://zfsonlinux.org/epel/zfs-release-3-0$(rpm --eval "%{dist}").noarch.rpm && sudo dnf config-manager --disable zfs && sudo dnf config-manager --enable zfs-kmod && sudo dnf install -y zfs`},
		{ID: "dnf", Label: "Fedora (OpenZFS repository)", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://openzfs.github.io/openzfs-docs/Getting%20Started/Fedora/index.html",
			Command: `(sudo rpm -e --nodeps zfs-fuse 2>/dev/null || true) && sudo dnf install -y https://zfsonlinux.org/fedora/zfs-release-3-2$(rpm --eval "%{dist}").noarch.rpm && ` +
				`sudo dnf install -y kernel-devel-$(uname -r | awk -F'-' '{print $1}') && sudo dnf install -y zfs && sudo modprobe zfs`},
		apk("zfs"),
	},
}

var Btrfs = require.Requirement{
	Name: "btrfs-progs", DocsURL: "https://btrfs.readthedocs.io",
	Why:      "v/btrfs makes each volume a subvolume, with quotas and snapshots.",
	Binaries: []string{"btrfs"},
	Recipes: []require.Recipe{
		apt("btrfs-progs"),
		{ID: "dnf-epel", Label: "Rocky / Alma (EPEL)", OS: []string{"rocky", "almalinux", "centos"}, GOOS: linux, Manager: "dnf", NeedsRoot: true,
			Command: "sudo dnf install -y epel-release && sudo dnf install -y btrfs-progs"},
		{ID: "dnf", Label: "Fedora", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true, Command: "sudo dnf install -y btrfs-progs"},
		apk("btrfs-progs"), pacman("btrfs-progs"),
	},
}

// ---- GPUs (D381) ----

// None of these is in a component's requirements: only a machine whose GPUs an
// admin gives to services needs them, and core/gpu names them then. NVIDIA's
// commands are from its guides and Ubuntu's for servers, checked on 2026-12-29.
//
// A Proxmox host says that it is Debian, with a kernel of its own ("6.8.12-1-pve").
// That needs headers of another name, and its firmware package takes the place of
// Debian's: to install one of those would remove Proxmox's kernel. By the package
// lists of Proxmox VE 8 and 9, read on 2026-12-30.

// cudaArch is what NVIDIA's repositories call the machine's architecture.
const cudaArch = `A=$([ "$(uname -m)" = aarch64 ] && echo sbsa || echo x86_64)`

var NVIDIADriver = require.Requirement{
	Name: "NVIDIA driver", DocsURL: "https://docs.nvidia.com/datacenter/tesla/driver-installation-guide/latest/",
	Why:      "Runs the cards. Its nvidia-smi lists them.",
	Binaries: []string{"nvidia-smi"},
	Recipes: []require.Recipe{
		{ID: "apt-ubuntu", Label: "Ubuntu (signed for Secure Boot)", OS: []string{"ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			DocsURL: "https://ubuntu.com/server/docs/how-to/graphics/install-nvidia-drivers/",
			Command: "sudo apt-get update && sudo apt-get install -y ubuntu-drivers-common && sudo ubuntu-drivers install"},
		{ID: "apt", Label: "Debian (NVIDIA's repository)", OS: []string{"debian"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			Command: `. /etc/os-release && ` + cudaArch + ` && for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do [ ! -f "$f" ] || sudo sed -i -E '/^(deb|Components:)/{/contrib/!s/ main/ main contrib/}' "$f"; done && ` +
				`sudo apt-get update && sudo apt-get install -y curl ca-certificates "$(uname -r | grep -q pve && echo proxmox || echo linux)-headers-$(uname -r)" && cd "$(mktemp -d)" && ` +
				`curl -fsSLO "https://developer.download.nvidia.com/compute/cuda/repos/debian$VERSION_ID/$A/cuda-keyring_1.1-1_all.deb" && sudo dpkg -i cuda-keyring_1.1-1_all.deb && ` +
				`sudo apt-get update && sudo apt-get install -y nvidia-open`},
		{ID: "dnf-rhel", Label: "RHEL / Rocky / Alma (NVIDIA's repository)", OS: el, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "dnf", NeedsRoot: true,
			Command: `N=$(rpm -E %rhel) && ` + cudaArch + ` && sudo dnf install -y dnf-plugins-core "https://dl.fedoraproject.org/pub/epel/epel-release-latest-$N.noarch.rpm" && sudo /usr/bin/crb enable && ` +
				`sudo dnf config-manager --add-repo "https://developer.download.nvidia.com/compute/cuda/repos/rhel$N/$A/cuda-rhel$N.repo" && ` +
				`{ [ "$N" -ge 10 ] || sudo dnf module enable -y nvidia-driver:open-dkms; } && ` +
				`sudo dnf install -y "$([ "$N" -ge 9 ] && echo kernel-devel-matched || echo "kernel-devel-$(uname -r)")" kernel-headers nvidia-open`},
		{ID: "dnf", Label: "Fedora (NVIDIA's repository)", OS: []string{"fedora"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "dnf", NeedsRoot: true,
			Command: `N=$(rpm -E %fedora) && ` + cudaArch + ` && sudo dnf config-manager addrepo --overwrite --from-repofile="https://developer.download.nvidia.com/compute/cuda/repos/fedora$N/$A/cuda-fedora$N.repo" && ` +
				`sudo dnf install -y kernel-devel-matched kernel-headers nvidia-open`},
		pacman(`nvidia-open-dkms nvidia-utils $(sed 's/$/-headers/' /usr/lib/modules/*/pkgbase)`), // for every kernel that is installed; nvidia-open only fits the one named linux
	},
}

var NVIDIAToolkit = require.Requirement{
	Name: "NVIDIA Container Toolkit", DocsURL: "https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html",
	Why:      "Describes the cards to containers (its device file, CDI), and brings the driver's files into them.",
	Binaries: []string{"nvidia-ctk"},
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu (NVIDIA's repository)", OS: []string{"debian", "ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			Command: `sudo apt-get update && sudo apt-get install -y ca-certificates curl gnupg && ` +
				`curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey | sudo gpg --dearmor --yes -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg && ` +
				`curl -fsSL https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' | sudo tee /etc/apt/sources.list.d/nvidia-container-toolkit.list >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y nvidia-container-toolkit`},
		{ID: "dnf", Label: "Fedora / RHEL (NVIDIA's repository)", OS: append([]string{"fedora"}, el...), GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "dnf", NeedsRoot: true,
			Command: "curl -fsSL https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo | sudo tee /etc/yum.repos.d/nvidia-container-toolkit.repo >/dev/null && " +
				"sudo dnf install -y nvidia-container-toolkit"},
		pacman("nvidia-container-toolkit"),
	},
}

// AMD's and Intel's drivers come with Linux. Kernels for servers and virtual
// machines often leave them out, and no distribution puts the cards' firmware on
// every machine. The lists of names (libdrm, pci.ids) say what a card is called.
// Packages checked on 2026-12-30: Ubuntu keeps the drivers in linux-modules-extra
// up to 24.04, Debian's kernel for clouds has none and starts before the full one
// as long as it is installed, Fedora and RHEL have them in kernel-modules.
var AMDDriver = linuxGPU("AMD", "https://instinct.docs.amd.com/projects/amdgpu-docs/en/latest/", []string{"/sys/module/amdgpu"},
	"firmware-amd-graphics", "amd-gpu-firmware", "linux-firmware-amdgpu", "linux-firmware-amdgpu")

// AMDNewer is a kernel whose driver for AMD's cards clears their memory (6.10).
// Checked on 2026-12-30: Ubuntu 24.04 has 7.0, Debian 12 has 6.12, Proxmox VE 8
// has 6.14. Those of Fedora, Arch, Alpine and Red Hat have it with their updates.
// Debian 11 has none, and a list of packages that is not there would break every
// later apt-get update.
var AMDNewer = require.Requirement{
	Name: "AMD graphics driver from Linux 6.10 or newer", DocsURL: "https://instinct.docs.amd.com/projects/amdgpu-docs/en/latest/",
	Why:   "Clears what a program leaves in the memory of a card.",
	Paths: []string{"/sys/module/amdgpu"},
	Recipes: []require.Recipe{
		{ID: "apt-ubuntu", Label: "Ubuntu 24.04. An older one has no such kernel, so upgrade the system first", OS: []string{"ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: `sudo apt-get update && sudo apt-get install -y "linux-generic-hwe-$(. /etc/os-release && echo "$VERSION_ID")" && sudo reboot`},
		{ID: "apt", Label: "Debian 12 (its backports), Proxmox VE 8. An older one has no such kernel, so upgrade the system first", OS: []string{"debian"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
			Command: `if uname -r | grep -q pve; then sudo apt-get update && sudo apt-get install -y proxmox-kernel-6.14; else ` +
				`CN=$(. /etc/os-release && echo "$VERSION_CODENAME") && L=/etc/apt/sources.list.d/kild-backports.list && echo "deb http://deb.debian.org/debian $CN-backports main" | sudo tee $L >/dev/null && ` +
				`{ sudo apt-get update || { sudo rm $L; false; }; } && sudo apt-get install -y -t "$CN-backports" "linux-image-$(dpkg --print-architecture)"; fi && sudo reboot`},
		{ID: "dnf", Label: "Fedora / RHEL", OS: append([]string{"fedora"}, el...), GOOS: linux, Manager: "dnf", NeedsRoot: true, Command: "sudo dnf upgrade -y && sudo reboot"},
		{ID: "apk", Label: "Alpine (as root), 3.21 or newer", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true, Command: "apk upgrade -U && reboot"},
	},
}

var IntelDriver = linuxGPU("Intel", "https://dgpu-docs.intel.com/driver/installation.html", []string{"/sys/module/i915", "/sys/module/xe"},
	`"$([ "${VERSION_ID:-99}" -ge 13 ] && echo firmware-intel-graphics || echo firmware-misc-nonfree)"`, "intel-gpu-firmware", "linux-firmware-intel", "linux-firmware-i915 linux-firmware-xe")

// linuxGPU names a maker's firmware on Debian, Fedora, Arch and Alpine.
func linuxGPU(maker, docs string, paths []string, debian, fedora, arch, alpine string) require.Requirement {
	return require.Requirement{
		Name: maker + " graphics driver", DocsURL: docs,
		Why:   "Runs the cards. It is part of Linux, but not of every kernel, and the cards need their firmware.",
		Paths: paths,
		Recipes: []require.Recipe{
			{ID: "apt-ubuntu", Label: "Ubuntu", OS: []string{"ubuntu"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
				Command: `sudo apt-get update && sudo apt-get install -y linux-firmware libdrm-common pci.ids $(apt-cache search --names-only "^linux-modules-extra-$(uname -r)\$" | cut -d ' ' -f 1)`},
			{ID: "apt", Label: "Debian (with its section for firmware)", OS: []string{"debian"}, GOOS: linux, Manager: "apt-get", NeedsRoot: true,
				Command: `. /etc/os-release && for f in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do [ ! -f "$f" ] || sudo sed -i -E '/^(deb|Components:)/{/non-free-firmware/!s/ main/ main non-free-firmware/}' "$f"; done && ` +
					`F=` + debian + ` && { ! uname -r | grep -q pve || F=pve-firmware; } && ` +
					`sudo apt-get update && sudo apt-get install -y libdrm-common pci.ids "$F" && { ! uname -r | grep -q cloud || { A=$(dpkg --print-architecture) && ` +
					`sudo apt-get install -y "linux-image-$A" && sudo DEBIAN_FRONTEND=noninteractive apt-get remove -y "linux-image-$(uname -r)" "linux-image-cloud-$A"; }; }`},
			{ID: "dnf-rhel", Label: "RHEL / Rocky / Alma", OS: el, GOOS: linux, Manager: "dnf", NeedsRoot: true,
				Command: `sudo dnf install -y kernel-modules libdrm hwdata "$([ "$(rpm -E %rhel)" -ge 10 ] && echo ` + fedora + ` || echo linux-firmware)"`},
			{ID: "dnf", Label: "Fedora", OS: []string{"fedora"}, GOOS: linux, Manager: "dnf", NeedsRoot: true, Command: "sudo dnf install -y kernel-modules libdrm hwdata " + fedora},
			pacman(arch + " libdrm hwdata"),
			{ID: "apk", Label: "Alpine (as root; start its kernel lts after that, the one named virt has no drivers for cards)", OS: []string{"alpine"}, GOOS: linux, Manager: "apk", NeedsRoot: true,
				Command: "apk add linux-lts libdrm hwdata-pci " + alpine},
		},
	}
}

// ---- routers and tunnels (the server) ----

var Cloudflared = require.Requirement{
	Name: "cloudflared", DocsURL: "https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/downloads/",
	Why:      "Runs the tunnel when Connector is process (the default). With Connector external you run it yourself and Kild does not need it.",
	Binaries: []string{"cloudflared"},
	Recipes: []require.Recipe{
		{ID: "apt", Label: "Debian / Ubuntu (Cloudflare's repository)", OS: []string{"debian", "ubuntu"}, GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "apt-get", NeedsRoot: true,
			DocsURL: "https://pkg.cloudflare.com/index.html",
			Command: `sudo apt-get update && sudo apt-get install -y curl ca-certificates && sudo mkdir -p --mode=0755 /usr/share/keyrings && ` +
				`curl -fsSL https://pkg.cloudflare.com/cloudflare-main.gpg | sudo tee /usr/share/keyrings/cloudflare-main.gpg >/dev/null && ` +
				`echo 'deb [signed-by=/usr/share/keyrings/cloudflare-main.gpg] https://pkg.cloudflare.com/cloudflared any main' | sudo tee /etc/apt/sources.list.d/cloudflared.list >/dev/null && ` +
				`sudo apt-get update && sudo apt-get install -y cloudflared`},
		{ID: "dnf", Label: "Fedora / RHEL (Cloudflare's repository)", OS: append([]string{"fedora"}, el...), GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "dnf", NeedsRoot: true,
			DocsURL: "https://pkg.cloudflare.com/index.html",
			Command: "curl -fsSL https://pkg.cloudflare.com/cloudflared.repo | sudo tee /etc/yum.repos.d/cloudflared.repo >/dev/null && sudo dnf install -y cloudflared"},
		brew("cloudflared"),
		{ID: "binary", Label: "Release binary (any Linux)", GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "curl", NeedsRoot: true,
			Command: "sudo curl -fsSLo /usr/local/bin/cloudflared https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-" + uname + " && sudo chmod +x /usr/local/bin/cloudflared"},
	},
}

var Nginx = require.Requirement{
	Name: "nginx", DocsURL: "https://nginx.org/en/linux_packages.html",
	Why:      "The router itself, when Run the router is on (the default).",
	Binaries: []string{"nginx"},
	Recipes:  distro("nginx", true),
}

var Traefik = require.Requirement{
	Name: "traefik", DocsURL: "https://github.com/traefik/traefik/releases",
	Why:      "The router itself, when Run the router is on (the default).",
	Binaries: []string{"traefik"},
	Recipes: []require.Recipe{
		apk("traefik"), brew("traefik"),
		{ID: "binary", Label: "Release binary (any Linux)", GOOS: linux, Arch: []string{"amd64", "arm64", "riscv64"}, Manager: "curl", NeedsRoot: true,
			Command: `V=$(basename "$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/traefik/traefik/releases/latest)") && A=` + uname + ` && ` +
				`curl -fsSL "https://github.com/traefik/traefik/releases/download/$V/traefik_${V}_linux_$A.tar.gz" | sudo tar -xz -C /usr/local/bin traefik`},
	},
}

var Envoy = require.Requirement{
	Name: "envoy", DocsURL: "https://www.envoyproxy.io/docs/envoy/latest/start/install",
	Why:      "The router itself, when Run the router is on (the default).",
	Binaries: []string{"envoy"},
	Recipes: []require.Recipe{
		brew("envoy"),
		{ID: "binary", Label: "Release binary (glibc Linux)", GOOS: linux, Arch: []string{"amd64", "arm64"}, Manager: "curl", NeedsRoot: true,
			Command: `V=$(basename "$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/envoyproxy/envoy/releases/latest)") && A=$(uname -m | sed 's/aarch64/aarch_64/') && ` +
				`sudo curl -fsSLo /usr/local/bin/envoy "https://github.com/envoyproxy/envoy/releases/download/$V/envoy-${V#v}-linux-$A" && sudo chmod +x /usr/local/bin/envoy`},
	},
}

// ---- function runtimes (the server, as its own user) ----

var Deno = require.Requirement{
	Name: "deno", DocsURL: "https://docs.deno.com/runtime/getting_started/installation/",
	Why:      "Runs f/deno's functions. Or set the binary to its path.",
	Binaries: []string{"deno"},
	Paths:    []string{"~/.deno/bin/deno"},
	Recipes: []require.Recipe{
		brew("deno"), apk("deno"),
		{ID: "script-user", Label: "Install script, for Kild's user (~/.deno; needs unzip)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "curl",
			Command: "curl -fsSL https://deno.land/install.sh | sh -s -- -y"},
		{ID: "script", Label: "Install script, system-wide (/usr/local/bin; needs unzip)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "curl", NeedsRoot: true,
			Command: "curl -fsSL https://deno.land/install.sh | sudo DENO_INSTALL=/usr/local sh -s -- -y"},
	},
}

// FWasm is Kild's own runner. On Linux, Kild downloads it (core/helpers); the
// recipe is for other systems and for whoever builds their own.
var FWasm = require.Requirement{
	Name: "f-wasm", DocsURL: "https://github.com/oxums/kild/releases",
	Why:      "Runs f/wasm's functions (Kild's own program around Wasmtime). Or set the binary to its path.",
	Binaries: []string{"f-wasm"},
	Paths:    []string{"~/.local/bin/f-wasm"},
	Recipes: []require.Recipe{
		{ID: "source-user", Label: "Build from Kild's source, for Kild's user (~/.local/bin; needs git, Rust and a C compiler such as gcc)", GOOS: unixes, Arch: []string{"amd64", "arm64"},
			DocsURL: "https://rustup.rs",
			Command: `cd "$(mktemp -d)" && git clone --depth 1 https://github.com/oxums/kild . && cd tools/f-wasm && cargo build --release && mkdir -p ~/.local/bin && install -m 0755 target/release/f-wasm ~/.local/bin/f-wasm`},
	},
}

var Workerd = require.Requirement{
	Name: "workerd", DocsURL: "https://github.com/cloudflare/workerd",
	Why:      "Runs f/workerd's functions (Cloudflare's Workers runtime). Or set the binary to its path.",
	Binaries: []string{"workerd"},
	Paths:    []string{"~/.local/bin/workerd"},
	Recipes: []require.Recipe{
		{ID: "npm-user", Label: "npm, for Kild's user (~/.local/bin)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "npm",
			Command: "npm install -g --prefix ~/.local workerd"},
		// Cloudflare's own release binaries (workerd-<os>-<64|arm64>.gz): no npm needed.
		{ID: "release-user", Label: "Release binary, for Kild's user (~/.local/bin)", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "curl",
			Command: `mkdir -p ~/.local/bin && curl -fsSL "https://github.com/cloudflare/workerd/releases/latest/download/workerd-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/64/;s/aarch64/arm64/').gz" | gunzip > ~/.local/bin/workerd.part && chmod +x ~/.local/bin/workerd.part && mv ~/.local/bin/workerd.part ~/.local/bin/workerd`},
		{ID: "npm", Label: "npm, system-wide", GOOS: unixes, Arch: []string{"amd64", "arm64"}, Manager: "npm", NeedsRoot: true,
			Command: "sudo npm install -g workerd"},
	},
}
