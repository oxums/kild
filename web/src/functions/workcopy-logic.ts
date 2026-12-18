// The Code tab ↔ working copy sync decision (workcopy.ts), kept pure for tests.
import type { FunctionWorkcopy, FunctionWorkcopyPut } from "@/gen/api/types.gen";
import type { Spec } from "./api";
import { specKey } from "./logic";

export type SyncStep = "adopt" | "push" | "discard" | "none";

/**
 * What the Code tab does with its draft. local: the draft now; synced: the
 * spec both sides last agreed on; remote: the server's working copy (when it
 * just changed); head: the deployed code.
 */
export function syncStep(local: Spec, synced: string, head: Spec, remote?: FunctionWorkcopy): SyncStep {
  const l = specKey(local);
  if (remote && specKey(remote.spec) !== synced) return l === synced ? "adopt" : "push"; // theirs is newer; ours wins only if we edited too
  if (l === synced) return "none";
  return l === specKey(head) ? "discard" : "push"; // back to the deployed code: no working copy needed
}

/**
 * What the Code tab sends: only the files it changed since synced (so the server merges it with
 * edits to other files made in VS Code meanwhile), or the whole spec when triggers or limits changed.
 */
export function pushBody(local: Spec, synced: Spec): Pick<FunctionWorkcopyPut, "spec" | "files" | "delete"> {
  if (specKey({ ...local, files: [] }) !== specKey({ ...synced, files: [] })) return { spec: local };
  const before = new Map((synced.files ?? []).map((f) => [f.path, f]));
  const files = (local.files ?? []).filter((f) => {
    const o = before.get(f.path);
    return !o || o.content !== f.content || (o.encoding || "utf8") !== (f.encoding || "utf8");
  });
  const kept = new Set((local.files ?? []).map((f) => f.path));
  return { files, delete: [...before.keys()].filter((p) => !kept.has(p)) };
}
