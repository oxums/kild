// The Code tab ↔ working copy sync decision (workcopy.ts), kept pure for tests.
import type { FunctionWorkcopy, FunctionWorkcopyPut } from "@/gen/api/types.gen";
import type { FnFile, Spec } from "./api";
import { digestOf, isBinary, keepContents, specKey } from "./logic";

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
    return !o || digestOf(o) !== digestOf(f) || isBinary(o) !== isBinary(f);
  });
  const kept = new Set((local.files ?? []).map((f) => f.path));
  return { files, delete: [...before.keys()].filter((p) => !kept.has(p)) };
}

/**
 * The draft after a push: `answer` is `sent` merged with what others saved meanwhile (VS Code, the
 * assistant), so what this tab has not touched since sending comes from it. Without that the next push would put
 * the tab's old copy of a file back over theirs.
 */
export function afterPush(draft: Spec, sent: Spec, answer: Spec): Spec {
  const by = (s: Spec) => new Map((s.files ?? []).map((f) => [f.path, f]));
  const [was, now, mine] = [by(sent), by(answer), by(draft)];
  const same = (a: FnFile | undefined, b: FnFile | undefined) => a === b || (!!a && !!b && digestOf(a) === digestOf(b) && isBinary(a) === isBinary(b));
  const files = [...(answer.files ?? []), ...(draft.files ?? []).filter((f) => !now.has(f.path))].flatMap((f) => {
    const l = mine.get(f.path);
    const use = same(l, was.get(f.path)) ? now.get(f.path) : l;
    return use ? [use] : [];
  });
  const rest = (s: Spec) => specKey({ ...s, files: [] });
  const next = keepContents({ ...(rest(draft) === rest(sent) ? answer : draft), files }, draft);
  return specKey(next) === specKey(draft) ? draft : next;
}
