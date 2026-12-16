// Mock feature flags (?mock=1): one of each stage, one locked by the environment,
// one instance-only. Values live in memory: instance values plus per-project overrides.
import { ApiError } from "@/api/api";
import type { Flag, FlagsApi } from "./api";

type Def = Omit<Flag, "instance" | "enabled" | "source" | "project">;

const defs: Def[] = [
  { key: "flags.assistant", title: "AI assistant", description: "The assistant panel and its tools for this project.", stage: "experimental", default: false, perProject: true },
  { key: "sandbox.enabled", title: "Sandboxes", description: "Create sandboxes: short-lived VMs for code you don't trust.", stage: "beta", default: true, perProject: true },
  { key: "flags.status_pages", title: "Status pages", description: "Public status pages built from monitors.", stage: "beta", default: false, perProject: true },
  { key: "flags.native_components", title: "Native-library components", description: "Load .so/.dll/.dylib components through kild-shim.", stage: "stable", default: true, perProject: false, locked: "KILD_FLAGS_NATIVE_COMPONENTS" },
];

export function mockFlags(): FlagsApi {
  const inst = new Map<string, boolean>();
  const proj = new Map<string, boolean>(); // `${project}|${key}`
  const view = (d: Def, pid?: string): Flag => {
    const i = inst.get(d.key) ?? d.default;
    const p = pid && d.perProject ? proj.get(`${pid}|${d.key}`) : undefined;
    return { ...d, instance: i, project: p, enabled: p ?? i, source: p !== undefined || inst.has(d.key) ? "override" : d.locked ? "env" : "default" };
  };
  const find = (key: string) => {
    const d = defs.find((x) => x.key === key || x.key === `flags.${key}`);
    if (!d) throw new ApiError(404, "No such flag", `${key} is not a feature flag. List them with: kild flags`, "not_found");
    return d;
  };
  const check = (d: Def, pid?: string) => {
    if (pid && !d.perProject) throw new ApiError(422, "Instance only", `${d.title} applies to the whole instance; an admin sets it in the Instance view.`);
    if (!pid && d.locked) throw new ApiError(409, "Set outside Kild", `${d.key} is set by ${d.locked}; change it there.`, "setting_locked");
  };
  return {
    list: async (pid) => defs.map((d) => view(d, pid)),
    async set(key, on, pid) {
      const d = find(key);
      check(d, pid);
      if (pid) proj.set(`${pid}|${d.key}`, on);
      else inst.set(d.key, on);
      return view(d, pid);
    },
    async reset(key, pid) {
      const d = find(key);
      check(d, pid);
      if (pid) proj.delete(`${pid}|${d.key}`);
      else inst.delete(d.key);
      return view(d, pid);
    },
  };
}
