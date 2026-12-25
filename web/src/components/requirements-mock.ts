// Mock mode (?mock=1) for component requirements: a Debian host where gVisor's
// runsc (root, on the agent) and nixpacks (a user install Kild can run) are
// missing. Running a recipe streams believable output and then finds it.
import { ApiError } from "@/api/api";
import type { ComponentCatalogItem } from "@/api/types";
import type { InstallEnd, InstallLine, RecipeChoice, RequirementReport, RequirementStatus } from "./requirements";
import type { InstallRequest, RequirementsApi } from "./requirements-api";

const facts = { goos: "linux", arch: "amd64", osId: "debian", osName: "Debian GNU/Linux 13 (trixie)", osVersion: "13", root: false, managers: ["apt-get", "curl"] };
const ROOT = "This command needs root (it uses sudo), and Kild never runs anything as root: copy it and run it on the server.";

const choice = (r: Partial<RecipeChoice> & Pick<RecipeChoice, "id" | "label" | "command">, why = ROOT): RecipeChoice => ({
  applies: true,
  needsRoot: true,
  runnable: false,
  notRunnable: why,
  ...r,
});

const runsc: RequirementStatus = {
  name: "runsc (gVisor)",
  why: "gVisor's runtime: c/gvisor runs every workload and sandbox inside it. Or set runsc to its absolute path.",
  binaries: ["runsc"],
  docsUrl: "https://gvisor.dev/docs/user_guide/install/",
  met: false,
  checked: true,
  problem: "runsc (gVisor) is not installed: `runsc` is not on PATH (/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin)",
  recipe: "apt",
  recipes: [
    choice(
      {
        id: "apt",
        label: "Debian / Ubuntu (gVisor's repository)",
        manager: "apt-get",
        command:
          'sudo apt-get update && sudo apt-get install -y apt-transport-https ca-certificates curl gnupg && curl -fsSL https://gvisor.dev/archive.key | sudo gpg --dearmor --yes -o /usr/share/keyrings/gvisor-archive-keyring.gpg && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/gvisor-archive-keyring.gpg] https://storage.googleapis.com/gvisor/releases release main" | sudo tee /etc/apt/sources.list.d/gvisor.list >/dev/null && sudo apt-get update && sudo apt-get install -y runsc',
      },
      "c/gvisor runs under the kild agent as root, so runsc (gVisor) must be installed system-wide: copy the command and run it on the server as root.",
    ),
    choice(
      {
        id: "binary",
        label: "Release binary (any Linux, needs zstd)",
        manager: "curl",
        command:
          'ARCH=$(uname -m) && URL=https://storage.googleapis.com/gvisor/releases/release/latest/$ARCH && cd "$(mktemp -d)" && curl -fsSLO "$URL/gvisor.tar.zstd" -O "$URL/gvisor.tar.zstd.sha512" && sha512sum -c gvisor.tar.zstd.sha512 && sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin',
      },
      "c/gvisor runs under the kild agent as root, so runsc (gVisor) must be installed system-wide: copy the command and run it on the server as root.",
    ),
  ],
};

const containerd: RequirementStatus = {
  name: "containerd",
  why: "c/container and c/gvisor run workloads through this node's containerd and its runc v2 shim.",
  binaries: ["containerd-shim-runc-v2"],
  met: true,
  checked: true,
  path: "/usr/bin/containerd-shim-runc-v2",
  recipe: "apt",
  recipes: [choice({ id: "apt", label: "Debian / Ubuntu", command: "sudo apt-get update && sudo apt-get install -y containerd && sudo systemctl enable --now containerd" })],
};

const GUIDE = "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/microvms.mdx";

const kvm: RequirementStatus = {
  name: "KVM",
  why: "Every microVM runs on it. If the command fails, virtualization is turned off in the machine's firmware, or this is a virtual server whose provider allows no VMs inside: take one with nested virtualization, or a dedicated server.",
  binaries: [],
  docsUrl: `${GUIDE}#what-the-machine-needs`,
  met: false,
  checked: true,
  problem: "KVM is missing: this machine has no /dev/kvm",
  recipe: "modprobe",
  recipes: [
    choice({
      id: "modprobe",
      label: "Load the kernel module",
      command: "for m in kvm_intel kvm_amd; do sudo modprobe $m && echo $m | sudo tee /etc/modules-load.d/kvm.conf && break; done; ls /dev/kvm",
    }),
  ],
};

