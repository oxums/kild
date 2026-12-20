// Queue operations shared by the card, its menus, the panel and the palette.
// Adding and deleting a queue are staged like every edit; message operations
// act at once. Dangerous ones confirm first (purge and rotate by typing the
// name, GitHub's repo-delete pattern; moving several messages to the dead
// letters with a plain confirmation); reversible ones offer Undo instead.
import { runAction } from "@/actions/registry";
import type { ID } from "@/api/types";
import { stagePlan } from "@/canvas/add/stage";
import { canvasHandle, startRename } from "@/canvas/handle";
import { copyText, resourceOf } from "@/canvas/ops";
import { copyText as copySecret } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { connectTo } from "@/templates/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { queuesApi } from "./api";
import { compact, connectVariables, span } from "./logic";
import { notDeployed, queueOf, refreshQueue } from "./queries";
import type { PurgeState, QueueRotation, SendInput } from "./types";

export const QUEUE_ICON = { kind: "lucide", value: "inbox" } as const;

const fail = (title: string, e: unknown) => toast({ title, description: errorText(e), tone: "danger" });
const nameOf = (envId: ID, id: ID) => resourceOf(envId, id)?.name ?? queueOf(id)?.name ?? "the queue";
const plural = (n: number, one: string, many = `${one}s`) => `${compact(n)} ${n === 1 ? one : many}`;

/** Opens the queue's panel on a tab (the canvas selects it). */
export const openQueue = (id: ID, tab = "messages") => canvasHandle.get()?.openResource(id, tab);

/** Stages a new queue where you are looking, selects it and starts renaming it on the canvas. */
export async function addQueue(envId: ID, name = "queue") {
  let ids: string[];
  try {
    ids = await stagePlan(envId, [{ name, kind: "queue", icon: { ...QUEUE_ICON }, config: {} }]);
  } catch {
    return; // stagePlan showed why
  }
  const id = ids[0];
  if (!id) return;
  canvasHandle.get()?.select([id]);
  startRename(id);
  toast({
    title: `${nameOf(envId, id)} staged`,
    description: "Deploy to create the queue and its variables (QUEUE_URL, QUEUE_TOKEN). Then connect services to it from their menu: Connect to queue.",
    tone: "success",
    action: { label: "Review", onClick: () => void runAction("canvas.review") },
  });
}

/** Publishes one test message; the toast offers to peek at it. */
export async function sendTest(envId: ID, id: ID, input: SendInput): Promise<boolean> {
  const name = nameOf(envId, id);
  try {
    const r = await queuesApi.send(id, input);
    void refreshQueue(id);
    toast(
      r.duplicate
        ? { title: "Not sent again", description: `${name} saw this deduplication id within its window, so it kept the first message (${r.id}). Clear Deduplication id to send a copy.`, tone: "info" }
        : { title: `Sent to ${name}`, description: input.delayMs ? `Message ${r.id}, delivered in ${span(input.delayMs)}.` : `Message ${r.id}.`, tone: "success", action: { label: "Peek", onClick: () => openQueue(id) } },
    );
    return true;
  } catch (e) {
    fail(`Couldn't send to ${name}`, e);
    return false;
  }
}

/** Dead letters back to ready; without ids every dead letter, after a confirmation with the count. Undo moves them back. */
export async function requeue(envId: ID, id: ID, ids?: string[]): Promise<boolean> {
  const name = nameOf(envId, id);
  if (!ids?.length) {
    const dead = queueOf(id)?.stats.dead;
    const ok = await confirm({
      title: dead ? `Retry ${plural(dead, "dead letter")}?` : "Retry every dead letter?",
      body: `They go back to ready with their attempts reset, and consumers get them again. If the bug that made them fail is still there, they fail again and come back here after ${queueOf(id)?.settings.maxAttempts ?? "the max"} attempts.`,
      confirmLabel: "Retry all",
    });
    if (!ok) return false;
  }
  try {
    const n = await queuesApi.requeue(id, ids);
    void refreshQueue(id);
    toast({
      title: n ? `${plural(n, "message")} back in ${name}` : "Nothing to retry",
      description: n ? "Ready again, attempts reset." : "Those messages are not dead letters any more: another tab or a consumer moved them.",
      tone: n ? "success" : "info",
      undo: n > 0 && ids?.length ? () => deadLetter(envId, id, ids, { quiet: true }) : undefined,
    });
    return true;
  } catch (e) {
    fail(`Couldn't retry messages of ${name}`, e);
    return false;
  }
}

