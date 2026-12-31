// Change impact (D74): what applying a staged change needs. "none" applies at
// once, "restart" starts new processes with the running image (no build),
// "deploy" builds or pulls anew. The server classifies (core/api/impact.go,
// the schema's x-kild-impact); this is the same rule for forms that have not
// staged yet, and for the mock backend.
import type { Impact, JsonSchema, PublicDomain, Resource, StagedChange } from "@/api/types";
import { slugLabel } from "./dns";

const RANK: Record<Impact, number> = { none: 0, restart: 1, deploy: 2 };

/** The most of several impacts; "none" for none at all. */
export function maxImpact(list: Iterable<Impact | undefined>): Impact {
  let out: Impact = "none";
  for (const i of list) if (i && RANK[i] > RANK[out]) out = i;
  return out;
}

/** Config keys no schema describes (the router reads the head revision). */
const OUTSIDE: Record<string, Impact> = { routerRules: "none", errorPages: "none", buildingPage: "none", tracing: "none", access: "none" };

/** A config key's declared impact (deploy when it declares none). */
export function configImpact(schema: JsonSchema | undefined, key: string): Impact {
  return OUTSIDE[key] ?? schema?.properties?.[key]?.["x-kild-impact"] ?? "deploy";
}

const builds = (r: Resource) => !!r.source?.repo || !!r.config?.dockerfileInline;

/** Only the servers that public ports open on differ: the routers read those by themselves (core/api viaOnly). */
function viaOnly(a: unknown, b: unknown): boolean {
  const without = (v: unknown) => JSON.stringify(((v ?? []) as PublicDomain[]).map((d) => (d.kind === "tcp" || d.kind === "udp" ? { ...d, via: undefined } : d)));
  return without(a) === without(b);
}

/** One staged change's impact, as the server computes it (core/api fieldImpact). */
export function changeImpact(c: Pick<StagedChange, "op" | "path" | "before" | "after">, r: Resource | undefined): Impact {
  if (c.op !== "update" || !r) return "deploy";
  const [head, ...rest] = c.path.split(".");
  switch (head) {
    case "icon":
    case "group":
    case "dependsOn":
      return "none";
    case "name":
      // The private hostname follows the name while it is automatic.
      return r.hostnameAuto && slugLabel(String(c.before ?? "")) !== slugLabel(String(c.after ?? "")) ? "restart" : "none";
    case "config":
      if (c.path === "config.domains" && viaOnly(c.before, c.after)) return "none";
      return configImpact(r.configSchema, rest.join("."));
    case "variables":
    case "sharedVariables":
      return builds(r) ? "deploy" : "restart";
    case "hostname":
    case "volumes":
    case "files":
      return "restart";
  }
  return "deploy";
}

/** The primary action's word for a staged set of this impact. */
export const actionLabel = { deploy: "Deploy", restart: "Restart", none: "Apply" } as const satisfies Record<Impact, string>;

/** Why the action says what it says. */
export const actionHint = {
  deploy: "Apply the staged changes and deploy what changed",
  restart: "Only restart-level changes are staged: replicas restart with the new settings, no rebuild",
  none: "The staged changes need no restart: they apply at once",
} as const satisfies Record<Impact, string>;

/** The review badge of a change. */
export const impactBadge = {
  deploy: { label: "Deploy", hint: "Needs a new build or image" },
  restart: { label: "Restart", hint: "Restarts with the running image: no rebuild" },
  none: { label: "Instant", hint: "Takes effect at once: nothing restarts" },
} as const satisfies Record<Impact, { label: string; hint: string }>;
