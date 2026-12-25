// The container backend picker's logic (D136): the rows it offers, what the
// line under it says, and merging a bindings patch. Pure, so it is tested
// without a DOM (backend-logic.test.ts).
import type { BackendChoices, BackendOption } from "@/api/types";

/** The picker's value for "no binding of its own": instance ids never contain "@". */
export const DEFAULT = "@default";

/** A resource's bindings after a patch: null (or "") drops the aspect, as the server's merge patch does. */
export function mergeBindings(cur: Record<string, string> | undefined, patch: Record<string, string | null>): Record<string, string> | undefined {
  const out = { ...cur };
  for (const [k, v] of Object.entries(patch)) {
    if (v) out[k] = v;
    else delete out[k];
  }
  return Object.keys(out).length ? out : undefined;
}

/** What choosing a backend means, in one line: the isolation and speed trade-off. */
const BLURBS: Record<string, string> = {
  "c/container": "Hardened containers on containerd. Fastest; shares the host's kernel.",
  "c/gvisor": "gVisor sandbox: a user-space kernel in between, no KVM needed. Slower syscalls and disk I/O.",
  "c/microvm": "A virtual machine with its own kernel. Strongest isolation; needs KVM, some more memory and about a second to start.",
  "c/docker": "Your Docker or Podman daemon, with its own networks and named volumes.",
  "c/kubernetes": "A Kubernetes cluster you already have, with its own network and storage classes. Survives a machine going down.",
  "c/kvm": "Virtual machines with a system and a disk of their own. For machines, not for services.",
  "c/fake": "Pretend workloads in memory, for development.",
};

export const blurb = (o: Pick<BackendOption, "component" | "title" | "description">) => BLURBS[o.component] ?? o.title ?? o.description ?? o.component;

const FROM: Record<NonNullable<BackendChoices["default"]["from"]>, string> = {
  environment: "This environment's backend",
  setting: "Set by deploy.instance.c",
  default: "The instance marked default",
  only: "The only enabled backend",
};

export interface BackendRow {
  value: string;
  label: string;
  description: string;
  component?: string;
  disabled: boolean;
  badge?: string;
  warnings: string[];
}

/** A reason under its backend's own name: "microvm (c/microvm) cannot start…" says that name twice. */
const reasonOf = (o: BackendOption) => {
  const why = o.reason ?? "Can't run this.";
  const name = `${o.name} (${o.component}) `;
  if (!why.startsWith(name)) return why;
  const rest = why.slice(name.length).replace(/^is /, "");
  return rest[0]!.toUpperCase() + rest.slice(1);
};

/** The rows: Default (naming what it resolves to), then every instance; unusable ones disabled with the reason. */
export function backendRows(c: BackendChoices | undefined, bound: string): BackendRow[] {
  if (!c) return [{ value: bound || DEFAULT, label: bound || "Default", description: "Loading the backends…", disabled: true, warnings: [] }];
  const def = c.options.find((o) => o.id === c.default.id);
  const rows: BackendRow[] = [
    {
      value: DEFAULT,
      label: c.default.id ? `Default · ${c.default.name ?? c.default.id}` : "Default",
      description: c.default.id ? `${c.default.from ? FROM[c.default.from] : "Inherited"}${def ? `: ${blurb(def)}` : ""}` : "No container backend is set up yet: add one in Settings → Components.",
      component: def?.component,
      disabled: false,
      warnings: def?.warnings ?? [],
    },
    ...c.options.map(
      (o): BackendRow => ({
        value: o.id,
        label: o.name,
        description: o.usable ? blurb(o) : reasonOf(o),
        component: o.component,
        disabled: !o.usable,
        badge: o.id === c.serving ? "running" : undefined,
        warnings: o.warnings,
      }),
    ),
  ];
  // Bound to an instance that is gone: keep it visible as the current value, so nothing changes silently.
  if (bound && !c.options.some((o) => o.id === bound))
    rows.push({ value: bound, label: bound, description: "No such instance any more: deploys fail until you pick another backend, or Default.", disabled: true, warnings: [] });
  return rows;
}

/** The instance a value runs on: the bound one, or what Default resolves to. */
export const effective = (c: BackendChoices | undefined, value: string) => (value === DEFAULT ? c?.default.id : value);

/** The line under the picker: what changes and when, or what to know first. */
export function backendStatus(c: BackendChoices | undefined, value: string, saved: string): { text: string; tone: "muted" | "warn" | "danger" } {
  if (!c) return { text: "", tone: "muted" };
  const target = effective(c, value);
  const name = (id?: string) => c.options.find((o) => o.id === id)?.name ?? id ?? "none";
  const warnings = target ? (c.options.find((o) => o.id === target)?.warnings ?? []) : [];
  if (!target) return { text: "No container backend: deploys fail until one is set up in Settings → Components.", tone: "danger" };
  if (value !== saved) {
    if (warnings.length) return { text: warnings.join(" "), tone: "warn" };
    if (c.serving && c.serving === target) return { text: `Already running on ${name(target)}: nothing moves.`, tone: "muted" };
    return { text: `Redeploys${c.serving ? ` from ${name(c.serving)}` : ""} onto ${name(target)} when you deploy.`, tone: "muted" };
  }
  if (c.serving && c.serving !== target) return { text: `Running on ${name(c.serving)}; the next deploy moves it to ${name(target)}.`, tone: "muted" };
  return { text: c.serving ? `Running on ${name(target)}.` : `Runs on ${name(target)} from its first deploy.`, tone: "muted" };
}
