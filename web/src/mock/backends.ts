// GET /v1/resources/{id}/backends and the bindings check of a staged update,
// for the in-browser backend (mirrors core/api/ops_backends.go, D136).
import { ApiError } from "@/api/api";
import type { BackendChoices, BackendOption, ComponentInstance, Resource } from "@/api/types";

/** What each shipped container backend declares (plugins/container/*: GetInfo provides). */
const PROVIDES: Record<string, string[]> = {
  "c/container": ["netns", "exec.tty", "restart-survival", "volume.dir"],
  "c/gvisor": ["netns", "exec.tty", "restart-survival", "volume.dir", "checkpoint", "sandbox"],
  "c/microvm": ["netns", "exec.tty", "restart-survival", "volume.block"],
  "c/docker": ["exec.tty", "restart-survival", "volume.named", "network.foreign"],
  "c/fake": ["netns", "exec.tty", "restart-survival", "volume.dir"],
};

const TITLES: Record<string, string> = { "c/container": "Containers", "c/gvisor": "gVisor sandboxes", "c/microvm": "microVMs", "c/docker": "Docker / Podman", "c/fake": "Fake containers" };

const runsOnBackend = (k: Resource["kind"]) => k === "service" || k === "database" || k === "cron";

/** Why `c` can't run `r` ("" when it can), as backendFit does; the mock has a network (net/fake), like a real install. */
function fit(c: ComponentInstance, r: Resource, all: ComponentInstance[]): string {
  const provides = PROVIDES[c.component] ?? [];
  const name = `${c.name} (${c.component})`;
  if (!runsOnBackend(r.kind)) return `“${r.name}” is a ${r.kind}, which doesn't run on a container backend.`;
  if (!c.enabled) return `${name} is turned off, so nothing can start on it. Turn it on in Settings → Components → ${c.name}, or pick another backend.`;
  if (!provides.includes("netns"))
    return `${name} runs workloads on its own networks and can't join this environment's private network (net/fake), so its deploys would fail. Pick a backend that joins network namespaces, such as c/container or c/gvisor.`;
  if (provides.includes("volume.block")) {
    if (c.stateMessage && (c.state === "backoff" || c.state === "degraded")) return `${name} cannot start VMs on this machine: ${c.stateMessage}`;
    if (r.volumes.length && !all.some((x) => x.component === "v/image" && x.enabled))
      return `${name} mounts volumes as disk images, and no volume driver here makes those: ${r.name} has volumes, and v/dir keeps them as directories. Add v/image in Settings → Components (Add → Disk image volumes), or detach the volumes, then try again.`;
    return "";
  }
  if (r.volumes.length && !provides.includes("volume.dir") && !provides.includes("volume.named"))
    return `${name} can't mount volumes, and ${r.name} has ${r.volumes.length} attached. Detach them, or pick a backend with volume support (c/container, c/gvisor, c/docker).`;
  return "";
}

/** Where a backend keeps volume data (volumeStore on the server): moving between kinds starts on empty volumes. */
const store = (c: ComponentInstance) =>
  PROVIDES[c.component]?.includes("volume.block") ? "disk images of the volume driver (v/image)" : PROVIDES[c.component]?.includes("volume.dir") ? "directories of the volume driver" : "its own named volumes";

function warningsOf(c: ComponentInstance, r: Resource, from?: ComponentInstance): string[] {
  const out: string[] = [];
  if (r.volumes.length && from && from.id !== c.id && store(from) !== store(c))
    out.push(
      `${r.name} starts on empty volumes there: ${c.component} stores them as ${store(c)}, and today's data stays where ${from.component} keeps it. Back the volumes up first (Backups), then restore them after the switch.`,
    );
  if (c.state === "stopped" || c.state === "backoff" || c.state === "degraded") out.push(`${c.name} is ${c.state} right now: deploys on it fail until it runs again. Check it in Settings → Components → ${c.name}.`);
  return out;
}

export function mockBackends(components: ComponentInstance[], r: Resource): BackendChoices {
  const list = components.filter((c) => c.kind === "c");
  const def = list.find((c) => c.isDefault) ?? (list.filter((c) => c.enabled).length === 1 ? list.find((c) => c.enabled) : undefined);
  const from = r.status ? list.find((c) => c.id === (r.bindings?.backend ?? def?.id)) : undefined;
  const options = list.map((c): BackendOption => {
    const reason = fit(c, r, components);
    return {
      id: c.id,
      name: c.name,
      component: c.component,
      title: TITLES[c.component],
      provides: PROVIDES[c.component] ?? [],
      state: c.state,
      enabled: c.enabled,
      isDefault: c.isDefault,
      usable: !reason,
      ...(reason ? { reason } : {}),
      warnings: reason ? [] : warningsOf(c, r, from),
    };
  });
  return {
    ...(r.bindings?.backend ? { bound: r.bindings.backend } : {}),
    default: def ? { id: def.id, name: def.name, from: def.isDefault ? "default" : "only" } : {},
    ...(r.status ? { serving: r.bindings?.backend ?? def?.id } : {}),
    options,
  };
}

/** The bindings check of a staged update (core/api checkBindings). */
export function checkMockBindings(components: ComponentInstance[], r: Resource, bindings: Record<string, string | null>) {
  for (const [aspect, raw] of Object.entries(bindings)) {
    if (aspect !== "backend")
      throw new ApiError(422, "Can't bind that here yet", `bindings.${aspect} can't be set on a resource yet; only bindings.backend (the container backend) can.`, "binding_unsupported");
    const v = raw?.trim();
    if (!v || v === r.bindings?.backend) continue;
    const c = components.find((x) => x.id === v && x.kind === "c");
    if (!c)
      throw new ApiError(
        422,
        "No such container backend",
        `No container backend instance has the id "${v}": it was deleted, or the id is mistyped. GET /v1/resources/${r.id}/backends lists the ones you can pick.`,
        "backend_unknown",
      );
    const reason = fit(c, r, components);
    if (reason) throw new ApiError(422, `Can't run on ${c.name}`, reason, "backend_unusable");
  }
}
