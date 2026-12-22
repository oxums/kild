// Coding task operations shared by the context menus, the header buttons and
// the palette (coding.*, nav.coding): each confirms what is dangerous,
// updates the cache from the answer and explains failures (what/why/fix).
import { Ban, Code2, Copy, ExternalLink, GitPullRequest, Hand, Plus, Trash2, Workflow } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { ApiError } from "@/api/api";
import { router } from "@/app/router";
import { copy } from "@/sandboxes/actions";
import { confirm } from "@/ui/confirm";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { codingApi, type CodingTask } from "./api";
import { busy, can, changeId } from "./logic";
import { dropTask, putTask, reloadTask } from "./queries";

/** Stops a task; for one whose change waits for a person (held), drops the change. */
export async function cancelTask(t: CodingTask) {
  const held = t.state === "held";
  const ok = await confirm({
    title: held ? `Drop the change of "${t.title}"?` : `Stop "${t.title}"?`,
    body: held
      ? "The change is thrown away and no pull request opens; you cannot bring it back from here. The transcript stays until you delete the task."
      : "The agent stops at once. Its changes stay in the paused sandbox until you delete the task; no pull request is opened.",
    confirmLabel: held ? "Drop the change" : "Stop task",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(codingApi.cancel(t.id), {
    loading: held ? "Dropping the change…" : "Stopping…",
    success: (x) => (putTask(x), held ? { title: "Change dropped", description: "No pull request was opened." } : { title: "Task stopped" }),
    error: held ? "Couldn't drop the change" : "Couldn't stop the task",
  });
}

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
    error: "Couldn't delete the task",
  });
  return true;
}

export async function proposeTask(t: CodingTask) {
  await toast.promise(codingApi.propose(t.id), {
    loading: "Opening the pull request…",
    success: (x) => (putTask(x), { title: "Opening the pull request", description: `${t.changed?.length ?? 0} changed files go to ${t.branch} on ${t.repository}.` }),
    error: "Couldn't open the pull request",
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
    error: "Couldn't open the pull request",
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
    { kind: "item", label: "Open pull request", icon: ExternalLink, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => openPR(t) },
    held
      ? { kind: "item", label: "Read the waiting change", icon: Hand, disabled: c.release, onSelect: () => showChange(t) }
      : { kind: "item", label: "Open pull request now", icon: GitPullRequest, disabled: c.propose, onSelect: () => void proposeTask(t).catch(() => {}) },
    { kind: "item", label: "Open its automation", icon: Workflow, disabled: automation ? false : "A person started it", onSelect: () => router.history.push(automation!) },
    { kind: "separator" },
    { kind: "item", label: "Copy branch", icon: Copy, onSelect: () => copy(t.branch, "Branch") },
    { kind: "item", label: "Copy prompt", icon: Copy, onSelect: () => copy(t.prompt, "Prompt") },
    { kind: "item", label: "Copy pull request link", icon: Copy, disabled: t.pullRequest ? false : "No pull request yet", onSelect: () => copy(t.pullRequest!.url, "Link") },
    { kind: "separator" },
    { kind: "item", label: held ? "Drop the change…" : "Stop", icon: Ban, danger: held, disabled: c.cancel, onSelect: () => void cancelTask(t).catch(() => {}) },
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
