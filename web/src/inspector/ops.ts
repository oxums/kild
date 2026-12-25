// Inspector operations shared by the Webhooks tab, its menus and the capture
// URLs page. Recording rules are service config (config.capture), staged like
// every setting. Recordings act at once: deleting one, clearing a service's,
// rotating or deleting a capture URL ask first (rotate and delete break the
// address senders use); a replay never asks, it is recorded and audited.
import { useSyncExternalStore } from "react";
import type { Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { copy, errorText, stage } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { confirmDeletes } from "@/ui/confirm-deletes";
import { toast } from "@/ui/toast";
import { inspectorApi, inspectorKey } from "./api";
import { bodyText, rulePathError } from "./logic";
import type { CaptureDetail, CaptureRule, CaptureSummary, CaptureURL, CaptureURLInput, ReplayInput } from "./types";

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const refreshLists = () => queryClient.invalidateQueries({ queryKey: inspectorKey.all });

export const rulesOf = (r: Resource | undefined): CaptureRule[] => (Array.isArray(r?.config?.capture) ? (r!.config!.capture as CaptureRule[]) : []);

/** Stages a capture rule on the service (Deploy or apply records from then on). */
export async function recordPath(envId: string, r: Resource, rule: CaptureRule): Promise<boolean> {
  const why = rulePathError(rule.path);
  if (why) {
    toast({ title: "Not a path pattern", description: why, tone: "danger" });
    return false;
  }
  const rules = rulesOf(r).filter((x) => x.path !== rule.path);
  return !!(await stage(envId, r.id, { config: { ...r.config, capture: [...rules, rule] } }, `recording ${rule.path}`));
}

/** Stages removing a capture rule (or all of them). The recordings stay until they age out or are cleared. */
export async function stopRecording(envId: string, r: Resource, path?: string): Promise<boolean> {
  const rules = path ? rulesOf(r).filter((x) => x.path !== path) : [];
  return !!(await stage(envId, r.id, { config: { ...r.config, capture: rules.length ? rules : null } }, path ? `stop recording ${path}` : "stop recording"));
}

/** curl for a recording. Masked values stay masked unless revealed (the command then says ••••••••). */
export async function copyCurl(envId: string, s: CaptureSummary, base: string, reveal = false) {
  try {
    await copy(await inspectorApi.curl(envId, s.id, base, reveal), "curl command");
  } catch (e) {
    fail("Couldn't build the curl command", e);
  }
}

export const copyBody = (d: CaptureDetail, which: "request" | "response" = "request") => copy(bodyText(d[which]), which === "request" ? "body" : "answer body");

export async function removeCapture(envId: string, s: CaptureSummary): Promise<boolean> {
  const ok = await confirm({ title: "Delete this recording?", body: `${s.method} ${s.path} goes for good; replays of it keep their own recordings.`, confirmLabel: "Delete", danger: true });
  if (!ok) return false;
  try {
    await inspectorApi.remove(envId, s.id);
    void refreshLists();
    toast({ title: "Recording deleted", tone: "success", duration: 1600 });
    return true;
  } catch (e) {
    fail("Couldn't delete the recording", e);
    return false;
  }
}

export async function clearService(serviceId: string, name: string): Promise<boolean> {
  const ok = await confirm({ title: `Delete every recording of ${name}?`, body: "The recorded requests and answers go for good. Recording continues; new requests show up as they come.", confirmLabel: "Delete all", danger: true, hold: true });
  if (!ok) return false;
  try {
    const n = await inspectorApi.clear(serviceId);
    void refreshLists();
    toast({ title: `${n} recording${n === 1 ? "" : "s"} deleted`, tone: "success" });
    return true;
  } catch (e) {
    fail("Couldn't delete the recordings", e);
    return false;
  }
}

/** Sends a recording again. The answer is the replay's own recording (replayOf points back). */
export async function replay(envId: string, s: CaptureSummary, input: ReplayInput, label: string): Promise<CaptureDetail | null> {
  try {
    const d = await inspectorApi.replay(envId, s.id, input);
    void refreshLists();
    const good = d.status >= 200 && d.status < 300;
    toast({
      title: d.error ? `Replay to ${label} failed` : `Replayed to ${label}: ${d.status}`,
      description: d.error ?? (good ? `${d.method} ${d.path} in ${d.durationMs} ms. The replay is recorded next to the original.` : "The target answered, but not with a success. Open the replay to see its answer."),
      tone: d.error || !good ? "danger" : "success",
    });
    return d;
  } catch (e) {
    fail("Couldn't replay", e);
    return null;
  }
}

// ---- capture URLs ----

const refreshURLs = (envId: string) => queryClient.invalidateQueries({ queryKey: inspectorKey.urls(envId) });

export async function createURL(envId: string, input: CaptureURLInput): Promise<CaptureURL | null> {
  try {
    const u = await inspectorApi.createURL(envId, input);
    void refreshURLs(envId);
    if (!u.masked) void copy(u.address, "capture URL");
    return u;
  } catch (e) {
    fail("Couldn't create the capture URL", e);
    return null;
  }
}

export async function updateURL(envId: string, id: string, input: CaptureURLInput): Promise<boolean> {
  try {
    if (!(await confirmDeletes((confirmDelete) => inspectorApi.updateURL(envId, id, { ...input, confirmDelete })))) return false;
    void refreshURLs(envId);
    return true;
  } catch (e) {
    fail("Couldn't save the capture URL", e);
    return false;
  }
}

export async function rotateURL(envId: string, u: CaptureURL): Promise<boolean> {
  const ok = await confirm({
    title: `New address for ${u.name || "this capture URL"}?`,
    body: "The current address stops at once: senders still using it get 404 until you give them the new one. Recordings stay.",
    confirmLabel: "Rotate",
    danger: true,
  });
  if (!ok) return false;
  try {
    const n = await inspectorApi.rotateURL(envId, u.id);
    void refreshURLs(envId);
    if (!n.masked) void copy(n.address, "new capture URL");
    return true;
  } catch (e) {
    fail("Couldn't rotate the address", e);
    return false;
  }
}

export async function deleteURL(envId: string, u: CaptureURL): Promise<boolean> {
  const ok = await confirm({
    title: `Delete ${u.name || "this capture URL"}?`,
    body: "Its address stops at once (404) and its recordings and pending forwards go with it.",
    confirmLabel: "Delete",
    danger: true,
    typeToConfirm: u.name || undefined,
    hold: !u.name,
  });
  if (!ok) return false;
  try {
    await inspectorApi.deleteURL(envId, u.id);
    void refreshURLs(envId);
    toast({ title: "Capture URL deleted", tone: "success", duration: 1600 });
    return true;
  } catch (e) {
    fail("Couldn't delete the capture URL", e);
    return false;
  }
}

// ---- the replay dialog: state, so menus outside React can open it ----

/** same: Replay… (the recording's own service first); other: Replay to… (another environment or an address first). */
export type ReplayRequest = { envId: string; capture: CaptureSummary; pick: "same" | "other"; canEdit: boolean } | null;
let current: ReplayRequest = null;
const listeners = new Set<() => void>();
export function openReplay(r: ReplayRequest) {
  current = r;
  listeners.forEach((f) => f());
}
function subscribe(f: () => void) {
  listeners.add(f);
  return () => {
    listeners.delete(f);
  };
}
export const useReplayRequest = () => useSyncExternalStore(subscribe, () => current);