/** Stops delivering messages (poison messages). Several at once confirm first; Undo retries them. */
export async function deadLetter(envId: ID, id: ID, ids: string[], o: { quiet?: boolean } = {}): Promise<boolean> {
  if (!ids.length) return false;
  const name = nameOf(envId, id);
  if (ids.length > 1 && !o.quiet) {
    const ok = await confirm({
      title: `Move ${plural(ids.length, "message")} to the dead letters?`,
      body: `${name} stops delivering them. A consumer working on one now gets a stale receipt when it acknowledges. You can retry them later from the Dead tab.`,
      confirmLabel: "Move to dead letters",
      danger: true,
    });
    if (!ok) return false;
  }
  try {
    const n = await queuesApi.deadLetter(id, ids, "moved to the dead letters from the dashboard");
    void refreshQueue(id);
    if (o.quiet) return true;
    toast({
      title: n ? `${plural(n, "message")} moved to the dead letters` : "Nothing moved",
      description: n ? `${name} won't deliver ${n === 1 ? "it" : "them"} until retried.` : "Those messages are gone or already dead: a consumer may have acknowledged them.",
      tone: n ? "success" : "info",
      undo: n ? () => requeue(envId, id, ids) : undefined,
    });
    return true;
  } catch (e) {
    fail(`Couldn't move messages of ${name}`, e);
    return false;
  }
}

const purged: Record<PurgeState, string> = { ready: "ready messages", dead: "dead letters", "": "messages" };

/** Deletes messages for good; the dialog has already checked the typed name (the server checks it again). */
export async function purge(envId: ID, id: ID, state: PurgeState, typed: string): Promise<boolean> {
  const name = nameOf(envId, id);
  try {
    const n = await queuesApi.purge(id, state, typed);
    void refreshQueue(id);
    toast({ title: `Purged ${name}`, description: `${compact(n)} ${purged[state]} deleted.`, tone: "success" });
    return true;
  } catch (e) {
    fail(`Couldn't purge ${name}`, e);
    return false;
  }
}

/** New token generation; the dialog shows the result. */
export async function rotate(envId: ID, id: ID, typed: string, redeploy: boolean): Promise<QueueRotation | null> {
  try {
    const r = await queuesApi.rotate(id, typed, redeploy);
    void refreshQueue(id);
    return r;
  } catch (e) {
    fail(`Couldn't rotate the tokens of ${nameOf(envId, id)}`, e);
    return null;
  }
}

/** Copies QUEUE_URL (from the view, read now when not loaded). */
export async function copyUrl(envId: ID, id: ID) {
  try {
    copyText(queueOf(id)?.url ?? (await queuesApi.view(id)).url, "QUEUE_URL");
  } catch (e) {
    if (notDeployed(e)) toast({ title: `${nameOf(envId, id)} isn't deployed yet`, description: "Its address and tokens exist once it is created: deploy it first (Review in the canvas bar).", tone: "info" });
    else fail("Couldn't read the queue's address", e);
  }
}

/**
 * Copies a token without showing it (a toast would put a secret on screen).
 * The token is read only now, inside the click (ClipboardItem keeps Safari's
 * permission). Needs manage permission; the server audits the read.
 */
export async function copyToken(envId: ID, id: ID, which: "token" | "publishToken" = "token") {
  const label = which === "token" ? "QUEUE_TOKEN" : "QUEUE_PUBLISH_TOKEN";
  if (!(await copySecret(() => queuesApi.connection(id).then((c) => c[which]), label))) return;
  toast({
    title: `Copied ${label} of ${nameOf(envId, id)}`,
    description: which === "token" ? "It can publish and consume. Keep it secret; Rotate tokens in Settings revokes it." : "It can only publish. Rotate tokens in Settings revokes it.",
    tone: "success",
    duration: 3000,
  });
}

/** Stages <NAME>_QUEUE_URL and <NAME>_QUEUE_TOKEN on the service as references to the queue (D42: the reference draws the wire). */
export function connectToQueue(envId: ID, queueId: ID, serviceId: ID) {
  const q = resourceOf(envId, queueId);
  if (!q) return Promise.resolve(false);
  return connectTo(envId, queueId, serviceId, connectVariables(q.name));
}