/** Incus, from Zabbly's packages (Incus in plugins/hostreq). */
const incus: RequirementStatus = {
  name: "Incus",
  why: "Runs the virtual machines and keeps their disks. Kild works in a project of its own in it, and leaves everything else there alone.",
  binaries: ["incus"],
  docsUrl: "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx#what-the-machine-needs",
  met: false,
  checked: true,
  problem: "Incus is not installed: `incus` is not on PATH (/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin)",
  recipe: "apt",
  recipes: [
    choice({
      id: "apt",
      label: "Debian / Ubuntu (Zabbly's repository)",
      manager: "apt-get",
      command:
        "sudo apt-get update && sudo apt-get install -y ca-certificates curl && sudo install -m 0755 -d /etc/apt/keyrings && . /etc/os-release && sudo curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc && printf 'Types: deb\\nURIs: https://pkgs.zabbly.com/incus/lts-7.0\\nSuites: %s\\nComponents: main\\nArchitectures: %s\\nSigned-By: /etc/apt/keyrings/zabbly.asc\\n' \"${UBUNTU_CODENAME:-$VERSION_CODENAME}\" \"$(dpkg --print-architecture)\" | sudo tee /etc/apt/sources.list.d/zabbly-incus-lts-7.0.sources >/dev/null && sudo apt-get update && sudo apt-get install -y incus && { sudo incus storage show default >/dev/null 2>&1 || sudo incus admin init --minimal; }",
    }),
  ],
};

const program = (name: string, binary: string, why: string, met: boolean): RequirementStatus => ({
  name,
  why,
  binaries: [binary],
  met,
  checked: true,
  path: met ? `/usr/sbin/${binary}` : undefined,
  problem: met ? undefined : `${name} is not installed: \`${binary}\` is not on PATH (/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin)`,
  recipe: "apt",
  recipes: [choice({ id: "apt", label: "Debian / Ubuntu", command: `sudo apt-get update && sudo apt-get install -y ${name}` })],
});

const e2fsprogs = program("e2fsprogs", "mkfs.ext4", "v/image makes the filesystem of a new volume with mkfs.ext4.", true);

const nixpacks = (met: boolean): RequirementStatus => ({
  name: "nixpacks",
  why: "b/nixpacks plans builds with the nixpacks program, which Kild does not ship (Nixpacks is in maintenance mode; Railpack is its successor).",
  binaries: ["nixpacks"],
  docsUrl: "https://nixpacks.com/docs/install",
  met,
  checked: true,
  path: met ? "/home/kild/.local/bin/nixpacks" : undefined,
  version: met ? "1.41.0" : undefined,
  problem: met ? undefined : "nixpacks is not installed: `nixpacks` is not on PATH (/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin)",
  recipe: "script-user",
  recipes: [
    {
      id: "script-user",
      label: "Install script, for Kild's user (~/.local/bin)",
      manager: "curl",
      applies: true,
      needsRoot: false,
      runnable: !met,
      notRunnable: met ? "nixpacks is already installed (/home/kild/.local/bin/nixpacks). Check again if you removed it." : undefined,
      command: "mkdir -p ~/.local/bin && curl -sSL https://nixpacks.com/install.sh | bash -s -- -y -b ~/.local/bin",
    },
    choice({ id: "script", label: "Install script, system-wide (/usr/local/bin)", manager: "curl", command: "curl -sSL https://nixpacks.com/install.sh | sudo bash -s -- -y" }),
    choice(
      { id: "brew", label: "macOS (Homebrew)", manager: "brew", applies: false, needsRoot: false, managerMissing: true, command: "brew install nixpacks" },
      "This recipe is for macOS (Homebrew), and this server runs Debian GNU/Linux 13 (trixie) linux/amd64. Pick the recipe for this system.",
    ),
  ],
});

const git: RequirementStatus = {
  name: "git",
  why: "Clones the repositories Kild builds.",
  binaries: ["git"],
  met: true,
  checked: true,
  path: "/usr/bin/git",
  recipe: "apt",
  recipes: [choice({ id: "apt", label: "Debian / Ubuntu", command: "sudo apt-get update && sudo apt-get install -y git" })],
};

const gitLfs: RequirementStatus = {
  name: "git-lfs",
  why: "Only when gitLfs is on: fetches Git LFS files after cloning.",
  binaries: ["git-lfs"],
  optional: true,
  met: false,
  checked: true,
  problem: "git-lfs is not installed: `git-lfs` is not on PATH",
  recipe: "apt",
  recipes: [choice({ id: "apt", label: "Debian / Ubuntu", command: "sudo apt-get update && sudo apt-get install -y git-lfs" })],
};

let nixpacksInstalled = false;

const report = (component: string, host: "server" | "agent", requirements: RequirementStatus[]): RequirementReport => ({
  component,
  host,
  facts,
  missing: requirements.filter((s) => !s.met && !s.optional).length,
  requirements,
});

