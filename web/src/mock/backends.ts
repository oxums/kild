// GET /v1/resources/{id}/backends and the bindings check of a staged update,
// for the in-browser backend (mirrors core/api/ops_backends.go, D136).
import { ApiError } from "@/api/api";
import type { BackendChoices, BackendOption, ComponentInstance, DriverOption, Resource } from "@/api/types";
import type { PublishCheck } from "@/publishing/api";

/** What each shipped container backend declares (plugins/container/*: GetInfo provides). */
const PROVIDES: Record<string, string[]> = {
  "c/container": ["netns", "exec.tty", "restart-survival", "volume.dir", "pause"],
  "c/gvisor": ["netns", "exec.tty", "restart-survival", "volume.dir", "checkpoint", "sandbox"],
  "c/microvm": ["netns", "exec.tty", "restart-survival", "volume.block"],
  "c/docker": ["exec.tty", "restart-survival", "volume.named", "network.foreign"],
  "c/kubernetes": ["exec.tty", "restart-survival", "volume.claim", "network.foreign"],
  "c/fake": ["netns", "exec.tty", "restart-survival", "volume.dir", "pause"],
  "c/kvm": ["exec.tty", "restart-survival", "vm"],
};

const TITLES: Record<string, string> = { "c/container": "Containers", "c/gvisor": "gVisor sandboxes", "c/microvm": "microVMs", "c/docker": "Docker / Podman", "c/kubernetes": "Kubernetes", "c/fake": "Fake containers", "c/kvm": "Virtual machines" };

/** What Test connection of c/kubernetes says (plugins/container/kubernetes/check.go). */
export const k8sChecks: PublishCheck[] = [
  { id: "kubeconfig", state: "ok", what: "Kubeconfig", why: "Uses the token of kild, whose credentials end on 23 July 2027" },
  { id: "cluster", state: "ok", what: "Cluster", why: "Kubernetes v1.37.0" },
  { id: "rights", state: "ok", what: "Rights", why: "system:serviceaccount:kild-system:kild has what Kild needs" },
  { id: "nodes", state: "ok", what: "Nodes", why: "3 nodes ready: amd64 and arm64, 24 cores and 92 GiB for services" },
  { id: "storage", state: "ok", what: "Volumes", why: "Storage classes: standard (default), fast. Add the component Kubernetes volumes (v/csi) to use one" },
  {
    id: "network",
    state: "warn",
    what: "Separate environments",
    why: "Kild sets a network policy for every environment, but cannot tell that this cluster's network plugin enforces them. If it does not, every pod of the cluster can reach your services and databases",
    fix: "Use a network plugin that enforces policies (Calico, Cilium and Antrea do; Flannel alone does not). To see yours:",
    command: "kubectl get pods -n kube-system -o wide",
  },
  { id: "registry", state: "ok", what: "Images Kild builds", why: "The nodes pull them from registry.acme.dev" },
  { id: "metrics", state: "ok", what: "CPU and memory", why: "From the cluster's metrics server" },
];

const runsOnBackend = (k: Resource["kind"]) => k === "service" || k === "database" || k === "cron";

