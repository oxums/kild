// Coding task operations shared by the context menus, the header buttons and
// the palette (coding.*, nav.coding): each confirms what is dangerous,
// updates the cache from the answer and explains failures (what/why/fix).
import { Ban, Code2, Copy, ExternalLink, GitPullRequest, Hand, MessagesSquare, Plus, RotateCcw, Square, Trash2, Workflow } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";
import { why } from "@/automations/logic";
import { copyText } from "@/panel/CopyButton";
import { copy } from "@/sandboxes/actions";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { codingApi, type AccessAsk, type Answer, type CodingTask, type CodingTaskView, type QueuedMessage } from "./api";
import { compose, toField } from "./drafts";
import { busy, can, changeId } from "./logic";
import { dropTask, putAsks, putTask, qks, reloadTask } from "./queries";
import { conversationText } from "./turns";

/** Copies without repeating the text in the toast: a whole file or answer does not fit there. */
export const copyQuietly = (text: string | (() => Promise<string>), what: string) => void copyText(text, what).then((ok) => ok && toast({ title: `Copied the ${what}`, tone: "success" }));

const couldnt = (title: string) => (e: unknown) => ({ title, description: why(e) });
const failed = (title: string) => (e: unknown) => void toast({ ...couldnt(title)(e), tone: "danger" });

/** Ends a task for good; for one whose change waits for a person (held), drops the change. */
export async function cancelTask(t: CodingTask) {
  const held = t.state === "held";
  const ok = await confirm({
    title: held ? `Drop the change of "${t.title}"?` : t.headless ? `Stop "${t.title}"?` : `End "${t.title}"?`,
    body: held
      ? "The change is thrown away and no pull request opens; you cannot bring it back from here. The transcript stays until you delete the task."
      : `${t.headless ? "The agent stops at once." : "The agent stops, and the workspace takes no more messages."} Its changes stay in the sandbox until that is deleted, and no pull request is opened.`,
    confirmLabel: held ? "Drop the change" : t.headless ? "Stop task" : "End task",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(codingApi.cancel(t.id), {
    loading: held ? "Dropping the change…" : t.headless ? "Stopping…" : "Ending…",
    success: (x) => (putTask(x), held ? { title: "Change dropped", description: "No pull request was opened." } : { title: t.headless ? "Task stopped" : "Task ended" }),
    error: couldnt(held ? "Couldn't drop the change" : t.headless ? "Couldn't stop the task" : "Couldn't end the task"),
  });
}

/** Ends the answer the agent is giving. Nothing is lost by it, so nothing asks. */
export const stopAnswer = (t: Pick<CodingTask, "id">) => codingApi.stop(t.id).then(putTask, failed("Couldn't stop the agent"));

/** Answers for a host that the sandbox asks for. The first answer counts, so one that came too late only says who was faster. */
export async function answerHost(taskId: string, a: AccessAsk, answer: Answer) {
  const items = () => queryClient.getQueryData<CodingTaskView>(qks.task(taskId))?.access.items ?? [];
  try {
    const now = await codingApi.answer(taskId, a.id, answer);
    putAsks(taskId, items().map((x) => (x.id === a.id ? now : x)));
  } catch (e) {
    await reloadTask(taskId).catch(() => {});
    const is = items().find((x) => x.id === a.id);
    if (e instanceof ApiError && e.status === 409 && is && is.state !== "waiting") toast({ title: "Already answered", description: why(e) });
    else failed(answer === "deny" ? `Couldn't say no to ${a.host}` : `Couldn't allow ${a.host}`)(e);
  }
}

/** Shuts a host again that this task was allowed. Nothing is lost by it, so nothing asks. */
export async function takeBack(taskId: string, a: AccessAsk) {
  try {
    const now = await codingApi.answer(taskId, a.id, "revoke");
    putAsks(taskId, (queryClient.getQueryData<CodingTaskView>(qks.task(taskId))?.access.items ?? []).map((x) => (x.id === a.id ? now : x)));
  } catch (e) {
    await reloadTask(taskId).catch(() => {});
    failed(`Couldn't take back ${a.host}`)(e);
  }
}

/** Takes a message that the agent has not read back into the field. */
export function editWaiting(t: CodingTask, m: QueuedMessage) {
  toField();
  return codingApi.drop(t.id, m.id).then(() => compose(t.id, m.text), failed("Couldn't take the message back"));
}

export function dropWaiting(t: CodingTask, m: QueuedMessage) {
  toField();
  return codingApi.drop(t.id, m.id).catch(failed("Couldn't remove the message"));
}

/** Stops what the agent does, so that it reads all that waits now. */
export function sendWaiting(t: CodingTask) {
  toField();
  return codingApi.message(t.id, "", true).then(putTask, failed("Couldn't send it now"));
}

/** Opens the New task dialog with what t was asked. */
export const startAgain = (t: CodingTask) =>
  void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: t.projectId, envId: t.environmentId }, search: { task: t.id, new: true, again: t.id } });

export async function deleteTask(t: CodingTask): Promise<boolean> {
  const ok = await confirm({
    title: `Delete "${t.title}"?`,
    body: busy(t.state)
      ? "It is still running: the agent stops, and its sandbox and transcript are deleted for good. An open pull request stays open."
      : "Its sandbox and transcript are deleted for good. An open pull request stays open on the forge.",
    confirmLabel: "Delete task",
    danger: true,
    hold: busy(t.state),
  });
  if (!ok) return false;
  await toast.promise(codingApi.remove(t.id), {
    loading: "Deleting…",
    success: () => (dropTask(t.environmentId, t.id), { title: "Task deleted" }),
    error: couldnt("Couldn't delete the task"),
  });
  return true;
}