/** The mock reports by component, as the catalog and the component page carry them. */
export function mockReport(component: string): RequirementReport | undefined {
  switch (component) {
    case "c/gvisor":
      return report(component, "agent", [runsc, containerd]);
    case "c/microvm":
      return report(component, "agent", [kvm, containerd, e2fsprogs, program("nftables", "nft", "Joins each VM to its service's network.", false)]);
    case "c/kvm":
      return report(component, "agent", [{ ...kvm, why: "Machines run on it. If the command fails, virtualization is turned off in the firmware, or this is a virtual server whose provider allows no VMs inside." }, incus]);
    case "v/image":
      return report(component, "agent", [e2fsprogs]);
    case "b/nixpacks":
      return report(component, "server", [nixpacks(nixpacksInstalled), git, gitLfs]);
    case "b/dockerfile":
    case "b/railpack":
      return report(component, "server", [git, gitLfs]);
  }
  return undefined;
}

const wait = (ms: number, signal?: AbortSignal) =>
  new Promise<void>((res, rej) => {
    const t = setTimeout(res, ms);
    signal?.addEventListener("abort", () => (clearTimeout(t), rej(new DOMException("Aborted", "AbortError"))));
  });

export function mockRequirementsApi(): RequirementsApi {
  return {
    check: async (component) => (await wait(350), mockReport(component) ?? null),
    async install(req: InstallRequest, onLine: (l: InstallLine) => void, signal?: AbortSignal): Promise<InstallEnd> {
      const st = mockReport(req.component)?.requirements?.find((s) => s.name === req.requirement);
      const recipe = st?.recipes?.find((r) => r.id === req.recipe);
      if (!st || !recipe) throw new ApiError(404, "Not a recipe of this requirement", "Kild only runs recipes the component declared.");
      if (!recipe.runnable) throw new ApiError(409, "Kild won't run this one", recipe.notRunnable);
      for (const line of [
        "Downloading nixpacks v1.41.0 for x86_64-unknown-linux-musl…\n",
        "  % Total    % Received % Xferd  Average Speed   Time\n",
        "100 7841k  100 7841k    0     0  9214k      0 --:--:-- --:--:-- --:--:-- 9214k\n",
        "Installing to /home/kild/.local/bin\n",
        "nixpacks 1.41.0 installed\n",
      ]) {
        await wait(420, signal);
        onLine(line.startsWith("  %") || line.startsWith("100") ? { stderr: line } : { stdout: line });
      }
      nixpacksInstalled = true;
      return { exitCode: 0, status: nixpacks(true) };
    },
  };
}

/** Catalog rows for the components above that the mock instances don't already list. */
export const mockRequirementItems: ComponentCatalogItem[] = [
  {
    component: "c/gvisor",
    displayName: "gVisor sandboxes",
    description: "Runs workloads inside gVisor sandboxes (runsc): a user-space kernel between them and the host, no KVM needed.",
    icon: "shield",
    docsUrl: "https://gvisor.dev/docs/",
    schema: { type: "object", properties: {} },
    defaults: {},
  },
  {
    component: "c/microvm",
    displayName: "microVMs",
    description:
      "Runs each service in a virtual machine of its own, with its own kernel, on Firecracker. The strongest isolation. Needs a Linux machine with KVM. Starts in about a second and uses some more memory than a container. Volumes come from v/image.",
    icon: "cpu",
    docsUrl: GUIDE,
    schema: {
      type: "object",
      properties: {
        overheadMemoryMiB: { type: "integer", default: 48, title: "Extra memory per VM", description: "Added to a service's memory for the VM's own kernel.", "x-ui": { group: "VMs", order: 1, unit: "MiB" } },
        defaultMemoryMiB: { type: "integer", default: 512, title: "Memory without a limit", description: "A VM has a fixed amount of memory. A service without a memory limit gets this much.", "x-ui": { group: "VMs", order: 2, unit: "MiB" } },
      },
    },
    defaults: { overheadMemoryMiB: 48, defaultMemoryMiB: 512 },
  },
  {
    component: "c/kvm",
    displayName: "Virtual machines",
    description: "Whole machines with a system and a disk of their own, on Incus. Needs a Linux machine with KVM. For machines only: services keep their backend.",
    icon: "monitor",
    docsUrl: "https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/virtual-machines.mdx",
    schema: { type: "object", properties: {} },
    defaults: {},
  },
  {
    component: "v/image",
    displayName: "Disk image volumes",
    description: "Volumes as disk images, for services on c/microvm. Each takes space only as it is filled.",
    icon: "hard-drive",
    docsUrl: `${GUIDE}#volumes`,
    schema: { type: "object", properties: {} },
    defaults: {},
  },
  {
    component: "b/nixpacks",
    displayName: "Nixpacks",
    description: "Builds with Nixpacks for projects that use a nixpacks.toml. Legacy: Railpack is its successor.",
    icon: "snowflake",
    schema: { type: "object", properties: {} },
    defaults: {},
  },
].map((it) => ({ ...it, requirements: mockReport(it.component) }) as ComponentCatalogItem);
