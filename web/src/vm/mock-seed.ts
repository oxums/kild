// Machines of the in-browser backend (?mock=1): one of each state a person may
// meet. mock/data.ts puts them on the canvas, mock/vm.ts gives them a life.
// `?mockVM=off|empty|error|loading|many|away|hung` shows the rarer answers.
import type { Deployment, Resource } from "@/api/types";
import type { VmImageView, VmSnapshotView, VmView } from "./api";
import { GIB, MIB, vmIcon } from "./logic";

export type VMScene = "" | "off" | "empty" | "error" | "loading" | "many" | "away" | "hung";
/** Read as the mock loads: the first navigation drops the parameter, the tab keeps the scene. */
const scene = ((): VMScene => {
  try {
    const q = new URLSearchParams(location.search).get("mockVM");
    if (q !== null) sessionStorage.setItem("kild.mock.vm", q);
    return (sessionStorage.getItem("kild.mock.vm") ?? "") as VMScene;
  } catch {
    return "";
  }
})();
export const vmScene = () => scene;

const min = 60_000;
const hour = 60 * min;
const day = 24 * hour;

/** What the server knows of a machine beyond its resource and deployment. */
export interface Facts {
  address?: string;
  hostname?: string;
  agent: boolean;
  /** Ago, ms. */
  up?: number;
  used: number;
  cloudInit?: VmView["cloudInit"];
  /** What the server says is wrong with it. */
  trouble?: string;
  snapshots: (Omit<VmSnapshotView, "createdAt"> & { ago: number })[];
  note?: string;
  /** Its system does not react to the shutdown request. */
  ignoresStop?: boolean;
}

const FAILED_LOG = `Cloud-init v. 25.2 running 'modules:config' at Tue, 23 Dec 2026 08:14:02 +0000. Up 21.40 seconds.
Fedora 43 - x86_64 - Updates                    8.4 MB/s |  21 MB     00:02
Last metadata expiration check: 0:00:01 ago on Tue Dec 23 08:14:09 2026.
No match for argument: podman-dockr
Error: Unable to find a match: podman-dockr
2026-12-23 08:14:10,118 - util.py[WARNING]: Failed to install packages: ['podman-dockr', 'git']
2026-12-23 08:14:10,121 - log_util.py[WARNING]: Running module package_update_upgrade_install failed
sh: line 3: /usr/local/bin/register-runner: No such file or directory
2026-12-23 08:14:12,480 - cc_scripts_user.py[WARNING]: Failed to run module scripts_user
Cloud-init v. 25.2 finished at Tue, 23 Dec 2026 08:14:12 +0000. Up 31.92 seconds.`;

export const vmFacts: Record<string, Facts> = {
  res_vm_build: {
    address: "10.42.0.21",
    hostname: "build-box",
    agent: true,
    up: 3 * day + 4 * hour,
    used: 11.4 * GIB,
    cloudInit: { status: "done", errors: [] },
    snapshots: [
      { name: "before-the-upgrade-20261220-101500", ago: 3 * day, clean: true, sizeBytes: 1.9 * GIB },
      { name: "20261212-020000", ago: 11 * day, clean: true, sizeBytes: 3.2 * GIB },
      { name: "first-boot-20261201-164210", ago: 22 * day, clean: false, sizeBytes: 640 * MIB },
    ],
  },
  res_vm_old: { hostname: "staging-box", agent: false, used: 6.1 * GIB, cloudInit: { status: "done", errors: [] }, snapshots: [{ name: "working-20261118-090000", ago: 35 * day, clean: true, sizeBytes: 900 * MIB }] },
  res_vm_runner: {
    address: "10.42.0.23",
    hostname: "runner",
    agent: true,
    up: 26 * min,
    used: 2.8 * GIB,
    cloudInit: {
      status: "error",
      errors: ["package_update_upgrade_install: Failed to install packages: podman-dockr, git", "scripts_user: /usr/local/bin/register-runner: No such file or directory"],
      log: FAILED_LOG,
    },
    snapshots: [],
  },
  res_vm_lab: { hostname: "lab", agent: false, up: 9 * hour, used: 0, note: "This system does not start with Secure Boot, so it is off for this machine.", ignoresStop: true, trouble: "Changed in Incus, outside Kild: limits.memory is 4GiB and was 1.0 GiB. Deploying again puts back what its settings here say, and leaves what was added.", snapshots: [] },
};

type Svc = (r: Partial<Resource> & Pick<Resource, "id" | "environmentId" | "kind" | "name" | "icon" | "internalHost" | "position">) => Resource;

