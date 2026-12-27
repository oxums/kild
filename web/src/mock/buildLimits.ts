// Mock build limits (?mock=1, D393): a machine with 8 vCPUs and 16 GB, and the
// builder settings the demo's store has no defs of. The rules are
// core/build/limits.go's, on the one layer the demo keeps.
import { amount, kindOf, LIMIT_CPU, LIMIT_MAX_CPU, LIMIT_MAX_MEMORY, LIMIT_MEMORY, type BuildLimit, type BuildLimits } from "@/buildlimits/logic";
import { resolvedSetting } from "@/settings/store";
import type { SettingDef } from "@/settings/types";

const MACHINE = { cpu: 8, memory: 16 * 1024 ** 3 };
const below = ["workspace", "project", "environment"] as SettingDef["scopes"];
const base = { group: "Builders", client: true, default: 0, min: 0, widget: "build-limit" };
const cpu = { ...base, kind: "float" as const, max: 256, step: 0.25, unit: "vCPU" };
const memory = { ...base, kind: "int" as const, max: 1024 ** 4, unit: "bytes" };

export const buildMockDefs: SettingDef[] = [
  { ...cpu, key: LIMIT_CPU, scopes: below, zero: "No limit", title: "CPU of one build", description: "The most processor time one build may use, all its steps together. No project gets more than builder.limits.max_cpu." },
  { ...memory, key: LIMIT_MEMORY, scopes: below, zero: "No limit", title: "Memory of one build", description: "The most memory one build may use, all its steps together. A build that needs more is ended and says so, instead of making everything on this machine slow." },
  { ...cpu, key: LIMIT_MAX_CPU, scopes: null, zero: "No upper bound", title: "Most CPU a project may give a build", description: "The upper bound of builder.limits.cpu on this server." },
  { ...memory, key: LIMIT_MAX_MEMORY, scopes: null, zero: "No upper bound", title: "Most memory a project may give a build", description: "The upper bound of builder.limits.memory on this server." },
  { group: "Builders", client: false, key: "builder.isolation", kind: "enum", default: "container", options: ["container", "microvm"], scopes: below, title: "Where builds run", description: "container: in the BuildKit all builds of this machine share, on its kernel. microvm: each build gets a BuildKit in a microVM of its own." },
];

const read = (key: string) => Number(resolvedSetting(key)?.value ?? 0);

export function mockBuildLimits(): BuildLimits {
  const notes: string[] = [];
  const one = (key: string, most: string, machine: number): BuildLimit => {
    const asked = read(key);
    const bound = read(most);
    const say = (n: number) => amount(kindOf(key), n);
    let value = bound && (!asked || asked > bound) ? bound : asked;
    if (asked && value < asked) notes.push(`${key} asks for ${say(asked)}, and this server gives a build ${say(bound)} at most (${most})`);
    if (value > machine) {
      notes.push(`${value === asked ? key : most} is ${say(value)}, and this machine has ${say(machine)}, so the build may use all of it`);
      value = machine;
    }
    return { value, machine, ...(bound ? { most: bound } : {}), ...(value ? { setting: value === asked ? key : most } : {}) };
  };
  return { cpu: one(LIMIT_CPU, LIMIT_MAX_CPU, MACHINE.cpu), memory: one(LIMIT_MEMORY, LIMIT_MAX_MEMORY, MACHINE.memory), microvm: resolvedSetting("builder.isolation")?.value === "microvm", notes };
}
