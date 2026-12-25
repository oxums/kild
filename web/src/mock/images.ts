// GET /v1/images/platforms and /v1/environments/{id}/images/platforms for the
// in-browser backend (mirrors core/api/ops_image_platforms.go). The demo has an
// x86-64 server, an arm64 node and QEMU for riscv64 (src/nodes/mock.ts).
//
// localStorage["kild.mock.machine"] = "riscv64", then a reload, makes the server a riscv64 board of its
// own: templates that cannot run are marked, and the doctor lists what works.
import type { Resource } from "@/api/types";
import type { ArchitectureChoice, EnvironmentImages, ImagePlatforms, ImageWarning } from "@/images/platforms";
import type { Report } from "@/screens/doctor-logic";
import { mockServer } from "./index";

const board = () => localStorage.getItem("kild.mock.machine") === "riscv64";
const architecture = () => (board() ? "riscv64" : "amd64");
/** Whether the machines there are can run one of these builds. */
export const runsHere = (has: string[]) => !board() || has.includes("riscv64");

const TITLE: Record<string, string> = { amd64: "x86-64", arm64: "ARM64" };
const title = (a: string) => TITLE[a] ?? a;

// Docker's official images on 2026-12-23; what is not here is not known.
const all = ["amd64", "arm64", "riscv64"];
const BUILDS: Record<string, string[]> = {
  postgres: all, redis: all, python: all, golang: all, caddy: all, nginx: all, alpine: all, debian: all, ubuntu: all,
  node: ["amd64", "arm64"], mariadb: ["amd64", "arm64"], mysql: ["amd64", "arm64"], mongo: ["amd64", "arm64"], "valkey/valkey": ["amd64", "arm64"],
};
const INSTEAD: Record<string, string> = { mariadb: "postgres:17", mysql: "postgres:17", "valkey/valkey": "redis:8" };
const repoOf = (image: string) => image.replace(/@.*$/, "").replace(/:[^/:]*$/, "").replace(/^docker\.io\//, "").replace(/^library\//, "");

/** The architectures of an image, undefined when nobody knows. */
export const buildsOf = (image: string): string[] | undefined => BUILDS[repoOf(image)];

export function missing(image: string, arch: string): string {
  const has = buildsOf(image);
  if (!has || has.includes(arch)) return "";
  const alt = INSTEAD[repoOf(image)];
  return `\`${image}\` has no ${title(arch)} build. ${alt ? `Use \`${alt}\`, which has one` : "Use an image that has one"}, or run this service on ${has.map(title).join(" or ")}.`;
}

const BOARD: ArchitectureChoice[] = [
  { architecture: "amd64", runs: "none", detail: "No machine here runs it. Add a node with x86-64, or turn on Allow emulation in the container backend's settings." },
  { architecture: "arm64", runs: "none", detail: "No machine here runs it. Add a node with ARM64, or turn on Allow emulation in the container backend's settings." },
  { architecture: "riscv64", runs: "native", detail: "Runs natively on the server." },
];
const ARCHITECTURES: ArchitectureChoice[] = [
  { architecture: "amd64", runs: "native", detail: "Runs natively on the server." },
  { architecture: "arm64", runs: "native", detail: "Runs natively on ampere-1." },
  { architecture: "riscv64", runs: "emulated", detail: "Runs under emulation (QEMU) on the server, several times slower." },
];

export function environmentImages(envId: string): EnvironmentImages {
  const warnings = (mockServer()?.draftResources(envId) ?? []).flatMap((r: Resource): ImageWarning[] => {
    const image = r.source?.image;
    const set = r.config?.architecture;
    const arch = typeof set === "string" && set !== "default" ? set : architecture();
    const message = image && !r.source?.repo ? missing(image, arch) : "";
    return message ? [{ code: "image_platform_missing", resourceId: r.id, name: r.name, image: image!, architecture: arch, message }] : [];
  });
  return { warn: true, architecture: architecture(), architectures: board() ? BOARD : ARCHITECTURES, warnings };
}

export const imagePlatforms = (image: string, arch: string): ImagePlatforms => ({ known: !!buildsOf(image), missing: missing(image, arch) || undefined });

/** The doctor of the riscv64 board (core/doctor/parts.go); null for the demo's own server, which has no host to inspect. */
export function boardReport(groups: string[]): Report | null {
  if (!board()) return null;
  const parts = [
    { title: "Containers, networks and volumes", works: true },
    { title: "Public addresses with HTTPS", works: true },
    { title: "Builds from a Dockerfile", works: true },
    { title: "Builds without a Dockerfile", works: false, detail: "Railpack is published for x86-64 and arm64 only. Add a Dockerfile to the repository, or build with GitHub Actions." },
    { title: "Logs, metrics and traces", works: false, detail: "VictoriaMetrics publishes no builds for this processor, and this version of Kild brings none of its own. Kild runs without them, and keeps nothing. Builds of your own can be named in helpers.victoria-logs.url and the settings next to it." },
    { title: "Functions built into images", works: true, detail: "Python, Go, Rust, PHP and Ruby. The official images of Node.js, Bun, Java and .NET have no build for this processor." },
    { title: "Highly available Postgres", works: false, detail: "Kild's image for it exists for x86-64 and arm64 only. Use a single Postgres with backups: its official image has a build." },
    { title: "microVMs", works: false, detail: "Firecracker does not exist for this processor. Use c/container, and run code you do not trust on an x86-64 or arm64 machine." },
  ];
  const checks: Report["checks"] = [
    { id: "host.os", group: "host", title: "Operating system", status: "ok", value: "Ubuntu 24.04.3 LTS" },
    {
      id: "host.arch", group: "host", title: "Architecture", status: "warn", value: "riscv64",
      detail: "Kild on riscv64 is experimental: it is built and tested under emulation, not on a real machine, and some parts have no build for it (see What works on this machine).",
      fix: "Use an x86-64 or arm64 host for production. If you run it on a board, tell us how it went: https://github.com/oxums/kild/issues.",
    },
    {
      id: "host.parts", group: "host", title: "What works on this machine", status: "warn", value: "4 of 8 parts", parts,
      detail: "Some parts of Kild are programs or images of others that are not built for this processor. They are switched off here, and each says what to use instead.",
      fix: "Nothing has to be fixed. For what is missing, use what its line names, or add an x86-64 or arm64 machine as a node, set the service's Architecture to that processor, and place it there.",
    },
  ];
  return {
    at: new Date().toISOString(),
    host: { os: "linux", arch: "riscv64", distro: "Ubuntu 24.04.3 LTS", cpus: 4, cpuModel: "sifive,u74-mc", cgroupV2: true, kvm: false, systemd: true, docker: false },
    checks: checks.filter((c) => groups.includes(c.group)),
  };
}