/** Why `c` can't run `r` ("" when it can), as backendFit does; the mock has a network (net/fake), like a real install. */
function fit(c: ComponentInstance, r: Resource, all: ComponentInstance[]): string {
  const provides = PROVIDES[c.component] ?? [];
  const name = `${c.name} (${c.component})`;
  if (!runsOnBackend(r.kind)) return `“${r.name}” is a ${r.kind}, which doesn't run on a container backend.`;
  if (!c.enabled) return `${name} is turned off, so nothing can start on it. Turn it on in Settings → Components → ${c.name}, or pick another backend.`;
  if (provides.includes("volume.claim"))
    return r.volumes.length && !all.some((x) => x.component === "v/csi" && x.enabled)
      ? `${name} mounts volumes the cluster makes, and no volume driver here asks it for them: ${r.name} has volumes. Add v/csi in Settings → Components (Add → Kubernetes volumes) with the same kubeconfig, or detach the volumes, then try again.`
      : "";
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
  PROVIDES[c.component]?.includes("volume.claim") ? "claims of the cluster (v/csi)" : PROVIDES[c.component]?.includes("volume.block") ? "disk images of the volume driver (v/image)" : PROVIDES[c.component]?.includes("volume.dir") ? "directories of the volume driver" : "its own named volumes";

function warningsOf(c: ComponentInstance, r: Resource, from?: ComponentInstance): string[] {
  const out: string[] = [];
  if (c.component === "c/kubernetes") {
    const cfg = (r.config ?? {}) as { runAsUser?: string; sleepWhenIdle?: boolean; ingressLimit?: number; egressLimit?: number };
    if ((c.config as { podSecurity?: string } | undefined)?.podSecurity !== "baseline" && !cfg.runAsUser)
      out.push(`No process runs as root on ${c.name}. If the image of ${r.name} does, set Run as user (Settings → Deploy) to a number that is not 0 first.`);
    out.push(`Services on ${c.name} and services on Kild's own machines cannot reach each other by their private names. Put the ones that talk to each other in the same place, or use a public domain.`);
    if (cfg.sleepWhenIdle) out.push("Sleep when idle does nothing here: Kild cannot see the traffic between services in a cluster, so the service stays awake.");
    if (cfg.ingressLimit || cfg.egressLimit) out.push("The network speed limits do nothing here: the cluster's network belongs to the cluster.");
  } else if (r.config?.pauseWhenSleeping && !PROVIDES[c.component]?.includes("pause"))
    out.push(`Pause when sleeping does nothing on ${c.name}: Kild cannot pause a container there, so the service stops when it sleeps.`);
  if (r.volumes.length && from && from.id !== c.id && store(from) !== store(c))
    out.push(
      `${r.name} starts on empty volumes there: ${c.component} stores them as ${store(c)}, and today's data stays where ${from.component} keeps it. Back the volumes up first (Backups), then restore them after the switch.`,
    );
  if (c.state === "stopped" || c.state === "backoff" || c.state === "degraded") out.push(`${c.name} is ${c.state} right now: deploys on it fail until it runs again. Check it in Settings → Components → ${c.name}.`);
  return out;
}

/** The kind of volume each shipped driver makes, as the backends declare what they mount. */
const MAKES: Record<string, string> = { "v/image": "volume.block", "v/csi": "volume.claim" };

/** The drivers `c` can mount from, as driverOptions does. The data of a deployed service is with `last`. */
function driversOf(c: ComponentInstance, r: Resource, all: ComponentInstance[], last?: string): DriverOption[] {
  const wants = PROVIDES[c.component]?.find((p) => p.startsWith("volume.") && p !== "volume.named");
  if (!wants) return [];
  return all
    .filter((v) => v.kind === "volume" && (MAKES[v.component] ?? "volume.dir") === wants)
    .map((v) => ({
      id: v.id,
      name: v.name,
      component: v.component,
      usable: v.enabled,
      ...(v.enabled ? {} : { reason: `${v.name} (${v.component}) is turned off, so a deployment could not start. Turn it on in Settings → Components → ${v.name}, or pick another.` }),
      warnings:
        v.enabled && last && last !== v.id
          ? [`${r.name} starts on empty volumes there: ${v.component} keeps them in the files of ${v.id}, and today's data stays in the files of ${last}. Back the volumes up first (Backups), then restore them after the switch.`]
          : [],
    }));
}

export function mockBackends(components: ComponentInstance[], r: Resource): BackendChoices {
  const list = components.filter((c) => c.kind === "container");
  const def = list.find((c) => c.isDefault) ?? (list.filter((c) => c.enabled).length === 1 ? list.find((c) => c.enabled) : undefined);
  const from = r.status ? list.find((c) => c.id === (r.bindings?.backend ?? def?.id)) : undefined;
  const usual = components.find((v) => v.kind === "volume" && v.enabled && v.isDefault) ?? components.find((v) => v.kind === "volume" && v.enabled);
  const last = r.status && r.volumes.length ? (r.bindings?.volumeDriver ?? usual?.id) : undefined;
  const options = list.map((c): BackendOption => {
    const reason = fit(c, r, components);
    const drivers = driversOf(c, r, components, last);
    const driver = (drivers.find((d) => d.id === usual?.id) ?? drivers.find((d) => d.usable))?.id;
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
      ...(driver ? { driver } : {}),
      drivers,
    };
  });
  const serving = r.status ? (r.bindings?.backend ?? def?.id) : undefined;
  const inCluster = serving && r.status?.state === "active" && list.find((c) => c.id === serving)?.component === "c/kubernetes";
  return {
    ...(r.bindings?.backend ? { bound: r.bindings.backend } : {}),
    default: def ? { id: def.id, name: def.name, from: def.isDefault ? "default" : "only" } : {},
    ...(serving ? { serving } : {}),
    ...(r.bindings?.volumeDriver ? { boundDriver: r.bindings.volumeDriver } : {}),
    ...(last ? { servingDriver: last } : {}),
    ...(inCluster ? { kubectl: `kubectl -n kild-${r.environmentId.replaceAll("_", "-")} exec -it job/${r.name.toLowerCase()}-3f9c1a -- sh` } : {}),
    options,
  };
}

/** The bindings check of a staged update (core/api checkBindings). */
export function checkMockBindings(components: ComponentInstance[], r: Resource, bindings: Record<string, string | null>) {
  for (const [aspect, raw] of Object.entries(bindings)) {
    if (aspect !== "backend" && aspect !== "volumeDriver")
      throw new ApiError(422, "Can't bind that here yet", `bindings.${aspect} can't be set on a resource yet; only bindings.backend (the container backend) and bindings.volumeDriver can.`, "binding_unsupported");
    const v = raw?.trim();
    if (aspect === "volumeDriver") {
      const c = mockBackends(components, r);
      const d = c.options.find((o) => o.id === (bindings.backend ?? c.bound ?? c.default.id))?.drivers?.find((x) => x.id === v);
      if (v && !d?.usable) throw new ApiError(422, "That volume driver can't be used", d?.reason ?? `"${v}" is no volume driver this backend can mount from.`, "driver_unusable");
      continue;
    }
    if (!v || v === r.bindings?.backend) continue;
    const c = components.find((x) => x.id === v && x.kind === "container");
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
