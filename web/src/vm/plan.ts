// The Add picker's "Virtual machine" plan (canvas/add/plan.ts calls it): the
// system, its size, the keys that may sign in and what cloud-init does. Pure, tested.
import { freeName, type Draft, type Plan, type PlanDefaults } from "@/canvas/add/plan";
import { bytes } from "@/lib/format";
import { cloudInitError, GIB, loginUser, osOf, plural, systemName, vmIcon } from "./logic";

export interface VMDraft {
  /** The image's alias; "" until one is picked. */
  image: string;
  /** It takes SSH keys and cloud-init. */
  cloud: boolean;
  /** To download, for the plan's line; 0: not known. */
  download: number;
  cpu: number;
  memory: number;
  disk: number;
  /** The public keys that may sign in; undefined until the profile's are read. */
  keys?: string[];
  cloudInit: string;
  staticAddress: boolean;
}

/** Sizes are vmSchema's defaults. */
export const vmDraftOf = (d: Draft): VMDraft => d.vm ?? { image: "", cloud: true, download: 0, cpu: 2, memory: 2 * GIB, disk: 20 * GIB, cloudInit: "", staticAddress: false };

/** The machine's name: what was typed, else the system's, with a number while that is taken. */
export const vmName = (d: Draft, taken: readonly string[] = []) => d.name.trim() || freeName(osOf(vmDraftOf(d).image) || "machine", taken);

/** Nobody could sign in: these systems come without a password. */
export const noWayIn = (v: VMDraft) => !v.cloud || (v.keys?.length === 0 && !v.cloudInit.trim());

export function vmPlan(d: Draft, o: Pick<PlanDefaults, "names">): Plan {
  const v = vmDraftOf(d);
  if (!v.image) return { items: [], lines: [], error: "Pick a system for the machine." };
  const bad = v.cloud ? cloudInitError(v.cloudInit) : undefined;
  if (bad) return { items: [], lines: [], error: `Cloud-init: ${bad}` };
  const keys = v.cloud ? (v.keys ?? []) : [];
  const script = v.cloud ? v.cloudInit.trim() : "";
  const user = loginUser(v.image);
  const lines = [
    `Downloads ${systemName(v.image)} once${v.download ? ` (${bytes(v.download)})` : ""}, makes a ${bytes(v.disk)} disk and starts it`,
    ...(keys.length ? [`Lets ${plural(keys.length, "SSH key")} sign in as ${user ?? "the system's own user"}`] : []),
    ...(script ? ["Runs your cloud-init at the first start"] : []),
  ];
  return {
    items: [
      {
        name: vmName(d, o.names),
        kind: "vm",
        icon: vmIcon(v.image),
        source: { image: v.image },
        config: {
          cpuLimit: v.cpu,
          memoryLimit: v.memory,
          sizeBytes: v.disk,
          ...(keys.length ? { sshKeys: keys } : {}),
          ...(script ? { cloudInit: v.cloudInit } : {}),
          ...(v.cloud && v.staticAddress ? { staticAddress: true } : {}),
        },
      },
    ],
    lines,
  };
}