export async function proposeTask(t: Pick<CodingTask, "id">) {
  const waiting = queryClient.getQueryData<CodingTaskView>(qks.task(t.id))?.queue?.length;
  if (waiting && !(await confirm({ title: "Open the pull request now?", body: `The agent has not read ${waiting === 1 ? "a message" : `${waiting} messages`} yet. An open pull request ends the workspace, so nothing answers ${waiting === 1 ? "it" : "them"}.`, confirmLabel: "Open pull request" }))) return;
  await toast.promise(codingApi.propose(t.id), {
    loading: "Opening the pull request…",
    success: (x) => (putTask(x), { title: "Opening the pull request", description: `${x.changed?.length ?? 0} changed files go to ${x.branch} on ${x.repository}.` }),
    error: couldnt("Couldn't open the pull request"),
  });
}

/**
 * Opens the pull request of the change in t, the one the person read: its digest goes along. When the
 * server holds another one by now (409), the task is read again, so the new files are on screen.
 */
export async function releaseTask(t: CodingTask) {
  const read = t.hold;
  if (!read) return;
  const release = async () => {
    try {
      return await codingApi.release(t.id, read.digest);
    } catch (e) {
      const now = e instanceof ApiError && e.status === 409 ? await reloadTask(t.id).catch(() => null) : null;
      if (now?.hold && now.hold.digest !== read.digest)
        throw new ApiError(409, "The change moved on", "Its files are not the ones you read, so nothing was opened. The new ones are shown now: read them, then open the pull request or drop the change.", "conflict");
      throw e;
    }
  };
  await toast.promise(release(), {
    loading: "Opening the pull request…",
    success: (x) => (putTask(x), { title: "Opening the pull request", description: `${read.files.length} changed ${read.files.length === 1 ? "file goes" : "files go"} to ${t.branch} on ${t.repository}.` }),
    error: couldnt("Couldn't open the pull request"),
  });
}

/** The waiting change on screen: scrolled to where the task is open, else its task is opened. Releasing starts there, never from a menu. */
function showChange(t: CodingTask) {
  const open = document.getElementById(changeId(t));
  if (open) open.scrollIntoView({ block: "start" });
  else void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: t.projectId, envId: t.environmentId }, search: { task: t.id } });
}

/** Where the automation that started t is shown. A string link: its page is another package's route. */
export const automationHref = (t: CodingTask) => (t.automation ? `/p/${encodeURIComponent(t.projectId)}/automations?automation=${encodeURIComponent(t.automation.id)}` : undefined);

export function openPR(t: CodingTask) {
  if (t.pullRequest) window.open(t.pullRequest.url, "_blank", "noopener");
}

/** The task's context menu: the same actions as its header buttons. */
export function taskMenu(t: CodingTask, onGone?: () => void): MenuEntry[] {
  const c = can(t);
  const held = t.state === "held";
  const automation = automationHref(t);
  return [
    { kind: "item", label: "Go to pull request", icon: ExternalLink, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => openPR(t) },
    held
      ? { kind: "item", label: "Read the waiting change", icon: Hand, disabled: c.release, onSelect: () => showChange(t) }
      : { kind: "item", label: "Open pull request", icon: GitPullRequest, disabled: c.propose, onSelect: () => void proposeTask(t).catch(() => {}) },
    { kind: "item", label: "Open its automation", icon: Workflow, disabled: automation ? false : "A person started it", onSelect: () => router.history.push(automation!) },
    { kind: "item", label: "Start again…", icon: RotateCcw, onSelect: () => startAgain(t) },
    { kind: "separator" },
    { kind: "item", label: "Copy branch", icon: Copy, onSelect: () => copy(t.branch, "Branch") },
    { kind: "item", label: "Copy prompt", icon: Copy, onSelect: () => copy(t.prompt, "Prompt") },
    { kind: "item", label: "Copy conversation", icon: MessagesSquare, onSelect: () => copyQuietly(() => codingApi.get(t.id).then((v) => conversationText(v.task, v.events ?? [])), "conversation") },
    { kind: "item", label: "Copy pull request link", icon: Copy, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => copy(t.pullRequest!.url, "Link") },
    { kind: "separator" },
    ...(t.headless ? [] : [{ kind: "item" as const, label: "Stop the agent", icon: Square, disabled: c.stop, onSelect: () => void stopAnswer(t) }]),
    { kind: "item", label: held ? "Drop the change…" : t.headless ? "Stop…" : "End task…", icon: Ban, danger: true, disabled: c.cancel, onSelect: () => void cancelTask(t).catch(() => {}) },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void deleteTask(t).then((gone) => gone && onGone?.(), () => {}) },
  ];
}

const needEnv = (c: { projectId?: string; envId?: string }) => (c.projectId && c.envId ? false : "Open a project first");

registerActions([
  {
    id: "nav.coding",
    title: "Go to coding tasks",
    group: "Navigate",
    icon: Code2,
    shortcut: ["g", "t"],
    keywords: ["agent", "ai", "pull request", "pr", "workspace", "claude", "code"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: c.projectId!, envId: c.envId! } }),
  },
  {
    id: "coding.new",
    title: "New coding task…",
    group: "Coding",
    icon: Plus,
    keywords: ["agent", "ai", "pull request", "pr", "fix", "implement"],
    disabled: needEnv,
    run: (c) => void router.navigate({ to: "/p/$projectId/e/$envId/coding", params: { projectId: c.projectId!, envId: c.envId! }, search: { new: true } }),
  },
]);