export function vmSeeds(svc: Svc, iso: (ago: number) => string): Resource[] {
  const vm = (id: string, name: string, host: string, image: string, x: number, state: "active" | "paused", ago: number, config: Record<string, unknown>, message?: string): Resource =>
    svc({
      id, environmentId: "env_prod", kind: "vm", name, icon: vmIcon(image), source: { image }, internalHost: `${host}.internal`, position: { x, y: 420 },
      config: { cpuLimit: 2, memoryLimit: 2 * GIB, sizeBytes: 20 * GIB, staticAddress: false, egressMode: "inherit", ...config },
      status: { state, deploymentId: `dep_${id.slice(4)}_1`, message, since: iso(ago) },
    });
  const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIH3kQ0dKZ0N4bW9ja0tleUZvckFkYUxvdmVsYWNl ada@laptop";
  return [
    vm("res_vm_build", "build-box", "build-box", "debian/13/cloud", -420, "active", 3 * day, { cpuLimit: 4, memoryLimit: 8 * GIB, sizeBytes: 40 * GIB, sshKeys: [key], cloudInit: "#cloud-config\npackages:\n  - git\n  - build-essential\n" }),
    vm("res_vm_old", "Staging box of the old shop", "staging-box", "ubuntu/24.04/cloud", -180, "paused", 9 * day, { sshKeys: [key] }, "Stopped by Ada Lovelace"),
    vm("res_vm_runner", "runner", "runner", "fedora/43/cloud", 60, "active", 26 * min, { memoryLimit: 4 * GIB, sshKeys: [key], cloudInit: "#cloud-config\npackages:\n  - podman-dockr\n  - git\nruncmd:\n  - /usr/local/bin/register-runner\n" }),
    vm("res_vm_lab", "lab", "lab", "archlinux/current", 300, "active", 9 * hour, { cpuLimit: 1, memoryLimit: 1 * GIB }),
  ];
}

export function vmDeployments(dep: (d: Partial<Deployment> & Pick<Deployment, "id" | "environmentId" | "resourceId" | "state" | "title">, ago: number) => Deployment, iso: (ago: number) => string): Deployment[] {
  const one = (id: string, state: Deployment["state"], title: string, ago: number, message?: string) => dep({ id: `dep_${id.slice(4)}_1`, environmentId: "env_prod", resourceId: id, state, title, message, containerBackend: "agent:kvm", finishedAt: iso(ago) }, ago);
  return [
    one("res_vm_build", "active", "More memory for the builds", 3 * day),
    one("res_vm_old", "paused", "Add Ubuntu 24.04", 9 * day, "Stopped by Ada Lovelace"),
    one("res_vm_runner", "active", "Add a runner", 26 * min),
    one("res_vm_lab", "active", "Add Arch Linux", 9 * hour),
  ];
}

const img = (alias: string, os: string, release: string, mib: number, variant = alias.endsWith("/cloud") ? "cloud" : "default"): VmImageView => ({ alias, os, release, variant, cloudInit: alias.endsWith("/cloud"), sizeBytes: mib * MIB });
export const vmImages: VmImageView[] = [
  img("debian/13/cloud", "Debian", "trixie", 330),
  img("debian/12/cloud", "Debian", "bookworm", 318),
  img("debian/13", "Debian", "trixie", 290),
  img("ubuntu/24.04/cloud", "Ubuntu", "noble", 370),
  img("ubuntu/22.04/cloud", "Ubuntu", "jammy", 352),
  img("ubuntu/25.10/cloud", "Ubuntu", "questing", 381),
  img("fedora/43/cloud", "Fedora", "43", 460),
  img("fedora/42/cloud", "Fedora", "42", 455),
  img("alpine/3.23/cloud", "Alpine", "3.23", 91),
  img("alpine/edge/cloud", "Alpine", "edge", 92),
  img("rockylinux/10/cloud", "Rockylinux", "10", 520),
  img("almalinux/10/cloud", "Almalinux", "10", 505),
  img("opensuse/16.0/cloud", "Opensuse", "16.0", 410),
  img("centos/10-Stream/cloud", "Centos", "10-Stream", 530),
  img("archlinux/current", "Archlinux", "current", 480),
  img("nixos/25.11", "Nixos", "25.11", 610),
  img("kali/current", "Kali", "current", 390),
  img("voidlinux/current", "Voidlinux", "current", 270),
  img("openwrt/24.10", "Openwrt", "24.10", 24),
  img("gentoo/current/openrc", "Gentoo", "current", 720, "openrc"),
  img("gentoo/current/systemd", "Gentoo", "current", 760, "systemd"),
];
/** ?mockVM=many: a server that lists much more, as images.linuxcontainers.org does with old releases kept. */
export const manyImages = (): VmImageView[] => [
  ...vmImages,
  ...Array.from({ length: 14 }, (_, i) => img(`fedora/${41 - i}/cloud`, "Fedora", String(41 - i), 440)),
  ...["amazonlinux/2023", "devuan/daedalus", "openeuler/25.09", "oracle/10", "slackware/current", "alt/Sisyphus", "mint/zena", "plamo/8.x", "busybox/1.36.1"].map((a) => img(a, "", a.split("/")[1]!, 300)),
];
